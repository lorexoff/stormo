package update

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

const here = runtime.GOOS + "/" + runtime.GOARCH

func programName(version string) string {
	return "stormo_" + version + "_" + runtime.GOOS + "_" + runtime.GOARCH
}

// saying is a program that says only its version.
func saying(version, platform string) string {
	return fmt.Sprintf("#!/bin/sh\n[ \"$*\" = 'version --json' ] && echo '{\"version\":\"%s\",\"commit\":\"\",\"platform\":\"%s\"}'\n", version, platform)
}

func sumOf(content, name string) string {
	return fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(content)), name)
}

// site is a GitHub with the files of some releases, by their path.
type site struct {
	files map[string]string
	key   touchKey
	asked []string
}

func (s *site) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.asked = append(s.asked, r.URL.Path)
	path := strings.TrimPrefix(r.URL.Path, "/files") // GitHub sends to another address
	if path == r.URL.Path {
		http.Redirect(w, r, "/files"+path, http.StatusFound)
		return
	}
	content, ok := s.files[path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, _ = io.WriteString(w, content)
}

// newSite makes the releases come from a server of this test.
func newSite(t *testing.T) *site {
	t.Helper()
	s := &site{files: map[string]string{}, key: newTouchKey(t)}
	serve(t, s, s.key.line("release"))
	return s
}

func serve(t *testing.T, h http.Handler, signers string) {
	t.Helper()
	server := httptest.NewTLSServer(h)
	restore := SetForTest(server.URL, server.Client().Transport, signers)
	t.Cleanup(func() { restore(); server.Close() })
}

// publish puts a release at "download/<version>", signed.
func (s *site) publish(t *testing.T, version, program string) {
	t.Helper()
	sums := sumOf("other", "stormo_"+version+"_plan9_mips") + sumOf(program, programName(version)) +
		sumOf("{}", programName(version)+".cdx.json") + sumOf("licence", "LICENSE")
	s.put(t, "/download/"+version, sums)
	s.files["/download/"+version+"/"+programName(version)] = program
}

func (s *site) put(t *testing.T, folder, sums string) {
	t.Helper()
	s.files[folder+"/"+sumsFile] = sums
	s.files[folder+"/"+signatureFile] = s.key.sign(t, namespace, sums, 1)
}

func (s *site) latest(version string) {
	for _, f := range []string{sumsFile, signatureFile} {
		s.files["/latest/download/"+f] = s.files["/download/"+version+"/"+f]
	}
}

func wantError(t *testing.T, err error, code int, text string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), text) || ExitCode(err) != code {
		t.Errorf("error %v, exit code %d: want %q, %d", err, ExitCode(err), text, code)
	}
}

func TestFind(t *testing.T) {
	s := newSite(t)
	s.publish(t, "v0.3.1", saying("v0.3.1", here))
	s.publish(t, "v0.3.2", saying("v0.3.2", here))
	s.latest("v0.3.2")
	for asked, want := range map[string]string{"": "v0.3.2", "v0.3.1": "v0.3.1"} {
		r, err := Find(t.Context(), asked, "")
		if err != nil {
			t.Fatal(err)
		}
		if r.Version != want || !strings.HasPrefix(r.Key, "SHA256:") {
			t.Errorf("asked %q: %+v", asked, r)
		}
	}
	if ExitCode(nil) != model.ExitOK {
		t.Error("no error is not success")
	}
}

func TestFindRefuses(t *testing.T) {
	s := newSite(t)
	s.publish(t, "v0.3.1", saying("v0.3.1", here))
	good := s.files["/download/v0.3.1/"+sumsFile]
	sig := s.files["/download/v0.3.1/"+signatureFile]
	ours := sumOf("x", programName("v0.3.1"))
	const unsigned = "are not signed by a key this program knows"
	for _, c := range []struct {
		name, sums, sig string // without sig it is signed as it is
		code            int
		want            string
	}{
		{"changed after the signature", good + sumOf("x", "more"), sig, model.ExitConfig, unsigned},
		{"no signature", good, "-", model.ExitConfig, unsigned},
		{"for a tag", good, s.key.sign(t, "git", good, 1), model.ExitConfig, unsigned},
		{"without a touch", good, s.key.sign(t, namespace, good, 0), model.ExitConfig, unsigned},
		{"another release", sumOf("x", programName("v0.3.0")), "", model.ExitConfig, "what was given as v0.3.1 is v0.3.0"},
		{"two programs", ours + sumOf("y", programName("v0.3.1")), "", model.ExitConfig, "do not name one program"},
		{"two versions", ours + sumOf("y", programName("v0.3.0")), "", model.ExitConfig, "do not name one program"},
		{"not a release", sumOf("x", programName("v0.3.1-rc1")), "", model.ExitConfig, "do not name one program"},
		{"not for this computer", sumOf("x", "stormo_v0.3.1_plan9_mips"), "", model.ExitConfig, "v0.3.1 has no program for " + here},
		{"not checksums", ours + "hello\n", "", model.ExitConfig, "a line that is not a checksum"},
		{"empty", "", "", model.ExitConfig, "a line that is not a checksum"},
		{"too large", good + strings.Repeat("#", maxSums), sig, model.ExitConfig, "larger than 65536 bytes"},
		{"signature too large", good, sig + strings.Repeat("\n", maxSignature), model.ExitConfig, "larger than 16384 bytes"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s.put(t, "/download/v0.3.1", c.sums)
			switch c.sig {
			case "":
			case "-":
				delete(s.files, "/download/v0.3.1/"+signatureFile)
			default:
				s.files["/download/v0.3.1/"+signatureFile] = c.sig
			}
			_, err := Find(t.Context(), "v0.3.1", "")
			wantError(t, err, c.code, c.want)
		})
	}

	s.asked = nil
	for _, v := range []string{"0.3.1", "v0.3", "v0.3.1+brew", "v0.3.01", "v0.3.1\n", "latest", "../v0.3.1", "v0.3.1/.."} {
		_, err := Find(t.Context(), v, "")
		wantError(t, err, model.ExitConfig, "is not the version of a release")
	}
	if len(s.asked) != 0 {
		t.Errorf("asked %v for what is not a version", s.asked)
	}
	_, err := Find(t.Context(), "v9.9.9", "")
	wantError(t, err, model.ExitInfra, "v9.9.9 is not at ")
}

// The keys of this repository are not real yet: nothing can be good.
func TestFindWithoutKeys(t *testing.T) {
	s := newSite(t)
	s.publish(t, "v0.3.1", saying("v0.3.1", here))
	allowedSigners = `release namespaces="stormo-release,git" PLACEHOLDER not-a-key`
	_, err := Find(t.Context(), "v0.3.1", "")
	wantError(t, err, model.ExitConfig, "this program has no keys to check a release with")
	allowedSigners = ""
	_, err = Find(t.Context(), "v0.3.1", "")
	wantError(t, err, model.ExitConfig, "are not signed by a key this program knows")
}

func TestFindInAFolder(t *testing.T) {
	s := newSite(t)
	s.publish(t, "v0.3.1", saying("v0.3.1", here))
	dir := t.TempDir()
	_, err := Find(t.Context(), "", dir)
	wantError(t, err, model.ExitConfig, dir+" has no SHA256SUMS: download it there")
	copyFile := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s.files["/download/v0.3.1/"+name]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	copyFile(sumsFile)
	_, err = Find(t.Context(), "", dir)
	wantError(t, err, model.ExitConfig, "the checksums of "+dir+" are not signed")
	copyFile(signatureFile)
	for _, asked := range []string{"", "v0.3.1"} {
		if r, err := Find(t.Context(), asked, dir); err != nil || r.Version != "v0.3.1" {
			t.Errorf("asked %q: %+v, %v", asked, r, err)
		}
	}
	_, err = Find(t.Context(), "v0.3.2", dir)
	wantError(t, err, model.ExitConfig, "what was given as v0.3.2 is v0.3.1")

	p, file := installed(t)
	r, err := Find(t.Context(), "", dir)
	if err != nil {
		t.Fatal(err)
	}
	wantError(t, p.Fetch(t.Context(), r), model.ExitConfig, " has no "+programName("v0.3.1"))
	copyFile(programName("v0.3.1"))
	if err := errors.Join(p.Fetch(t.Context(), r), p.Replace()); err != nil {
		t.Fatal(err)
	}
	if got := read(t, file); got != saying("v0.3.1", here) {
		t.Errorf("the program is %q", got)
	}
	if len(s.asked) != 0 {
		t.Errorf("with a folder the network was asked %v", s.asked)
	}
}

func TestDownloadLimits(t *testing.T) {
	was := silence
	silence = 300 * time.Millisecond
	t.Cleanup(func() { silence = was })
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "in clear") }))
	defer plain.Close()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/clear":
			http.Redirect(w, r, plain.URL, http.StatusFound)
		case "/1", "/2", "/3", "/4", "/5":
			http.Redirect(w, r, "/"+string(r.URL.Path[1]-1), http.StatusFound)
		case "/6":
			http.Redirect(w, r, "/5", http.StatusFound)
		case "/0":
			_, _ = io.WriteString(w, "here")
		case "/broken":
			w.WriteHeader(http.StatusBadGateway)
		case "/cut":
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "half")
		case "/silent":
			<-r.Context().Done()
		case "/stops":
			_, _ = io.WriteString(w, "half")
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		case "/slow": // longer than the limit, never silent
			for range 10 {
				_, _ = io.WriteString(w, ".")
				_ = http.NewResponseController(w).Flush()
				time.Sleep(50 * time.Millisecond)
			}
		}
	})
	serve(t, handler, "")
	get := func(ctx context.Context, path string) (string, error) {
		var b strings.Builder
		err := download(ctx, &b, address+path, 10)
		return b.String(), err
	}
	for path, want := range map[string]string{"/5": "here", "/slow": ".........."} {
		if got, err := get(t.Context(), path); err != nil || got != want {
			t.Errorf("%s: %q, %v", path, got, err)
		}
	}
	for path, want := range map[string]string{
		"/6":      "sent on more than 5 times",
		"/clear":  "sent to an address without https",
		"/broken": "502 Bad Gateway",
		"/cut":    "unexpected EOF",
		"/silent": "nothing came for 300ms",
		"/stops":  "nothing came for 300ms",
	} {
		got, err := get(t.Context(), path)
		wantError(t, err, model.ExitInfra, want)
		if strings.Contains(got, "clear") {
			t.Errorf("%s: took %q", path, got)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := get(ctx, "/0"); !errors.Is(err, context.Canceled) || ExitCode(err) != model.ExitInfra {
		t.Errorf("canceled: %v", err)
	}
}

func TestCompare(t *testing.T) {
	inOrder := []string{"v0.0.1", "v0.2.9", "v0.2.10", "v0.3.0", "v1.0.0", "v2.0.0", "v10.0.0", "v99999999999999999999.0.0"}
	for i, a := range inOrder {
		if !IsRelease(a) {
			t.Errorf("%s is a release", a)
		}
		for j, b := range inOrder {
			if got := Compare(a, b); got < 0 != (i < j) || got > 0 != (i > j) {
				t.Errorf("Compare(%s, %s) = %d", a, b, got)
			}
		}
	}
	for _, v := range []string{"", "(devel)", "0.3.0", "v0.3", "v0.3.0+brew", "v0.3.0-rc1", "v0.3.1-0.20261228120000-4c79cba00000", "v0.03.0"} {
		if IsRelease(v) {
			t.Errorf("%q is not a release", v)
		}
	}
}

// Programs since v0.3.0 look here, for ever.
func TestAddressOfTheReleases(t *testing.T) {
	if address != "https://github.com/lorexoff/stormo/releases" {
		t.Error(address)
	}
}

// Some bytes now and then are no sign that it will end.
func TestDownloadThatNeverEnds(t *testing.T) {
	wasSilence, wasWhole := silence, whole
	silence, whole = 10*time.Second, 300*time.Millisecond
	t.Cleanup(func() { silence, whole = wasSilence, wasWhole })
	serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for r.Context().Err() == nil {
			_, _ = io.WriteString(w, "x")
			_ = http.NewResponseController(w).Flush()
			time.Sleep(20 * time.Millisecond)
		}
	}), newTouchKey(t).line("release"))
	_, err := Find(t.Context(), "v0.3.1", "")
	wantError(t, err, model.ExitInfra, "it was not over after 300ms")
}
