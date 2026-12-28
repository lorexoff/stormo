package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.yaml.in/yaml/v3"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/tlsid"
)

const (
	dialLimit     = 3 * time.Second // a sleeping coordinator must not stall the fallback
	briefLimit    = 2 * time.Second
	callLimit     = 10 * time.Second
	manifestLimit = time.Minute
	stallLimit    = 30 * time.Second // without progress, for transfers of any size
	busyLimit     = 30 * time.Second // for a coordinator that has too many requests of this access

	fallbackLocal = "local"
	fallbackNever = "never"
)

// userConfig is <home>/config.yaml.
type userConfig struct {
	Coordinator string `yaml:"coordinator"`
	Fingerprint string `yaml:"fingerprint,omitempty"` // empty: a certificate the system trusts
	Token       string `yaml:"token"`
	Fallback    string `yaml:"fallback,omitempty"`
}

// readPrivate reads a file that holds a token: nobody else may access it.
func readPrivate(path string) ([]byte, error) {
	f, err := nowait.Open(path) // a job of this user can replace it
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("other users can access the token in %s (mode %04o): run chmod 600 %s", path, info.Mode().Perm(), path)
	}
	return io.ReadAll(io.LimitReader(f, 1<<20))
}

// quoted is what a YAML error repeats from the file, which can be the token.
var quoted = regexp.MustCompile("`[^`]*`")

// readYAML reads a private file into v. Its errors never repeat the content.
func readYAML(path string, v any) error {
	b, err := readPrivate(path)
	if err != nil {
		return err
	}
	d := yaml.NewDecoder(bytes.NewReader(b))
	d.KnownFields(true)
	if err := d.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s: %s", path, quoted.ReplaceAllString(err.Error(), "`...`"))
	}
	if err := d.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%s: only one YAML document is allowed", path)
	}
	return nil
}

// askForAccess is how a person gets into a coordinator that others run. The string
// in its data directory makes an administrator of whoever uses it.
const askForAccess = "ask an administrator for an access string, made with: stormo token create <name> --role user; then: "

// coordinatorAccess is the access string of the coordinator of this machine, if
// there is one, for the person who runs it.
func (a *App) coordinatorAccess() (file string, found bool) {
	file = filepath.Join(a.Home, "server", accessName)
	_, err := os.Lstat(file)
	return file, err == nil
}

// errNoAccess means that this user has no access to a coordinator that others run.
var errNoAccess = errors.New(askForAccess + "stormo connect -")

// needsAccess tells whether a role or an access is the reason of an error.
func needsAccess(err error) bool {
	var no *refusal
	return errors.Is(err, errNoAccess) || errors.As(err, &no) && !no.foreign &&
		(no.status == http.StatusUnauthorized || no.status == http.StatusForbidden)
}

func (a *App) howToConnect() string {
	if file, found := a.coordinatorAccess(); found {
		return "stormo connect - < " + word(file)
	}
	return errNoAccess.Error()
}

func (a *App) loadConfig() (userConfig, error) {
	var cfg userConfig
	path := a.configPath()
	err := readYAML(path, &cfg)
	if _, ours := a.coordinatorAccess(); errors.Is(err, os.ErrNotExist) && !ours {
		return cfg, fmt.Errorf("no user configuration in %s: %w", path, errNoAccess)
	}
	if errors.Is(err, os.ErrNotExist) {
		return cfg, fmt.Errorf("no user configuration in %s: %s", path, a.howToConnect())
	}
	if err != nil {
		return cfg, err
	}
	if cfg.Fallback == "" {
		cfg.Fallback = fallbackLocal
	}
	if cfg.Fallback != fallbackLocal && cfg.Fallback != fallbackNever {
		err = errors.New("fallback must be local or never")
	} else {
		cfg.Coordinator, err = checkConnection(cfg.Coordinator, cfg.Fingerprint, cfg.Token)
	}
	if err != nil {
		return cfg, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func (a *App) configPath() string { return filepath.Join(a.Home, "config.yaml") }

// checkConnection checks what a configuration says about the coordinator and
// returns its URL.
func checkConnection(coordinator, fingerprint, token string) (string, error) {
	if token == "" {
		return "", errors.New("token is missing")
	}
	if !validToken(token) {
		return "", errors.New("token must not hold blanks or control characters")
	}
	if _, err := tlsid.ClientConfig(fingerprint); err != nil {
		return "", err
	}
	return coordinatorURL(coordinator)
}

// validToken reports whether s can be a token: it goes into a header.
func validToken(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

// coordinatorURL accepts https and a host, nothing else. The error never repeats
// the value, which can hold a password.
func coordinatorURL(s string) (string, error) {
	s = strings.TrimSuffix(s, "/")
	u, err := url.Parse(s)
	if err == nil && u.Scheme == "http" {
		return "", errors.New("coordinator: plain http would send the token unencrypted: the URL must start with https://")
	}
	if err != nil || u.Scheme != "https" || u.Host == "" ||
		u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("coordinator must be a URL like https://127.0.0.1:7711, without path, user or query")
	}
	return s, nil
}

type client struct {
	cfg    userConfig
	source string // where cfg is from, for messages
	http   *http.Client
	book   *addressBook // of the client, unless a caller makes it that of the node
}

// client reads the configuration; without one it has said why.
func (a *App) client() (*client, bool) {
	cfg, err := a.loadConfig()
	if err != nil {
		a.fail(model.ExitConfig, err)
		return nil, false
	}
	c, err := a.newClient(cfg, a.configPath())
	if err != nil {
		a.fail(model.ExitConfig, err)
		return nil, false
	}
	return c, true
}

func (a *App) newClient(cfg userConfig, source string) (*client, error) {
	verify, err := tlsid.ClientConfig(cfg.Fingerprint)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// The token goes to the coordinator and nowhere else.
	transport.Proxy = nil
	transport.TLSClientConfig = verify
	transport.DialContext = a.dial
	if a.dial == nil {
		transport.DialContext = (&net.Dialer{Timeout: dialLimit}).DialContext
	}
	book := newAddressBook(a.Home, cfg.Coordinator, cfg.Fingerprint)
	c := &client{cfg: cfg, source: source, book: book, http: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	tlsid.UseAddresses(transport, dialLimit, func() []string { return c.book.list() })
	return c, nil
}

// useBook is for a client that acts for the node, before its first request.
func (c *client) useBook(b *addressBook) { c.book = b }

// noAnswer means that the coordinator did not answer.
type noAnswer struct{ err error }

func (e *noAnswer) Error() string { return "the coordinator does not answer: " + e.err.Error() }
func (e *noAnswer) Unwrap() error { return e.err }

// notSent reports whether the request certainly never left this machine.
func notSent(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// refusal is an answer other than success, with the exit code it calls for.
type refusal struct {
	code    int
	message string
	status  int    // HTTP, 0 when not from an answer
	foreign bool   // the answer is not from a coordinator
	version string // of the coordinator, if it said it
}

func (e *refusal) Error() string { return e.message }

// exitCode is what a command exits with when a request fails.
func exitCode(err error) int {
	var r *refusal
	if errors.As(err, &r) {
		return r.code
	}
	return model.ExitInfra
}

// patient calls f again while the coordinator says that too many requests of this
// access are open.
func patient(ctx context.Context, f func() error) error {
	wait := 100 * time.Millisecond
	for start := time.Now(); ; wait = min(2*wait, 2*time.Second) {
		err := f()
		var no *refusal
		if !errors.As(err, &no) || no.foreign || no.status != http.StatusTooManyRequests ||
			time.Since(start) >= busyLimit || !sleep(ctx, wait) {
			return err
		}
	}
}

// do sends a request. Without an error the caller closes the body.
func (c *client) do(ctx context.Context, method, path string, body []byte) (res *http.Response, err error) {
	err = patient(ctx, func() error {
		res, err = c.once(ctx, method, path, bytes.NewReader(body)) //nolint:bodyclose // the caller does
		return err
	})
	return res, err
}

// once is do for a body that cannot be sent again.
func (c *client) once(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.cfg.Coordinator+path, body) //nolint:gosec // G704: the user chooses the coordinator
	if err != nil {
		return nil, &refusal{code: model.ExitConfig, message: err.Error()}
	}
	if c.cfg.Token != "" { // a node that joins has none to show
		req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	}
	req.Header.Set(api.HeaderProtocol, strconv.Itoa(api.Protocol))
	res, err := c.http.Do(req) //nolint:gosec // G704: the user chooses the coordinator
	if err != nil {
		var cert *tls.CertificateVerificationError
		if errors.As(err, &cert) || errors.Is(err, tlsid.ErrFingerprint) {
			return nil, &refusal{code: model.ExitConfig, message: err.Error()}
		}
		return nil, &noAnswer{withoutURL(err)}
	}
	// Only an answer with the protocol header is from a coordinator: another
	// server must never be taken at its word.
	stormo := res.Header.Get(api.HeaderProtocol) != ""
	if stormo {
		c.book.learn(res.Header.Get(api.HeaderAddresses))
	}
	if stormo && res.StatusCode >= 200 && res.StatusCode < 300 {
		return res, nil
	}
	defer res.Body.Close()
	var e api.Error
	b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	_ = json.Unmarshal(b, &e) // a body that is not one leaves it empty
	if stormo && e.Error != "" && e.ExitCode >= model.ExitJobFailed && e.ExitCode <= model.ExitRunning {
		if res.StatusCode == http.StatusUnauthorized {
			e.Error += " (check the token in " + c.source + ")"
		}
		return nil, &refusal{code: e.ExitCode, message: e.Error, status: res.StatusCode, version: res.Header.Get(api.HeaderVersion)}
	}
	code := model.ExitConfig
	if res.StatusCode >= 500 {
		code = model.ExitInfra
	}
	return nil, &refusal{code: code, message: fmt.Sprintf("%s answered with status %d and is not a stormo coordinator: check the URL in %s",
		c.cfg.Coordinator, res.StatusCode, c.source), status: res.StatusCode, foreign: !stormo}
}

// call sends in as JSON and decodes the answer into out, within a time limit.
func (c *client) call(ctx context.Context, limit time.Duration, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return &refusal{code: model.ExitConfig, message: err.Error()}
		}
	}
	res, err := c.do(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 128<<20)).Decode(out); err != nil {
		return &noAnswer{err} // cut off on the way
	}
	return nil
}

// stall cancels a transfer that stands still for stallLimit: every read of a
// wrapped reader starts the wait again.
type stall struct {
	timer  *time.Timer
	cancel context.CancelFunc
}

func watch(ctx context.Context) (context.Context, stall) {
	ctx, cancel := context.WithCancel(ctx)
	return ctx, stall{time.AfterFunc(stallLimit, cancel), cancel}
}

func (s stall) stop() {
	s.timer.Stop()
	s.cancel()
}

func (s stall) Reader(r io.Reader) io.Reader { return stallReader{r, s.timer} }

type stallReader struct {
	r     io.Reader
	timer *time.Timer
}

func (s stallReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.timer.Reset(stallLimit)
	}
	return n, err
}

// sleep waits for d and reports whether ctx is still alive.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}
