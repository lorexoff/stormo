package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/agent"
	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/server"
	"github.com/lorexoff/stormo/internal/tlsid"
)

// TestMain puts a fake docker first in PATH: no test may reach a real one.
func TestMain(m *testing.M) {
	// The test binary as the command, for what only a process of its own shows.
	if os.Getenv("STORMO_CLI_TEST_PROCESS") != "" {
		os.Exit(process())
	}
	dir, err := os.MkdirTemp("", "stormo-cli-test-")
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\necho fake docker >&2\nexit 1\n"), 0o700); err != nil {
		panic(err)
	}
	for k, v := range map[string]string{
		"PATH": dir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME": dir, "STORMO_HOME": filepath.Join(dir, "stormo"),
	} {
		if err := os.Setenv(k, v); err != nil {
			panic(err)
		}
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func process() int {
	ctx, stop := Signals(context.Background())
	defer stop()
	cwd, err := os.Getwd()
	if err != nil {
		panic(err)
	}
	app := &App{Stdout: os.Stdout, Stderr: os.Stderr, Home: os.Getenv("STORMO_HOME"), Cwd: cwd, detect: nodeInfo}
	if version := os.Getenv("STORMO_CLI_TEST_VERSION"); version != "" {
		return release(ctx, app, version)
	}
	return app.Run(ctx, os.Args[1:])
}

// command is stormo in a process of its own.
func (l *local) command(args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...)
	cmd.Dir = l.app.Cwd
	cmd.Env = append(os.Environ(), "STORMO_CLI_TEST_PROCESS=1", "STORMO_HOME="+l.app.Home)
	return cmd
}

const projectYAML = `project: example
jobs:
  lint:
    run: echo linted
    weight: light
  build:
    run: mkdir -p out && echo built && echo apk > out/app.apk
    artifacts: ["out/**"]
  fail:
    run: echo broken && exit 7
  slow:
    run: echo started && while [ ! -f "$RELEASE" ]; do sleep 0.05; done
    env: { RELEASE: "@RELEASE@" }
  with-db:
    run: echo db
    needs: { services: [postgres] }
    env: { DATABASE_URL: "x:{{postgres.port}}" }
  sign:
    run: echo signed
    needs: { location: local }
  escape:
    run: mkdir -p out && ln -s /etc/hosts out/hosts && echo ran
    artifacts: ["out/**"]
  other-os:
    run: echo other
    needs: { os: [plan9] }
`

const servicesYAML = `x-stormo:
  provides:
    postgres: [DATABASE_URL]
services:
  postgres: { image: "postgres:17" }
`

// syncBuffer is written by the command and read by the test while it runs.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuffer) Len() int { return len(s.String()) }

func (s *syncBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}

func nodeInfo(context.Context) model.NodeInfo {
	os := runtime.GOOS
	if os == "darwin" {
		os = "macos"
	}
	return model.NodeInfo{
		OS: []string{os}, Arch: runtime.GOARCH, CPUs: 8, RAMBytes: 16 << 30, RAMFree: 8 << 30,
		DiskFree: 100 << 30, OnAC: true, Tools: map[string]string{"docker": "29.0"}, DockerRunning: true,
	}
}

func newProject(t *testing.T, release string) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"stormo.yaml":         strings.ReplaceAll(projectYAML, "@RELEASE@", release),
		"stormo.services.yml": servicesYAML,
		"a.txt":               "x",
		"sub/b.txt":           "y",
	}
	for name, content := range files {
		write(t, filepath.Join(dir, name), content, 0o644)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %s", out)
		}
	}
	return dir
}

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// local is an App with a project and an empty home, without any coordinator.
type local struct {
	t         *testing.T
	app       *App
	out, errs *syncBuffer
	release   string          // creating it ends the slow job
	compared  *api.Comparison // what answers says of its job
}

func newLocal(t *testing.T) *local {
	t.Helper()
	l := &local{t: t, out: &syncBuffer{}, errs: &syncBuffer{}, release: filepath.Join(t.TempDir(), "release")}
	l.app = &App{
		Stdout: l.out, Stderr: l.errs, Home: t.TempDir(), Cwd: newProject(t, l.release),
		detect: nodeInfo, poll: 10 * time.Millisecond,
		submitFor: 500 * time.Millisecond, outage: 500 * time.Millisecond,
	}
	return l
}

// Every httptest server shows the same certificate.
var tlsClient, fingerprint = func() (*http.Client, string) {
	srv := httptest.NewTLSServer(nil)
	defer srv.Close()
	return srv.Client(), tlsid.Fingerprint(srv.Certificate())
}()

func (l *local) configure(url, extra string) {
	l.t.Helper()
	write(l.t, filepath.Join(l.app.Home, "config.yaml"),
		"coordinator: "+url+"\nfingerprint: "+fingerprint+"\ntoken: api-token\n"+extra, 0o600)
}

func (l *local) run(args ...string) int {
	l.out.Reset()
	l.errs.Reset()
	return l.app.Run(context.Background(), args)
}

// want runs a command and fails unless it exits with code.
func (l *local) want(code int, args ...string) {
	l.t.Helper()
	if got := l.run(args...); got != code {
		l.t.Fatalf("stormo %s: exit %d, want %d\nstdout: %s\nstderr: %s", strings.Join(args, " "), got, code, l.out, l.errs)
	}
}

func contains(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
}

// world is a real coordinator on loopback, seen by an App.
type world struct {
	*local
	core *server.Core
	url  string
	srv  *httptest.Server

	mu        sync.Mutex
	intercept func(w http.ResponseWriter, r *http.Request, real http.Handler) // nil: serve
	requests  []string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	core, err := server.NewCore(server.Config{
		DataDir: t.TempDir(), APIToken: "api-token", Unsynced: true, Log: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = core.Run(ctx) }()
	w := &world{local: newLocal(t), core: core}
	handler := server.Handler(core)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		w.requests = append(w.requests, r.Method+" "+r.URL.Path)
		f := w.intercept
		w.mu.Unlock()
		if f != nil {
			f(rw, r, handler)
			return
		}
		handler.ServeHTTP(rw, r)
	}))
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
		cancel()
		<-done
		if err := core.Close(); err != nil {
			t.Error(err)
		}
	})
	w.url, w.srv = srv.URL, srv
	core.Announce(w.access().Host, fingerprint)
	w.configure(srv.URL, "")
	return w
}

func (w *world) setIntercept(f func(http.ResponseWriter, *http.Request, http.Handler)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.intercept = f
}

func (w *world) count(prefix string) (n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, r := range w.requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

func (w *world) enroll(name string) string {
	w.t.Helper()
	token, err := w.core.AddNode(context.Background(), name, false)
	if err != nil {
		w.t.Fatal(err)
	}
	return token
}

// agent starts a real node agent, which runs the jobs.
func (w *world) agent(name string) {
	w.t.Helper()
	token := w.enroll(name)
	dir := w.t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- agent.Run(ctx, agent.Config{
			URL: w.url, Fingerprint: fingerprint, Token: token, WorkRoot: filepath.Join(dir, "work"), SpoolDir: filepath.Join(dir, "spool"),
			SecretsDir: filepath.Join(w.app.Home, "secrets"), // as when the client is a node too
			Detect:     nodeInfo, Refresh: func(_ context.Context, i model.NodeInfo) model.NodeInfo { return i },
			HeartbeatEvery: 100 * time.Millisecond, Log: slog.New(slog.DiscardHandler),
		})
	}()
	w.t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			w.t.Error(err)
		}
	})
}

// node speaks to the coordinator as a node would.
func (w *world) node(token, path string, in, out any) int {
	w.t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		w.t.Fatal(err)
	}
	req, err := http.NewRequest("POST", w.url+path, bytes.NewReader(b))
	if err != nil {
		w.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set(api.HeaderProtocol, "1")
	res, err := tlsClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		w.t.Fatal(err)
	}
	if out != nil && res.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, out); err != nil {
			w.t.Fatal(err)
		}
	}
	return res.StatusCode
}

// idle registers a node that is online and never asks for work, so that jobs
// stay queued.
func (w *world) idle(name string) {
	w.t.Helper()
	token := w.enroll(name)
	if s := w.node(token, "/v1/agent/heartbeat", api.HeartbeatRequest{Info: nodeInfo(context.Background())}, nil); s != 200 {
		w.t.Fatalf("heartbeat: %d", s)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never happened: " + what)
		}
	}
}
