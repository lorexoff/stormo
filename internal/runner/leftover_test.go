package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/workspace"
)

// TestMain also serves as the program of a job, a server on a fixed port or a
// daemon that leaves its group, and as an agent that runs one job.
func TestMain(m *testing.M) {
	if addr := os.Getenv("STORMO_TEST_LISTEN"); addr != "" {
		listen(addr)
	}
	if os.Getenv("STORMO_TEST_DETACH") != "" {
		detach()
	}
	if os.Getenv("STORMO_TEST_LEAVE") != "" {
		leaveGroup()
	}
	if run := os.Getenv("STORMO_TEST_AGENT"); run != "" {
		agent(run)
	}
	os.Exit(m.Run())
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no %s", what)
		}
	}
}

func pidIn(t *testing.T, file string) int {
	t.Helper()
	var pid int
	waitFor(t, file, func() bool {
		b, _ := os.ReadFile(file)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return pid > 1 && strings.HasSuffix(string(b), "\n")
	})
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

// endless is a shell loop that writes to file for as long as it lives.
func endless(file string) string { return "while :; do echo x >>'" + file + "'; done" }

// hasEnded checks that the process, which runs endless, had ended when this was
// called: it writes nothing more. Its number says less. An orphan keeps it until
// init has collected it, a moment later on a busy machine.
func hasEnded(t *testing.T, pid int, file string) {
	t.Helper()
	size := func() int64 {
		info, err := os.Stat(file)
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	before := size()
	waitFor(t, "end of the process", func() bool { return !alive(pid) })
	if after := size(); after != before {
		t.Fatalf("the process was still running: it wrote %d bytes more", after-before)
	}
}

// A job that leaves a server on a port runs twice: the port is free again.
func TestServerLeftBehindDoesNotBlockTheNextJob(t *testing.T) {
	l := freePort(t)
	run := "STORMO_TEST_LISTEN=" + l + " '" + os.Args[0] + "' & until [ -e up ]; do sleep 0.02; done"
	ws, req, log := request(t, files{"a": "x"}, config.Job{Run: run, Timeout: 20 * time.Second})
	for n := range 2 {
		if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK {
			t.Fatalf("run %d: %+v\n%s", n, r, log)
		}
	}
	if n := strings.Count(log.String(), "listening\n"); n != 2 {
		t.Fatalf("%d servers\n%s", n, log)
	}
}

// A process left behind that ignores SIGTERM is killed, whatever the result of
// the command, also if it has closed the output.
func TestLeftoverThatIgnoresTermIsKilled(t *testing.T) {
	for run, want := range map[string]int{"exit 0": model.ExitOK, "exit 3": model.ExitJobFailed} {
		t.Run(run, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			pidFile, written := filepath.Join(dir, "pid"), filepath.Join(dir, "written")
			stubborn := `(trap "" TERM; sh -c 'echo $PPID' >` + pidFile + `; ` + endless(written) + `) >/dev/null 2>&1 & until [ -s ` + written + ` ]; do sleep 0.02; done; `
			ws, req, log := request(t, files{"a": "x"}, config.Job{Run: stubborn + run})
			start := time.Now()
			r := Run(context.Background(), ws, req)
			took := time.Since(start)
			if r.ExitCode != want {
				t.Fatalf("got %+v\n%s", r, log)
			}
			hasEnded(t, pidIn(t, pidFile), written)
			if took < 2*time.Second || took > 4*time.Second {
				t.Fatalf("took %s, SIGKILL comes after 2 s", took)
			}
		})
	}
}

// Cancel and timeout ask first, too.
func TestCancelLetsTheJobCleanUp(t *testing.T) {
	ws, req, log := request(t, files{"a": "x"}, config.Job{Run: `trap 'echo cleaned; exit 0' TERM; echo up >up; while :; do sleep 0.05; done`})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for _, err := os.Stat(filepath.Join(ws.Dir(), "up")); err != nil; _, err = os.Stat(filepath.Join(ws.Dir(), "up")) {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	if r := Run(ctx, ws, req); !r.Cancelled || !strings.Contains(log.String(), "cleaned\n") {
		t.Fatalf("got %+v\n%s", r, log)
	}
}

// The output that a command wrote just before its end is all there.
func TestOutputIsCompleteWithLeftovers(t *testing.T) {
	ws, req, log := request(t, files{"a": "x"}, config.Job{Run: "sleep 30 & seq 1 20000"})
	if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK || !strings.Contains(log.String(), "\n19999\n20000\n") {
		t.Fatalf("got %+v", r)
	}
}

// A daemon that left the group is not found. If it holds the output, the job
// ends all the same.
func TestDetachedDaemonDoesNotHoldTheJob(t *testing.T) {
	run := "STORMO_TEST_DETACH=1 '" + os.Args[0] + "' & until [ -e daemon ]; do sleep 0.02; done; echo last"
	ws, req, log := request(t, files{"a": "x"}, config.Job{Run: run, Timeout: 20 * time.Second})
	start := time.Now()
	r := Run(context.Background(), ws, req)
	if r.ExitCode != model.ExitOK || !strings.Contains(log.String(), "last\n") || time.Since(start) > 10*time.Second {
		t.Fatalf("after %s: %+v\n%s", time.Since(start), r, log)
	}
	if !alive(pidIn(t, filepath.Join(ws.Dir(), "daemon"))) {
		t.Fatal("the daemon has ended: this test proves nothing")
	}
}

// A command that has moved to another group is not in the one that is ended:
// it must not run past its timeout.
func TestTimeoutEndsACommandThatLeftItsGroup(t *testing.T) {
	ws, req, log := request(t, files{"a": "x"}, config.Job{Run: "exec env STORMO_TEST_LEAVE=1 '" + os.Args[0] + "'", Timeout: 2 * time.Second})
	start := time.Now()
	r := Run(context.Background(), ws, req)
	took := time.Since(start)
	pid := pidIn(t, filepath.Join(ws.Dir(), "left")) // written once it is out of the group
	if r.Cause != model.CauseTimeout || r.ExitCode != model.ExitInfra || took > 8*time.Second {
		t.Fatalf("after %s: %+v\n%s", took, r, log)
	}
	if alive(pid) {
		t.Fatal("still running")
	}
}

// What still handles the output when the command ends has the time to finish.
func TestHelperOfTheOutputCanFinish(t *testing.T) {
	ws, req, log := request(t, files{"a": "x"}, config.Job{Run: "bash -c 'exec > >(sleep 0.2; exec tee file); seq 1 2000'"})
	if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK {
		t.Fatalf("got %+v\n%s", r, log)
	}
	b, err := os.ReadFile(filepath.Join(ws.Dir(), "file"))
	if err != nil || !strings.HasSuffix(string(b), "\n1999\n2000\n") || !strings.Contains(log.String(), "\n2000\n") {
		t.Fatalf("%d bytes in the file, %v\n%s", len(b), err, log)
	}
}

func groupsOf(t *testing.T, ws *workspace.Workspace) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(filepath.Dir(ws.Dir()), "meta", "group-*"))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestNoRecordStaysAfterAJob(t *testing.T) {
	// The number of the group is known, and recorded, once the command runs: on a slow
	// machine it can look before that.
	const recorded = "n=0; until ls ../meta | grep group-; do n=$((n+1)); [ $n -lt 100 ] || exit 1; sleep 0.05; done; "
	ws, req, log := request(t, files{"a": "x"}, config.Job{Run: recorded + "sleep 30 &"})
	if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK || !strings.Contains(log.String(), "group-") {
		t.Fatalf("got %+v\n%s", r, log)
	}
	if left := groupsOf(t, ws); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// Whoever takes the lane after an agent was killed ends its processes.
func TestProcessesOfAKilledAgentEnd(t *testing.T) {
	for name, then := range map[string]string{
		"command alive": "wait",
		// It dies with the agent, which read its output.
		"command gone": "while :; do echo output; sleep 0.02; done",
	} {
		t.Run(name, func(t *testing.T) { killedAgent(t, then) })
	}
}

func killedAgent(t *testing.T, then string) {
	root, dir := t.TempDir(), t.TempDir()
	pidFile, written := filepath.Join(dir, "pid"), filepath.Join(dir, "written")
	script := filepath.Join(dir, "script")
	if err := os.WriteFile(script, []byte("echo $$ >"+pidFile+"\n"+endless(written)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0])
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "STORMO_TEST_AGENT=sh "+script+" & echo $$ >"+pidFile+".leader; "+then)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.Open(root, "p", 0)
	if err != nil {
		t.Fatal(err)
	}
	pid, leader := pidIn(t, pidFile), pidIn(t, pidFile+".leader")
	// The command can get this far before the agent has written who it is.
	waitFor(t, "record", func() bool {
		b, _ := os.ReadFile(filepath.Join(filepath.Dir(ws.Dir()), "meta", "group-"+strconv.Itoa(leader)))
		return len(b) > 0
	})
	waitFor(t, "output of the process", func() bool { info, err := os.Stat(written); return err == nil && info.Size() > 0 })
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if then != "wait" {
		waitFor(t, "end of the command", func() bool { return !alive(leader) })
	}
	if !alive(pid) {
		t.Fatal("the job did not survive its agent: this test proves nothing")
	}
	unlock, err := ws.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	hasEnded(t, pid, written)
	if left := groupsOf(t, ws); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// The same with a command that has left the group it was recorded with.
func TestCommandOfAKilledAgentThatLeftItsGroupEnds(t *testing.T) {
	root := t.TempDir()
	cmd := exec.Command(os.Args[0])
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "STORMO_TEST_AGENT=exec env STORMO_TEST_LEAVE=1 '"+os.Args[0]+"'")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.Open(root, "p", 0)
	if err != nil {
		t.Fatal(err)
	}
	pid := pidIn(t, filepath.Join(ws.Dir(), "left"))
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if !alive(pid) || syscall.Kill(-pid, 0) == nil || len(groupsOf(t, ws)) != 1 {
		t.Fatal("not a recorded command outside its group: this test proves nothing")
	}
	unlock, err := ws.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if alive(pid) {
		t.Fatal("the old process can still write in the workspace")
	}
	if left := groupsOf(t, ws); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// What ends with its command is told.
func TestEndedLeftoversAreTold(t *testing.T) {
	const told = "ended what the command left running"
	for name, c := range map[string]struct {
		setup, run string
		want       int
	}{
		"nothing left":  {"true", "true", 0},
		"after a setup": {"sleep 30 >/dev/null 2>&1 &", "true", 1},
		"after both":    {"sleep 30 &", "sleep 30 & true", 2},
		"a helper":      {"true", "(sleep 0.1) & true", 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ws, req, log := request(t, files{"x": ""}, config.Job{Setup: c.setup, Run: c.run})
			r := Run(context.Background(), ws, req)
			if r.ExitCode != model.ExitOK || strings.Count(log.String(), told) != c.want {
				t.Fatalf("%+v\n%s", r, log)
			}
		})
	}
}
