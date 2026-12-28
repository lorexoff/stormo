package update

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
)

const (
	sumsFile      = "SHA256SUMS"
	signatureFile = "SHA256SUMS.sig"

	maxSums      = 64 << 10
	maxSignature = 16 << 10
	maxProgram   = 100 << 20
	maxRedirects = 5
)

// Changed by tests only.
var (
	address                     = "https://github.com/lorexoff/stormo/releases"
	transport http.RoundTripper = direct()
	silence                     = time.Minute      // without a byte
	whole                       = 30 * time.Minute // for one file
)

// direct is a transport that gives the bytes as they are. It obeys the proxies of
// the environment.
func direct() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DisableCompression = true
	return t
}

// SetForTest makes the releases come from another address, signed by other keys,
// until restore is called. Outside of a test it panics: a user must have no way
// to do this.
func SetForTest(from string, through http.RoundTripper, signers string) (restore func()) {
	if flag.Lookup("test.v") == nil {
		panic("update: SetForTest outside of a test")
	}
	a, t, s := address, transport, allowedSigners
	address, transport, allowedSigners = from, through, signers
	return func() { address, transport, allowedSigners = a, t, s }
}

// refused is a release, a program or a folder that is not good: to try again
// does not help.
type refused struct {
	message string
	cause   error // can be nil
}

func (e *refused) Error() string { return e.message }
func (e *refused) Unwrap() error { return e.cause }

func refuse(format string, args ...any) error { return &refused{message: fmt.Sprintf(format, args...)} }

// ExitCode is what a command exits with after an error of this package.
func ExitCode(err error) int {
	var r *refused
	switch {
	case err == nil:
		return model.ExitOK
	case errors.As(err, &r):
		return model.ExitConfig
	}
	return model.ExitInfra
}

const versionPattern = `v(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)`

var (
	releaseVersion = regexp.MustCompile(`^` + versionPattern + `$`)
	sumLine        = regexp.MustCompile(`^([0-9a-f]{64}) [ *](\S+)$`)
)

// IsRelease says whether version is that of a release, vX.Y.Z. A program built in
// another way, or by a package manager, links something else.
func IsRelease(version string) bool { return releaseVersion.MatchString(version) }

// Compare is negative if the release a is older than b, positive if it is newer.
// Both must be IsRelease.
func Compare(a, b string) int {
	as, bs := strings.Split(a[1:], "."), strings.Split(b[1:], ".")
	order := 0
	for i := range as {
		// Without zeros in front the longer number is the larger one.
		order = cmp.Or(order, cmp.Compare(len(as[i]), len(bs[i])), strings.Compare(as[i], bs[i]))
	}
	return order
}

// Release is a release whose signature is good, for this system and processor.
type Release struct {
	Version string
	Key     string // fingerprint of the key that signed it

	folder string // where its files are, empty for GitHub
	name   string
	sum    string
}

// Find checks the signature of a release and reads what it holds. Without a
// version it is the latest, without a folder it comes from GitHub. It writes
// nothing.
func Find(ctx context.Context, version, folder string) (*Release, error) {
	if version != "" && !IsRelease(version) {
		return nil, refuse("%q is not the version of a release, such as v0.3.1", version)
	}
	keys, err := parseSigners(allowedSigners)
	if err != nil {
		return nil, refuse("this program has no keys to check a release with (%v): see docs/install.md", err)
	}
	what := cmp.Or(version, "the latest release")
	if folder != "" {
		what = cmp.Or(version, folder)
	}
	var sums, signature bytes.Buffer
	if err := fetch(ctx, &sums, folder, version, sumsFile, maxSums); err != nil {
		if folder == "" && errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%s is not at %s", what, address)
		}
		return nil, err
	}
	err = fetch(ctx, &signature, folder, version, signatureFile, maxSignature)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	key, ok := verify(keys, sums.Bytes(), signature.Bytes())
	if !ok {
		return nil, refuse("the checksums of %s are not signed by a key this program knows: nothing was changed. "+
			"A program much older than the release must first go to the version docs/install.md names", what)
	}
	// Only now the text says something.
	r := &Release{Key: key.fingerprint(), folder: folder}
	platform := "_" + runtime.GOOS + "_" + runtime.GOARCH
	for _, line := range strings.Split(strings.TrimSuffix(sums.String(), "\n"), "\n") {
		m := sumLine.FindStringSubmatch(line)
		if m == nil {
			return nil, refuse("the checksums of %s have a line that is not a checksum", what)
		}
		v, ours := strings.CutPrefix(m[2], "stormo_")
		v, here := strings.CutSuffix(v, platform)
		if !ours || !here {
			continue
		}
		if r.name != "" || !IsRelease(v) {
			return nil, refuse("the checksums of %s do not name one program for %s/%s", what, runtime.GOOS, runtime.GOARCH)
		}
		r.Version, r.sum, r.name = v, m[1], m[2]
	}
	if r.name == "" {
		return nil, refuse("%s has no program for %s/%s", what, runtime.GOOS, runtime.GOARCH)
	}
	// Who controls the address can give an old release, with its good signature.
	if version != "" && r.Version != version {
		return nil, refuse("what was given as %s is %s: nothing was changed", version, r.Version)
	}
	return r, nil
}

// fetch writes a file of a release to w. The error is fs.ErrNotExist if it is not
// there.
func fetch(ctx context.Context, w io.Writer, folder, version, name string, limit int64) error {
	if folder != "" {
		f, err := nowait.Open(filepath.Join(folder, name))
		if errors.Is(err, fs.ErrNotExist) {
			return &refused{fmt.Sprintf("%s has no %s: download it there", folder, name), err}
		}
		if err != nil {
			return refuse("%v", err)
		}
		defer f.Close()
		return copyUpTo(w, f, name, limit)
	}
	if version == "" {
		return download(ctx, w, address+"/latest/download/"+name, limit)
	}
	return download(ctx, w, address+"/download/"+version+"/"+name, limit)
}

func copyUpTo(w io.Writer, r io.Reader, name string, limit int64) error {
	n, err := io.Copy(w, io.LimitReader(r, limit+1))
	if err == nil && n > limit {
		return refuse("%s is larger than %d bytes: it is not from a release", name, limit)
	}
	return err
}

func download(ctx context.Context, w io.Writer, from string, limit int64) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	slow := time.AfterFunc(whole, func() { cancel(fmt.Errorf("it was not over after %s", whole)) })
	defer slow.Stop()
	quiet := time.AfterFunc(silence, func() { cancel(fmt.Errorf("nothing came for %s", silence)) })
	defer quiet.Stop()
	failed := func(err error) error {
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
		// Where it was sent is long, and changes each time.
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err
		}
		return fmt.Errorf("download %s: %w", from, err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, from, nil) //nolint:gosec // G704: the address is fixed, and the version is vX.Y.Z
	if err != nil {
		return failed(err)
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(next *http.Request, before []*http.Request) error {
		if next.URL.Scheme != "https" {
			return errors.New("sent to an address without https")
		}
		if len(before) > maxRedirects {
			return fmt.Errorf("sent on more than %d times", maxRedirects)
		}
		return nil
	}}
	resp, err := client.Do(request) //nolint:gosec // G704: what comes from there counts only if it is signed
	if err != nil {
		return failed(err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return failed(fs.ErrNotExist)
	default:
		return failed(errors.New(resp.Status))
	}
	err = copyUpTo(w, heardReader{resp.Body, quiet}, from, limit)
	if err == nil {
		err = context.Cause(ctx) // the body can also end well in the moment it is cut
	}
	var no *refused
	if err != nil && !errors.As(err, &no) {
		return failed(err)
	}
	return err
}

// heardReader starts the silence again at each byte.
type heardReader struct {
	io.Reader
	quiet *time.Timer
}

func (r heardReader) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	if n > 0 {
		r.quiet.Reset(silence)
	}
	return n, err
}
