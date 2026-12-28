package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/live"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/tlsid"
)

// A broken configuration is not an unreachable coordinator.
func TestBrokenUserConfigIsAnError(t *testing.T) {
	commands := [][]string{
		{"run", "lint"}, {"wait", "1"}, {"attach", "1"}, {"results", "1"}, {"cancel", "1"},
		{"status"}, {"status", "--brief"}, {"node", "enroll", "n1"}, {"node", "drain", "n1"},
	}
	l := newLocal(t)
	path := filepath.Join(l.app.Home, "config.yaml")
	for _, args := range commands {
		l.want(model.ExitConfig, args...)
		contains(t, l.errs.String(), path, "stormo connect", "access string")
	}
	for name, c := range map[string]struct{ content, want string }{
		"syntax":        {"coordinator: https://127.0.0.1:1\n  token: [\n", "line "},
		"unknown field": {"coordinator: https://127.0.0.1:1\ntokn: secret-value\n", "line 2"},
		"bare token":    {"secret-value-0123456789\n", "line 1"},
		"fallback":      {"coordinator: https://127.0.0.1:1\ntoken: t\nfallback: maybe\n", "fallback"},
		"no token":      {"coordinator: https://127.0.0.1:1\n", "token"},
		"no url":        {"token: t\n", "coordinator"},
		"bad url":       {"coordinator: 127.0.0.1:7711\ntoken: t\n", "coordinator"},
		"url with path": {"coordinator: https://127.0.0.1:1/api\ntoken: t\n", "coordinator"},
		"token block":   {"coordinator: https://127.0.0.1:1\ntoken: |\n  secret-value-1\n", "token"},
		"token blank":   {"coordinator: https://127.0.0.1:1\ntoken: \"secret-value 1\"\n", "token"},
		"token control": {"coordinator: https://127.0.0.1:1\ntoken: \"secret-value\\x01\"\n", "token"},
		"plain http":    {"coordinator: http://example.com:7711\ntoken: t\n", "https://"},
		"http loopback": {"coordinator: http://127.0.0.1:1\ntoken: t\n", "https://"},
		"fingerprint":   {"coordinator: https://127.0.0.1:1\nfingerprint: sha256:12\ntoken: secret-value\n", "fingerprint"},
		"two documents": {"coordinator: https://127.0.0.1:1\ntoken: t\n---\nfallback: never\n", "one"},
	} {
		t.Run(name, func(t *testing.T) {
			write(t, path, c.content, 0o600)
			for _, args := range commands {
				l.want(model.ExitConfig, args...)
				contains(t, l.errs.String(), path, c.want)
				if strings.Contains(l.errs.String(), "secret-va") {
					t.Error("the token is printed: " + l.errs.String())
				}
			}
		})
	}
	t.Run("readable by others", func(t *testing.T) {
		write(t, path, "coordinator: https://127.0.0.1:1\ntoken: t\n", 0o640)
		for _, args := range commands {
			l.want(model.ExitConfig, args...)
			contains(t, l.errs.String(), "chmod 600 "+path)
		}
	})
	if _, err := os.Stat(filepath.Join(l.app.Home, "runs")); err == nil {
		t.Error("something ran")
	}
}

func TestHelpForEveryCommand(t *testing.T) {
	l := newLocal(t)
	for _, name := range []string{
		"run", "wait", "attach", "results", "cancel", "jobs", "validate", "status",
		"node", "node enroll", "node drain", "node resume", "node remove", "server", "agent", "version", "connect",
	} {
		for _, flag := range []string{"--help", "-h"} {
			l.want(model.ExitOK, append(strings.Fields(name), flag)...)
			contains(t, l.out.String(), "usage: stormo "+name, "example")
			if l.errs.String() != "" {
				t.Errorf("%s: stderr %q", name, l.errs)
			}
		}
	}
	l.want(model.ExitOK, "--help")
	contains(t, l.out.String(), "usage: stormo ", "example")
	l.want(model.ExitOK, "help")
}

func TestWrongUsageExitsWithConfig(t *testing.T) {
	l := newLocal(t)
	for _, args := range [][]string{
		{}, {"nope"}, {"run"}, {"run", "a", "b"}, {"run", "lint", "--nope"}, {"wait"}, {"cancel"},
		{"jobs", "x"}, {"node"}, {"node", "enroll"}, {"node", "nope", "n1"}, {"status", "x"}, {"server", "x"},
		{"agent", "x"}, {"agent", "--max-jobs", "-1"}, {"version", "x"},
	} {
		l.want(model.ExitConfig, args...)
		contains(t, l.errs.String(), "usage: stormo")
		if l.out.String() != "" {
			t.Errorf("%v: stdout %q", args, l.out)
		}
	}
}

func TestVersion(t *testing.T) {
	l := newLocal(t)
	l.want(model.ExitOK, "version")
	if !regexp.MustCompile(`^stormo \S+\n$`).MatchString(l.out.String()) {
		t.Errorf("%q", l.out)
	}
	l.app.Version = "1.2.3"
	l.want(model.ExitOK, "version")
	if l.out.String() != "stormo 1.2.3\n" {
		t.Errorf("%q", l.out)
	}
}

func TestProjectErrors(t *testing.T) {
	l := newLocal(t)
	l.want(model.ExitConfig, "run", "nope")
	contains(t, l.errs.String(), "unknown job nope", "build, escape, fail, lint")
	l.want(model.ExitOK, "validate")
	l.want(model.ExitOK, "jobs")
	contains(t, l.out.String(), "lint", "light", "services: postgres", "only local")

	write(t, filepath.Join(l.app.Cwd, "release.jks"), "k", 0o600)
	l.want(model.ExitConfig, "run", "lint")
	contains(t, l.errs.String(), "release.jks")

	write(t, filepath.Join(l.app.Cwd, "stormo.yaml"), "project: BAD\njobs:\n  x: {}\n", 0o600)
	l.want(model.ExitConfig, "validate")
	contains(t, l.errs.String(), "BAD", "needs run or suite")

	l.app.Cwd = t.TempDir()
	l.want(model.ExitConfig, "run", "lint")
	contains(t, l.errs.String(), "stormo.yaml")
}

func TestStatus(t *testing.T) {
	w := newWorld(t)
	w.idle("n1")
	w.enroll("n2")
	w.want(model.ExitOK, "status", "--brief")
	if got := w.out.String(); got != "Stormo: 1 node ready, 0 running, 0 queued · warning: n2 never connected\n" {
		t.Errorf("%q", got)
	}
	w.want(model.ExitOK, "status")
	contains(t, w.out.String(), "n1: online", "n2: never connected", "docker 29.0")
	// A node never seen has told no number of processors.
	contains(t, w.out.String(), "\nn1: online, 8 processors, 0 heavy, 0 light, docker 29.0\n", "\nn2: never connected, 0 heavy, 0 light, \n")
	w.want(model.ExitOK, "status", "--json")
	contains(t, w.out.String(), `"nodes"`)

	w.want(model.ExitOK, "node", "drain", "n1")
	w.want(model.ExitOK, "status")
	contains(t, w.out.String(), "n1: draining")
	w.want(model.ExitOK, "node", "resume", "n1")
	w.want(model.ExitOK, "node", "remove", "n2")
	w.want(model.ExitOK, "status", "--brief")
	if got := w.out.String(); got != "Stormo: 1 node ready, 0 running, 0 queued\n" {
		t.Errorf("%q", got)
	}
	for _, verb := range []string{"drain", "resume", "remove"} {
		w.want(model.ExitConfig, "node", verb, "ghost")
		contains(t, w.errs.String(), "ghost")
	}
}

// status --brief runs at the start of every agent session: it must not delay it.
// Whoever lost the answer to a submission finds the job here.
func TestStatusListsTheUnfinishedJobs(t *testing.T) {
	w := newWorld(t)
	w.idle("n1")
	for range 22 {
		w.want(model.ExitRunning, "run", "lint", "--fresh", "--detach")
	}
	w.want(model.ExitOK, "cancel", "21")
	const queued = "queued, waiting, resources: n1: not asking for work\n"
	eventually(t, "the reason", func() bool { // the coordinator has it after its next look at the queue
		w.want(model.ExitOK, "status")
		return strings.Contains(w.out.String(), "\njob 22: lint of example, "+queued)
	})
	got := w.out.String()
	contains(t, got, "\njob 22: lint of example, "+queued+"job 20: lint of example, "+queued, "\njob 2: lint of example, "+queued+"and 1 more unfinished job\n")
	if strings.Contains(got, "job 21:") || strings.Contains(got, "job 1:") {
		t.Error(got)
	}
	w.want(model.ExitOK, "status", "--json")
	var s api.Status
	if err := json.Unmarshal([]byte(w.out.String()), &s); err != nil || len(s.Jobs) != 20 || s.Queued != 21 ||
		s.Jobs[0] != (api.ActiveJob{ID: "22", Submitter: "local", Project: "example", Name: "lint", State: model.JobQueued,
			Wait: model.WaitResources, WaitReason: "n1: not asking for work"}) {
		t.Errorf("%v %+v", err, s.Jobs)
	}

	r := newWorld(t)
	r.agent("n1")
	r.want(model.ExitRunning, "run", "slow", "--detach")
	eventually(t, "running", func() bool {
		r.want(model.ExitOK, "status")
		return strings.Contains(r.out.String(), "job 1: slow of example, running on n1\n")
	})
	write(t, r.release, "", 0o600)
	r.want(model.ExitOK, "wait", "1")
	r.want(model.ExitOK, "status")
	if strings.Contains(r.out.String(), "job 1") {
		t.Error(r.out)
	}
}

func TestStatusBriefGivesUpQuickly(t *testing.T) {
	w := newWorld(t)
	release := make(chan struct{})
	defer close(release)
	w.setIntercept(func(http.ResponseWriter, *http.Request, http.Handler) { <-release })
	start := time.Now()
	w.want(model.ExitOK, "status", "--brief")
	if d := time.Since(start); d > 4*time.Second {
		t.Errorf("took %v", d)
	}
	contains(t, w.out.String(), "Stormo unreachable")
	w.configure("https://127.0.0.1:1", "")
	w.want(model.ExitInfra, "status")
}

func TestEnrollExistingNodeNeedsReplace(t *testing.T) {
	w := newWorld(t)
	w.want(model.ExitOK, "node", "enroll", "n1")
	first := w.out.String()
	want := w.access()
	want.Node, want.Secret = "n1", parse(t, first).Secret
	if first != want.String()+"\n" || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(want.Secret) {
		t.Fatalf("stdout %q", first)
	}
	contains(t, w.errs.String(), "15 minutes", "stormo agent --join -")
	if strings.Contains(w.errs.String(), want.Secret) {
		t.Errorf("the code is in %q", w.errs)
	}
	w.enroll("n1") // registered meanwhile
	w.want(model.ExitConfig, "node", "enroll", "n1")
	contains(t, w.errs.String(), "n1", "--replace")

	out := filepath.Join(t.TempDir(), "token")
	write(t, out, "old", 0o644)
	w.want(model.ExitOK, "node", "enroll", "n1", "--replace", "--out", out)
	code := parse(t, read(t, out)).Secret
	if len(code) != 64 || code == want.Secret || w.out.String() != "" || strings.Contains(w.errs.String(), code) {
		t.Errorf("code %q, stdout %q, stderr %q", code, w.out, w.errs)
	}
	if info, err := os.Stat(out); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode: %v %v", info.Mode().Perm(), err)
	}
	// Nothing is asked for when the string could not be saved.
	w.want(model.ExitConfig, "node", "enroll", "n2", "--out", filepath.Join(out, "x"))
	w.want(model.ExitConfig, "node", "enroll", "n2", "--out", t.TempDir())
	w.want(model.ExitOK, "node", "enroll", "n2")
}

// started runs a long-lived command and returns how to stop it.
func (l *local) started(args ...string) (stop func() int) {
	l.t.Helper()
	l.out.Reset()
	l.errs.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	code := make(chan int, 1)
	go func() { code <- l.app.Run(ctx, args) }()
	stopped := false
	stop = func() int {
		stopped = true
		cancel()
		select {
		case c := <-code:
			return c
		case <-time.After(30 * time.Second):
			l.t.Fatal("did not stop")
			return -1
		}
	}
	l.t.Cleanup(func() {
		if !stopped {
			stop()
		}
	})
	return stop
}

// What others are given must lead here, and a mistake must not start anything.
func TestServerNeedsAnAddressForOthers(t *testing.T) {
	l := newLocal(t)
	for want, all := range map[string][][]string{
		"--url": {
			{"--listen", "0.0.0.0:0"}, {"--listen", ":0"}, {"--listen", "[::]:0"},
			{"--listen", ":0", "--url", "example.com"}, {"--listen", ":0", "--url", "https://example.com:1"},
			{"--listen", ":0", "--url", "0.0.0.0:7711"}, {"--listen", ":0", "--url", "example.com:0"}, {"--url", ":7711"},
		},
		"--listen":  {{"--listen", "nonsense"}},
		"--tls-key": {{"--tls-cert", "x"}, {"--tls-key", "x"}},
	} {
		for _, args := range all {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			l.errs.Reset()
			if code := l.app.Run(ctx, append([]string{"server"}, args...)); code != model.ExitConfig {
				t.Errorf("%v: exit %d\n%s", args, code, l.errs)
			}
			cancel()
			contains(t, l.errs.String(), want)
		}
	}
	if _, err := os.Stat(filepath.Join(l.app.Home, "server", "api-token")); err == nil {
		t.Error("a refused server created a token")
	}
}

func TestServerAndAgent(t *testing.T) {
	s := newLocal(t)
	data := filepath.Join(s.app.Home, "server")
	stopServer := s.started("server", "--listen", "127.0.0.1:0")
	access := s.listening(data)
	connection := "coordinator: https://" + access.Host + "\nfingerprint: " + access.Fingerprint + "\n"
	tokenFile := filepath.Join(data, "api-token")
	token := strings.TrimSpace(read(t, tokenFile))
	if len(token) != 64 {
		t.Fatalf("token of %d characters", len(token))
	}
	if info, err := os.Stat(tokenFile); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode: %v %v", info.Mode().Perm(), err)
	}
	contains(t, s.errs.String(), tokenFile)

	c := newLocal(t)
	c.app.Stdin = strings.NewReader(read(t, filepath.Join(data, "access")))
	c.want(model.ExitOK, "connect", "-")
	a := newLocal(t)
	agentFile := filepath.Join(a.app.Home, "agent", "config.yaml")

	a.want(model.ExitConfig, "agent")
	contains(t, a.errs.String(), "stormo node enroll", "stormo agent --join -")
	write(t, agentFile, connection+"token: t\n", 0o644)
	a.want(model.ExitConfig, "agent")
	contains(t, a.errs.String(), "chmod 600 "+agentFile)
	if err := os.Chmod(agentFile, 0o600); err != nil {
		t.Fatal(err)
	}
	nodeAccess := filepath.Join(t.TempDir(), "access")
	c.want(model.ExitOK, "node", "enroll", "n1", "--out", nodeAccess)
	code := parse(t, read(t, nodeAccess)).Secret
	join := func() { a.app.Stdin = strings.NewReader(read(t, nodeAccess)) }
	join()
	secrets := filepath.Join(a.app.Home, "agent", "secrets.env")
	write(t, secrets, "X=1\n", 0o600)
	a.want(model.ExitConfig, "agent", "--join", "-") // before the code is used
	contains(t, a.errs.String(), secrets+" is not used any more", filepath.Join(a.app.Home, "secrets", "<project>.env"))
	if err := os.Remove(secrets); err != nil {
		t.Fatal(err)
	}
	b := newLocal(t)
	write(t, filepath.Join(b.app.Home, "agent", "config.yaml"), strings.Replace(connection, "\n", "/path\n", 1)+"token: t\n", 0o600)
	b.want(model.ExitConfig, "agent")
	contains(t, b.errs.String(), "without path")

	t.Setenv("PATH", os.Getenv("PATH")) // --path-extra changes it
	extra := t.TempDir()
	// The detection of the test, never the real one of this machine.
	var detected atomic.Bool
	a.app.detect = func(ctx context.Context) model.NodeInfo {
		detected.Store(true)
		return nodeInfo(ctx)
	}
	join()
	stopAgent := a.started("agent", "--join", "-", "--path-extra", extra, "--max-jobs", "2")
	eventually(t, "node online", func() bool {
		c.run("status", "--brief")
		return strings.HasPrefix(c.out.String(), "Stormo: 1 node ready")
	})
	if !detected.Load() {
		t.Error("the agent did not use the detection of the command")
	}
	private(t, agentFile)
	nodeToken := agentToken(t, a)
	contains(t, a.errs.String(), "n1 has joined")
	if !strings.HasPrefix(os.Getenv("PATH"), extra+string(os.PathListSeparator)) {
		t.Error("--path-extra is not in PATH")
	}
	c.want(model.ExitOK, "run", "lint") // light: the load of this machine does not matter
	contains(t, c.out.String(), "succeeded")
	for _, dir := range []string{"work", "spool"} {
		if _, err := os.Stat(filepath.Join(a.app.Home, "agent", dir)); err != nil {
			t.Error(err)
		}
	}
	// One agent per spool.
	b.app.Home = a.app.Home
	b.want(model.ExitConfig, "agent")
	contains(t, b.errs.String(), "another agent is using")

	logs := a.errs.String()
	if code := stopAgent(); code != model.ExitOK {
		t.Errorf("agent: exit %d\n%s", code, a.errs)
	}
	// From now on it needs no code, and the same command again does no harm.
	for _, args := range [][]string{{"agent"}, {"agent", "--join", "-"}} {
		join()
		stopAgent = a.started(args...)
		eventually(t, "the agent", func() bool { return strings.Contains(a.errs.String(), "agent started") })
		if code := stopAgent(); code != model.ExitOK || agentToken(t, a) != nodeToken {
			t.Errorf("%v: exit %d\n%s", args, code, a.errs)
		}
		logs += a.errs.String()
	}
	// An open poll does not delay the stop.
	start := time.Now()
	if code := stopServer(); code != model.ExitOK {
		t.Errorf("server: exit %d\n%s", code, s.errs)
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Errorf("the server took %v to stop", d)
	}
	for _, secret := range []string{token, code, nodeToken} {
		if strings.Contains(s.errs.String()+logs, secret) {
			t.Error("a secret is in a log")
		}
	}

	// The token stays, and is refused if others can read it.
	if err := os.Chmod(tokenFile, 0o644); err != nil {
		t.Fatal(err)
	}
	s.want(model.ExitConfig, "server", "--listen", "127.0.0.1:0")
	contains(t, s.errs.String(), "chmod 600 "+tokenFile)
}

func TestPlainHTTPIsRefused(t *testing.T) {
	for _, u := range []string{"https://localhost:7711", "https://[::1]:7711", "https://example.com"} {
		if _, err := coordinatorURL(u); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	for _, u := range []string{
		"http://example.com", "http://10.0.0.1:7711", "http://0.0.0.0:7711", "http://[2001:db8::1]:7711",
		"http://localhost.example.com", "http://127.0.0.1.example.com",
		"http://localhost:7711", "http://127.0.0.1:7711", "http://127.9.8.7", "http://[::1]:7711",
	} {
		if _, err := coordinatorURL(u); err == nil || !strings.Contains(err.Error(), "https") {
			t.Errorf("%s: %v", u, err)
		}
	}
	l := newLocal(t)
	write(t, filepath.Join(l.app.Home, "agent", "config.yaml"), "coordinator: http://127.0.0.1:7711\ntoken: t\n", 0o600)
	l.want(model.ExitConfig, "agent")
	contains(t, l.errs.String(), "https")
}

func TestNoFailureExitsZero(t *testing.T) {
	l := newLocal(t)
	a := *l.app
	if code := a.fail(model.ExitOK, errors.New("broken")); code != model.ExitInfra {
		t.Errorf("exit %d", code)
	}
}

func TestWrongUsageWithJSON(t *testing.T) {
	l := newLocal(t)
	for _, args := range [][]string{
		{"run", "--json"}, {"run", "lint", "--nope", "--json"}, {"wait", "--json"}, {"results", "1", "2", "--json"},
		{"status", "x", "--json"}, {"cancel", "1", "--json"}, {"nope", "--json"}, {"node", "--json"},
	} {
		l.want(model.ExitConfig, args...)
		contains(t, l.errs.String(), "usage: stormo")
		var e api.Error
		if err := json.Unmarshal([]byte(l.out.String()), &e); err != nil || e.ExitCode != model.ExitConfig || e.Error == "" {
			t.Errorf("%v: stdout %q: %v", args, l.out, err)
		}
	}
}

func TestLostEnrollAnswer(t *testing.T) {
	w := newWorld(t)
	w.setIntercept(func(_ http.ResponseWriter, r *http.Request, real http.Handler) {
		real.ServeHTTP(httptest.NewRecorder(), r)
		panic(http.ErrAbortHandler)
	})
	w.want(model.ExitInfra, "node", "enroll", "n1")
	contains(t, w.errs.String(), "does not answer")
	// A code that nobody has got is harmless: asking again is enough.
	w.setIntercept(nil)
	w.want(model.ExitOK, "node", "enroll", "n1")
	if st, err := w.core.Status(context.Background()); err != nil || len(st.Nodes) != 0 {
		t.Errorf("a code alone registered %v, %v", st.Nodes, err)
	}
	w.configure("https://127.0.0.1:1", "")
	w.want(model.ExitInfra, "node", "enroll", "n1")
}

// "already exists" is the status and the exit code, whatever the words.
func TestExistingNodeIsToldByStatus(t *testing.T) {
	l := newLocal(t)
	status, body := http.StatusConflict, `{"error":"taken","exit_code":4}`
	srv := fake(t, func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(status)
		_, _ = io.WriteString(rw, body)
	})
	l.configure(srv.URL, "")
	l.want(model.ExitConfig, "node", "enroll", "n1", "--common")
	contains(t, l.errs.String(), "taken", "--replace")
	status, body = http.StatusBadRequest, `{"error":"the name exists in another sense","exit_code":4}`
	l.want(model.ExitConfig, "node", "enroll", "n1", "--common")
	if strings.Contains(l.errs.String(), "--replace") {
		t.Error(l.errs)
	}
}

// With nobody reading any more, the run goes on and keeps its exit code.
func TestClosedPipeDoesNotKillTheRun(t *testing.T) {
	l := newLocal(t)
	l.configure("https://127.0.0.1:1", "")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	defer w.Close()
	cmd := l.command("run", "build", "--follow")
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(l.app.Home, "runs"))
	if err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
	l.want(model.ExitOK, "results", entries[0].Name())
}

// A closed terminal cancels a local run in order, as SIGTERM does.
func TestHangupCancelsALocalRun(t *testing.T) {
	l := newLocal(t)
	l.configure("https://127.0.0.1:1", "")
	out := &syncBuffer{}
	cmd := l.command("run", "slow", "--follow")
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Ends the job should the signal kill the command and leave it behind.
	defer write(t, l.release, "", 0o600)
	eventually(t, "running", func() bool { return strings.Contains(out.String(), "started") })
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	cmd.WaitDelay = 10 * time.Second
	_ = cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != model.ExitJobFailed {
		t.Errorf("exit %d\n%s", code, out)
	}
	contains(t, out.String(), "cancelled")
}

// What the handlers use is closed only after the last one has returned.
func TestServeReturnsAfterTheLastHandler(t *testing.T) {
	var lc net.ListenConfig
	listener, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := make(chan error, 1)
	go func() {
		returned <- serve(ctx, listener, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			close(entered)
			<-r.Context().Done() // cancelled at shutdown
			<-release            // and still busy
		}), log.New(io.Discard, "", 0))
	}()
	go func() {
		res, err := http.Get("http://" + listener.Addr().String())
		if err == nil {
			_ = res.Body.Close()
		}
	}()
	<-entered
	cancel()
	select {
	case <-returned:
		t.Fatal("returned with a handler running")
	case <-time.After(shutdownLimit + time.Second):
	}
	close(release)
	select {
	case err := <-returned:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not return")
	}
}

func TestRunDirTakesOnlyJobIDs(t *testing.T) {
	a := &App{Home: "/home/x"}
	for _, id := range []string{"", "..", "../x", "a/b", "a b"} {
		if dir, err := a.runDir(id); err == nil {
			t.Errorf("%q: %s", id, dir)
		}
	}
	if dir, err := a.runDir("12"); err != nil || dir != filepath.Join("/home/x", "runs", "12") {
		t.Error(dir, err)
	}
}

// The token never reaches a coordinator with another certificate, and that is
// not a coordinator that is off: nothing runs here instead.
func TestAnotherCertificateGetsNoRequest(t *testing.T) {
	w := newWorld(t)
	path := filepath.Join(w.app.Home, "config.yaml")
	write(t, path, "coordinator: "+w.url+"\nfingerprint: sha256:"+strings.Repeat("00", 32)+"\ntoken: api-token\n", 0o600)
	for _, args := range [][]string{{"run", "lint"}, {"status"}, {"status", "--brief"}, {"wait", "1"}, {"node", "enroll", "n1"}} {
		w.want(model.ExitConfig, args...)
		contains(t, w.errs.String(), "not the one of the known coordinator", fingerprint, "new access string", "another machine answers")
	}
	// Without a fingerprint the certificate must be one the system trusts.
	write(t, path, "coordinator: "+w.url+"\ntoken: api-token\n", 0o600)
	w.want(model.ExitConfig, "status")
	contains(t, w.errs.String(), "certificate")
	if n := w.count(""); n != 0 {
		t.Errorf("%d requests left", n)
	}
	if strings.Contains(w.errs.String(), "api-token") {
		t.Error("the token is printed")
	}
}

// "stormo update" waits for this file, and learns from it whether the new server
// has let anybody in: it is there before the first request.
func TestServerTellsItsState(t *testing.T) {
	l := newLocal(t)
	l.app.Version = "v0.3.1"
	stop := l.started("server", "--listen", "127.0.0.1:0")
	eventually(t, "a server that is ready", func() bool { s, err := live.ReadServer(l.app.Home); return err == nil && s.Ready })
	s, err := live.ReadServer(l.app.Home)
	if err != nil || s.Version != "v0.3.1" || s.PID != os.Getpid() {
		t.Errorf("%+v, %v", s, err)
	}
	stop()

	// One that does not get as far as to let anybody in leaves the file of the last.
	l.app.Version = "v0.3.2"
	l.want(model.ExitConfig, "server", "--listen", "192.0.2.1:1")
	if s, err := live.ReadServer(l.app.Home); err != nil || s.Version != "v0.3.1" {
		t.Errorf("%+v, %v", s, err)
	}

	// Without a place for the file the server works, and leaves no old one.
	run := filepath.Join(l.app.Home, "run")
	if err := errors.Join(os.RemoveAll(run), os.WriteFile(run, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	stop = l.started("server", "--listen", "127.0.0.1:0")
	access := l.listening(filepath.Join(l.app.Home, "server"))
	verify, err := tlsid.ClientConfig(access.Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: verify}}
	defer client.CloseIdleConnections()
	eventually(t, "an answer", func() bool {
		res, err := client.Get("https://" + access.Host + "/readyz")
		if err != nil {
			return false
		}
		defer res.Body.Close()
		return res.StatusCode == http.StatusOK
	})
	if !strings.Contains(l.errs.String(), "will not know how the server is") {
		t.Errorf("not said: %s", l.errs.String())
	}
	stop()
}
