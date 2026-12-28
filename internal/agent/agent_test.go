package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/live"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/server"
	"github.com/lorexoff/stormo/internal/snapshot"
	"github.com/lorexoff/stormo/internal/tlsid"
	"github.com/lorexoff/stormo/internal/workspace"
)

// TestMain hides the real docker from every test of the package: pruning
// removes containers and volumes.
func TestMain(m *testing.M) {
	if home := os.Getenv("STORMO_TEST_HOLD"); home != "" { // the process that a test kills
		if _, err := live.TakeHold(home); err != nil {
			panic(err)
		}
		time.Sleep(time.Minute)
		return
	}
	dir, err := os.MkdirTemp("", "stormo-agent-test-")
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\necho 'no docker in tests' >&2\nexit 1\n"), 0o755); err != nil {
		panic(err)
	}
	os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

type seen struct {
	at     time.Time
	method string
	path   string // as sent, escaped
	body   []byte // heartbeats, logs and results only
}

// coordinator is the real one, with a hook in front of its routes.
type coordinator struct {
	t     *testing.T
	core  *server.Core
	data  string // its data directory
	url   string
	token string
	dial  func(ctx context.Context, network, addr string) (net.Conn, error) // nil: loopback

	mu        sync.Mutex
	requests  []seen
	intercept func(w http.ResponseWriter, r *http.Request) bool // true: answered
}

// identity is the certificate of every coordinator in these tests.
var identity, fingerprint = func() (tls.Certificate, string) {
	srv := httptest.NewTLSServer(nil)
	defer srv.Close()
	return srv.TLS.Certificates[0], tlsid.Fingerprint(srv.Certificate())
}()

func newCoordinator(t *testing.T) *coordinator {
	t.Helper()
	c, handler := newHandler(t)
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	c.url = srv.URL
	return c
}

// withFakeTime runs a test against the real coordinator over connections in
// memory: time jumps ahead whenever everything waits. A process stops the clock
// while it runs, so jobs must be short. A goroutine left behind fails the test.
func withFakeTime(t *testing.T, test func(t *testing.T, c *coordinator)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		t.Cleanup(func() { time.Sleep(time.Second) }) // the server closes connections after half a second
		c, handler := newHandler(t)
		c.url, c.dial = "https://localhost", serveInMemory(t, handler)
		test(t, c)
	})
}

func newHandler(t *testing.T) (*coordinator, http.Handler) {
	t.Helper()
	data := filepath.Join(t.TempDir(), "data")
	core, err := server.NewCore(server.Config{DataDir: data, Unsynced: true,
		Log: slog.New(slog.NewTextHandler(t.Output(), nil))})
	must(t, err)
	t.Cleanup(func() { core.Close() })
	token, err := core.AddNode(t.Context(), "n1", false)
	must(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan struct{})
	go func() { defer close(ran); _ = core.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-ran })

	c := &coordinator{t: t, core: core, data: data, token: token}
	real := server.Handler(core)
	return c, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := seen{at: time.Now(), method: r.Method, path: r.URL.EscapedPath()}
		if !strings.Contains(s.path, "/artifacts/") {
			s.body, _ = io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(s.body))
		}
		c.mu.Lock()
		c.requests = append(c.requests, s)
		intercept := c.intercept
		c.mu.Unlock()
		w.Header().Set(api.HeaderProtocol, strconv.Itoa(api.Protocol)) // a hook speaks for the coordinator
		if intercept != nil && intercept(w, r) {
			return
		}
		real.ServeHTTP(w, r)
	})
}

func (c *coordinator) hook(f func(w http.ResponseWriter, r *http.Request) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.intercept = f
}

// refuse answers requests whose path contains part with a status.
func (c *coordinator) refuse(part string, status, exitCode int) {
	c.hook(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(r.URL.Path, part) {
			return false
		}
		answer(w, status, exitCode)
		return true
	})
}

func answer(w http.ResponseWriter, status, exitCode int) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(api.Error{Error: "as the test wants", ExitCode: exitCode})
}

// got returns the requests whose path contains part.
func (c *coordinator) got(part string) []seen {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []seen
	for _, s := range c.requests {
		if strings.Contains(s.path, part) {
			out = append(out, s)
		}
	}
	return out
}

func (c *coordinator) beats() []api.HeartbeatRequest {
	c.t.Helper()
	var out []api.HeartbeatRequest
	for _, s := range c.got("/heartbeat") {
		var b api.HeartbeatRequest
		must(c.t, json.Unmarshal(s.body, &b))
		out = append(out, b)
	}
	return out
}

func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// submit adds a job of the project "example" and returns its id.
func (c *coordinator) submit(spec config.Job) string {
	c.t.Helper()
	return c.submitFor("example", spec)
}

func (c *coordinator) submitFor(project string, spec config.Job) string {
	c.t.Helper()
	const content = "hello"
	snap, err := c.core.PutSnapshot(snapshot.Manifest{Entries: []snapshot.Entry{{Path: "a.txt", Mode: 0o644, Size: int64(len(content)), SHA256: hash(content)}}})
	must(c.t, err)
	if len(snap.Missing) > 0 {
		must(c.t, c.core.PutBlob(hash(content), strings.NewReader(content)))
	}
	spec.Weight = config.WeightLight
	r, err := c.core.Submit(c.t.Context(), "test", api.SubmitRequest{Project: project, Name: "test", SnapshotID: snap.ID, Spec: spec, Fresh: true})
	must(c.t, err)
	return r.ID
}

func (c *coordinator) job(id string) api.JobView {
	c.t.Helper()
	v, err := c.core.Job(c.t.Context(), id)
	must(c.t, err)
	return v
}

func (c *coordinator) finished(id string) model.Job {
	c.t.Helper()
	eventually(c.t, "the end of job "+id, func() bool { return c.job(id).Job.State.Final() })
	return c.job(id).Job
}

// file returns what the coordinator stores for the first attempt of a job.
func (c *coordinator) file(id string, elem ...string) string {
	c.t.Helper()
	dir := filepath.Join(c.data, "leases", c.job(id).Attempts[0].Lease)
	b, err := os.ReadFile(filepath.Join(append([]string{dir}, elem...)...))
	must(c.t, err)
	return string(b)
}

func healthy() model.NodeInfo {
	return model.NodeInfo{OS: []string{"macos"}, CPUs: 10, RAMBytes: 16 << 30, RAMFree: 8 << 30, DiskFree: 100 << 30, Tools: map[string]string{}}
}

func (c *coordinator) config() Config {
	return Config{
		URL: c.url, Fingerprint: fingerprint, Token: c.token, WorkRoot: filepath.Join(c.t.TempDir(), "work"), SpoolDir: filepath.Join(c.t.TempDir(), "spool"),
		SecretsDir:     filepath.Join(c.t.TempDir(), "secrets"),
		HeartbeatEvery: 20 * time.Millisecond,
		Detect:         func(context.Context) model.NodeInfo { return healthy() },
		Refresh:        func(_ context.Context, i model.NodeInfo) model.NodeInfo { return i },
		Log:            slog.New(slog.NewTextHandler(c.t.Output(), nil)),
	}
}

// start runs an agent and returns a function that stops it and waits.
func (c *coordinator) start(cfg Config) (stop func()) {
	c.t.Helper()
	if c.dial != nil {
		return c.startWith(cfg, func(*agent) {})
	}
	return c.running(func(ctx context.Context) {
		if err := Run(ctx, cfg); err != nil {
			c.t.Errorf("Run: %v", err)
		}
	})
}

// startWith lets the test change the agent before it runs.
func (c *coordinator) startWith(cfg Config, change func(*agent)) (stop func()) {
	c.t.Helper()
	a, err := newAgent(cfg)
	must(c.t, err)
	if c.dial != nil {
		a.transport.DialContext = c.dial
	}
	change(a)
	return c.running(a.run)
}

func (c *coordinator) running(run func(context.Context)) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); run(ctx) }()
	stop = sync.OnceFunc(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			c.t.Error("the agent did not stop")
		}
	})
	c.t.Cleanup(stop)
	return stop
}

func alive(t *testing.T, pidFile string) bool {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	must(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	must(t, err)
	return syscall.Kill(pid, 0) == nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// attemptsIn lists the attempts in a spool.
func attemptsIn(t *testing.T, spool string) []string {
	t.Helper()
	entries, err := os.ReadDir(spool)
	must(t, err)
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestJobRunsAndIsDelivered(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	secret(t, cfg, "example", "KEY=s3cr3t-value\n")
	c.start(cfg)
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	id := c.submit(config.Job{Secrets: []string{"KEY"}, Run: `cat a.txt; echo "$KEY"; mkdir out; echo built >out/app`, Artifacts: []string{"out/*"}})
	j := c.finished(id)
	if j.State != model.JobSucceeded || !j.Outcome.Success {
		t.Fatalf("got %s %+v", j.State, j.Outcome)
	}
	if log := c.file(id, "log"); !strings.Contains(log, "hello***") {
		t.Fatalf("log %q", log)
	}
	if got := c.file(id, "artifacts", "out", "app"); got != "built\n" {
		t.Fatalf("artifact %q", got)
	}
	eventually(t, "an empty spool", func() bool { return len(attemptsIn(t, cfg.SpoolDir)) == 0 })
	eventually(t, "the warm project", func() bool {
		b := c.beats()
		return slices.Equal(b[len(b)-1].Projects, []string{"example@test"}) && len(b[len(b)-1].Held) == 0
	})
	for _, dir := range []string{cfg.SpoolDir, cfg.WorkRoot} {
		if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v %v", dir, info.Mode(), err)
		}
	}
}

func TestJobOnANodeHasGitAndItsCommit(t *testing.T) {
	c := newCoordinator(t)
	commit := strings.Repeat("ab", 20)
	first := c.job(c.submit(config.Job{Run: "true"})).Job
	r, err := c.core.Submit(t.Context(), "test", api.SubmitRequest{Project: "example", Name: "git", SnapshotID: first.SnapshotID, Commit: commit, Dirty: true,
		Spec: config.Job{Weight: config.WeightLight, Run: `git diff --exit-code && git ls-files && echo "$STORMO_COMMIT $STORMO_DIRTY"`}})
	must(t, err)
	c.start(c.config())
	if j := c.finished(r.ID); j.State != model.JobSucceeded {
		t.Fatalf("got %s %+v", j.State, j.Outcome)
	}
	if log := c.file(r.ID, "log"); !strings.Contains(log, "\na.txt\n"+commit+" true\n") {
		t.Errorf("log %q", log)
	}
}

func TestFailedJobKeepsItsOutcome(t *testing.T) {
	c := newCoordinator(t)
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	j := c.finished(c.submit(config.Job{Run: "exit 7"}))
	if j.State != model.JobFailed || j.Outcome.Cause != model.CauseCommand || j.Outcome.ExitCode != model.ExitJobFailed || j.Outcome.Stage != "run" {
		t.Fatalf("got %s %+v", j.State, j.Outcome)
	}
}

// noSpace makes what a job prints after "full" fail to be written.
func noSpace(a *agent) {
	a.writeLog = func(f *os.File, p []byte) (int, error) {
		if bytes.Contains(p, []byte("full")) {
			return 0, &os.PathError{Op: "write", Path: f.Name(), Err: syscall.ENOSPC}
		}
		return f.Write(p)
	}
}

func TestLogThatCannotBeWritten(t *testing.T) {
	for _, test := range []struct {
		end   string
		state model.JobState
		cause model.Cause
	}{
		{"exit 1", model.JobFailed, model.CauseCommand},
		{"true", model.JobQueued, model.CauseDisk},
	} {
		c := newCoordinator(t)
		var log lockedBuffer
		cfg := c.config()
		cfg.Log = newTextLog(&log)
		c.startWith(cfg, noSpace)
		eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
		id := c.submit(config.Job{Run: "echo start; sleep 0.1; echo full; " + test.end})
		o := c.ended(id)
		v := c.job(id)
		if v.Attempts[0].Cause != test.cause || v.Job.State != test.state {
			t.Fatalf("%s: %s, attempts %+v", test.end, v.Job.State, v.Attempts)
		}
		if !strings.Contains(o.Summary, "log") || !strings.Contains(o.Summary, "no space left") {
			t.Errorf("%s: summary %q", test.end, o.Summary)
		}
		checkNoLease(t, v.Attempts[0].Lease, o, &log)
		if test.cause == model.CauseCommand {
			warned(t, &log, "no space left")
		}
	}
}

// ended waits for the first attempt of a job and returns what was delivered.
func (c *coordinator) ended(id string) model.Outcome {
	c.t.Helper()
	eventually(c.t, "the end of the attempt", func() bool {
		v := c.job(id)
		return len(v.Attempts) > 0 && v.Attempts[0].State == model.AttemptDone
	})
	for _, s := range c.got("/leases/" + c.job(id).Attempts[0].Lease + "/complete") {
		var o model.Outcome
		must(c.t, json.Unmarshal(s.body, &o))
		return o
	}
	c.t.Fatal("no result")
	return model.Outcome{}
}

func warned(t *testing.T, log *lockedBuffer, text string) {
	t.Helper()
	for line := range strings.Lines(log.String()) {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, text) {
			return
		}
	}
	t.Errorf("no warning with %q in the log:\n%s", text, log.String())
}

func checkNoLease(t *testing.T, lease string, o model.Outcome, log *lockedBuffer) {
	t.Helper()
	for what, text := range map[string]string{"reason": o.Reason, "summary": o.Summary, "log": log.String()} {
		if strings.Contains(text, lease) {
			t.Errorf("the lease is in the %s: %s", what, text)
		}
	}
}

// The spool of the running attempt breaks in ways that give file errors with
// the lease in their paths.
func TestNoLeaseInFileErrors(t *testing.T) {
	for name, spoil := range map[string]func(dir string) error{
		"log":    func(dir string) error { return os.Chmod(filepath.Join(dir, "log"), 0) },
		"folder": func(dir string) error { return os.Chmod(dir, 0o500) },
	} {
		t.Run(name, func(t *testing.T) {
			c := newCoordinator(t)
			var log lockedBuffer
			cfg := c.config()
			cfg.Log = newTextLog(&log)
			var once sync.Once
			c.hook(func(_ http.ResponseWriter, r *http.Request) bool {
				if strings.Contains(r.URL.Path, "/snapshots/") {
					once.Do(func() {
						dir := filepath.Join(cfg.SpoolDir, attemptsIn(t, cfg.SpoolDir)[0])
						must(t, spoil(dir))
						t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
					})
				}
				return false
			})
			c.start(cfg)
			eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
			id := c.submit(config.Job{Run: "sleep 1.2; exit 1"})
			o := c.ended(id)
			checkNoLease(t, c.job(id).Attempts[0].Lease, o, &log)
			if !strings.Contains(log.String(), "denied") {
				t.Fatalf("nothing failed: %+v\n%s", o, log.String())
			}
		})
	}
}

// The start of an attempt can fail too, with the lease in the path.
func TestNoLeaseWhenTheSpoolIsClosed(t *testing.T) {
	c := newCoordinator(t)
	var log lockedBuffer
	cfg := c.config()
	cfg.Log = newTextLog(&log)
	c.hook(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/confirm") {
			must(t, os.Chmod(cfg.SpoolDir, 0o500))
		}
		return false
	})
	t.Cleanup(func() { _ = os.Chmod(cfg.SpoolDir, 0o700) })
	c.start(cfg)
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	id := c.submit(config.Job{Run: "true"})
	o := c.ended(id)
	if o.Cause != model.CauseDisk || !strings.Contains(o.Reason, "denied") {
		t.Fatalf("got %+v", o)
	}
	checkNoLease(t, c.job(id).Attempts[0].Lease, o, &log)
}

// The next start only finds what was saved.
func TestKeptResultIsAnnouncedOnlyIfSaved(t *testing.T) {
	for _, saved := range []bool{true, false} {
		withFakeTime(t, func(t *testing.T, c *coordinator) {
			var log lockedBuffer
			cfg := c.config()
			cfg.HeartbeatEvery = time.Second
			cfg.Log = newTextLog(&log)
			c.hook(func(w http.ResponseWriter, r *http.Request) bool {
				if strings.Contains(r.URL.Path, "/snapshots/") && !saved {
					// Nothing can take the place of a folder that is not empty.
					file := filepath.Join(cfg.SpoolDir, attemptsIn(t, cfg.SpoolDir)[0], "attempt.json")
					must(t, os.Remove(file))
					must(t, os.MkdirAll(filepath.Join(file, "x"), 0o700))
				}
				if !strings.HasSuffix(r.URL.Path, "/complete") {
					return false
				}
				answer(w, http.StatusServiceUnavailable, model.ExitInfra)
				return true
			})
			stop := c.start(cfg)
			eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
			id := c.submit(config.Job{Run: "true"})
			eventually(t, "a refused delivery", func() bool { return len(c.got("/complete")) > 0 })
			stop()
			if got := strings.Contains(log.String(), "result kept for the next start"); got != saved {
				t.Errorf("saved %v, announced %v", saved, got)
			}
			if got := strings.Contains(log.String(), "result not saved"); got == saved {
				t.Errorf("saved %v, said to be lost %v", saved, got)
			}
			if strings.Contains(log.String(), c.job(id).Attempts[0].Lease) {
				t.Errorf("the lease is in the log: %s", log.String())
			}
		})
	}
}

// The log reaches the coordinator while the job is still running.
func TestLogIsLive(t *testing.T) {
	c := newCoordinator(t)
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	c.submit(config.Job{Run: "echo early; sleep 30"})
	eventually(t, "the log", func() bool {
		return slices.ContainsFunc(c.got("/log"), func(s seen) bool { return strings.Contains(string(s.body), "early") })
	})
	if got := c.got("/complete"); len(got) != 0 {
		t.Fatal("the job is over")
	}
}

func TestConfirmBeforeRunning(t *testing.T) {
	c := newCoordinator(t)
	c.refuse("/confirm", http.StatusConflict, model.ExitInfra)
	cfg := c.config()
	c.start(cfg)
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	mark := filepath.Join(t.TempDir(), "ran")
	c.submit(config.Job{Run: "touch " + mark})
	eventually(t, "confirm", func() bool { return len(c.got("/confirm")) > 0 })
	eventually(t, "the next request for work", func() bool { return len(c.got("/poll")) >= 2 })
	n := len(c.beats())
	eventually(t, "more heartbeats", func() bool { return len(c.beats()) > n+5 })
	if exists(mark) || len(c.got("/complete")) > 0 || len(attemptsIn(t, cfg.SpoolDir)) > 0 {
		t.Fatal("a job ran or was reported without a lease")
	}
	for _, b := range c.beats() {
		if len(b.Held) > 0 {
			t.Fatalf("held %v without a confirmation", b.Held)
		}
	}
}

func TestMaxJobs(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	cfg.MaxJobs = 1
	c.start(cfg)
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	gate := filepath.Join(t.TempDir(), "gate")
	first := c.submit(config.Job{Run: "while [ ! -e " + gate + " ]; do sleep 0.05; done"})
	eventually(t, "the first job", func() bool { return c.job(first).Job.State == model.JobRunning })
	second := c.submit(config.Job{Run: "true"})
	n := len(c.beats())
	eventually(t, "heartbeats", func() bool { return len(c.beats()) > n+20 })
	if polls := len(c.got("/poll")); polls != 1 || c.job(second).Job.State != model.JobQueued {
		t.Fatalf("%d requests for work while full, second job %s", polls, c.job(second).Job.State)
	}
	must(t, os.WriteFile(gate, nil, 0o600))
	for _, id := range []string{first, second} {
		if j := c.finished(id); j.State != model.JobSucceeded {
			t.Fatalf("job %s: %s %+v", id, j.State, j.Outcome)
		}
	}
}

func TestDeliveryDoesNotTakeAPlace(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	cfg.MaxJobs = 1
	first := ""
	var mu sync.Mutex
	c.hook(func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if !strings.HasSuffix(r.URL.Path, "/complete") || first != "" && first != r.URL.Path {
			return false
		}
		first = r.URL.Path
		answer(w, http.StatusServiceUnavailable, model.ExitInfra)
		return true
	})
	c.start(cfg)
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	stuck := c.submit(config.Job{Run: "true"})
	eventually(t, "a refused delivery", func() bool { return len(c.got("/complete")) > 0 })
	if j := c.finished(c.submit(config.Job{Run: "true"})); j.State != model.JobSucceeded {
		t.Fatalf("got %s %+v", j.State, j.Outcome)
	}
	if s := c.job(stuck).Job.State; s != model.JobRunning {
		t.Fatalf("first job %s", s)
	}
	c.hook(nil)
}

func TestParallelJobsUseSeparateLanes(t *testing.T) {
	c := newCoordinator(t)
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	dir := t.TempDir()
	meet := func(me, other string) string { // each waits for the other, so they overlap
		return "pwd >" + dir + "/" + me + "; while [ ! -e " + dir + "/" + other + " ]; do sleep 0.05; done"
	}
	a, b := c.submit(config.Job{Run: meet("a", "b")}), c.submit(config.Job{Run: meet("b", "a")})
	c.finished(a)
	c.finished(b)
	x, _ := os.ReadFile(filepath.Join(dir, "a"))
	y, _ := os.ReadFile(filepath.Join(dir, "b"))
	if len(x) == 0 || bytes.Equal(x, y) {
		t.Fatalf("lanes %q and %q", x, y)
	}
}

func TestStopKillsJob(t *testing.T) {
	c := newCoordinator(t)
	// The answer to a log block would also tell that the lease is lost. Only the
	// heartbeat may: a job that prints nothing has nothing else.
	c.hook(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/log") {
			return false
		}
		w.WriteHeader(http.StatusNoContent)
		return true
	})
	cfg := c.config()
	c.start(cfg)
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	pid := filepath.Join(t.TempDir(), "pid")
	id := c.submit(config.Job{Run: "sleep 300 & echo $! >" + pid + ".tmp; mv " + pid + ".tmp " + pid + "; wait"})
	eventually(t, "the process", func() bool { return exists(pid) })
	must(t, c.core.Cancel(t.Context(), id))
	eventually(t, "the end of the process", func() bool { return !alive(t, pid) })
	eventually(t, "an empty spool", func() bool { return len(attemptsIn(t, cfg.SpoolDir)) == 0 })
	n := len(c.beats())
	eventually(t, "more heartbeats", func() bool { return len(c.beats()) > n+5 })
	if got := c.got("/complete"); len(got) != 0 {
		t.Fatalf("a stopped job was delivered: %s", got[0].body)
	}
}

func TestShutdownReportsAgentStopped(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	stop := c.start(cfg)
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	pid := filepath.Join(t.TempDir(), "pid")
	id := c.submit(config.Job{Run: "sleep 300 & echo $! >" + pid + ".tmp; mv " + pid + ".tmp " + pid + "; wait"})
	eventually(t, "the process", func() bool { return exists(pid) })
	stop()
	if alive(t, pid) {
		t.Fatal("the job outlived the agent")
	}
	v := c.job(id)
	if v.Job.State != model.JobQueued || len(v.Attempts) != 1 || v.Attempts[0].Cause != model.CauseAgentStopped {
		t.Fatalf("job %s, attempts %+v", v.Job.State, v.Attempts)
	}
	if left := attemptsIn(t, cfg.SpoolDir); len(left) != 0 {
		t.Fatalf("spool %v", left)
	}
}

// While the snapshot is still being copied the runner reports a failed
// copy, not a cancelled job.
func TestShutdownDuringSyncReportsAgentStopped(t *testing.T) {
	c := newCoordinator(t)
	reached := make(chan struct{}, 1)
	c.hook(func(_ http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(r.URL.Path, "/blobs") {
			return false
		}
		reached <- struct{}{}
		<-r.Context().Done()
		return true
	})
	stop := c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	id := c.submit(config.Job{Run: "true"})
	<-reached
	stop()
	if v := c.job(id); len(v.Attempts) != 1 || v.Attempts[0].Cause != model.CauseAgentStopped {
		t.Fatalf("attempts %+v", v.Attempts)
	}
}

// Whether a request that was cut off had started the job, nobody would know.
func TestShutdownDuringConfirm(t *testing.T) {
	c := newCoordinator(t)
	reached := make(chan struct{}, 1)
	c.hook(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/confirm") {
			reached <- struct{}{}
			time.Sleep(300 * time.Millisecond)
		}
		return false
	})
	stop := c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	mark := filepath.Join(t.TempDir(), "ran")
	id := c.submit(config.Job{Run: "touch " + mark})
	<-reached
	stop()
	if v := c.job(id); len(v.Attempts) != 1 || v.Attempts[0].Cause != model.CauseAgentStopped || exists(mark) {
		t.Fatalf("attempts %+v", v.Attempts)
	}
}

// hang makes a job stay in its download, running and with a started log but
// without a process.
func hang(r *http.Request, part string) bool {
	if !strings.Contains(r.URL.Path, part) {
		return false
	}
	<-r.Context().Done()
	return true
}

// A log that hangs must not use up the time to report the stop.
func TestShutdownWithHungLog(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		c.hook(func(_ http.ResponseWriter, r *http.Request) bool { return hang(r, "/log") || hang(r, "/blobs") })
		stop := c.start(c.config())
		eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
		id := c.submit(config.Job{Run: "true"})
		eventually(t, "the log", func() bool { return len(c.got("/log")) > 0 })
		stop()
		if v := c.job(id); v.Attempts[0].Cause != model.CauseAgentStopped {
			t.Fatalf("attempts %+v", v.Attempts)
		}
	})
}

// What cannot be delivered while stopping stays for the next start.
func TestShutdownWithoutCoordinator(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		c.hook(func(_ http.ResponseWriter, r *http.Request) bool { return hang(r, "/blobs") })
		cfg := c.config()
		cfg.HeartbeatEvery = 200 * time.Millisecond
		stop := c.start(cfg)
		eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
		id := c.submit(config.Job{Run: "true"})
		eventually(t, "the download", func() bool { return len(c.got("/blobs")) > 0 })
		c.refuse("/leases/", http.StatusServiceUnavailable, model.ExitInfra)
		began, before := time.Now(), len(c.beats())
		stop()
		// 10 s to deliver, up to 5 s for the runner to let go of the output.
		if took := time.Since(began); took > 16*time.Second {
			t.Fatalf("stopping took %v", took)
		}
		// The lease is kept alive meanwhile.
		if b := c.beats(); len(b) < before+20 || len(b[len(b)-1].Held) != 1 {
			t.Fatalf("%d heartbeats while stopping, the last with %v", len(b)-before, b[len(b)-1].Held)
		}
		if left := attemptsIn(t, cfg.SpoolDir); len(left) != 1 {
			t.Fatalf("spool %v", left)
		}
		c.hook(nil)
		c.start(cfg)
		eventually(t, "the delivery", func() bool { return c.job(id).Attempts[0].Cause == model.CauseAgentStopped })
	})
}

// crashed leaves a spool as an agent killed during a job would.
func crashed(t *testing.T, c *coordinator, cfg Config) (id, lease string) {
	t.Helper()
	_, err := c.core.Heartbeat(t.Context(), "n1", api.HeartbeatRequest{Info: healthy()})
	must(t, err)
	id = c.submit(config.Job{Run: "true"})
	a, err := c.core.TryPoll(t.Context(), "n1")
	must(t, err)
	if a == nil {
		t.Fatal("no assignment")
	}
	must(t, c.core.Confirm(t.Context(), "n1", a.Lease))
	must(t, os.MkdirAll(cfg.SpoolDir, 0o700))
	return id, a.Lease
}

func TestResultSurvivesAgentRestart(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		c.refuse("/complete", http.StatusServiceUnavailable, model.ExitInfra)
		cfg := c.config()
		cfg.HeartbeatEvery = 200 * time.Millisecond
		stop := c.start(cfg)
		eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
		id := c.submit(config.Job{Run: "echo x >out", Artifacts: []string{"out"}})
		eventually(t, "a refused delivery", func() bool { return len(c.got("/complete")) > 0 })
		lease := c.job(id).Attempts[0].Lease
		stop()
		if v := c.job(id); v.Job.State != model.JobRunning {
			t.Fatalf("job %s", v.Job.State)
		}
		old := len(c.beats())
		// The first detection never ends: heartbeats start with what was saved.
		cfg.Detect = func(ctx context.Context) model.NodeInfo { <-ctx.Done(); return model.NodeInfo{} }
		c.start(cfg)
		eventually(t, "heartbeats", func() bool { return len(c.beats()) > old })
		if first := c.beats()[old]; !slices.Equal(first.Held, []string{lease}) || len(first.Info.OS) == 0 {
			t.Fatalf("first heartbeat %+v", first)
		}
		c.hook(nil)
		if j := c.finished(id); j.State != model.JobSucceeded {
			t.Fatalf("got %s %+v", j.State, j.Outcome)
		}
		eventually(t, "an empty spool", func() bool { return len(attemptsIn(t, cfg.SpoolDir)) == 0 })
	})
}

func TestCrashReportsAgentStopped(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	id, lease := crashed(t, c, cfg)
	must(t, os.MkdirAll(filepath.Join(cfg.SpoolDir, lease), 0o700))
	must(t, os.WriteFile(filepath.Join(cfg.SpoolDir, lease, "log"), []byte("last words\n"), 0o600))
	c.start(cfg)
	eventually(t, "the delivery", func() bool { return c.job(id).Attempts[0].Cause == model.CauseAgentStopped })
	if got := c.file(id, "log"); got != "last words\n" {
		t.Fatalf("log %q", got)
	}
}

func TestLeaseLostDropsResult(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		c.refuse("/complete", http.StatusConflict, model.ExitInfra)
		cfg := c.config()
		c.start(cfg)
		eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
		c.submit(config.Job{Run: "true"})
		eventually(t, "the delivery", func() bool { return len(c.got("/complete")) > 0 })
		eventually(t, "an empty spool", func() bool { return len(attemptsIn(t, cfg.SpoolDir)) == 0 })
		time.Sleep(1500 * time.Millisecond) // the first wait of a retry is 1 s
		if got := len(c.got("/complete")); got != 1 {
			t.Fatalf("%d deliveries", got)
		}
		if b := c.beats(); len(b[len(b)-1].Held) != 0 {
			t.Fatalf("held %v", b[len(b)-1].Held)
		}
	})
}

func TestSpoolBelongsToOneAgent(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	c.start(cfg)
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	if err := Run(t.Context(), cfg); err == nil || !strings.Contains(err.Error(), "another agent") {
		t.Fatalf("got %v", err)
	}
}

func TestLoadSecrets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.env")
	if got, err := LoadSecrets(path); got != nil || err != nil {
		t.Fatalf("missing file: %v, %v", got, err)
	}
	must(t, os.WriteFile(path, []byte("# note\nA=1\n\n  \nB =x=y\n C=\n"), 0o600))
	got, err := LoadSecrets(path)
	if err != nil || len(got) != 3 || got["A"] != "1" || got["B"] != "x=y" || got["C"] != "" {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, line := range []string{"s3cr3t", "=s3cr3t", " = s3cr3t", "export A=s3cr3t", "s3cr3tS3CR3T==", "a=s3cr3t"} {
		must(t, os.WriteFile(path, []byte("# note\nA=1\n"+line+"\nB=2\n"), 0o600))
		_, err := LoadSecrets(path)
		if err == nil || !strings.Contains(err.Error(), path+":3:") || strings.Contains(err.Error(), "s3cr3t") {
			t.Fatalf("%q: %v", line, err)
		}
	}
	for _, mode := range []os.FileMode{0o640, 0o604, 0o620, 0o644} {
		must(t, os.Chmod(path, mode))
		if _, err := LoadSecrets(path); err == nil || !strings.Contains(err.Error(), "chmod 600 "+path) {
			t.Fatalf("mode %o: %v", mode, err)
		}
	}
}

// The token of the node travels only encrypted, and never through a proxy.
func TestPlainHTTPIsRefused(t *testing.T) {
	cfg := func(url string) Config {
		return Config{URL: url, Token: "t", WorkRoot: filepath.Join(t.TempDir(), "work"), SpoolDir: filepath.Join(t.TempDir(), "spool")}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // an accepted agent has nothing to do here
	for _, url := range []string{
		"http://example.com", "http://10.0.0.1:7711", "http://0.0.0.0:7711", "http://[2001:db8::1]:7711",
		"http://localhost.example.com", "http://127.0.0.1.example.com", "HTTP://example.com",
		"http://localhost:7711", "http://127.0.0.1:7711", "http://127.9.8.7", "http://[::1]:7711", "localhost:7711", "",
	} {
		if _, err := newAgent(cfg(url)); err == nil || !strings.Contains(err.Error(), "https") {
			t.Errorf("%s: %v", url, err)
			continue
		}
		if err := Run(ctx, cfg(url)); err == nil {
			t.Errorf("%s: Run started", url)
		}
	}
	for _, url := range []string{"https://localhost:7711", "https://[::1]:7711", "https://example.com"} {
		a, err := newAgent(cfg(url))
		if err != nil {
			t.Errorf("%s: %v", url, err)
			continue
		}
		if a.transport.Proxy != nil {
			t.Errorf("%s: the agent would use a proxy", url)
		}
		a.unlock()
	}
}

// slowly answers the first download of a content with one byte every 25 s: the
// job waits for 125 s without a process, which would stop the fake clock.
func slowly() func(w http.ResponseWriter, r *http.Request) bool {
	var taken atomic.Bool
	return func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.Contains(r.URL.Path, "/blobs") || taken.Swap(true) {
			return false
		}
		for _, b := range []byte("hello") {
			if sleep(r.Context(), 25*time.Second) {
				_, _ = w.Write([]byte{b})
				w.(http.Flusher).Flush()
			}
		}
		return true
	}
}

// A removed node hears only 401, never which jobs to stop, while another
// node runs them again.
func TestRemovedNodeStopsItsJob(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		ran := filepath.Join(t.TempDir(), "ran")
		c.hook(slowly())
		var log lockedBuffer
		removed := c.config()
		removed.HeartbeatEvery, removed.Log = 10*time.Second, newTextLog(&log)
		c.start(removed)
		time.Sleep(time.Second)
		id := c.submit(config.Job{Run: "echo run >>" + ran})
		time.Sleep(time.Second)

		token, err := c.core.AddNode(t.Context(), "n2", false)
		must(t, err)
		other := c.config()
		other.Token, other.HeartbeatEvery = token, model.HeartbeatEvery
		c.start(other)
		time.Sleep(time.Second)
		must(t, c.core.RemoveNode(t.Context(), "n1"))
		at := time.Now()
		time.Sleep(3 * time.Minute)

		if v := c.job(id); v.Job.State != model.JobSucceeded || len(v.Attempts) != 2 {
			t.Fatalf("got %s, attempts %+v", v.Job.State, v.Attempts)
		}
		if b, _ := os.ReadFile(ran); string(b) != "run\n" {
			t.Errorf("the command ran %d times", bytes.Count(b, []byte("\n")))
		}
		var o model.Outcome
		sent := c.got("/leases/" + c.job(id).Attempts[0].Lease + "/complete")
		if len(sent) == 0 {
			t.Fatal("no result from the removed node")
		}
		must(t, json.Unmarshal(sent[0].body, &o))
		if o.Cause != model.CauseAgentStopped {
			t.Errorf("got %+v", o)
		}
		if after := sent[0].at.Sub(at); after < model.LeasePeriod || after > model.LeasePeriod+11*time.Second {
			t.Errorf("stopped after %v", after)
		}
		if n := strings.Count(log.String(), "stormo node enroll"); n != 1 {
			t.Errorf("%d explanations in the log:\n%s", n, log.String())
		}
	})
}

// The coordinator can answer 401 by mistake while a node is added or removed.
func TestAcceptedHeartbeatForgetsRefusals(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		ran := filepath.Join(t.TempDir(), "ran")
		cfg := c.config()
		cfg.HeartbeatEvery = model.HeartbeatEvery
		c.start(cfg)
		time.Sleep(time.Second)
		slow := slowly()
		var beats atomic.Int32
		c.hook(func(w http.ResponseWriter, r *http.Request) bool {
			// Two series of 30 s with one accepted heartbeat between them.
			if strings.HasSuffix(r.URL.Path, "/heartbeat") && slices.Contains([]int32{1, 2, 3, 5, 6, 7}, beats.Add(1)) {
				answer(w, http.StatusUnauthorized, model.ExitConfig)
				return true
			}
			return slow(w, r)
		})
		id := c.submit(config.Job{Run: "echo run >>" + ran, Retry: "never"})
		time.Sleep(3 * time.Minute)
		if v := c.job(id); v.Job.State != model.JobSucceeded || len(v.Attempts) != 1 {
			t.Fatalf("got %s, attempts %+v", v.Job.State, v.Attempts)
		}
		if n := beats.Load(); n < 8 {
			t.Fatalf("only %d heartbeats", n)
		}
	})
}

func TestRefusedNodeKeepsResultsAndAsksForNothing(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		cfg := c.config()
		cfg.HeartbeatEvery = model.HeartbeatEvery
		c.start(cfg)
		time.Sleep(time.Second)
		c.refuse("/complete", http.StatusServiceUnavailable, model.ExitInfra)
		id := c.submit(config.Job{Run: "true", Retry: "never"})
		time.Sleep(5 * time.Second)

		c.refuse("/v1/agent/", http.StatusUnauthorized, model.ExitConfig)
		time.Sleep(model.HeartbeatEvery + model.LeasePeriod + time.Second)
		polls := len(c.got("/poll"))
		time.Sleep(3 * time.Minute)
		if n := len(c.got("/poll")) - polls; n > 0 {
			t.Errorf("%d requests for work", n)
		}
		if left := attemptsIn(t, cfg.SpoolDir); len(left) != 1 {
			t.Fatalf("spool %v", left)
		}

		c.hook(nil) // accepted again
		next := c.submit(config.Job{Run: "true"})
		time.Sleep(90 * time.Second)
		for _, id := range []string{id, next} {
			if v := c.job(id); v.Job.State != model.JobSucceeded || len(v.Attempts) != 1 {
				t.Errorf("job %s: %s, attempts %+v", id, v.Job.State, v.Attempts)
			}
		}
	})
}

// Another coordinator at the same address gets nothing, and the agent goes on
// asking: the right one can come back.
func TestAnotherCertificateGetsNoRequest(t *testing.T) {
	c := newCoordinator(t)
	log := &lockedBuffer{}
	cfg := c.config()
	cfg.Fingerprint, cfg.Log = "sha256:"+strings.Repeat("00", 32), newTextLog(log)
	stop := c.start(cfg)
	eventually(t, "a second try", func() bool { return strings.Count(log.String(), "heartbeat") > 1 })
	stop()
	if got := c.got(""); len(got) != 0 {
		t.Errorf("requests left: %+v", got)
	}
	if out := log.String(); !strings.Contains(out, "level=ERROR") || !strings.Contains(out, fingerprint) || strings.Contains(out, c.token) {
		t.Errorf("log:\n%s", out)
	}
	cfg.Fingerprint = "sha256:00"
	if _, err := newAgent(cfg); err == nil {
		t.Error("malformed fingerprint accepted")
	}
}

// A result belongs to the coordinator that gave the job. Another one, after a
// join elsewhere, gets nothing of it, and it stays where it is.
func TestResultOfAnotherCoordinatorStays(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		c.refuse("/complete", http.StatusServiceUnavailable, model.ExitInfra)
		cfg := c.config()
		stop := c.start(cfg)
		eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
		id := c.submit(config.Job{Run: "echo words"})
		eventually(t, "a refused delivery", func() bool { return len(c.got("/complete")) > 0 })
		lease := c.job(id).Attempts[0].Lease
		stop()
		file := filepath.Join(cfg.SpoolDir, lease, "attempt.json")
		b, err := os.ReadFile(file)
		must(t, err)
		if !strings.Contains(string(b), fingerprint) {
			t.Fatalf("whose result is it: %s", b)
		}
		other := strings.ReplaceAll(string(b), fingerprint, "sha256:"+strings.Repeat("ab", 32))
		must(t, os.WriteFile(file, []byte(other), 0o600))
		c.hook(nil)
		log := &lockedBuffer{}
		cfg.Log = slog.New(slog.NewTextHandler(log, nil))
		beats, requests := len(c.beats()), len(c.got("/leases/"+lease))
		stop = c.start(cfg)
		eventually(t, "heartbeats", func() bool { return len(c.beats()) > beats+2 })
		stop()
		if got := len(c.got("/leases/" + lease)); got != requests {
			t.Errorf("%d requests about it", got-requests)
		}
		if held := c.beats()[beats].Held; len(held) != 0 {
			t.Errorf("held %v", held)
		}
		if after, err := os.ReadFile(file); err != nil || string(after) != other {
			t.Errorf("the result was touched: %v %s", err, after)
		}
		if n := strings.Count(log.String(), "another coordinator"); n != 1 || strings.Contains(log.String(), lease) {
			t.Errorf("log:\n%s", log)
		}
		// Nothing removes it, so the line says where it is and that one may.
		for _, want := range []string{cfg.SpoolDir, "delete"} {
			if !strings.Contains(log.String(), want) {
				t.Errorf("no %q in the log:\n%s", want, log)
			}
		}
	})
}

// An agent that was killed left a job behind, in a lane that no job may take for
// days: the next agent ends it without waiting for one.
func TestStartEndsWhatAKilledAgentLeft(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	ws, err := workspace.Open(cfg.WorkRoot, "example", 1)
	must(t, err)
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	must(t, cmd.Start())
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) })
	ended := make(chan struct{})
	go func() { _ = cmd.Wait(); close(ended) }()
	_, err = ws.RecordGroup(cmd.Process.Pid)
	must(t, err)
	c.start(cfg)
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the job of the killed agent still runs")
	}
}
