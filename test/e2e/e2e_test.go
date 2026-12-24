// Package e2e runs the built stormo binary: a coordinator, node agents and the
// command line, each with its own STORMO_HOME, on free ports of 127.0.0.1.
//
// What a job did is proved from outside: each counted run of a command appends
// its pid to a file of the test, and "stormo results --json" shows the attempts.
//
// STORMO_E2E_RACE=1 builds the binary with -race; a race found in any of its
// processes then fails the package and is printed.
package e2e

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/tlsid"

	_ "github.com/lorexoff/stormo/internal/cli" // go reuses an earlier pass unless what it built has changed
)

var (
	binary   string
	raceLogs string // of the processes of a -race binary; empty otherwise
)

func TestMain(m *testing.M) { os.Exit(run(m)) }

// The main package cannot be imported as internal/cli is, but go also sees the
// files that a test reads: without this it could answer with an earlier pass.
func TestMainIsWatched(t *testing.T) {
	if _, err := os.ReadFile("../../cmd/stormo/main.go"); err != nil {
		t.Fatal(err)
	}
}

func run(m *testing.M) int {
	dir, err := os.MkdirTemp("", "stormo-e2e-")
	if err != nil {
		fmt.Println(err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	binary = filepath.Join(dir, "stormo")
	args, cgo := []string{"build", "-trimpath", "-o", binary}, "CGO_ENABLED=0"
	if os.Getenv("STORMO_E2E_RACE") == "1" {
		args, cgo = append(args, "-race"), "CGO_ENABLED=1"
		raceLogs = filepath.Join(dir, "race")
		if err := os.Mkdir(raceLogs, 0o700); err != nil {
			fmt.Println(err)
			return 1
		}
		fmt.Println("e2e: the binary is built with -race")
	}
	build := exec.Command("go", append(args, "../../cmd/stormo")...)
	build.Env = append(os.Environ(), cgo)
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Printf("build: %v\n%s", err, out)
		return 1
	}
	code := m.Run()
	// Every test ends its own processes; one still here is a failure.
	for pid, p := range processes() {
		if strings.Contains(p.command, binary) {
			fmt.Printf("left running: %d %s\n", pid, p.command)
			_ = syscall.Kill(pid, syscall.SIGKILL)
			code = 1
		}
	}
	if raceLogs != "" {
		reports, err := filepath.Glob(filepath.Join(raceLogs, "*"))
		if err != nil || len(reports) > 0 {
			code = 1
		}
		for _, report := range reports {
			b, _ := os.ReadFile(report)
			fmt.Printf("race found, %s:\n%s", filepath.Base(report), b)
		}
		fmt.Printf("e2e: %d race reports\n", len(reports))
	}
	return code
}

type process struct {
	parent  int
	command string
}

func processes() map[int]process {
	out, err := exec.Command("ps", "-axww", "-o", "pid=,ppid=,command=").Output()
	if err != nil {
		panic(err) // without it nothing can be cleaned up
	}
	found := map[int]process{}
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		pid, _ := strconv.Atoi(f[0])
		parent, _ := strconv.Atoi(f[1])
		found[pid] = process{parent, strings.Join(f[2:], " ")}
	}
	return found
}

// buffer is the output of a process that is still writing.
type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// proc is a stormo process the test has started.
type proc struct {
	name           string
	cmd            *exec.Cmd
	stdout, stderr buffer
	done           chan struct{}
}

func (p *proc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *proc) code(t testing.TB, limit time.Duration) int {
	t.Helper()
	select {
	case <-p.done:
		return p.cmd.ProcessState.ExitCode()
	case <-time.After(limit):
		t.Fatalf("%s still running after %s\nstderr:\n%s", p.name, limit, p.stderr.String())
		return 0
	}
}

func (p *proc) signal(t testing.TB, s syscall.Signal) {
	t.Helper()
	if err := p.cmd.Process.Signal(s); err != nil {
		t.Fatalf("signal %s: %v", p.name, err)
	}
}

// waitFor looks at a condition until it holds or the deadline passes.
func waitFor(t testing.TB, limit time.Duration, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(limit); !ok(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("after %s still not true: %s", limit, what)
		}
	}
}

// cluster is one coordinator with its agents, a client and a project.
type cluster struct {
	t       testing.TB
	root    string   // holds the homes
	jobs    string   // E2E_DIR: what the job commands write and read
	project string   // a git repository
	env     []string // of every process, without STORMO_HOME
	address string   // host:port of the coordinator
	server  *proc
	agents  map[string]*proc

	mu      sync.Mutex
	started []*proc
}

const fakeDocker = "#!/bin/sh\nexit 1\n"

// The fake xcrun keeps the detection away from the simulators of this machine.
const fakeXcrun = "#!/bin/sh\nexit 1\n"

// fakePnpm stands for the test runner of a suite: it leaves the report of the
// package where asked and exits with RUNNER_EXIT.
const fakePnpm = `#!/bin/sh
[ "$1" = --version ] && { echo 1.0.0; exit 0; }
dir=$2
for a; do case $a in --outputFile.junit=*) out=${a#*=} ;; esac; done
cp "$dir/report.xml" "$out" || exit 2
exit "${RUNNER_EXIT:-0}"
`

type options struct {
	path string   // after the fake tools; default the system folders
	env  []string // added to every process
	// fakes are the tools replaced; default docker, xcrun and pnpm.
	fakes map[string]string
	// slow puts everybody but the coordinator at the other end of a line.
	slow *line
}

func newCluster(t testing.TB, o options, nodes ...string) *cluster {
	t.Helper()
	root := t.TempDir()
	c := &cluster{t: t, root: root, jobs: filepath.Join(root, "jobs"), project: filepath.Join(root, "project"),
		agents: map[string]*proc{}}
	// Registered after TempDir, so it runs before the folders are removed. It
	// reports to this test, also when c.t has been a subtest since.
	t.Cleanup(func() { c.cleanup(t) })
	bin, home, tmp := filepath.Join(root, "bin"), filepath.Join(root, "home"), filepath.Join(root, "tmp")
	for _, dir := range []string{c.jobs, bin, home, tmp} {
		c.must(os.MkdirAll(dir, 0o700))
	}
	if o.fakes == nil {
		o.fakes = map[string]string{"docker": fakeDocker, "xcrun": fakeXcrun, "pnpm": fakePnpm}
	}
	for name, script := range o.fakes {
		c.must(os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700))
	}
	if o.path == "" {
		o.path = "/usr/bin:/bin:/usr/sbin:/sbin"
	}
	c.env = append([]string{
		"PATH=" + bin + ":" + o.path, "HOME=" + home, "TMPDIR=" + tmp,
		"GIT_CONFIG_NOSYSTEM=1",
	}, o.env...)
	if raceLogs != "" {
		// A file for each process: stderr of a killed one may never be read.
		c.env = append(c.env, "GORACE=log_path="+filepath.Join(raceLogs, "race"))
	}

	c.must(os.CopyFS(c.project, os.DirFS("testdata/project")))
	config := filepath.Join(c.project, "stormo.yaml")
	c.must(os.WriteFile(config, []byte(strings.ReplaceAll(c.read(config), "@E2E_DIR@", c.jobs)), 0o600))
	c.git("init", "-q")
	c.git("add", ".")
	c.git("-c", "user.name=e2e", "-c", "user.email=e2e@example.invalid", "commit", "-qm", "example")

	if o.slow == nil {
		c.startServer("127.0.0.1:0")
	} else {
		c.startServer("127.0.0.1:0", "--url", o.slow.address)
		o.slow.leadTo(c.address)
	}
	connect := c.startWith(c.read(filepath.Join(c.home("server"), "server", "access")), "cli", c.project, "connect", "-")
	if code := connect.code(t, time.Minute); code != model.ExitOK {
		t.Fatalf("connect: exit %d\n%s", code, connect.stderr.String())
	}
	settings := filepath.Join(c.home("cli"), "config.yaml")
	c.must(os.WriteFile(settings, []byte(c.read(settings)+"fallback: never\n"), 0o600))
	for _, n := range nodes {
		c.joinAgent(n, n)
	}
	waitFor(t, time.Minute, "every node is online", func() bool {
		var st api.Status
		c.must(json.Unmarshal([]byte(c.ok("status", "--json")), &st))
		online := 0
		for _, n := range st.Nodes {
			if n.Online {
				online++
			}
		}
		return online == len(nodes)
	})
	return c
}

// agentArgs starts an agent that takes jobs however full and busy this machine
// is: the tests are not about the limits of a node.
func agentArgs(more ...string) []string {
	return append([]string{"agent", "--min-free-disk", "0", "--max-load", "1000", "--min-free-memory", "0"}, more...)
}

func (c *cluster) startAgent(node string) {
	c.t.Helper()
	c.agents[node] = c.start(node, c.project, agentArgs()...)
}

// joinAgent starts an agent in a new home, which joins as a node.
func (c *cluster) joinAgent(role, node string, enroll ...string) {
	c.t.Helper()
	access := filepath.Join(c.root, role+".access")
	c.ok(append([]string{"node", "enroll", node, "--out", access}, enroll...)...)
	c.agents[role] = c.startWith(c.read(access), role, c.project, agentArgs("--join", "-")...)
}

func (c *cluster) read(path string) string {
	c.t.Helper()
	b, err := os.ReadFile(path)
	c.must(err)
	return string(b)
}

func (c *cluster) must(err error) {
	c.t.Helper()
	if err != nil {
		c.t.Fatal(err)
	}
}

func (c *cluster) home(role string) string { return filepath.Join(c.root, "stormo-"+role) }

func (c *cluster) git(args ...string) {
	c.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = c.project, c.env
	if out, err := cmd.CombinedOutput(); err != nil {
		c.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// start runs stormo with the home of a role: "server", a node, or "cli".
func (c *cluster) start(role, dir string, args ...string) *proc {
	c.t.Helper()
	return c.startWith("", role, dir, args...)
}

func (c *cluster) startWith(stdin, role, dir string, args ...string) *proc {
	c.t.Helper()
	p := &proc{name: role + ": stormo " + strings.Join(args, " "), done: make(chan struct{})}
	p.cmd = exec.Command(binary, args...)
	p.cmd.Dir = dir
	p.cmd.Env = append(slices.Clone(c.env), "STORMO_HOME="+c.home(role))
	p.cmd.Stdin, p.cmd.Stdout, p.cmd.Stderr = strings.NewReader(stdin), &p.stdout, &p.stderr
	p.cmd.WaitDelay = 5 * time.Second
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.must(p.cmd.Start())
	go func() { _ = p.cmd.Wait(); close(p.done) }()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.started = append(c.started, p)
	return p
}

var listening = regexp.MustCompile(`listening on https://(\S+)`)

func (c *cluster) startServer(listen string, more ...string) {
	c.t.Helper()
	c.server = c.start("server", c.root, append([]string{"server", "--listen", listen}, more...)...)
	waitFor(c.t, 30*time.Second, "the coordinator listens", func() bool {
		if c.server.exited() {
			c.t.Fatalf("the coordinator ended:\n%s", c.server.stderr.String())
		}
		m := listening.FindStringSubmatch(c.server.stderr.String())
		if m != nil {
			c.address = m[1]
		}
		return m != nil
	})
}

// cli runs a client command to its end.
func (c *cluster) cli(args ...string) (code int, stdout, stderr string) {
	c.t.Helper()
	p := c.start("cli", c.project, args...)
	code = p.code(c.t, 2*time.Minute)
	return code, p.stdout.String(), p.stderr.String()
}

func (c *cluster) ok(args ...string) string {
	c.t.Helper()
	code, stdout, stderr := c.cli(args...)
	if code != model.ExitOK {
		c.t.Fatalf("stormo %v: exit %d\n%s%s", args, code, stdout, stderr)
	}
	return stdout
}

var queued = regexp.MustCompile(`job (\d+): \S+ queued`)

// submit starts "stormo run" and returns once the job has an id.
func (c *cluster) submit(job string, flags ...string) (*proc, string) {
	c.t.Helper()
	p := c.start("cli", c.project, append([]string{"run", job}, flags...)...)
	var id string
	waitFor(c.t, 30*time.Second, "job "+job+" is queued", func() bool {
		if m := queued.FindStringSubmatch(p.stderr.String()); m != nil {
			id = m[1]
		} else if p.exited() {
			c.t.Fatalf("run %s ended without a job:\n%s", job, p.stderr.String())
		}
		return id != ""
	})
	return p, id
}

// results is what "stormo results --json" says, and its exit code.
func (c *cluster) results(id string) (api.JobView, int) {
	c.t.Helper()
	code, stdout, stderr := c.cli("results", id, "--json")
	var v api.JobView
	if err := json.Unmarshal([]byte(stdout), &v); err != nil || v.Job.ID != id {
		c.t.Fatalf("results %s: exit %d, not a job: %v\n%s%s", id, code, err, stdout, stderr)
	}
	return v, code
}

// pids are those of the runs of a job command, one for each run.
func (c *cluster) pids(name string) []int {
	c.t.Helper()
	b, err := os.ReadFile(filepath.Join(c.jobs, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	c.must(err)
	var out []int
	for line := range strings.Lines(string(b)) {
		if !strings.HasSuffix(line, "\n") {
			break // still being written
		}
		first, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		pid, err := strconv.Atoi(first)
		c.must(err)
		out = append(out, pid)
	}
	return out
}

func (c *cluster) awaitRuns(name string, n int, limit time.Duration) []int {
	c.t.Helper()
	var pids []int
	waitFor(c.t, limit, fmt.Sprintf("%d runs of %s", n, name), func() bool {
		pids = c.pids(name)
		return len(pids) >= n
	})
	return pids
}

func (c *cluster) release() {
	c.t.Helper()
	c.must(os.WriteFile(filepath.Join(c.jobs, "release"), nil, 0o600))
}

// groupAlive reports whether anything of a job's process group is left.
func groupAlive(pid int) bool { return syscall.Kill(-pid, 0) == nil }

// cleanup ends every process of the test and what they started. Agents are asked
// first, so that they stop their jobs: a job still there afterwards is a failure.
func (c *cluster) cleanup(t testing.TB) {
	c.t = t
	c.mu.Lock()
	started := c.started
	c.mu.Unlock()
	all := processes()
	ours := map[int]bool{}
	for _, p := range started {
		if !p.exited() {
			ours[p.cmd.Process.Pid] = true
		}
	}
	for grown := true; grown; {
		grown = false
		for pid, p := range all {
			if !ours[pid] && ours[p.parent] {
				ours[pid], grown = true, true
			}
		}
	}
	// Agents before the coordinator: they deliver to it.
	for _, p := range slices.Backward(started) {
		if p.exited() {
			continue
		}
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.done:
		case <-time.After(20 * time.Second):
			t.Errorf("%s did not stop on SIGTERM", p.name)
			_ = p.cmd.Process.Kill()
			<-p.done
		}
	}
	now := processes()
	for pid := range ours {
		if p, alive := now[pid]; alive && p.command == all[pid].command {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	files, _ := os.ReadDir(c.jobs)
	for _, f := range files {
		if f.Name() == "release" {
			continue
		}
		for _, pid := range c.pids(f.Name()) {
			// The command tells it from a process that has taken the pid since.
			if groupAlive(pid) && strings.Contains(now[pid].command, "E2E_DIR") {
				t.Errorf("a process of job %s outlived its agent: group %d", f.Name(), pid)
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
	}
	if t.Failed() {
		for _, p := range started {
			t.Logf("--- %s\nstdout:\n%s\nstderr:\n%s", p.name, p.stdout.String(), p.stderr.String())
		}
	}
}

// What a run produces and how it fails, on one cluster.
func TestResults(t *testing.T) {
	t.Parallel()
	c := newCluster(t, options{}, "n1", "n2")

	t.Run("uncommitted files and artifact", func(t *testing.T) {
		c.t = t
		c.must(os.WriteFile(filepath.Join(c.project, "greeting.txt"), []byte("edited greeting\n"), 0o600))
		c.must(os.WriteFile(filepath.Join(c.project, "note.txt"), []byte("untracked note\n"), 0o600))
		p, id := c.submit("greet")
		if code := p.code(t, time.Minute); code != model.ExitOK {
			t.Fatalf("exit %d\n%s%s", code, p.stdout.String(), p.stderr.String())
		}
		got, err := os.ReadFile(filepath.Join(c.home("cli"), "runs", id, "artifacts", "out", "result.txt"))
		c.must(err)
		if string(got) != "edited greeting\nuntracked note\n" {
			t.Fatalf("artifact %q", got)
		}
	})

	t.Run("failed test", func(t *testing.T) {
		c.t = t
		code, stdout, stderr := c.cli("run", "fail")
		if code != model.ExitJobFailed || !strings.Contains(stdout, "failed in run") {
			t.Fatalf("exit %d\n%s%s", code, stdout, stderr)
		}
		if n := len(c.pids("fail")); n != 1 {
			t.Fatalf("%d runs, want 1", n)
		}
	})

	// A report without failures does not make up for a runner that failed.
	t.Run("runner exits 1 with a clean report", func(t *testing.T) {
		c.t = t
		if code, stdout, stderr := c.cli("run", "suite-clean"); code != model.ExitOK ||
			!strings.Contains(stdout, "1 test executed, 0 failed") {
			t.Fatalf("control: exit %d\n%s%s", code, stdout, stderr)
		}
		code, stdout, stderr := c.cli("run", "suite-runner-fails")
		if code != model.ExitJobFailed || !strings.Contains(stdout, "1 test executed, 0 failed") ||
			!strings.Contains(stdout, "exited with code 1 but its report has no failures") {
			t.Fatalf("exit %d\n%s%s", code, stdout, stderr)
		}
	})

	t.Run("retry never", func(t *testing.T) {
		c.t = t
		p, id := c.submit("crash-never")
		if code := p.code(t, time.Minute); code != model.ExitInfra {
			t.Fatalf("exit %d\n%s%s", code, p.stdout.String(), p.stderr.String())
		}
		v, code := c.results(id)
		if code != model.ExitInfra || v.Job.State != model.JobInfraFailed || len(v.Attempts) != 1 ||
			len(c.pids("crash-never")) != 1 {
			t.Fatalf("exit %d, %d runs: %+v", code, len(c.pids("crash-never")), v)
		}
	})

	// The same fault without "retry: never" is tried again, so the one run above
	// is the rule at work. The third attempt waits 30 s for a node.
	t.Run("retry after an infrastructure failure", func(t *testing.T) {
		c.t = t
		p, id := c.submit("crash")
		if code := p.code(t, 90*time.Second); code != model.ExitInfra {
			t.Fatalf("exit %d\n%s%s", code, p.stdout.String(), p.stderr.String())
		}
		v, _ := c.results(id)
		if len(v.Attempts) != model.MaxAttempts || len(c.pids("crash")) != model.MaxAttempts {
			t.Fatalf("%d runs, want %d: %+v", len(c.pids("crash")), model.MaxAttempts, v)
		}
	})
}

// Each part ends only once the other has started, and a node takes one heavy job at a
// time: a success shows that both nodes had one, on the same code.
func TestSeveralJobsOnTwoNodes(t *testing.T) {
	t.Parallel()
	c := newCluster(t, options{}, "n1", "n2")
	config := filepath.Join(c.project, "stormo.yaml")
	part := func(mine, other string) string {
		return fmt.Sprintf(`
  %s:
    env: {E2E_DIR: "%s"}
    run: |
      echo $$ >> "$E2E_DIR/%[1]s"
      i=0
      while [ ! -f "$E2E_DIR/%[3]s" ]; do
        [ -d "$E2E_DIR" ] && [ "$i" -lt 600 ] || exit 9
        i=$((i + 1))
        sleep 0.1
      done
`, mine, c.jobs, other)
	}
	c.must(os.WriteFile(config, []byte(c.read(config)+part("part1", "part2")+part("part2", "part1")), 0o600))
	code, stdout, stderr := c.cli("run", "part1", "part2", "--json")
	var l api.JobList
	if err := json.Unmarshal([]byte(stdout), &l); err != nil || code != model.ExitOK || len(l.Jobs) != 2 {
		t.Fatalf("exit %d, %v\n%s%s", code, err, stdout, stderr)
	}
	one, two := l.Jobs[0].Job, l.Jobs[1].Job
	if one.NodeID == two.NodeID || one.SnapshotID != two.SnapshotID || l.ExitCode != model.ExitOK {
		t.Errorf("on %s and %s, code %s and %s", one.NodeID, two.NodeID, one.SnapshotID, two.SnapshotID)
	}
	if a, b := len(c.pids("part1")), len(c.pids("part2")); a != 1 || b != 1 {
		t.Errorf("%d and %d runs", a, b)
	}
	if out := c.ok("wait", one.ID, two.ID); !strings.Contains(out, "2 jobs on the same code "+one.SnapshotID[:12]+": 2 succeeded\n") {
		t.Error(out)
	}
	if code, stdout, stderr := c.cli("run", "part1", "fail"); code != model.ExitJobFailed || !strings.Contains(stdout, ": 1 succeeded, 1 failed\n") {
		t.Errorf("exit %d\n%s%s", code, stdout, stderr)
	}
}

func TestCancel(t *testing.T) {
	t.Parallel()
	c := newCluster(t, options{}, "n1", "n2")
	p, id := c.submit("hold", "--follow")
	pid := c.awaitRuns("hold", 1, 30*time.Second)[0]
	// Once the coordinator has all of the log, the node has nothing left to send
	// that could be refused: only its heartbeat can tell it of the cancel.
	waitFor(t, 30*time.Second, "the log has arrived", func() bool {
		return strings.Contains(p.stdout.String(), "[stormo] running")
	})
	c.ok("cancel", id)
	if code := p.code(t, time.Minute); code != model.ExitJobFailed || !strings.Contains(p.stdout.String(), "cancelled") {
		t.Fatalf("exit %d\n%s%s", code, p.stdout.String(), p.stderr.String())
	}
	// The agent learns of it at its next heartbeat.
	waitFor(t, model.HeartbeatEvery+15*time.Second, "the job process is gone", func() bool { return !groupAlive(pid) })
	v, code := c.results(id)
	if code != model.ExitJobFailed || v.Job.State != model.JobCancelled || len(v.Attempts) != 1 || len(c.pids("hold")) != 1 {
		t.Fatalf("exit %d, %d runs: %+v", code, len(c.pids("hold")), v)
	}
}

func TestInterruptedCommand(t *testing.T) {
	t.Parallel()
	c := newCluster(t, options{}, "n1", "n2")
	p, id := c.submit("hold")
	c.awaitRuns("hold", 1, 30*time.Second)
	p.signal(t, syscall.SIGINT)
	if code := p.code(t, 15*time.Second); code != model.ExitRunning || !strings.Contains(p.stderr.String(), "stormo wait "+id) {
		t.Fatalf("exit %d\n%s", code, p.stderr.String())
	}
	if v, code := c.results(id); code != model.ExitRunning || v.Job.State != model.JobRunning {
		t.Fatalf("exit %d: %+v", code, v)
	}
	c.release()
	waitFor(t, 30*time.Second, "results finds the job succeeded", func() bool {
		v, code := c.results(id)
		return code == model.ExitOK && v.Job.State == model.JobSucceeded
	})
	if v, _ := c.results(id); len(v.Attempts) != 1 || len(c.pids("hold")) != 1 {
		t.Fatalf("%d runs: %+v", len(c.pids("hold")), v)
	}
}

// The lease of a killed agent expires after 45 s; the other one does the job.
func TestAgentKilled(t *testing.T) {
	t.Parallel()
	c := newCluster(t, options{}, "n1", "n2")
	p, id := c.submit("hold")
	first := c.awaitRuns("hold", 1, 30*time.Second)[0]
	v, _ := c.results(id)
	if len(v.Attempts) != 1 {
		t.Fatalf("attempts: %+v", v.Attempts)
	}
	killed := c.agents[v.Attempts[0].NodeID]
	killed.signal(t, syscall.SIGKILL)
	killed.code(t, 10*time.Second)
	// Its job may survive it. Nothing here depends on that.
	_ = syscall.Kill(-first, syscall.SIGKILL)
	waitFor(t, 10*time.Second, "the first run is gone", func() bool { return !groupAlive(first) })

	c.awaitRuns("hold", 2, model.LeasePeriod+45*time.Second)
	c.release()
	if code := p.code(t, time.Minute); code != model.ExitOK {
		t.Fatalf("exit %d\n%s%s", code, p.stdout.String(), p.stderr.String())
	}
	v, code := c.results(id)
	if code != model.ExitOK || v.Job.State != model.JobSucceeded || len(c.pids("hold")) != 2 || len(v.Attempts) != 2 {
		t.Fatalf("exit %d, %d runs: %+v", code, len(c.pids("hold")), v)
	}
	lost, done := v.Attempts[0], v.Attempts[1]
	// One single outcome: only the second attempt ended the job.
	if lost.State != model.AttemptSuperseded || lost.Cause != model.CauseNodeLost ||
		done.State != model.AttemptDone || done.Cause != model.CauseNone || done.NodeID == lost.NodeID {
		t.Fatalf("attempts: %+v", v.Attempts)
	}
}

// A coordinator killed and started again mid job must not run it a second time,
// also after the lease it had given out would have expired.
func TestCoordinatorRestarted(t *testing.T) {
	t.Parallel()
	c := newCluster(t, options{}, "n1", "n2")
	p, id := c.submit("hold")
	c.awaitRuns("hold", 1, 30*time.Second)
	v, _ := c.results(id)
	if len(v.Attempts) != 1 {
		t.Fatalf("attempts: %+v", v.Attempts)
	}
	before := v.Attempts[0]

	c.server.signal(t, syscall.SIGKILL)
	c.server.code(t, 10*time.Second)
	waitFor(t, 30*time.Second, "the waiting command sees the coordinator gone", func() bool {
		return strings.Contains(p.stderr.String(), "does not answer")
	})
	c.startServer(c.address)
	restarted := time.Now()

	// Past the expiry known before the kill, with a sweep after it, and with a
	// heartbeat that the new coordinator has taken.
	waitFor(t, model.LeasePeriod+45*time.Second, "the lease outlives its first expiry", func() bool {
		v, _ = c.results(id)
		if len(c.pids("hold")) != 1 || len(v.Attempts) != 1 || v.Job.State != model.JobRunning {
			t.Fatalf("%d runs: %+v", len(c.pids("hold")), v)
		}
		return time.Now().After(before.Expires.Add(10*time.Second)) &&
			v.Attempts[0].Expires.Add(-model.LeasePeriod).After(restarted)
	})
	c.release()
	if code := p.code(t, time.Minute); code != model.ExitOK {
		t.Fatalf("exit %d\n%s%s", code, p.stdout.String(), p.stderr.String())
	}
	v, code := c.results(id)
	if code != model.ExitOK || len(v.Attempts) != 1 || v.Attempts[0].NodeID != before.NodeID || len(c.pids("hold")) != 1 {
		t.Fatalf("exit %d, %d runs: %+v", code, len(c.pids("hold")), v)
	}
}

// The job ends while its coordinator is down for longer than a lease: the node
// keeps the result, and the restarted coordinator takes it, once.
func TestJobEndsWhileCoordinatorDown(t *testing.T) {
	t.Parallel()
	c := newCluster(t, options{}, "n1", "n2")
	p, id := c.submit("hold")
	pid := c.awaitRuns("hold", 1, 30*time.Second)[0]
	v, _ := c.results(id)
	if len(v.Attempts) != 1 {
		t.Fatalf("attempts: %+v", v.Attempts)
	}
	node := v.Attempts[0].NodeID

	c.server.signal(t, syscall.SIGKILL)
	c.server.code(t, 10*time.Second)
	down := time.Now()
	c.release()
	waitFor(t, 30*time.Second, "the job has ended", func() bool { return !groupAlive(pid) })
	waitFor(t, model.LeasePeriod+15*time.Second, "a lease period has passed without coordinator", func() bool {
		return time.Since(down) > model.LeasePeriod+5*time.Second
	})
	c.startServer(c.address)

	// The node tries again after growing waits, a minute at most.
	if code := p.code(t, 90*time.Second); code != model.ExitOK {
		t.Fatalf("exit %d\n%s%s", code, p.stdout.String(), p.stderr.String())
	}
	c.ok("wait", id)
	v, code := c.results(id)
	if code != model.ExitOK || v.Job.State != model.JobSucceeded || len(c.pids("hold")) != 1 || len(v.Attempts) != 1 ||
		v.Attempts[0].State != model.AttemptDone || v.Attempts[0].Cause != model.CauseNone || v.Attempts[0].NodeID != node {
		t.Fatalf("exit %d, %d runs: %+v", code, len(c.pids("hold")), v)
	}
	// One run could also be luck: the node's heartbeat may beat another node's
	// request for work. The job must never have left its node, which the
	// coordinator would have noted as a failure there.
	if len(v.Job.Failed) != 0 {
		t.Fatalf("the node was taken for lost: %+v", v.Job)
	}
}

// The only agent is killed and started again: it reports the attempt it lost,
// and runs the job once more.
func TestOnlyAgentKilledAndRestarted(t *testing.T) {
	t.Parallel()
	c := newCluster(t, options{}, "n1")
	p, id := c.submit("hold")
	first := c.awaitRuns("hold", 1, 30*time.Second)[0]
	c.agents["n1"].signal(t, syscall.SIGKILL)
	c.agents["n1"].code(t, 10*time.Second)
	// Its job may survive it. Nothing here depends on that.
	_ = syscall.Kill(-first, syscall.SIGKILL)
	waitFor(t, 10*time.Second, "the first run is gone", func() bool { return !groupAlive(first) })
	c.startAgent("n1")

	// A node gets a job that failed on it again after 30 s.
	c.awaitRuns("hold", 2, model.FailedNodeDelay+20*time.Second)
	c.release()
	if code := p.code(t, time.Minute); code != model.ExitOK {
		t.Fatalf("exit %d\n%s%s", code, p.stdout.String(), p.stderr.String())
	}
	c.stoppedThenDone(id, "n1", "n1")
}

// An agent that is asked to stop says so: the job does not wait for its lease.
func TestAgentStopped(t *testing.T) {
	t.Parallel()
	c := newCluster(t, options{}, "n1", "n2")
	p, id := c.submit("hold")
	first := c.awaitRuns("hold", 1, 30*time.Second)[0]
	v, _ := c.results(id)
	if len(v.Attempts) != 1 {
		t.Fatalf("attempts: %+v", v.Attempts)
	}
	node, other := v.Attempts[0].NodeID, "n1"
	if node == "n1" {
		other = "n2"
	}
	c.agents[node].signal(t, syscall.SIGTERM)
	if code := c.agents[node].code(t, 20*time.Second); code != model.ExitOK {
		t.Fatalf("agent exit %d\n%s", code, c.agents[node].stderr.String())
	}
	if groupAlive(first) {
		t.Fatalf("the job of the stopped agent still runs: group %d", first)
	}
	c.awaitRuns("hold", 2, model.LeasePeriod/2)
	c.release()
	if code := p.code(t, time.Minute); code != model.ExitOK {
		t.Fatalf("exit %d\n%s%s", code, p.stdout.String(), p.stderr.String())
	}
	v = c.stoppedThenDone(id, node, other)
	if wait := v.Attempts[1].Started.Sub(v.Attempts[0].Ended); wait > model.LeasePeriod/2 {
		t.Fatalf("requeued after %s: %+v", wait, v.Attempts)
	}
}

// stoppedThenDone checks a succeeded job of two runs: one attempt ended by a
// stopped agent, then the one whose result counts.
func (c *cluster) stoppedThenDone(id, stoppedNode, doneNode string) api.JobView {
	c.t.Helper()
	v, code := c.results(id)
	if code != model.ExitOK || v.Job.State != model.JobSucceeded || len(c.pids("hold")) != 2 || len(v.Attempts) != 2 {
		c.t.Fatalf("exit %d, %d runs: %+v", code, len(c.pids("hold")), v)
	}
	lost, done := v.Attempts[0], v.Attempts[1]
	if lost.State != model.AttemptDone || lost.Cause != model.CauseAgentStopped || lost.NodeID != stoppedNode ||
		done.State != model.AttemptDone || done.Cause != model.CauseNone || done.NodeID != doneNode {
		c.t.Fatalf("attempts: %+v", v.Attempts)
	}
	return v
}

// Another coordinator answers at the known address, with a key of its own: here
// it is this test, which sees every request. The node has a running job, then a
// result to deliver, and gives it nothing; nor does a client. Both go on once
// the known coordinator is back.
func TestCoordinatorReplacedByAnother(t *testing.T) {
	t.Parallel()
	c := newCluster(t, options{}, "n1")
	p, id := c.submit("hold")
	pid := c.awaitRuns("hold", 1, 30*time.Second)[0]
	c.server.signal(t, syscall.SIGKILL)
	c.server.code(t, 10*time.Second)

	cert, err := tlsid.LoadOrCreate(t.TempDir())
	c.must(err)
	listener, err := net.Listen("tcp", c.address)
	c.must(err)
	var requests atomic.Int32
	var refused buffer // a line for each connection that failed
	other := &http.Server{ErrorLog: log.New(&refused, "", 0), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "seen", http.StatusTeapot)
	})}
	go func() { _ = other.Serve(tls.NewListener(listener, tlsid.ServerConfig(cert))) }()
	t.Cleanup(func() { _ = other.Close() })

	const changed = "the certificate is not the one of the known coordinator"
	if code := p.code(t, time.Minute); code != model.ExitConfig || !strings.Contains(p.stderr.String(), changed) {
		t.Fatalf("the waiting command: exit %d\n%s", code, p.stderr.String())
	}
	if code, _, stderr := c.cli("status"); code != model.ExitConfig || !strings.Contains(stderr, changed) {
		t.Fatalf("status: exit %d\n%s", code, stderr)
	}
	c.release()
	waitFor(t, 30*time.Second, "the job has ended", func() bool { return !groupAlive(pid) })
	// Only the node is left to connect: with heartbeats, and to deliver.
	count := func() int { return strings.Count(refused.String(), "remote error: tls: bad certificate") }
	ended := count()
	waitFor(t, 2*time.Minute, "the node has tried three more times", func() bool { return count() >= ended+3 })
	if c.agents["n1"].exited() || !strings.Contains(c.agents["n1"].stderr.String(), changed) {
		t.Fatalf("the agent:\n%s", c.agents["n1"].stderr.String())
	}
	if n := requests.Load(); n != 0 || strings.Contains(refused.String(), "sent an HTTP request") {
		t.Fatalf("%d requests reached the other coordinator; failed connections:\n%s", n, refused.String())
	}
	// It would have seen them: one that is given its fingerprint gets through.
	access := tlsid.Access{Host: c.address, Fingerprint: tlsid.Fingerprint(cert.Leaf), Secret: "secret"}
	c.startWith(access.String(), "cli-2", c.project, "connect", "-").code(t, time.Minute)
	if requests.Load() == 0 {
		t.Fatal("the other coordinator sees no requests at all")
	}

	c.must(other.Close())
	c.startServer(c.address)
	waitFor(t, 90*time.Second, "the node has delivered", func() bool {
		_, code := c.results(id)
		return code != model.ExitRunning
	})
	v, code := c.results(id)
	if code != model.ExitOK || v.Job.State != model.JobSucceeded || len(c.pids("hold")) != 1 || len(v.Attempts) != 1 {
		t.Fatalf("exit %d, %d runs: %+v", code, len(c.pids("hold")), v)
	}
}

// A new machine takes the place of a node whose agent still runs a job. The old
// agent hears no more than that its token is refused.
func TestNodeReplacedDuringAJob(t *testing.T) {
	t.Parallel()
	c := newCluster(t, options{}, "n1")
	old := c.agents["n1"]
	p, id := c.submit("hold")
	first := c.awaitRuns("hold", 1, 30*time.Second)[0]
	c.joinAgent("n1-new", "n1", "--replace")

	// Refused from its next heartbeat on, it gives up after a lease.
	waitFor(t, model.HeartbeatEvery+model.LeasePeriod+15*time.Second, "the old agent has stopped its job",
		func() bool { return !groupAlive(first) })
	if old.exited() || !strings.Contains(old.stderr.String(), "refuses this node's token") {
		t.Fatalf("the old agent:\n%s", old.stderr.String())
	}
	// For the coordinator it is the same node: it waits before it tries there again.
	second := c.awaitRuns("hold", 2, model.LeasePeriod+model.FailedNodeDelay+20*time.Second)[1]
	if parent := processes()[second].parent; parent != c.agents["n1-new"].cmd.Process.Pid {
		t.Fatalf("the second run belongs to process %d, not to the new agent", parent)
	}
	c.release()
	if code := p.code(t, time.Minute); code != model.ExitOK {
		t.Fatalf("exit %d\n%s%s", code, p.stdout.String(), p.stderr.String())
	}
	v, code := c.results(id)
	if code != model.ExitOK || v.Job.State != model.JobSucceeded || len(c.pids("hold")) != 2 || len(v.Attempts) != 2 {
		t.Fatalf("exit %d, %d runs: %+v", code, len(c.pids("hold")), v)
	}
	lost, done := v.Attempts[0], v.Attempts[1]
	if lost.State != model.AttemptSuperseded || lost.Cause != model.CauseNodeLost ||
		done.State != model.AttemptDone || done.Cause != model.CauseNone {
		t.Fatalf("attempts: %+v", v.Attempts)
	}
}
