package cli

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/live"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/store"
	"github.com/lorexoff/stormo/internal/update"
)

// The service tools of these tests start the program of the service for real, with
// $FAKE/args.<role>, and stop it. With $FAKE/kill the one that would start it kills
// "stormo update" instead, with $FAKE/refuse it fails once, and with $FAKE/slow it
// takes its time.
const updateTools = `echo "$(basename "$0") $*" >>"$FAKE/calls"
pid() { cat "$FAKE/pid.$1" 2>/dev/null; }
alive() { [ -n "$(pid $1)" ] && kill -0 $(pid $1) 2>/dev/null; }
begin() {
	if [ -f "$FAKE/kill" ]; then rm "$FAKE/kill"; kill -9 $PPID; exit 1; fi
	if [ -f "$FAKE/slow" ]; then touch "$FAKE/slow.now"; sleep 1; fi
	if [ -f "$FAKE/refuse" ]; then rm "$FAKE/refuse"; echo "Bootstrap failed: 5" >&2; exit 5; fi
	eval "set -- $1 $(cat "$FAKE/args.$1" 2>/dev/null)"
	"$FAKE_PROGRAM" "$@" >>"$STORMO_HOME/logs/$1.log" 2>&1 </dev/null &
	echo $! >"$FAKE/pid.$1"
}
end() { while alive $1; do kill $(pid $1) 2>/dev/null; sleep 0.02; done; rm -f "$FAKE/pid.$1"; }
role=agent; case "$*" in *server*) role=server ;; esac
`

var updateFakes = map[string]string{
	"launchctl": updateTools + `case $1 in
bootstrap) begin $role ;;
bootout) end $role ;;
print) [ -f "$FAKE/pid.$role" ] || exit 113
	if alive $role; then echo "	state = running"; else echo "	state = spawn scheduled"; fi ;;
esac
`,
	"systemctl": updateTools + `case $2 in
restart) end $role; begin $role ;;
stop) end $role ;;
is-active) alive $role ;;
esac
`,
}

// release is what a program of these tests does as a service: the real server, or
// an agent that only tells its state.
func release(ctx context.Context, app *App, version string) int {
	app.Version = version
	switch os.Args[1] {
	case "server":
		return badServer(ctx, app, os.Getenv("STORMO_CLI_TEST_SERVER"))
	case "agent":
		s := live.Agent{Process: live.Self(version)}
		silent, deaf := filepath.Join(app.Home, "silent"), filepath.Join(app.Home, "deaf."+version)
		for {
			s.Held = ""
			if _, err := os.Stat(filepath.Join(app.Home, "undecided")); err != nil {
				s.Held, _ = live.Held(app.Home)
			}
			s.Jobs = 0
			if b, err := os.ReadFile(filepath.Join(app.Home, "jobs")); err == nil {
				s.Jobs, _ = strconv.Atoi(string(b))
			}
			if _, err := os.Stat(deaf); err != nil {
				s.Heartbeat = time.Now()
			}
			if _, err := os.Stat(silent); err != nil {
				_ = live.WriteAgent(app.Home, s)
			}
			if !sleep(ctx, 10*time.Millisecond) {
				return model.ExitOK
			}
		}
	case "update":
		return updateProcess(ctx, app)
	}
	return model.ExitConfig
}

// updateProcess is "stormo update" as a process that can be killed.
func updateProcess(ctx context.Context, app *App) int {
	defer update.SetForTest("", nil, os.Getenv("SIGNERS"))()
	serviceOS, serviceSettle, updateEvery = "darwin", 10*time.Millisecond, 10*time.Millisecond
	serviceExecutable = func() (string, error) { return os.Getenv("FAKE_PROGRAM"), nil }
	return app.Run(ctx, os.Args[1:])
}

func badServer(ctx context.Context, app *App, kind string) int {
	fl, f := app.serverFlags("server")
	if err := fl.Parse(os.Args[2:]); err != nil {
		panic(err)
	}
	path := filepath.Join(f.data, "stormo.db")
	if v, _ := store.Schema(path); strings.HasPrefix(kind, "migrates") && v != 99 {
		db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
		if err == nil {
			_, err = db.Exec(fmt.Sprintf(`VACUUM INTO '%s.v%d.bak'`, path, store.Known()))
		}
		if err == nil {
			_, err = db.Exec(`DROP TABLE nodes; PRAGMA user_version = 99`)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "stormo: the test cannot migrate:", err)
			return 1
		}
	}
	if kind == "migrates and serves" {
		_ = live.WriteServer(app.Home, live.Server{Process: live.Self(app.Version)})
	}
	switch kind {
	case "":
		return app.Run(ctx, os.Args[1:])
	case "waits", "migrates and serves":
		fmt.Fprintln(os.Stderr, "stormo: still not ready")
		<-ctx.Done()
		return model.ExitOK
	}
	if kind == "ends later" {
		sleep(ctx, time.Second)
	}
	fmt.Fprintln(os.Stderr, "stormo: something of this version is broken")
	return 1
}

// program is that of a release: it says its version, and as a service it is this
// test binary.
func program(version, server string) string {
	return fmt.Sprintf(`#!/bin/sh
if [ "$*" = "version --json" ]; then echo '{"version":"%s","platform":"%s/%s"}'; exit; fi
export STORMO_CLI_TEST_PROCESS=1 STORMO_CLI_TEST_VERSION=%s STORMO_CLI_TEST_SERVER="%s"
exec "%s" "$@"
`, version, runtime.GOOS, runtime.GOARCH, version, server, os.Args[0])
}

// updated is a computer with v0.3.0 and a GitHub.
type updated struct {
	*local
	fake, path, key, signers string
	files                    map[string]string // of GitHub
	asked                    int
	answers                  func() // before an answer of GitHub
}

func newUpdated(t *testing.T, goos string, roles ...string) *updated {
	t.Helper()
	l := newLocal(t)
	_, fake := fakeServices(t, l, goos)
	path, _ := serviceExecutable()
	u := &updated{local: l, fake: fake, path: path, key: filepath.Join(fake, "key"), files: map[string]string{}}
	write(t, path, program("v0.3.0", ""), 0o755)
	l.app.Version, l.app.WaitLimit = "v0.3.0", "20s"
	t.Setenv("STORMO_HOME", l.app.Home)
	t.Setenv("STORMO_JOB", "") // the tests of Stormo can be a job too
	t.Setenv("FAKE_PROGRAM", path)
	for name, body := range updateFakes {
		write(t, filepath.Join(fake, name), "#!/bin/sh\n"+body, 0o700)
	}
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "", "-f", u.key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	u.signers = `release namespaces="stormo-release,git" ` + readFile(t, u.key+".pub")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.asked++
		if u.answers != nil {
			u.answers()
		}
		content, ok := u.files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(content))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(update.SetForTest(srv.URL, srv.Client().Transport, u.signers))

	old := []time.Duration{updateEvery, serverLimit, agentLimit, agentSilence}
	oldUser := updateUser
	t.Cleanup(func() {
		updateEvery, serverLimit, agentLimit, agentSilence = old[0], old[1], old[2], old[3]
		updateUser = oldUser
	})
	updateEvery, serverLimit, agentLimit, agentSilence = 10*time.Millisecond, 20*time.Second, 20*time.Second, 300*time.Millisecond
	updateUser = func() int { return 501 }

	t.Cleanup(func() {
		for _, role := range []string{"server", "agent"} {
			if pid := u.pid(role); pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	for _, role := range roles {
		args := []string{}
		if role == "server" {
			args = []string{"--listen=127.0.0.1:0", "--data=" + u.data()}
			write(t, filepath.Join(fake, "args.server"), "'"+strings.Join(args, "' '")+"'", 0o600)
		}
		l.want(model.ExitOK, append([]string{"service", "install", role, "--"}, args...)...)
		u.runs(role, "v0.3.0")
	}
	write(t, filepath.Join(fake, "calls"), "", 0o600)
	return u
}

func (u *updated) data() string { return filepath.Join(filepath.Dir(u.path), "the data") }

func (u *updated) pid(role string) int {
	b, _ := os.ReadFile(filepath.Join(u.fake, "pid."+role))
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// state is what the running process of a role says.
func (u *updated) state(role string) (live.Process, bool) {
	if role == "server" {
		s, err := live.ReadServer(u.app.Home)
		return s.Process, err == nil && s.Ready && s.Alive() && s.PID == u.pid(role)
	}
	s, err := live.ReadAgent(u.app.Home)
	return s.Process, err == nil && s.Alive() && s.PID == u.pid(role)
}

// runs waits until a role runs in a version.
func (u *updated) runs(role, version string) {
	u.t.Helper()
	eventually(u.t, role+" "+version, func() bool {
		s, ok := u.state(role)
		return ok && s.Version == version
	})
}

// publish makes a release, signed, and the latest one. server is how its server fails.
func (u *updated) publish(version, server string) (folder string) {
	u.t.Helper()
	name := "stormo_" + version + "_" + runtime.GOOS + "_" + runtime.GOARCH
	content := program(version, server)
	sums := fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(content)), name)
	cmd := exec.Command("ssh-keygen", "-Y", "sign", "-n", "stormo-release", "-f", u.key)
	cmd.Stdin = strings.NewReader(sums)
	signature, err := cmd.Output()
	if err != nil {
		u.t.Fatal(err)
	}
	folder = u.t.TempDir()
	for file, text := range map[string]string{"SHA256SUMS": sums, "SHA256SUMS.sig": string(signature), name: content} {
		u.files["/latest/download/"+file] = text
		u.files["/download/"+version+"/"+file] = text
		write(u.t, filepath.Join(folder, file), text, 0o600)
	}
	return folder
}

// installed checks which version the program is, and which is kept.
func (u *updated) installed(version, previous string) {
	u.t.Helper()
	for path, want := range map[string]string{u.path: version, u.path + ".previous": previous} {
		b, err := os.ReadFile(path)
		if want == "" {
			if err == nil {
				u.t.Errorf("%s is there", path)
			}
			continue
		}
		if !strings.Contains(string(b), `"version":"`+want+`"`) {
			u.t.Errorf("%s is not %s: %v", path, want, err)
		}
	}
	entries, _ := os.ReadDir(filepath.Dir(u.path))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			u.t.Errorf("left: %s", e.Name())
		}
	}
}

func (u *updated) calls() string { return readFile(u.t, filepath.Join(u.fake, "calls")) }

func (u *updated) lacks(texts ...string) {
	u.t.Helper()
	for _, text := range texts {
		if strings.Contains(u.errs.String(), text) {
			u.t.Errorf("%q in:\n%s", text, u.errs)
		}
	}
}

func TestUpdateRestartsTheServices(t *testing.T) {
	for goos, start := range map[string][2]string{
		"darwin": {"launchctl bootstrap gui/", "stormo.agent.plist"},
		"linux":  {"systemctl --user restart stormo-server.service", "restart stormo-agent.service"},
	} {
		t.Run(goos, func(t *testing.T) {
			u := newUpdated(t, goos, "server", "agent")
			u.publish("v0.3.1", "")
			u.want(model.ExitOK, "update", "--check")
			contains(t, u.errs.String(), "v0.3.1, signed by the maintainer (key SHA256:", "this program is v0.3.0: to replace it: stormo update v0.3.1\n")
			u.installed("v0.3.0", "")

			u.want(model.ExitOK, "update")
			contains(t, u.errs.String(), "v0.3.0 replaced; the one before is ", ".previous\n", "the coordinator runs v0.3.1\n",
				"the agent runs v0.3.1 and the coordinator accepts it\n", "\nnext: update the other computers: stormo status says which\n")
			u.installed("v0.3.1", "v0.3.0")
			u.runs("server", "v0.3.1")
			u.runs("agent", "v0.3.1")
			server, agent := strings.Index(u.calls(), start[0]), strings.LastIndex(u.calls(), start[1])
			if server < 0 || agent < server {
				t.Errorf("not the coordinator first:\n%s", u.calls())
			}
			if _, held := live.Held(u.app.Home); held {
				t.Error("the agent is still held")
			}
			if _, err := os.Stat(u.app.restartingPath()); err == nil {
				t.Error("the note of the services to start was left")
			}

			// Again is safe.
			u.app.Version = "v0.3.1"
			calls, pid := u.calls(), u.pid("agent")
			u.want(model.ExitOK, "update")
			contains(t, u.errs.String(), "this program is v0.3.1: nothing to do")
			if strings.Contains(strings.TrimPrefix(u.calls(), calls), "start") || u.pid("agent") != pid {
				t.Errorf("restarted for nothing:\n%s", u.calls())
			}
			u.installed("v0.3.1", "v0.3.0")

			// A person can go back, by name only.
			u.publish("v0.3.0", "")
			u.want(model.ExitOK, "update")
			contains(t, u.errs.String(), "newer than that: nothing to do. To go back: stormo update v0.3.0\n")
			u.want(model.ExitOK, "update", "v0.3.0")
			contains(t, u.errs.String(), "going back from v0.3.1 to v0.3.0")
			u.installed("v0.3.0", "v0.3.1")
			u.runs("server", "v0.3.0")
		})
	}
}

func TestUpdateWaitsForTheJobs(t *testing.T) {
	u := newUpdated(t, "linux", "agent")
	folder := u.publish("v0.3.1", "")
	jobs, pid := filepath.Join(u.app.Home, "jobs"), u.pid("agent")
	write(t, jobs, "2", 0o600)
	u.want(model.ExitRunning, "update", "v0.3.1", "--from", folder, "--wait-limit", "2s")
	contains(t, u.errs.String(), "waiting for 2 jobs of this node (stormo update --now", "Nothing was changed, and the node takes jobs again")
	if u.asked != 0 {
		t.Error("GitHub was asked with --from")
	}
	unharmed := func() {
		t.Helper()
		u.installed("v0.3.0", "")
		if u.pid("agent") != pid || strings.Contains(u.calls(), "restart") {
			t.Errorf("the agent was touched:\n%s", u.calls())
		}
		if _, held := live.Held(u.app.Home); held {
			t.Error("the agent is still held")
		}
	}
	unharmed()

	// Ctrl-C while it waits.
	stop := u.started("update", "v0.3.1", "--from", folder)
	eventually(t, "waiting", func() bool { return strings.Contains(u.errs.String(), "waiting for 2 jobs") })
	if code := stop(); code != model.ExitInfra {
		t.Errorf("exit %d", code)
	}
	contains(t, u.errs.String(), "interrupted. Nothing was changed")
	unharmed()

	// While the agent has not answered yet, its jobs are known.
	write(t, filepath.Join(u.app.Home, "undecided"), "", 0o600)
	u.want(model.ExitRunning, "update", "v0.3.1", "--wait-limit", "300ms")
	contains(t, u.errs.String(), "waiting for 2 jobs of this node, and for the agent to take no more jobs, which can last half a minute")
	time.AfterFunc(300*time.Millisecond, func() { _ = os.Remove(filepath.Join(u.app.Home, "undecided")) })
	u.want(model.ExitRunning, "update", "v0.3.1", "--wait-limit", "2s")
	contains(t, u.errs.String(), "half a minute", "stormo: waiting for 2 jobs of this node (stormo")
	unharmed()

	// Another update of this home, with another program.
	hold, err := live.TakeHold(u.app.Home)
	if err != nil {
		t.Fatal(err)
	}
	u.want(model.ExitConfig, "update", "v0.3.1")
	contains(t, u.errs.String(), "another \"stormo update\" is running here", "nothing was changed")
	hold.Free()
	unharmed()

	time.AfterFunc(300*time.Millisecond, func() { _ = os.Remove(jobs) })
	u.want(model.ExitOK, "update", "v0.3.1")
	contains(t, u.errs.String(), "waiting for 2 jobs", "the agent runs v0.3.1 and")
	u.installed("v0.3.1", "v0.3.0")

	u.app.Version = "v0.3.1"
	u.publish("v0.3.2", "")
	write(t, jobs, "1", 0o600)
	u.want(model.ExitOK, "update", "--now", "v0.3.2")
	u.lacks("waiting")
	u.runs("agent", "v0.3.2")
}

// An agent before v0.3.0 under a new program, as after the update by hand.
func TestUpdateOfAnAgentThatSaysNothing(t *testing.T) {
	u := newUpdated(t, "darwin", "agent")
	silent := filepath.Join(u.app.Home, "silent")
	write(t, silent, "", 0o600)
	time.Sleep(50 * time.Millisecond)
	if err := os.RemoveAll(filepath.Join(u.app.Home, "run")); err != nil {
		t.Fatal(err)
	}
	pid := u.pid("agent")
	u.want(model.ExitConfig, "update", "v0.3.0")
	contains(t, u.errs.String(), "does not say which jobs it has", "Nothing was changed", "stormo update --now")
	if u.pid("agent") != pid || u.asked != 0 {
		t.Errorf("process %d, not %d; GitHub asked %d times", u.pid("agent"), pid, u.asked)
	}
	time.AfterFunc(200*time.Millisecond, func() { _ = os.Remove(silent) })
	u.want(model.ExitOK, "update", "v0.3.0", "--now")
	contains(t, u.errs.String(), "the agent runs v0.3.0. Whether")
	if u.pid("agent") == pid {
		t.Error("not restarted")
	}
	u.installed("v0.3.0", "")
}

func TestUpdateTakesBackABrokenServer(t *testing.T) {
	for kind, says := range map[string]string{"crashes": "something of this version is broken", "ends later": "it has ended. Its log", "waits": "still not ready"} {
		for _, goos := range []string{"darwin", "linux"} {
			t.Run(kind+" "+goos, func(t *testing.T) {
				u := newUpdated(t, goos, "server", "agent")
				u.publish("v0.3.1", kind)
				agent := u.pid("agent")
				if kind == "waits" {
					serverLimit = 3 * time.Second // that of before needs it too
				}
				start := time.Now()
				u.want(model.ExitInfra, "update")
				if d := time.Since(start); d > 15*time.Second {
					t.Errorf("after %s", d)
				}
				contains(t, u.errs.String(), says, "v0.3.1 was not kept: the program is v0.3.0 again, and the coordinator works with it")
				u.lacks("the coordinator runs v0.3.1", "the database", "next:")
				u.installed("v0.3.0", "")
				u.runs("server", "v0.3.0")
				if u.pid("agent") != agent {
					t.Error("the agent was restarted")
				}
				if _, held := live.Held(u.app.Home); held {
					t.Error("the agent is still held")
				}
			})
		}
	}
}

func TestUpdatePutsTheDatabaseBack(t *testing.T) {
	node := func(u *updated) error {
		s, err := store.OpenExisting(filepath.Join(u.data(), "stormo.db"), time.Now)
		if err != nil {
			return err
		}
		defer s.Close()
		return s.AddNode(context.Background(), "n1", "h1", false)
	}
	t.Run("nobody wrote", func(t *testing.T) {
		u := newUpdated(t, "darwin", "server")
		if err := node(u); err != nil {
			t.Fatal(err)
		}
		u.publish("v0.3.1", "migrates")
		u.want(model.ExitInfra, "update")
		contains(t, u.errs.String(), "with nothing lost", filepath.Join(u.data(), "stormo.db.failed"), "the coordinator works with it")
		u.installed("v0.3.0", "")
		u.runs("server", "v0.3.0")
		if err := node(u); !errors.Is(err, store.ErrExists) {
			t.Errorf("the node of before is not there: %v", err)
		}
		if v, err := store.Schema(filepath.Join(u.data(), "stormo.db.failed")); v != 99 {
			t.Errorf("set aside: version %d, %v", v, err)
		}
	})
	// The server let requests in: what they wrote must not be lost, so the new one stays.
	t.Run("somebody may have written", func(t *testing.T) {
		u := newUpdated(t, "darwin", "server")
		u.publish("v0.3.1", "migrates and serves")
		serverLimit = time.Second
		u.want(model.ExitInfra, "update")
		contains(t, u.errs.String(), "v0.3.1 may have already written in it", "So v0.3.1 stays", "Going back by hand")
		u.installed("v0.3.1", "v0.3.0")
		if v, err := store.Schema(filepath.Join(u.data(), "stormo.db")); v != 99 {
			t.Errorf("version %d, %v", v, err)
		}
		if _, err := os.Stat(filepath.Join(u.data(), "stormo.db.failed")); err == nil {
			t.Error("the database was touched")
		}
		if pid := u.pid("server"); pid == 0 || syscall.Kill(pid, 0) != nil {
			t.Error("the coordinator was left stopped")
		}
	})
}

func TestUpdateOfAnAgentThatIsNotAccepted(t *testing.T) {
	t.Run("alone it goes back", func(t *testing.T) {
		u := newUpdated(t, "darwin", "agent")
		u.publish("v0.3.1", "")
		write(t, filepath.Join(u.app.Home, "deaf.v0.3.1"), "", 0o600)
		agentLimit = time.Second
		u.want(model.ExitInfra, "update", "v0.3.1")
		contains(t, u.errs.String(), "the coordinator has not accepted it", "Local Network", "v0.3.1 was not kept: the program is v0.3.0 again, and the agent works with it")
		u.installed("v0.3.0", "")
		u.runs("agent", "v0.3.0")
	})
	t.Run("a good coordinator stays", func(t *testing.T) {
		u := newUpdated(t, "linux", "server", "agent")
		u.publish("v0.3.1", "")
		write(t, filepath.Join(u.app.Home, "deaf.v0.3.1"), "", 0o600)
		agentLimit = time.Second
		u.want(model.ExitInfra, "update")
		contains(t, u.errs.String(), "the coordinator runs v0.3.1 and keeps it; the agent does not work with v0.3.1")
		u.lacks("Local Network")
		u.installed("v0.3.1", "v0.3.0")
		u.runs("server", "v0.3.1")
		u.runs("agent", "v0.3.1")
	})
	t.Run("not asked for what was not there before", func(t *testing.T) {
		u := newUpdated(t, "linux", "agent")
		u.publish("v0.3.1", "")
		for _, v := range []string{"v0.3.0", "v0.3.1"} {
			write(t, filepath.Join(u.app.Home, "deaf."+v), "", 0o600)
		}
		if err := syscall.Kill(u.pid("agent"), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		u.want(model.ExitOK, "service", "restart", "agent")
		u.runs("agent", "v0.3.0")
		u.want(model.ExitOK, "update", "v0.3.1")
		contains(t, u.errs.String(), "the agent runs v0.3.1. Whether")
	})
}

// updating is the command in a process group of its own, as a terminal makes one.
func (u *updated) updating(args ...string) (*exec.Cmd, *syncBuffer) {
	u.t.Helper()
	cmd := u.command(append([]string{"update"}, args...)...)
	cmd.Env = append(cmd.Env, "STORMO_CLI_TEST_VERSION=v0.3.0", "SIGNERS="+u.signers)
	out := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		u.t.Fatal(err)
	}
	return cmd, out
}

// Killed after launchd has stopped the service and before it starts it: the next
// update knows that it is to run.
func TestUpdateKilledWithAServiceStopped(t *testing.T) {
	u := newUpdated(t, "darwin", "server", "agent")
	folder := u.publish("v0.3.1", "")
	write(t, filepath.Join(u.fake, "kill"), "", 0o600)
	cmd, out := u.updating("v0.3.1", "--from", folder)
	if err := cmd.Wait(); err == nil || cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("not killed: %v\n%s", err, out)
	}
	u.installed("v0.3.1", "v0.3.0")
	if u.pid("server") != 0 {
		t.Fatal("the coordinator was not stopped")
	}
	u.app.Version = "v0.3.1"
	u.want(model.ExitOK, "update", "v0.3.1")
	u.runs("server", "v0.3.1")
	u.runs("agent", "v0.3.1")

	// One that a person stopped stays so.
	if out, err := exec.Command("launchctl", "bootout", "gui/1/io.github.lorexoff.stormo.server").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	u.publish("v0.3.2", "")
	u.want(model.ExitOK, "update", "v0.3.2")
	contains(t, u.errs.String(), "the server service does not run, and stays so")
	if u.pid("server") != 0 {
		t.Error("started")
	}
}

// The same for the agent, which cannot say its jobs: it has none.
func TestUpdateKilledWithTheAgentStopped(t *testing.T) {
	u := newUpdated(t, "darwin", "agent")
	folder := u.publish("v0.3.1", "")
	write(t, filepath.Join(u.fake, "kill"), "", 0o600)
	cmd, out := u.updating("v0.3.1", "--from", folder)
	if err := cmd.Wait(); err == nil || cmd.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("not killed: %v\n%s", err, out)
	}
	if u.pid("agent") != 0 {
		t.Fatal("the agent was not stopped")
	}
	u.app.Version = "v0.3.1"
	u.want(model.ExitOK, "update", "v0.3.1")
	u.runs("agent", "v0.3.1")
}

// launchctl at times fails once: the agent must not stay stopped.
func TestUpdateTriesAStartAgain(t *testing.T) {
	u := newUpdated(t, "darwin", "agent")
	u.publish("v0.3.1", "")
	write(t, filepath.Join(u.fake, "refuse"), "", 0o600)
	u.want(model.ExitOK, "update", "v0.3.1")
	u.installed("v0.3.1", "v0.3.0")
	u.runs("agent", "v0.3.1")
}

// Ctrl-C reaches the whole group, the service tools too: a restart ends all the same.
func TestInterruptDoesNotStopARestart(t *testing.T) {
	u := newUpdated(t, "darwin", "server", "agent")
	folder := u.publish("v0.3.1", "")
	slow := filepath.Join(u.fake, "slow")
	write(t, slow, "", 0o600)
	cmd, out := u.updating("v0.3.1", "--from", folder)
	eventually(t, "restarting", func() bool { _, err := os.Stat(slow + ".now"); return err == nil })
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	contains(t, out.String(), "too late to stop", "the agent runs v0.3.1 and")
	if n := strings.Count(u.calls(), "launchctl bootstrap"); n != 2 {
		t.Errorf("%d starts of two services: one was interrupted\n%s", n, u.calls())
	}
	u.runs("server", "v0.3.1")
	u.runs("agent", "v0.3.1")
}

func TestUpdateChoosesTheVersion(t *testing.T) {
	coordinator := func(u *updated, version string) {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set(api.HeaderProtocol, "1")
			_ = json.NewEncoder(w).Encode(api.Status{Version: version})
		}))
		u.t.Cleanup(srv.Close)
		u.configure(srv.URL, "")
	}
	const choose = `to choose one: stormo update VERSION, the one that "stormo version" says on the computer of the coordinator`
	for name, c := range map[string]struct {
		client string // version of the coordinator it uses, "-" for none
		node   string // what the agent heard
		cutOff bool   // the coordinator does not accept it any more
		code   int
		says   string
		runs   string
	}{
		"client, newer coordinator":           {client: "v0.3.1", says: "v0.3.0 replaced", runs: "v0.3.1"},
		"client, same version":                {client: "v0.3.0", says: "nothing to do", runs: "v0.3.0"},
		"client, older coordinator":           {client: "v0.2.0", says: "newer than the coordinator, v0.2.0", runs: "v0.3.0"},
		"client, no version":                  {code: model.ExitInfra, says: choose, runs: "v0.3.0"},
		"client, not a release":               {client: "(devel)", code: model.ExitInfra, says: "runs (devel), which is not a release; " + choose, runs: "v0.3.0"},
		"node, the coordinator is not latest": {client: "-", node: "v0.3.1", says: "v0.3.0 replaced", runs: "v0.3.1"},
		"node, nothing heard":                 {client: "-", node: "-", code: model.ExitInfra, says: choose, runs: "v0.3.0"},
		"node, same version":                  {client: "-", node: "v0.3.0", says: "nothing to do", runs: "v0.3.0"},
		"node, same version, cut off":         {client: "-", node: "v0.3.0", cutOff: true, code: model.ExitInfra, says: "it has not accepted the agent since ", runs: "v0.3.0"},
		"node, newer version, cut off":        {client: "-", node: "v0.3.1", cutOff: true, says: "v0.3.0 replaced", runs: "v0.3.1"},
		"neither":                             {client: "-", says: "v0.3.0 replaced", runs: "v0.3.2"},
	} {
		t.Run(name, func(t *testing.T) {
			u := newUpdated(t, "linux")
			if err := os.Remove(u.app.agentConfigPath()); err != nil {
				t.Fatal(err)
			}
			u.publish("v0.3.1", "")
			u.publish("v0.3.2", "")
			if c.client != "-" {
				coordinator(u, c.client)
			}
			if c.node != "" {
				write(t, u.app.agentConfigPath(), "", 0o600)
				s := live.Agent{Process: live.Self("v0.3.0"), Coordinator: strings.Trim(c.node, "-"), Heartbeat: time.Now()}
				if c.cutOff {
					s.Heartbeat = s.Heartbeat.Add(-time.Hour)
				}
				if err := live.WriteAgent(u.app.Home, s); err != nil {
					t.Fatal(err)
				}
			}
			u.want(c.code, "update")
			contains(t, u.errs.String(), c.says)
			u.installed(c.runs, map[bool]string{true: "v0.3.0"}[c.runs != "v0.3.0"])
			if c.runs == "v0.3.1" && c.node != "" { // here the agent is no service
				contains(t, u.errs.String(), "started by hand: stop it and start it again to have v0.3.1")
			}
		})
	}
}

// A coordinator of another protocol refuses this program, and says where to go.
func TestUpdateToAnotherProtocol(t *testing.T) {
	u := newUpdated(t, "linux")
	u.publish("v0.4.0", "")
	u.publish("v0.5.0", "")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Stormo-Protocol", "2")
		w.Header().Set("Stormo-Version", "v0.4.0")
		w.WriteHeader(http.StatusUpgradeRequired)
		_, _ = w.Write([]byte(`{"error":"different protocol: request 1, coordinator 2","exit_code":4}`))
	}))
	defer srv.Close()
	u.configure(srv.URL, "")
	u.want(model.ExitOK, "update")
	u.installed("v0.4.0", "v0.3.0")
}

func TestUpdateInAJob(t *testing.T) {
	u := newUpdated(t, "linux", "agent")
	u.publish("v0.3.1", "")
	t.Setenv("STORMO_JOB", "true") // as package runner sets it
	u.want(model.ExitConfig, "update", "--now", "v0.3.1")
	contains(t, u.errs.String(), "run \"stormo update\" on that computer, not in a job")
	u.installed("v0.3.0", "")
	if u.calls() != "" {
		t.Errorf("a service was touched:\n%s", u.calls())
	}
	u.want(model.ExitOK, "update", "--check", "v0.3.1")
}

// In cron or after su, systemctl does not reach the services of the user.
func TestUpdateWithoutTheBus(t *testing.T) {
	u := newUpdated(t, "linux", "agent")
	u.publish("v0.3.1", "")
	write(t, filepath.Join(u.fake, "systemctl"), "#!/bin/sh\necho 'Failed to connect to bus: No medium found' >&2\nexit 1\n", 0o700)
	u.want(model.ExitInfra, "update", "v0.3.1")
	contains(t, u.errs.String(), "Failed to connect to bus", "Nothing was changed", "in a session of your own")
	u.installed("v0.3.0", "")
}

// The time is for the jobs: a slow download takes none of it.
func TestUpdateWithASlowDownload(t *testing.T) {
	u := newUpdated(t, "linux", "agent")
	u.publish("v0.3.1", "")
	u.answers = func() { time.Sleep(400 * time.Millisecond) }
	u.want(model.ExitOK, "update", "v0.3.1", "--wait-limit", "1s")
	u.runs("agent", "v0.3.1")
}

// What a release changed in a database that is not found could not be taken back.
func TestUpdateNeedsToKnowTheDatabase(t *testing.T) {
	u := newUpdated(t, "linux", "server")
	u.publish("v0.3.1", "migrates")
	unit := filepath.Join(os.Getenv("HOME"), ".config/systemd/user/stormo-server.service")
	before, pid := readFile(t, unit), u.pid("server")
	for _, c := range []struct{ old, changed string }{
		{`"--listen`, `--keep-history=200d "--listen`}, {`"--data=` + u.data(), `"--data=relative`}, {u.data(), u.data() + "2"}, {`"--listen`, `"--gone" "--listen`},
	} {
		write(t, unit, strings.Replace(before, c.old, c.changed, 1), 0o600)
		u.want(model.ExitConfig, "update")
		contains(t, u.errs.String(), "the database of the coordinator is not where "+unit+" says", "Nothing was changed", "stormo service install server")
		u.installed("v0.3.0", "")
	}
	if _, up := u.state("server"); !up || u.pid("server") != pid {
		t.Error("the coordinator was touched")
	}
}

func TestUpdateRefuses(t *testing.T) {
	u := newUpdated(t, "linux", "agent")
	folder := u.publish("v0.3.1", "")
	for _, args := range [][]string{{"a", "b"}, {"--now=x"}, {"--wait-limit", "x"}, {"--json"}, {"v0.3"}, {"--from", "/missing", "v0.3.1"}, {"v0.3.0-rc1"}} {
		u.want(model.ExitConfig, append([]string{"update"}, args...)...)
	}
	u.want(model.ExitInfra, "update", "v0.9.9")

	u.app.Version = "" // as after "go install"
	u.want(model.ExitConfig, "update", "v0.3.1")
	contains(t, u.errs.String(), "was not installed from a release", "docs/install.md")
	u.want(model.ExitOK, "update", "--check", "--from", folder, "v0.3.1")
	contains(t, u.errs.String(), "signed by the maintainer", "does not replace it")

	// scripts/sign.sh asks the new program about its own release.
	u.app.Version = "v0.3.1"
	u.want(model.ExitOK, "update", "--check", "--from", folder, "v0.3.1")
	contains(t, u.errs.String(), "signed by the maintainer", "nothing to replace", "the agent runs another version, v0.3.0")
	write(t, filepath.Join(folder, "SHA256SUMS"), "x\n", 0o600)
	u.want(model.ExitConfig, "update", "--check", "--from", folder, "v0.3.1")
	contains(t, u.errs.String(), "are not signed by a key this program knows")

	u.installed("v0.3.0", "")
	if strings.Contains(u.calls(), "restart") {
		t.Errorf("a service was touched:\n%s", u.calls())
	}
}

// Another update ended while this one asked GitHub: this program is not the one
// that would be kept.
func TestUpdateOfAProgramReplacedMeanwhile(t *testing.T) {
	u := newUpdated(t, "linux")
	u.publish("v0.3.2", "")
	u.answers = func() {
		u.answers = nil // once: Linux gives the number of a deleted file to the next one, and here no process keeps the first
		write(t, u.path+".new", program("v0.3.1", ""), 0o755)
		if err := os.Rename(u.path+".new", u.path); err != nil {
			t.Fatal(err)
		}
	}
	u.want(model.ExitInfra, "update", "v0.3.2")
	contains(t, u.errs.String(), "run it again")
	u.installed("v0.3.1", "")
}

func TestUpdateLeavesOtherServicesAlone(t *testing.T) {
	u := newUpdated(t, "linux", "server", "agent")
	u.publish("v0.3.1", "")
	other := filepath.Join(filepath.Dir(u.path), "other")
	if err := os.Link(u.path, other); err != nil {
		t.Fatal(err)
	}
	// Two names of one file are one program only until the update.
	write(t, other+"2", readFile(t, u.path), 0o755)
	unit := filepath.Join(os.Getenv("HOME"), ".config/systemd/user/stormo-agent.service")
	before := readFile(t, unit)
	write(t, unit, strings.Replace(before, u.path, other+"2", 1), 0o600)
	pid := u.pid("agent")
	u.want(model.ExitOK, "update")
	contains(t, u.errs.String(), "the agent service runs another program and is left alone: "+other+"2\n", "the coordinator runs v0.3.1")
	if u.pid("agent") != pid {
		t.Error("restarted")
	}
	write(t, unit, strings.ReplaceAll(before, u.app.Home, "/another/home"), 0o600)
	u.app.Version = "v0.3.1"
	u.want(model.ExitOK, "update", "v0.3.1")
	contains(t, u.errs.String(), "is of another Stormo home and is left alone: /another/home\n")
}

func TestUpdateAsRoot(t *testing.T) {
	u := newUpdated(t, "linux", "server", "agent")
	folder := u.publish("v0.3.1", "")
	dir := filepath.Dir(u.path)
	if os.Geteuid() != 0 {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(dir, 0o700)
		asked := u.asked
		u.want(model.ExitConfig, "update")
		contains(t, u.errs.String(), "you cannot write in ", "Run: sudo '"+u.path+"' update v0.3.1\n", "as yourself, to restart its services: stormo update v0.3.1\n")
		if u.asked != asked+2 {
			t.Error("the program was downloaded for nothing")
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	updateUser = func() int { return 0 }
	t.Setenv("SUDO_UID", "501")
	u.want(model.ExitConfig, "update")
	contains(t, u.errs.String(), "with sudo, name the version")
	u.want(model.ExitOK, "update", "v0.3.1", "--from", folder)
	contains(t, u.errs.String(), "v0.3.0 replaced", "\nnext: as the user of the services, if there are any, without sudo: stormo update v0.3.1 --from "+folder+"\n")
	if u.calls() != "" {
		t.Errorf("a service was touched:\n%s", u.calls())
	}
	u.installed("v0.3.1", "v0.3.0")

	// What it says then, in a folder that is still not writable.
	updateUser = func() int { return 501 }
	u.app.Version = "v0.3.1"
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	u.want(model.ExitOK, "update", "v0.3.1", "--from", folder)
	u.runs("server", "v0.3.1")
	u.runs("agent", "v0.3.1")
}

// The database of a coordinator that somebody else uses is not touched.
func TestDatabaseInUseIsNotPutBack(t *testing.T) {
	u := newUpdated(t, "linux", "server")
	u.publish("v0.3.1", "migrates")
	path := filepath.Join(u.data(), "stormo.db")
	up := &updater{App: u.app, to: "v0.3.1", database: path, schema: store.Known()}
	if aside, err := up.putDatabaseBack(); aside != "" || err != nil {
		t.Errorf("not migrated: %q, %v", aside, err)
	}
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	if _, err := up.putDatabaseBack(); !errors.Is(err, platform.ErrLocked) {
		t.Errorf("the server runs: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(u.app.Home, "run")); err != nil {
		t.Fatal(err)
	}
	if _, err := up.putDatabaseBack(); err == nil || !strings.Contains(err.Error(), "nobody knows") {
		t.Errorf("without a state: %v", err)
	}
}
