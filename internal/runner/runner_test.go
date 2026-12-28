package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/report"
	"github.com/lorexoff/stormo/internal/sched"
	"github.com/lorexoff/stormo/internal/snapshot"
	"github.com/lorexoff/stormo/internal/workspace"
)

type files map[string]string

func (f files) manifest() (snapshot.Manifest, workspace.Fetch) {
	blobs := map[string]string{}
	var m snapshot.Manifest
	for path, content := range f {
		h := sha256.Sum256([]byte(content))
		sha := hex.EncodeToString(h[:])
		blobs[sha] = content
		m.Entries = append(m.Entries, snapshot.Entry{Path: path, Mode: 0o755, Size: int64(len(content)), SHA256: sha})
	}
	return m, func(shas []string, save func(string, io.Reader) error) error {
		for _, sha := range shas {
			if err := save(sha, strings.NewReader(blobs[sha])); err != nil {
				return err
			}
		}
		return nil
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func request(t *testing.T, f files, job config.Job) (*workspace.Workspace, Request, *lockedBuffer) {
	t.Helper()
	ws, err := workspace.Open(t.TempDir(), "p", 0)
	if err != nil {
		t.Fatal(err)
	}
	m, fetch := f.manifest()
	log := &lockedBuffer{}
	if job.Weight == "" {
		job.Weight = config.WeightHeavy
	}
	return ws, Request{JobID: "1", Job: job, Manifest: m, Fetch: fetch, Log: log}, log
}

func fakePnpm(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pnpm"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

const reportScript = `for a in "$@"; do case "$a" in --outputFile.junit=*) cat > "${a#*=}" <<'X'
<testsuites><testsuite><testcase classname="a.test.ts" name="ok"></testcase></testsuite></testsuites>
X
;; esac; done
exit 0
`

func TestRunStagesInOrder(t *testing.T) {
	f := files{"stormo.yaml": "project: p\n"}
	ws, req, log := request(t, f, config.Job{Run: "echo run", Setup: "echo job-setup"})
	req.Setup = "echo project-setup"
	r := Run(context.Background(), ws, req)
	if r.ExitCode != model.ExitOK || r.Stage != StageDone {
		t.Fatalf("got %+v\n%s", r, log)
	}
	out := log.String()
	a, b, c := strings.Index(out, "project-setup\n"), strings.Index(out, "job-setup\n"), strings.Index(out, "\nrun\n")
	if a < 0 || b < a || c < b {
		t.Fatalf("wrong order:\n%s", out)
	}
}

func TestRunUsesCwdAndEnv(t *testing.T) {
	f := files{"sub/x.txt": "x"}
	job := config.Job{Run: `test -f x.txt && echo "$GREETING $CI"`, Cwd: "sub", Env: map[string]string{"GREETING": "hello"}}
	ws, req, log := request(t, f, job)
	if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK {
		t.Fatalf("got %+v\n%s", r, log)
	}
	if !strings.Contains(log.String(), "hello true") {
		t.Fatal(log.String())
	}
}

func TestProjectSetupSkippedWhenLockfileSame(t *testing.T) {
	f := files{"pnpm-lock.yaml": "v1"}
	ws, req, log := request(t, f, config.Job{Run: "true"})
	req.Setup = "echo installing"
	Run(context.Background(), ws, req)
	Run(context.Background(), ws, req)
	if n := strings.Count(log.String(), "installing\n"); n != 1 {
		t.Fatalf("setup ran %d times:\n%s", n, log)
	}
}

func TestFreshResetsWorkspace(t *testing.T) {
	f := files{"a.txt": "x"}
	ws, req, _ := request(t, f, config.Job{Run: "mkdir -p node_modules && touch node_modules/stale", CacheDirs: []string{"node_modules"}})
	Run(context.Background(), ws, req)
	req.Fresh = true
	req.Job.Run = "test ! -e node_modules/stale"
	if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK {
		t.Fatalf("got %+v", r)
	}
}

func TestSyncFailureIsInfra(t *testing.T) {
	ws, req, _ := request(t, files{"a.txt": "x"}, config.Job{Run: "true"})
	req.Fetch = func([]string, func(string, io.Reader) error) error { return errors.New("coordinator gone") }
	r := Run(context.Background(), ws, req)
	if r.Cause != model.CauseSync || r.ExitCode != model.ExitInfra || r.Stage != StageSync {
		t.Fatalf("got %+v", r)
	}
}

// Repeating the job on this disk would not help, and passing would be worse.
func TestNamesThatDifferByCaseAreRefused(t *testing.T) {
	ws, req, _ := request(t, files{"a.txt": "x", "A.txt": "y"}, config.Job{Run: `test "$(cat a.txt A.txt)" = xy`})
	want := Result{ExitCode: model.ExitOK}
	if _, err := os.Stat(filepath.Join(filepath.Dir(ws.Dir()), "SRC")); err == nil { // the disk ignores case
		want = Result{ExitCode: model.ExitConfig, Cause: model.CauseConfig, Stage: StageSync}
	}
	r := Run(context.Background(), ws, req)
	if r.ExitCode != want.ExitCode || r.Cause != want.Cause || want.Stage != "" && (r.Stage != want.Stage || !strings.Contains(r.Reason, "for the same name")) {
		t.Fatalf("got %+v", r)
	}
}

func TestAccentsTheDiskFoldsAreRefused(t *testing.T) {
	ws, req, _ := request(t, files{"caf\u00e9": "x", "cafe\u0301": "y"}, config.Job{Run: `test "$(cat caf*)" = yx`})
	probe := t.TempDir()
	if err := os.WriteFile(filepath.Join(probe, "\u00e9"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := os.Lstat(filepath.Join(probe, "e\u0301"))
	r := Run(context.Background(), ws, req)
	if same := err == nil; same && (r.Cause != model.CauseConfig || r.ExitCode != model.ExitConfig || !strings.Contains(r.Reason, "for the same name")) ||
		!same && r.ExitCode != model.ExitOK {
		t.Fatalf("one name for the disk: %v; got %+v", err == nil, r)
	}
}

func TestTestFailureNotInfra(t *testing.T) {
	ws, req, _ := request(t, files{"a": "x"}, config.Job{Run: "exit 1"})
	r := Run(context.Background(), ws, req)
	if r.Cause != model.CauseCommand || r.ExitCode != model.ExitJobFailed || r.Stage != StageRun {
		t.Fatalf("got %+v", r)
	}
}

func TestKilledByOOMIsInfra(t *testing.T) {
	ws, req, _ := request(t, files{"a": "x"}, config.Job{Run: "kill -9 $$"})
	r := Run(context.Background(), ws, req)
	if r.Cause != model.CauseMemory || r.ExitCode != model.ExitInfra || !strings.Contains(r.Reason, "memory") {
		t.Fatalf("got %+v", r)
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		stage  string
		exit   int
		signal string
		disk   bool
		cause  model.Cause
	}{
		{StageRun, 1, "", false, model.CauseCommand},
		{StageRun, 137, "", false, model.CauseMemory},
		{StageRun, -1, "killed", false, model.CauseMemory},
		{StageRun, 1, "", true, model.CauseDisk},
		{StageSync, 1, "", false, model.CauseSync},
		{StageServices, 1, "", false, model.CauseServices},
		{StageSetup, 1, "", false, model.CauseSetup},
	}
	for _, c := range cases {
		if got, _ := Classify(c.stage, c.exit, c.signal, c.disk); got != c.cause {
			t.Errorf("%+v: got %q", c, got)
		}
	}
}

// freeDisk makes every disk of the test have that much free space.
func freeDisk(t *testing.T, bytes uint64) {
	t.Helper()
	old := diskFree
	diskFree = func(string) (uint64, error) { return bytes, nil }
	t.Cleanup(func() { diskFree = old })
}

// The words of the system, of Node and of Go, on a disk that is
// short of space.
func TestDiskFullIsInfra(t *testing.T) {
	freeDisk(t, sched.DefaultLimits().MinDisk-1)
	for _, text := range []string{"write: No space left on device", "ENOSPC: no space left on device, write"} {
		for kind, job := range map[string]config.Job{
			"command": {Run: "echo '" + text + "'; exit 1"},
			"suite":   junitJob("echo '" + text + "'; exit 1"),
		} {
			r := runJob(t, files{"a": "x"}, job)
			if r.Cause != model.CauseDisk || r.ExitCode != model.ExitInfra || !strings.Contains(r.Reason, "disk") {
				t.Errorf("%s, %s: got %+v", kind, text, r)
			}
		}
	}
}

// A test can print the same words. With space on the disk the
// failures of the tests are shown as they are.
func TestTextAboutAFullDiskIsNotAFullDisk(t *testing.T) {
	const say = "echo 'No space left on device'; "
	freeDisk(t, sched.DefaultLimits().MinDisk)
	if r := runJob(t, files{"a": "x"}, config.Job{Run: say + "exit 1"}); r.Cause != model.CauseCommand || r.ExitCode != model.ExitJobFailed {
		t.Errorf("command: got %+v", r)
	}
	r := runJob(t, files{"a": "x"}, junitJob(say+writes("a.xml", red)+"; exit 1"))
	if r.Cause != model.CauseCommand || r.ExitCode != model.ExitJobFailed || !strings.Contains(told(r), "boom") {
		t.Errorf("suite: got %+v", r)
	}
}

// Either disk counts, and one that cannot be asked is not short.
func TestShortOfSpace(t *testing.T) {
	old := diskFree
	t.Cleanup(func() { diskFree = old })
	const plenty = 100 << 30
	for name, c := range map[string]struct {
		workspace, temporary uint64
		err                  error
		want                 bool
	}{
		"neither":   {plenty, plenty, nil, false},
		"workspace": {1, plenty, nil, true},
		"temporary": {plenty, 1, nil, true},
		"unknown":   {0, 0, errors.New("no answer"), false},
	} {
		diskFree = func(dir string) (uint64, error) {
			if dir == "/workspace" {
				return c.workspace, c.err
			}
			return c.temporary, c.err
		}
		if got := shortOfSpace("/workspace"); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestSetupFailureCause(t *testing.T) {
	for _, job := range []bool{false, true} {
		ws, req, _ := request(t, files{"a": "x"}, config.Job{Run: "true"})
		if job {
			req.Job.Setup = "exit 3"
		} else {
			req.Setup = "exit 3"
		}
		r := Run(context.Background(), ws, req)
		if r.Cause != model.CauseSetup || r.ExitCode != model.ExitJobFailed || r.Stage != StageSetup {
			t.Fatalf("job setup %v: %+v", job, r)
		}
	}
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func TestTimeoutKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile, written := filepath.Join(dir, "pid"), filepath.Join(dir, "written")
	run := "(" + endless(written) + ") & echo $! > " + pidFile + "; wait"
	ws, req, _ := request(t, files{"a": "x"}, config.Job{Run: run, Timeout: time.Second})
	r := Run(context.Background(), ws, req)
	if r.Cause != model.CauseTimeout || r.ExitCode != model.ExitInfra || !strings.Contains(r.Reason, "timeout") {
		t.Fatalf("got %+v", r)
	}
	hasEnded(t, pidIn(t, pidFile), written)
}

func TestTimeoutCause(t *testing.T) {
	ws, req, _ := request(t, files{"a": "x"}, config.Job{Run: "sleep 30", Timeout: 100 * time.Millisecond})
	r := Run(context.Background(), ws, req)
	if r.Cause != model.CauseTimeout || r.Cause.Infra() || r.ExitCode != model.ExitInfra {
		t.Fatalf("got %+v", r)
	}
}

// A command ended by a signal says which, as a shell would.
func TestSignalIsNamed(t *testing.T) {
	ws, req, _ := request(t, files{"a": "x"}, config.Job{Run: "kill -SEGV $$"})
	r := Run(context.Background(), ws, req)
	if r.Cause != model.CauseCommand || r.ExitCode != model.ExitJobFailed || r.Reason != "run exited with code 139 (segmentation fault)" {
		t.Fatalf("got %+v", r)
	}
}

// The exit code a signal stands for must not hide that there was one.
func TestSignalInAJUnitSuiteMakesItIncomplete(t *testing.T) {
	ws, req, _ := request(t, files{"a": "x"}, config.Job{Suite: &config.Suite{Type: config.SuiteJUnit, Run: "kill -SEGV $$", Reports: []string{"r.xml"}}})
	r := Run(context.Background(), ws, req)
	if r.Verdict == nil || !r.Verdict.Incomplete || !slices.Contains(r.Verdict.Problems, "suite.run was ended by a signal: see the log") {
		t.Fatalf("got %+v", r)
	}
}

// A timeout says whether the command hung: what it prints when told to end does
// not count.
func TestTimeoutSaysSinceLastOutput(t *testing.T) {
	for run, want := range map[string]string{
		"sleep 1; echo x; sleep 30":              "timeout in run after 3s, 2s after the last output",
		"trap 'echo bye; exit 1' TERM; sleep 30": "timeout in run after 3s, 3s after the last output",
	} {
		ws, req, _ := request(t, files{"a": "x"}, config.Job{Run: run, Timeout: 3 * time.Second})
		if r := Run(context.Background(), ws, req); r.Cause != model.CauseTimeout || r.Reason != want {
			t.Errorf("%s: got %q, want %q", run, r.Reason, want)
		}
	}
}

func TestCancelKillsProcessGroupAndCleans(t *testing.T) {
	ws, req, _ := request(t, files{"a": "x"}, config.Job{Run: "sleep 30"})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	start := time.Now()
	r := Run(ctx, ws, req)
	if !r.Cancelled || r.Cause != model.CauseNone || time.Since(start) > 10*time.Second {
		t.Fatalf("got %+v after %s", r, time.Since(start))
	}
}

func suiteRepo() files {
	return files{
		"package.json":        `{"name":"root"}`,
		"libs/a/package.json": `{"name":"a","scripts":{"test":"vitest run"}}`,
		"libs/b/package.json": `{"name":"b","scripts":{"test":"vitest run"}}`,
	}
}

func TestSuiteRunsEveryPackage(t *testing.T) {
	fakePnpm(t, reportScript)
	job := config.Job{Suite: &config.Suite{Type: "pnpm-packages", Filter: []string{"./libs/**"}}}
	ws, req, log := request(t, suiteRepo(), job)
	r := Run(context.Background(), ws, req)
	if r.ExitCode != model.ExitOK || r.Verdict == nil || r.Verdict.Executed != 2 {
		t.Fatalf("got %+v\n%s", r, log)
	}
	if o := r.Outcome(); o.Tests == nil || o.Tests.Executed != 2 {
		t.Fatalf("outcome: %+v", o)
	}
}

func TestExitZeroWithFailedVerdictIsFailed(t *testing.T) {
	fakePnpm(t, "exit 0\n")
	job := config.Job{Suite: &config.Suite{Type: "pnpm-packages", Filter: []string{"./libs/**"}}}
	ws, req, _ := request(t, suiteRepo(), job)
	r := Run(context.Background(), ws, req)
	if r.ExitCode != model.ExitJobFailed || r.Cause != model.CauseCommand || r.Stage != StageVerify {
		t.Fatalf("got %+v", r)
	}
	if !strings.Contains(told(r), "produced no test report") {
		t.Fatalf("outcome: %q", told(r))
	}
}

func TestSuiteNonZeroExitWithCleanReportFails(t *testing.T) {
	fakePnpm(t, strings.Replace(reportScript, "exit 0", "exit 1", 1))
	f := files{"package.json": `{"name":"r"}`, "libs/a/package.json": `{"name":"a","scripts":{"test":"vitest run"}}`}
	ws, req, _ := request(t, f, config.Job{Suite: &config.Suite{Type: "pnpm-packages", Filter: []string{"./libs/**"}}})
	r := Run(context.Background(), ws, req)
	if r.ExitCode != model.ExitJobFailed || r.Cause != model.CauseCommand {
		t.Fatalf("got %+v", r)
	}
	if !strings.Contains(told(r), "libs/a: test command exited with code 1 but its report has no failures") {
		t.Fatalf("outcome: %q", told(r))
	}
}

func TestStaleReportIsNotReused(t *testing.T) {
	fakePnpm(t, reportScript)
	job := config.Job{Suite: &config.Suite{Type: "pnpm-packages", Filter: []string{"./libs/**"}}}
	ws, req, _ := request(t, suiteRepo(), job)
	if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK {
		t.Fatalf("first: %+v", r)
	}
	fakePnpm(t, "exit 0\n")
	if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitJobFailed {
		t.Fatalf("old report counted: %+v", r)
	}
}

func TestArtifactsCollected(t *testing.T) {
	job := config.Job{Run: "mkdir -p out/x && touch out/x/app.apk out/x/skip.txt", Artifacts: []string{"out/**/*.apk"}}
	ws, req, _ := request(t, files{"a": "x"}, job)
	r := Run(context.Background(), ws, req)
	if len(r.Artifacts) != 1 || r.Artifacts[0] != "out/x/app.apk" {
		t.Fatalf("got %+v", r)
	}
}

func TestArtifactsCollectedOnFailure(t *testing.T) {
	job := config.Job{Run: "touch report.txt; exit 1", Artifacts: []string{"report.txt"}}
	ws, req, _ := request(t, files{"a": "x"}, job)
	if r := Run(context.Background(), ws, req); len(r.Artifacts) != 1 {
		t.Fatalf("got %+v", r)
	}
}

func TestSecretsAreMaskedInLog(t *testing.T) {
	ws, req, log := request(t, files{"a": "x"}, config.Job{Run: `echo "value=$TOKEN"`, Secrets: []string{"TOKEN"}})
	req.Secrets = map[string]string{"TOKEN": "s3cr3t-value"}
	Run(context.Background(), ws, req)
	if strings.Contains(log.String(), "s3cr3t-value") || !strings.Contains(log.String(), "value=***") {
		t.Fatal(log.String())
	}
}

func TestMaskHidesInjectedValuesAcrossChunks(t *testing.T) {
	var out bytes.Buffer
	m := Mask(&out, []string{"secret"})
	m.Write([]byte("a se"))
	m.Write([]byte("cret b"))
	m.Close()
	if out.String() != "a *** b" {
		t.Fatalf("got %q", out.String())
	}
}

func TestMaskIgnoresEmptyValue(t *testing.T) {
	var out bytes.Buffer
	m := Mask(&out, []string{""})
	m.Write([]byte("abc"))
	m.Close()
	if out.String() != "abc" {
		t.Fatalf("got %q", out.String())
	}
}

func TestSummaryMasksSecrets(t *testing.T) {
	fakePnpm(t, `for a in "$@"; do case "$a" in --outputFile.junit=*) cat > "${a#*=}" <<'X'
<testsuites><testsuite><testcase classname="a.test.ts" name="t"><failure message="got s3cr3t-value"></failure></testcase></testsuite></testsuites>
X
;; esac; done
exit 1
`)
	job := config.Job{Suite: &config.Suite{Type: "pnpm-packages", Filter: []string{"./libs/**"}}}
	ws, req, _ := request(t, suiteRepo(), job)
	req.Secrets = map[string]string{"TOKEN": "s3cr3t-value"}
	r := Run(context.Background(), ws, req)
	if strings.Contains(told(r), "s3cr3t-value") || !strings.Contains(told(r), "***") {
		t.Fatalf("outcome: %q", told(r))
	}
}

func TestOutcomeCapsFailures(t *testing.T) {
	var failures []model.Failure
	for i := range 130 {
		failures = append(failures, model.Failure{Test: "failure " + strconv.Itoa(i)})
	}
	got := Result{Verdict: &report.Verdict{Failures: failures, Failed: 130}}.Outcome().Tests
	if len(got.Failures) != 100 || got.Failures[99].Test != "failure 99" || got.Failed != 130 {
		t.Fatalf("%+v", got)
	}
}

func TestWorkersSplitCoresAcrossPackages(t *testing.T) {
	for cpus, want := range map[int]int{10: 2, 4: 1, 2: 1, 16: 4} {
		if got := workersPerPackage(cpus); got != want {
			t.Errorf("%d cpus: got %d, want %d", cpus, got, want)
		}
	}
}

func TestSuitePackageExit137IsMemory(t *testing.T) {
	fakePnpm(t, strings.Replace(reportScript, "exit 0", "exit 137", 1))
	job := config.Job{Suite: &config.Suite{Type: "pnpm-packages", Filter: []string{"./libs/**"}}}
	ws, req, _ := request(t, suiteRepo(), job)
	r := Run(context.Background(), ws, req)
	if r.Cause != model.CauseMemory || r.ExitCode != model.ExitInfra {
		t.Fatalf("got %+v", r)
	}
}

// A child that still holds the output does not change the result of the
// command.
func TestLingeringChildDoesNotFailJob(t *testing.T) {
	const linger = "sleep 8 & "
	for name, c := range map[string]struct {
		run, setup, jobSetup string
		exit                 int
	}{
		"run":           {run: linger + "true", exit: model.ExitOK},
		"project setup": {run: "true", setup: linger + "true", exit: model.ExitOK},
		"job setup":     {run: "true", jobSetup: linger + "true", exit: model.ExitOK},
		"failing run":   {run: linger + "exit 3", exit: model.ExitJobFailed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ws, req, log := request(t, files{"a": "x"}, config.Job{Run: c.run, Setup: c.jobSetup})
			req.Setup = c.setup
			if r := Run(context.Background(), ws, req); r.ExitCode != c.exit {
				t.Fatalf("got %+v\n%s", r, log)
			}
		})
	}
}
