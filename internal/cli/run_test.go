package cli

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
)

func view(t *testing.T, stdout string) (v api.JobView) {
	t.Helper()
	d := json.NewDecoder(strings.NewReader(stdout))
	d.DisallowUnknownFields()
	if err := d.Decode(&v); err != nil {
		t.Fatalf("not a JobView: %v\n%s", err, stdout)
	}
	if _, err := d.Token(); err != io.EOF {
		t.Fatalf("more than one JSON value:\n%s", stdout)
	}
	return v
}

func (l *local) runs(id string, parts ...string) string {
	return filepath.Join(append([]string{l.app.Home, "runs", id}, parts...)...)
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRunSavesLogAndArtifacts(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.want(model.ExitOK, "run", "build")
	contains(t, w.out.String(), "job 1: succeeded", "details: "+w.runs("1"))
	if strings.Contains(w.out.String(), "[stormo] syncing") {
		t.Error("the log is in the compact output")
	}
	contains(t, w.errs.String(), "job 1: build queued")
	contains(t, read(t, w.runs("1", "log")), "built")
	if got := read(t, w.runs("1", "artifacts", "out", "app.apk")); got != "apk\n" {
		t.Errorf("artifact %q", got)
	}
	for _, p := range []string{w.runs("1"), w.runs("1", "log"), w.runs("1", "artifacts", "out", "app.apk")} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s has mode %v", p, info.Mode().Perm())
		}
	}

	w.want(model.ExitOK, "results", "1")
	contains(t, w.out.String(), "job 1: succeeded")
	w.want(model.ExitOK, "wait", "1", "--json")
	if v := view(t, w.out.String()); v.Job.ID != "1" || v.Job.State != model.JobSucceeded || len(v.Attempts) != 1 {
		t.Errorf("view %+v", v)
	}
	w.want(model.ExitOK, "attach", "1")
	contains(t, w.out.String(), "built", "job 1: succeeded")
}

func TestRunReturnsJobExitCode(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.want(model.ExitJobFailed, "run", "fail", "--follow")
	contains(t, w.out.String(), "broken", "job 1: failed in run", "run exited with code 7")
	w.want(model.ExitJobFailed, "results", "1", "--json")
	view(t, w.out.String())
}

func TestRunFromSubdirectory(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.app.Cwd = filepath.Join(w.app.Cwd, "sub")
	w.want(model.ExitOK, "run", "lint", "--json")
	v := view(t, w.out.String())
	if v.Job.Source == "" || v.Job.Project != "example" {
		t.Errorf("job %+v", v.Job)
	}
}

func TestRunTwiceAttaches(t *testing.T) {
	w := newWorld(t)
	w.idle("n1")
	ctx, cancel := context.WithCancel(context.Background())
	codes := make(chan int, 1)
	first := &syncBuffer{}
	a := *w.app
	a.Stdout, a.Stderr = first, first
	go func() { codes <- a.Run(ctx, []string{"run", "lint"}) }()
	eventually(t, "queued", func() bool { return strings.Contains(first.String(), "job 1: lint queued") })

	second := &syncBuffer{}
	b := *w.app
	b.Stdout, b.Stderr = second, second
	ctx2, cancel2 := context.WithCancel(context.Background())
	go func() { codes <- b.Run(ctx2, []string{"run", "lint"}) }()
	eventually(t, "attached", func() bool { return strings.Contains(second.String(), "job 1: same job already active, attached") })

	// Ctrl-C leaves the job where it is.
	cancel()
	cancel2()
	for range 2 {
		if code := <-codes; code != model.ExitRunning {
			t.Errorf("exit %d, want 5", code)
		}
	}
	contains(t, first.String(), "stopped waiting, the job keeps running: stormo wait 1")
	if n := w.count("POST /v1/jobs/1/cancel"); n != 0 {
		t.Errorf("%d cancel requests", n)
	}

	w.want(model.ExitRunning, "results", "1")
	contains(t, w.out.String(), "job 1: ")
	w.want(model.ExitRunning, "results", "1", "--json")
	if v := view(t, w.out.String()); v.Job.State != model.JobQueued {
		t.Errorf("state %s", v.Job.State)
	}
	w.want(model.ExitOK, "cancel", "1")
	w.want(model.ExitJobFailed, "wait", "1")
	contains(t, w.out.String(), "job 1: cancelled")
}

func TestRerunUploadsOnlyMissing(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.want(model.ExitOK, "run", "lint")
	uploaded := w.count("POST /v1/blobs")
	if uploaded == 0 {
		t.Fatal("nothing uploaded")
	}
	w.want(model.ExitOK, "run", "lint")
	if n := w.count("POST /v1/blobs"); n != uploaded {
		t.Errorf("%d more uploads", n-uploaded)
	}
}

// The response to the submission gets lost.
func TestLostSubmitResponseDoesNotRunTwice(t *testing.T) {
	submitKeys := func(w *world, lose func(n int) bool) func() []string {
		keys := &[]string{}
		w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
			w.mu.Lock()
			seen := len(*keys)
			w.mu.Unlock()
			if r.Method == "POST" && r.URL.Path == "/v1/jobs" {
				body, _ := io.ReadAll(r.Body)
				var req api.SubmitRequest
				_ = json.Unmarshal(body, &req)
				w.mu.Lock()
				*keys = append(*keys, req.IdempotencyKey)
				n := len(*keys)
				w.mu.Unlock()
				r.Body = io.NopCloser(strings.NewReader(string(body)))
				if lose(n) {
					real.ServeHTTP(httptest.NewRecorder(), r) // accepted
					panic(http.ErrAbortHandler)               // and never answered
				}
			} else if seen > 0 && lose(seen+1) {
				panic(http.ErrAbortHandler)
			}
			real.ServeHTTP(rw, r)
		})
		return func() []string {
			w.mu.Lock()
			defer w.mu.Unlock()
			return slices.Clone(*keys)
		}
	}

	t.Run("answered on retry", func(t *testing.T) {
		w := newWorld(t)
		w.agent("n1")
		keys := submitKeys(w, func(n int) bool { return n == 1 })
		w.want(model.ExitOK, "run", "lint", "--json")
		if v := view(t, w.out.String()); v.Job.ID != "1" {
			t.Errorf("job %s", v.Job.ID)
		}
		contains(t, w.errs.String(), "job 1: same job already active, attached")
		if k := keys(); len(k) != 2 || k[0] == "" || k[0] != k[1] {
			t.Errorf("keys %q", k)
		}
		if _, err := w.core.Job(context.Background(), "2"); err == nil {
			t.Error("a second job exists")
		}
	})

	t.Run("gone for good", func(t *testing.T) {
		w := newWorld(t)
		w.idle("n1")
		var mu sync.Mutex
		var gone time.Time
		var tries []time.Time // connections tried since the coordinator went away
		w.app.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			mu.Lock()
			if !gone.IsZero() {
				tries = append(tries, time.Now())
			}
			mu.Unlock()
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}
		keys := submitKeys(w, func(int) bool {
			// Every further attempt is refused at the connection.
			mu.Lock()
			gone = time.Now()
			mu.Unlock()
			_ = w.srv.Listener.Close()
			w.srv.CloseClientConnections()
			return true
		})
		w.want(model.ExitInfra, "run", "lint")
		contains(t, w.errs.String(), "the coordinator may have accepted this job", "stormo status", "--fresh")
		if k := keys(); len(k) != 1 {
			t.Errorf("keys %q", k)
		}
		mu.Lock()
		defer mu.Unlock()
		// The submission goes on being tried, each time after twice as long.
		if len(tries) < 2 {
			t.Fatalf("%d attempts after the coordinator went away", len(tries))
		}
		last := gone
		for i, at := range tries {
			if wait, want := at.Sub(last), 100*time.Millisecond<<i; wait < want {
				t.Errorf("attempt %d after %v, want at least %v", i+1, wait, want)
			}
			last = at
		}
		if entries, _ := os.ReadDir(filepath.Join(w.app.Home, "runs")); len(entries) != 0 {
			t.Error("it ran here")
		}
	})
}

func TestLocalRunHasGitAndItsCommit(t *testing.T) {
	l := newLocal(t)
	l.configure("https://127.0.0.1:1", "")
	write(t, filepath.Join(l.app.Cwd, "stormo.yaml"), `project: example
jobs:
  look:
    run: git diff --exit-code && git ls-files && echo "commit ${STORMO_COMMIT-none} ${STORMO_DIRTY-none}"
  change:
    run: echo more >>a.txt && git diff --exit-code
`, 0o600)
	look := func(want string) {
		t.Helper()
		l.want(model.ExitOK, "run", "look", "--json")
		contains(t, read(t, l.runs(view(t, l.out.String()).Job.ID, "log")), "\na.txt\n", "\ncommit "+want+"\n")
	}
	look("none none")
	git(t, l.app.Cwd, "add", "-A")
	git(t, l.app.Cwd, "commit", "-qm", "one")
	head := strings.TrimSpace(git(t, l.app.Cwd, "rev-parse", "HEAD"))
	look(head + " false")
	write(t, filepath.Join(l.app.Cwd, "new.txt"), "new", 0o600)
	look(head + " true")
	l.want(model.ExitJobFailed, "run", "change")
	if got := git(t, l.app.Cwd, "status", "--porcelain"); got != "?? new.txt\n" {
		t.Errorf("the project has changed: %q", got)
	}
}

func TestFallbackOnlyBeforeSubmit(t *testing.T) {
	const dead = "https://127.0.0.1:1"
	t.Run("connection refused", func(t *testing.T) {
		l := newLocal(t)
		l.configure(dead, "")
		l.want(model.ExitOK, "run", "build")
		contains(t, l.errs.String(), "does not answer", "running on this machine")
		contains(t, l.out.String(), "job local-", "succeeded")
		entries, err := os.ReadDir(filepath.Join(l.app.Home, "runs"))
		if err != nil || len(entries) != 1 {
			t.Fatalf("runs: %v %v", entries, err)
		}
		id := entries[0].Name()
		contains(t, read(t, l.runs(id, "log")), "built")
		if got := read(t, l.runs(id, "artifacts", "out", "app.apk")); got != "apk\n" {
			t.Errorf("artifact %q", got)
		}
		l.want(model.ExitOK, "results", id, "--json")
		v := view(t, l.out.String())
		if v.Job.ID != id || !strings.HasPrefix(id, "local-") || v.Job.State != model.JobSucceeded || len(v.Attempts) != 1 {
			t.Errorf("view %+v", v)
		}
		l.want(model.ExitOK, "wait", id)
		l.want(model.ExitConfig, "cancel", id)
		l.want(model.ExitConfig, "results", "local-0")
	})
	t.Run("never", func(t *testing.T) {
		l := newLocal(t)
		l.configure(dead, "fallback: never\n")
		l.want(model.ExitInfra, "run", "lint")
		contains(t, l.errs.String(), "does not answer", "fallback: never")
		if _, err := os.Stat(filepath.Join(l.app.Home, "runs")); err == nil {
			t.Error("it ran here")
		}
	})
	t.Run("refused at the submission itself", func(t *testing.T) {
		l := newLocal(t)
		var srv *httptest.Server
		srv = httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/snapshots" {
				t.Errorf("unexpected %s", r.URL.Path)
			}
			_ = srv.Listener.Close()
			rw.Header().Set("Connection", "close")
			rw.Header().Set(api.HeaderProtocol, "1")
			_, _ = io.WriteString(rw, `{"id":"x","missing":[]}`)
		}))
		defer srv.Close()
		l.configure(srv.URL, "")
		l.want(model.ExitOK, "run", "lint")
		contains(t, l.errs.String(), "running on this machine")
		if entries, err := os.ReadDir(filepath.Join(l.app.Home, "runs")); err != nil || len(entries) != 1 {
			t.Errorf("runs: %v %v", entries, err)
		}
	})
	t.Run("forced node", func(t *testing.T) {
		l := newLocal(t)
		l.configure(dead, "")
		l.want(model.ExitInfra, "run", "lint", "--node", "n1")
	})
	t.Run("lost during the upload", func(t *testing.T) {
		w := newWorld(t)
		w.idle("n1")
		w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
			if r.URL.Path == "/v1/blobs" {
				panic(http.ErrAbortHandler)
			}
			real.ServeHTTP(rw, r)
		})
		w.want(model.ExitOK, "run", "lint")
		contains(t, w.errs.String(), "running on this machine")
	})
	t.Run("an answer is not silence", func(t *testing.T) {
		w := newWorld(t)
		w.setIntercept(func(rw http.ResponseWriter, _ *http.Request, _ http.Handler) {
			rw.WriteHeader(http.StatusBadGateway)
		})
		w.want(model.ExitInfra, "run", "lint")
		if strings.Contains(w.errs.String(), "running on this machine") {
			t.Error(w.errs)
		}
	})
}

// The fallback checks what a node would have to offer.
func TestLocalRunNeedsTheRequirements(t *testing.T) {
	l := newLocal(t)
	l.configure("https://127.0.0.1:1", "")
	l.want(model.ExitNoNode, "run", "other-os")
	contains(t, l.errs.String(), "this machine: needs plan9")
	l.want(model.ExitNoNode, "run", "with-db")
	contains(t, l.errs.String(), "--allow-local-services")
	// With the flag, the job reaches the fake docker, which fails.
	l.want(model.ExitInfra, "run", "with-db", "--allow-local-services")
	contains(t, l.out.String(), "fake docker")
}

func TestLocalRunFailsAndIsSaved(t *testing.T) {
	l := newLocal(t)
	l.configure("https://127.0.0.1:1", "")
	l.want(model.ExitJobFailed, "run", "fail", "--json")
	v := view(t, l.out.String())
	if v.Job.State != model.JobFailed || v.Job.Outcome.Cause != model.CauseCommand {
		t.Errorf("view %+v", v)
	}
	l.want(model.ExitJobFailed, "results", v.Job.ID)
}

func TestLocalOnlyJobNeedsNoCoordinator(t *testing.T) {
	l := newLocal(t)
	l.want(model.ExitOK, "run", "sign")
	contains(t, l.out.String(), "succeeded")
	l.want(model.ExitConfig, "run", "sign", "--node", "n1")
}

// One heavy job at a time on this machine; a light one does not wait.
func TestLocalRunsOneHeavyJobAtATime(t *testing.T) {
	l := newLocal(t)
	l.configure("https://127.0.0.1:1", "")
	first, second := &syncBuffer{}, &syncBuffer{}
	codes := make(chan int, 2)
	a, b := *l.app, *l.app
	a.Stdout, a.Stderr = first, first
	b.Stdout, b.Stderr = second, second
	go func() { codes <- a.Run(context.Background(), []string{"run", "slow", "--follow"}) }()
	eventually(t, "first running", func() bool { return strings.Contains(first.String(), "started") })

	id := strings.TrimSuffix(strings.Fields(first.String()[strings.Index(first.String(), "job local-"):])[1], ":")
	l.want(model.ExitRunning, "results", id)

	ctx, cancel := context.WithCancel(context.Background())
	go func() { codes <- b.Run(ctx, []string{"run", "build"}) }()
	eventually(t, "second waiting", func() bool { return strings.Contains(second.String(), "waiting for another local job") })
	l.want(model.ExitOK, "run", "lint")
	cancel()
	if code := <-codes; code != model.ExitInfra {
		t.Errorf("interrupted while waiting: exit %d, want 2\n%s", code, second)
	}
	write(t, l.release, "", 0o600)
	if code := <-codes; code != model.ExitOK {
		t.Errorf("first: exit %d\n%s", code, first)
	}
}

func TestInterruptedLocalRunIsCancelled(t *testing.T) {
	l := newLocal(t)
	l.configure("https://127.0.0.1:1", "")
	ctx, cancel := context.WithCancel(context.Background())
	codes := make(chan int, 1)
	go func() { codes <- l.app.Run(ctx, []string{"run", "slow", "--follow"}) }()
	eventually(t, "running", func() bool { return strings.Contains(l.out.String(), "started") })
	cancel()
	if code := <-codes; code != model.ExitJobFailed {
		t.Errorf("exit %d, want 1", code)
	}
	contains(t, l.out.String(), "cancelled")
}

func TestCoordinatorLostWhileWaiting(t *testing.T) {
	w := newWorld(t)
	w.idle("n1")
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
		if r.Method == "GET" {
			panic(http.ErrAbortHandler)
		}
		real.ServeHTTP(rw, r)
	})
	w.want(model.ExitInfra, "run", "lint")
	contains(t, w.errs.String(), "retrying", "stormo wait 1")
	w.want(model.ExitInfra, "wait", "1", "--json")
	var e api.Error
	if err := json.Unmarshal([]byte(w.out.String()), &e); err != nil || e.ExitCode != model.ExitInfra {
		t.Errorf("stdout %q: %v", w.out, err)
	}
	if strings.Contains(w.errs.String(), "running on this machine") {
		t.Error("it fell back after submitting")
	}
}

func TestRefusalsKeepMessageAndCode(t *testing.T) {
	w := newWorld(t)
	w.want(model.ExitNoNode, "run", "lint")
	contains(t, w.errs.String(), "no nodes registered")
	if strings.Contains(w.out.String()+w.errs.String(), "job ") {
		t.Error("an id for a job that does not exist")
	}
	w.idle("n1")
	w.want(model.ExitNoNode, "run", "lint", "--node", "ghost")
	contains(t, w.errs.String(), "node ghost is not registered")
	write(t, filepath.Join(w.app.Home, "config.yaml"), "coordinator: "+w.url+"\nfingerprint: "+fingerprint+"\ntoken: wrong\n", 0o600)
	w.want(model.ExitConfig, "run", "lint")
	contains(t, w.errs.String(), "missing or wrong token", "config.yaml")
}

func TestUnknownJobExitsWithConfig(t *testing.T) {
	w := newWorld(t)
	for _, args := range [][]string{
		{"wait", "99"}, {"attach", "99"}, {"results", "99"}, {"cancel", "99"},
		{"results", "../.."}, {"wait", "a/b"},
	} {
		w.want(model.ExitConfig, args...)
		contains(t, w.errs.String(), args[1])
	}
}

// The log of a new attempt is read from its beginning.
func TestNewAttemptIsReadFromTheStart(t *testing.T) {
	l := newLocal(t)
	polls := 0
	logs := map[string]string{"a": "first attempt, long line\n", "b": "second\nmore\n"}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set(api.HeaderProtocol, "1")
		lease := "a"
		if polls > 2 {
			lease = "b"
		}
		switch r.URL.Path {
		case "/v1/jobs/7":
			polls++
			state := model.JobRunning
			// The new attempt shows up together with the end: there is no later round.
			if polls > 2 {
				state = model.JobSucceeded
			}
			_ = json.NewEncoder(rw).Encode(api.JobView{Job: model.Job{ID: "7", State: state, NodeID: "n1"}})
		case "/v1/jobs/7/log":
			rw.Header().Set(api.HeaderLease, lease)
			var from int
			_ = json.Unmarshal([]byte(r.URL.Query().Get("from")), &from)
			if from < len(logs[lease]) {
				_, _ = io.WriteString(rw, logs[lease][from:])
			}
		case "/v1/jobs/7/artifacts":
			// A node runs project code and chooses these names.
			_ = json.NewEncoder(rw).Encode([]string{"../../escape", "/abs", "ok.txt"})
		case "/v1/jobs/7/artifacts/ok.txt":
			_, _ = io.WriteString(rw, "ok")
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			http.NotFound(rw, r)
		}
	}))
	defer srv.Close()
	l.configure(srv.URL, "")
	l.want(model.ExitOK, "attach", "7")
	if !strings.HasPrefix(l.out.String(), logs["a"]+logs["b"]+"job 7: succeeded") {
		t.Errorf("stdout %q", l.out)
	}
	contains(t, l.errs.String(), "new attempt")
	contains(t, l.out.String(), "details: "+l.runs("7"), "incomplete: ", `refusing artifact path "../../escape"`)
	if got := read(t, l.runs("7", "log")); got != logs["b"] {
		t.Errorf("log %q", got)
	}
	if got := read(t, l.runs("7", "artifacts", "ok.txt")); got != "ok" {
		t.Errorf("artifact %q", got)
	}
	for _, p := range []string{filepath.Join(l.app.Home, "escape"), filepath.Join(l.app.Home, "runs", "escape")} {
		if _, err := os.Stat(p); err == nil {
			t.Error("written outside: " + p)
		}
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	l := newLocal(t)
	other := 0
	elsewhere := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { other++ }))
	defer elsewhere.Close()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		http.Redirect(rw, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	l.configure(srv.URL, "")
	for _, args := range [][]string{{"run", "lint"}, {"status"}, {"wait", "1"}, {"node", "enroll", "n1"}} {
		l.want(model.ExitConfig, args...)
	}
	if other != 0 {
		t.Errorf("%d requests to the other host", other)
	}
}

func TestLocalArtifactCannotLeaveTheWorkspace(t *testing.T) {
	l := newLocal(t)
	l.configure("https://127.0.0.1:1", "")
	l.want(model.ExitJobFailed, "run", "escape")
	contains(t, l.out.String(), "not delivered: out/hosts")
}

func TestKilledLocalRunSaysSo(t *testing.T) {
	l := newLocal(t)
	write(t, l.runs("local-1", "log"), "half", 0o600)
	l.want(model.ExitInfra, "results", "local-1")
	contains(t, l.errs.String(), "killed", l.runs("local-1"))
}

// The local result and the remote one have the same shape.
func TestJSONHasTheSameShapeLocallyAndRemotely(t *testing.T) {
	keys := func(s string) []string {
		var v struct{ Job map[string]any }
		if err := json.Unmarshal([]byte(s), &v); err != nil {
			t.Fatal(err)
		}
		var out []string
		for k := range v.Job {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	w := newWorld(t)
	w.agent("n1")
	w.want(model.ExitOK, "run", "lint", "--json")
	remote := keys(w.out.String())
	w.configure("https://127.0.0.1:1", "")
	w.want(model.ExitOK, "run", "lint", "--json")
	view(t, w.out.String())
	if got := keys(w.out.String()); !reflect.DeepEqual(got, remote) {
		t.Errorf("local %v\nremote %v", got, remote)
	}
}

// fake is a server that says it is a coordinator.
func fake(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set(api.HeaderProtocol, "1")
		h(rw, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// An error without a usable exit code must never become success.
func TestForeignAnswersNeverSucceed(t *testing.T) {
	commands := [][]string{{"run", "lint"}, {"wait", "1"}, {"cancel", "1"}, {"status"}, {"node", "enroll", "n1"}}
	for name, c := range map[string]struct {
		status, want int
		stormo       bool
		body         string
	}{
		"200":                   {200, model.ExitConfig, false, `{"error":"Unauthorized"}`},
		"401":                   {401, model.ExitConfig, false, `{"error":"Unauthorized"}`},
		"404":                   {404, model.ExitConfig, false, `{"error":"Unauthorized"}`},
		"500":                   {500, model.ExitInfra, false, `{"error":"Unauthorized"}`},
		"401 with a code":       {401, model.ExitConfig, false, `{"error":"no","exit_code":1}`},
		"stormo, no code":       {401, model.ExitConfig, true, `{"error":"no"}`},
		"stormo, code 0":        {500, model.ExitInfra, true, `{"error":"no","exit_code":0}`},
		"stormo, code 99":       {404, model.ExitConfig, true, `{"error":"no","exit_code":99}`},
		"stormo, negative code": {409, model.ExitConfig, true, `{"error":"no","exit_code":-1}`},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLocal(t)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				if c.stormo {
					rw.Header().Set(api.HeaderProtocol, "1")
				}
				rw.WriteHeader(c.status)
				_, _ = io.WriteString(rw, c.body)
			}))
			defer srv.Close()
			l.configure(srv.URL, "")
			for _, args := range commands {
				l.want(c.want, args...)
				contains(t, l.errs.String(), "not a stormo coordinator")
				if l.out.String() != "" {
					t.Errorf("%v: stdout %q", args, l.out)
				}
				if args[0] == "cancel" || args[0] == "node" {
					continue // they have no --json
				}
				l.want(c.want, append(args, "--json")...)
				var e api.Error
				if err := json.Unmarshal([]byte(l.out.String()), &e); err != nil || e.ExitCode != c.want || e.Error == "" {
					t.Errorf("%v: stdout %q: %v", args, l.out, err)
				}
			}
		})
	}
}

// Commands on the same job do not disturb each other's download.
func TestConcurrentWaitsSaveOnce(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.want(model.ExitOK, "run", "build")
	for round := range 5 {
		if err := os.RemoveAll(w.runs("1")); err != nil {
			t.Fatal(err)
		}
		before := w.count("GET /v1/jobs/1/log")
		var wg sync.WaitGroup
		for range 6 {
			wg.Go(func() {
				out := &syncBuffer{}
				a := *w.app
				a.Stdout, a.Stderr = out, out
				code := a.Run(context.Background(), []string{"wait", "1"})
				if code != model.ExitOK || strings.Contains(out.String(), "incomplete") || strings.Contains(out.String(), "not fully") {
					t.Errorf("round %d: exit %d\n%s", round, code, out)
				}
				if b, err := os.ReadFile(w.runs("1", "artifacts", "out", "app.apk")); err != nil || string(b) != "apk\n" {
					t.Errorf("round %d: artifact %q %v", round, b, err)
				}
				if b, err := os.ReadFile(w.runs("1", "log")); err != nil || !strings.Contains(string(b), "built") {
					t.Errorf("round %d: log %q %v", round, b, err)
				}
			})
		}
		wg.Wait()
		if n := w.count("GET /v1/jobs/1/log") - before; n != 1 {
			t.Errorf("round %d: %d downloads", round, n)
		}
	}
}

func TestInterruptedWhileAnotherSaves(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.want(model.ExitOK, "run", "lint")
	unlock, err := platform.TryLock(w.runs("1", "lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithCancel(context.Background())
	out := &syncBuffer{}
	a := *w.app
	a.Stdout, a.Stderr = out, out
	code := make(chan int, 1)
	go func() { code <- a.Run(ctx, []string{"results", "1"}) }()
	eventually(t, "waiting", func() bool { return strings.Contains(out.String(), "waiting for another command") })
	cancel()
	if c := <-code; c != model.ExitOK {
		t.Errorf("exit %d, the job succeeded", c)
	}
	contains(t, out.String(), "job 1: succeeded", "incomplete: ")
}

// The folder of a run is named after the job asked for.
func TestAnswerAboutAnotherJobIsRefused(t *testing.T) {
	for _, other := range []string{"8", "../../escape", "local-1", ""} {
		l := newLocal(t)
		srv := fake(t, func(rw http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(rw).Encode(api.JobView{Job: model.Job{ID: other, State: model.JobSucceeded}})
		})
		l.configure(srv.URL, "")
		for _, args := range [][]string{{"wait", "7"}, {"results", "7"}} {
			l.want(model.ExitConfig, args...)
			contains(t, l.errs.String(), "another job")
		}
		if _, err := os.Stat(filepath.Join(l.app.Home, "runs")); err == nil {
			t.Errorf("%q: something was saved", other)
		}
	}
}

// A refusal after a lost answer: the job may exist, so it does not run here again.
func TestRefusalAfterALostTryDoesNotRunAgain(t *testing.T) {
	w := newWorld(t)
	w.idle("n1")
	tries := 0
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
		if r.Method == "POST" && r.URL.Path == "/v1/jobs" {
			if tries++; tries == 1 {
				real.ServeHTTP(httptest.NewRecorder(), r)
				panic(http.ErrAbortHandler)
			}
			rw.Header().Set(api.HeaderProtocol, "1")
			rw.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(rw).Encode(api.Error{Error: "no", ExitCode: model.ExitConfig})
			return
		}
		real.ServeHTTP(rw, r)
	})
	w.want(model.ExitConfig, "run", "lint", "--fresh")
	contains(t, w.errs.String(), "the job may already exist", "\nnext: stormo status\n")
}

// What is in a run folder belongs to the job that the coordinator describes.
func TestRunFolderOfAnotherJobIsEmptied(t *testing.T) {
	l := newLocal(t)
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	log, names, broken := "old log\n", []string{"old.txt"}, false
	srv := fake(t, func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/jobs/7":
			_ = json.NewEncoder(rw).Encode(api.JobView{Job: model.Job{ID: "7", State: model.JobSucceeded, Created: created}})
		case "/v1/jobs/7/log":
			_, _ = io.WriteString(rw, log)
		case "/v1/jobs/7/artifacts":
			_ = json.NewEncoder(rw).Encode(names)
		default:
			if broken {
				rw.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = io.WriteString(rw, "content")
		}
	})
	l.configure(srv.URL, "")
	l.want(model.ExitOK, "results", "7")

	// Pruned by the coordinator: what was saved stays.
	log, names = "", []string{}
	l.want(model.ExitOK, "results", "7")
	if got := read(t, l.runs("7", "log")) + read(t, l.runs("7", "artifacts", "old.txt")); got != "old log\ncontent" {
		t.Errorf("after pruning: %q", got)
	}

	// The data of the coordinator was reset: job 7 is another one now.
	created = created.Add(time.Hour)
	l.want(model.ExitOK, "results", "7")
	if got := read(t, l.runs("7", "log")); got != "" {
		t.Errorf("log of the other job: %q", got)
	}
	if _, err := os.Stat(l.runs("7", "artifacts")); err == nil {
		t.Error("artifacts of the other job are still there")
	}

	// An incomplete download says so and is tried again.
	created, names, broken = created.Add(time.Hour), []string{"new.txt"}, true
	l.want(model.ExitOK, "results", "7")
	contains(t, l.out.String(), "details: "+l.runs("7"), "incomplete: ", "new.txt")
	l.want(model.ExitOK, "results", "7", "--json")
	view(t, l.out.String())
	contains(t, l.errs.String(), "incomplete: ")
	broken = false
	l.want(model.ExitOK, "results", "7")
	if strings.Contains(l.out.String(), "incomplete") || read(t, l.runs("7", "artifacts", "new.txt")) != "content" {
		t.Errorf("not tried again: %s", l.out)
	}
}

func TestRefusalAfterALostTryWarns(t *testing.T) {
	l := newLocal(t)
	tries := 0
	srv := fake(t, func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/snapshots" {
			_, _ = io.WriteString(rw, `{"id":"x","missing":[]}`)
			return
		}
		if tries++; tries == 1 {
			panic(http.ErrAbortHandler)
		}
		rw.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(rw, `{"error":"missing or wrong token for this route","exit_code":4}`)
	})
	l.configure(srv.URL, "")
	l.want(model.ExitConfig, "run", "lint")
	contains(t, l.errs.String(), "wrong token", "may already exist", "stormo status")
}

// brokenPipe fails as a closed pipe does.
type brokenPipe struct{}

func (brokenPipe) Write([]byte) (int, error) { return 0, syscall.EPIPE }

// A reader that goes away only stops the following.
func TestClosedOutputDoesNotFailTheRun(t *testing.T) {
	t.Run("local", func(t *testing.T) {
		l := newLocal(t)
		l.configure("https://127.0.0.1:1", "")
		a := *l.app
		a.Stdout, a.Stderr = brokenPipe{}, brokenPipe{}
		if code := a.Run(context.Background(), []string{"run", "build", "--follow"}); code != model.ExitOK {
			t.Fatalf("exit %d", code)
		}
		entries, err := os.ReadDir(filepath.Join(l.app.Home, "runs"))
		if err != nil || len(entries) != 1 {
			t.Fatal(entries, err)
		}
		contains(t, read(t, l.runs(entries[0].Name(), "log")), "built")
		l.want(model.ExitOK, "results", entries[0].Name())
	})
	t.Run("remote", func(t *testing.T) {
		w := newWorld(t)
		w.agent("n1")
		a := *w.app
		a.Stdout = brokenPipe{}
		if code := a.Run(context.Background(), []string{"run", "build", "--follow"}); code != model.ExitOK {
			t.Fatalf("exit %d\n%s", code, w.errs)
		}
		contains(t, read(t, w.runs("1", "log")), "built")
	})
}

func TestRunningLocalRunPrintsAJobView(t *testing.T) {
	l := newLocal(t)
	l.configure("https://127.0.0.1:1", "")
	out := &syncBuffer{}
	a := *l.app
	a.Stdout, a.Stderr = out, out
	code := make(chan int, 1)
	go func() { code <- a.Run(context.Background(), []string{"run", "slow", "--follow"}) }()
	eventually(t, "running", func() bool { return strings.Contains(out.String(), "started") })
	entries, err := os.ReadDir(filepath.Join(l.app.Home, "runs"))
	if err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
	id := entries[0].Name()
	l.want(model.ExitRunning, "results", id, "--json")
	if v := view(t, l.out.String()); v.Job.ID != id || v.Job.State != model.JobRunning {
		t.Errorf("view %+v", v)
	}
	l.want(model.ExitRunning, "wait", id, "--wait-limit", "100ms")
	contains(t, l.out.String(), "job "+id+": running")
	write(t, l.release, "", 0o600)
	if c := <-code; c != model.ExitOK {
		t.Errorf("exit %d\n%s", c, out)
	}
	l.want(model.ExitOK, "results", id)
}

// What failed to arrive stays missing when the coordinator prunes its copy.
func TestPrunedAfterAFailedDownloadStaysIncomplete(t *testing.T) {
	for name, fail := range map[string]string{"at the log": "/v1/jobs/7/log", "at an artifact": "/v1/jobs/7/artifacts/a.txt"} {
		t.Run(name, func(t *testing.T) {
			l := newLocal(t)
			pruned := false
			srv := fake(t, func(rw http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/jobs/7" {
					rw.Header().Set(api.HeaderLease, "a") // still told after pruning
				}
				switch {
				case r.URL.Path == "/v1/jobs/7":
					_ = json.NewEncoder(rw).Encode(api.JobView{Job: model.Job{ID: "7", State: model.JobSucceeded}})
				case r.URL.Path == fail && !pruned:
					rw.WriteHeader(http.StatusInternalServerError)
				case r.URL.Path == "/v1/jobs/7/log":
					if !pruned {
						_, _ = io.WriteString(rw, "the log\n")
					}
				case r.URL.Path == "/v1/jobs/7/artifacts" && !pruned:
					_, _ = io.WriteString(rw, `["a.txt"]`)
				case r.URL.Path == "/v1/jobs/7/artifacts":
					_, _ = io.WriteString(rw, `[]`)
				}
			})
			l.configure(srv.URL, "")
			l.want(model.ExitOK, "results", "7")
			contains(t, l.out.String(), "incomplete: ", "status 500")
			pruned = true
			for range 2 {
				l.want(model.ExitOK, "results", "7")
				contains(t, l.out.String(), "incomplete: ", "status 500", "nothing more")
				l.want(model.ExitOK, "results", "7", "--json")
				contains(t, l.errs.String(), "incomplete: ", "status 500")
			}
		})
	}
}

// N1: readers of a killed local run do not take each other for the run.
func TestKilledLocalRunReadConcurrently(t *testing.T) {
	l := newLocal(t)
	write(t, l.runs("local-1", "job.json"), `{"job":{"id":"local-1","state":"running"},"attempts":[]}`, 0o600)
	var wg sync.WaitGroup
	var wrong atomic.Int32
	for range 8 {
		wg.Go(func() {
			a := *l.app
			a.Stdout, a.Stderr = io.Discard, io.Discard
			for range 200 {
				if a.Run(context.Background(), []string{"results", "local-1"}) != model.ExitInfra {
					wrong.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if n := wrong.Load(); n != 0 {
		t.Errorf("%d of 1600 did not answer 2", n)
	}
}

// A job can put a pipe in the place of its own folder: to open it would wait.
func TestLocalArtifactsFromAPipe(t *testing.T) {
	pipe := filepath.Join(t.TempDir(), "src")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan model.Outcome, 1)
	go func() {
		o := model.Outcome{Success: true}
		keepArtifacts(pipe, t.TempDir(), []string{"x"}, &o)
		done <- o
	}()
	select {
	case o := <-done:
		if o.Success {
			t.Error("a pipe was taken for a folder")
		}
	case <-time.After(20 * time.Second):
		t.Error("it waits")
	}
}
