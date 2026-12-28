// Package runner executes one job in a workspace. The node agent and the local
// fallback share it, so a job behaves the same wherever it runs.
package runner

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/mask"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/report"
	"github.com/lorexoff/stormo/internal/services"
	"github.com/lorexoff/stormo/internal/snapshot"
	"github.com/lorexoff/stormo/internal/workspace"
)

// Stages of a job, in order.
const (
	StageSync     = "sync"
	StageSetup    = "setup"
	StageServices = "services"
	StageRun      = "run"
	StageVerify   = "verify"
	StageDone     = "done"
)

const (
	// suiteParallelism matches pnpm's default for `pnpm -r test`.
	// limit: fixed value, derive it from node capacity if suites prove slow.
	suiteParallelism = 4
	// maxUndeclared is how many folders a warning about cache_dirs names.
	maxUndeclared = 5
	// settleTime is how long the rest of a group may take to end by itself
	// before it is asked to.
	settleTime = 500 * time.Millisecond
	// outputDelay is how long the output is read after the end of a command.
	outputDelay = 5 * time.Second
)

// Request is everything needed to run a job.
type Request struct {
	JobID    string
	Node     string // the name of this machine for the user
	Setup    string
	Job      config.Job
	Manifest snapshot.Manifest
	Fetch    workspace.Fetch
	Tools    map[string]string // versions on this machine, at least of the tools the job needs
	Fresh    bool
	Secrets  map[string]string // those that Job names, each given only to the commands it is for
	Hide     []string          // more values that nothing told may show; no command gets them
	Log      io.Writer
	Only     []model.Failure // the tests to repeat, nil for the whole job
	Commit   string          // that the copy started from, if known
	Dirty    bool            // the copy has changes since Commit
}

// hidden is what the log and the result must not show, in every form.
func (r Request) hidden() []string {
	return mask.Forms(slices.AppendSeq(slices.Clone(r.Hide), maps.Values(r.Secrets)))
}

// Result is the outcome of an attempt.
type Result struct {
	ExitCode  int
	Stage     string
	Verdict   *report.Verdict
	Tools     map[string]string // versions of the tools the job needs
	Artifacts []string
	Cause     model.Cause
	Cancelled bool
	Partial   bool // only some tests were asked for
	Reason    string
	Summary   string // beyond the verdict: see model.Outcome
	Warning   string // what the user has to do; also in Summary
	Duration  time.Duration
}

// Outcome is what the attempt reports.
func (r Result) Outcome() model.Outcome {
	o := model.Outcome{
		Success: r.ExitCode == model.ExitOK, Cause: r.Cause, ExitCode: r.ExitCode,
		Stage: r.Stage, Reason: r.Reason, Summary: r.Summary, Tools: r.Tools, Partial: r.Partial,
	}
	if v := r.Verdict; v != nil {
		o.Tests = &model.Tests{Executed: v.Executed, Failed: v.Failed, Skipped: v.Skipped, Set: v.Set(), All: v.All(), Warnings: v.Warnings, Failures: v.Failures, Problems: v.Problems, Incomplete: v.Incomplete}
	}
	o.Bound()
	return o
}

type execution struct {
	ctx     context.Context
	ws      *workspace.Workspace
	dir     string
	env     []string
	log     *syncWriter // gets nothing that is not masked
	secrets []string    // in every form that is hidden
	disk    atomic.Bool // the disk was full
	// last is when a command started or wrote, before the time limit, in Unix
	// nanoseconds: it tells a command that hangs from one that is slow.
	last atomic.Int64
}

func (e *execution) heard() {
	if e.ctx.Err() == nil {
		e.last.Store(time.Now().UnixNano())
	}
}

// Write notes the output of a command and keeps nothing.
func (e *execution) Write(p []byte) (int, error) {
	e.heard()
	return len(p), nil
}

// say writes a line of Stormo's own to the log.
func (e *execution) say(format string, args ...any) {
	_, _ = io.WriteString(e.log, "[stormo] "+mask.String(fmt.Sprintf(format, args...), e.secrets)+"\n")
}

// syncWriter serialises writes from parallel test processes. It never fails, or
// a command would be ended because its output has nowhere to go: err is the first
// error, after which nothing is written.
type syncWriter struct {
	mu  sync.Mutex
	w   io.Writer
	err error
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		_, s.err = s.w.Write(p)
	}
	return len(p), nil
}

func (s *syncWriter) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Run executes the job and always cleans up its services.
func Run(ctx context.Context, ws *workspace.Workspace, req Request) Result {
	start := time.Now()
	r := run(ctx, ws, req)
	r.Duration = time.Since(start)
	r.Partial = len(req.Only) > 0
	if r.Summary == "" {
		r.Summary = summarize(r)
	}
	// In the summary, which reaches the user from a node too.
	if r.Warning != "" && !strings.Contains(r.Summary, r.Warning) {
		r.Summary = strings.TrimSpace(r.Summary + "\nwarning: " + r.Warning)
	}
	hideIn(&r, ws.Dir(), req.hidden())
	for name := range req.Job.Needs.Tools {
		if version := req.Tools[name]; version != "" {
			if r.Tools == nil {
				r.Tools = map[string]string{}
			}
			r.Tools[name] = version
		}
	}
	return r
}

// hideIn masks what a result tells, which reaches people and agents as the log
// does, and names the files in dir as the project does. For the failures report
// does both, before it cuts them.
func hideIn(r *Result, dir string, secrets []string) {
	local := report.Relative(dir)
	for _, s := range []*string{&r.Summary, &r.Reason, &r.Warning} {
		*s = local(mask.String(*s, secrets))
	}
	if v := r.Verdict; v != nil {
		for i := range v.Problems {
			v.Problems[i] = mask.String(v.Problems[i], secrets)
		}
	}
}

func run(parent context.Context, ws *workspace.Workspace, req Request) (result Result) {
	ctx, cancel := context.WithTimeout(parent, jobTimeout(req))
	defer cancel()
	e := &execution{ctx: ctx, ws: ws, dir: ws.Dir(), log: &syncWriter{w: req.Log}, secrets: req.hidden()}
	// Told to the user, and never a reason to change the result.
	var warnings []string
	warn := func(text string) {
		warnings = append(warnings, text)
		e.say("warning: %s", text)
	}
	defer func() {
		result.Warning = strings.Join(warnings, "\n")
		// Whatever stopped the log can have made the command fail too.
		judged := result.ExitCode == model.ExitOK || result.ExitCode == model.ExitJobFailed
		if err := e.log.failure(); err != nil && judged && !result.Cancelled {
			result.ExitCode, result.Cause = model.ExitInfra, model.CauseDisk
			result.Reason, result.Summary = "cannot write the log: "+err.Error(), ""
			if result.Stage == StageDone {
				result.Stage = StageRun
			}
		}
	}()

	// Before anything is touched.
	if err := CheckReports(req.Job.Suite, req.Manifest); err != nil {
		return misconfigured(StageSync, err)
	}
	if req.Fresh {
		if err := ws.Reset(); err != nil {
			return infra(StageSync, model.CauseSync, err.Error())
		}
	}
	e.say("syncing %s", model.Count(len(req.Manifest.Entries), "file"))
	if err := ws.Sync(req.Manifest, req.Fetch, req.Job.CacheDirs); err != nil {
		// Another try, or another machine like this one, would end the same way.
		if clash := (*snapshot.ClashError)(nil); errors.As(err, &clash) {
			return misconfigured(StageSync, err)
		}
		return infra(StageSync, model.CauseSync, err.Error())
	}
	if err := ws.Git(req.Manifest, req.Job.CacheDirs); err != nil {
		return infra(StageSync, model.CauseSync, err.Error())
	}

	inherited := slices.Clip(append(platform.JobEnv(os.Environ()), "CI=true", "STORMO_JOB=true"))
	// Husky, which many JavaScript projects run while they install, would find the
	// repository and write hooks: outside cache_dirs, so the setup would never last.
	e.env = append(append(inherited, "HUSKY=0"), pick(req.Secrets, req.Job.ProjectSetupSecrets)...)
	if failed := e.projectSetup(parent, req, warn); failed != nil {
		return *failed
	}

	var running *services.Running
	if len(req.Job.Needs.Services) > 0 {
		e.say("starting %s", strings.Join(req.Job.Needs.Services, ", "))
		declared, err := config.LoadServices(e.dir)
		if err != nil {
			return infra(StageServices, model.CauseServices, err.Error())
		}
		running, err = services.Up(ctx, ws.Root(), req.JobID, e.dir, declared, req.Job.Needs.Services, req.Job.Env)
		leftover := func(err error) {
			var left *services.LeftoverError
			if errors.As(err, &left) {
				warn(left.Error())
			}
		}
		if err != nil {
			leftover(err)
			if parent.Err() != nil || ctx.Err() != nil {
				return stageFailure(parent, ctx, StageServices, err, req, e)
			}
			var broken *services.RuleError
			if errors.As(err, &broken) {
				return misconfigured(StageServices, err)
			}
			return infra(StageServices, model.CauseServices, err.Error())
		}
		// The job may be cancelled, but its containers must still go.
		defer func() { leftover(running.Down(context.WithoutCancel(ctx))) }()
	}
	env, err := running.Expand(req.Job.Env)
	if err != nil {
		return misconfigured(StageServices, err)
	}
	e.env = inherited
	// Not for the project setup, whose result outlives the commit.
	if req.Commit != "" {
		e.env = append(e.env, "STORMO_COMMIT="+req.Commit, "STORMO_DIRTY="+strconv.FormatBool(req.Dirty))
	}
	e.env = append(e.env, pick(req.Secrets, req.Job.Secrets)...)
	for k, v := range env {
		e.env = append(e.env, k+"="+v)
	}

	if req.Job.Setup != "" {
		e.say("job setup")
		env := e.env
		e.env = append(slices.Clip(env), pick(req.Secrets, req.Job.SetupSecrets)...)
		if err := e.shell(req.Job.Setup, e.dir); err != nil {
			return stageFailure(parent, ctx, StageSetup, err, req, e)
		}
		e.env = env
	}

	e.say("running")
	var r Result
	switch {
	case req.Job.Suite != nil && req.Job.Suite.Type == config.SuiteJUnit:
		r = e.runJUnit(parent, req)
	case req.Job.Suite != nil:
		r = e.runSuite(parent, req)
	default:
		cwd := filepath.Join(e.dir, req.Job.Cwd)
		if err := e.shell(req.Job.Run, cwd); err != nil {
			r = stageFailure(parent, ctx, StageRun, err, req, e)
		} else {
			r = Result{ExitCode: model.ExitOK, Stage: StageDone}
		}
	}
	var unread error
	r.Artifacts, unread = collect(e.dir, req.Job.Artifacts)
	if !r.Cancelled {
		expectArtifacts(&r, req.Job.Artifacts, unread)
	}
	return r
}

// projectSetup prepares the tree, if the last setup is not good any more. It returns
// the result of the job if that ends here, else nil.
func (e *execution) projectSetup(parent context.Context, req Request, warn func(string)) *Result {
	setup := workspace.Setup{Command: req.Setup, Manifest: req.Manifest, Tools: map[string]string{}, CacheDirs: req.Job.CacheDirs,
		Secrets: req.Job.ProjectSetupSecrets, Inputs: req.Job.ProjectSetupInputs}
	for name := range req.Job.Needs.Tools {
		setup.Tools[name] = req.Tools[name]
	}
	if req.Setup == "" || e.ws.SetupDone(setup) {
		return nil
	}
	e.say("project setup")
	done, err := e.ws.BeginSetup(setup)
	if err != nil {
		return new(infra(StageSetup, model.CauseSync, err.Error()))
	}
	if err := e.shell(req.Setup, e.dir); err != nil {
		return new(stageFailure(parent, e.ctx, StageSetup, err, req, e))
	}
	changed, err := e.ws.Changed(req.Manifest)
	var undeclared []string
	if err == nil {
		undeclared, err = e.ws.Undeclared(req.Manifest, req.Job.CacheDirs)
	}
	if len(changed) > 0 {
		warn(changedWarning(changed))
	}
	switch {
	case err != nil:
		warn("cannot tell what the setup created, so it will run again for the next job: " + err.Error())
	case len(undeclared) > 0:
		warn(undeclaredWarning(undeclared))
	case len(changed) > 0: // told above
	default:
		if err := done(); err != nil {
			return new(infra(StageSetup, model.CauseSync, err.Error()))
		}
	}
	return nil
}

// pick returns the named secrets as variables.
func pick(secrets map[string]string, names []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		out = append(out, name+"="+secrets[name])
	}
	return out
}

func undeclaredWarning(paths []string) string {
	return "the setup creates files that the next job will not find, so it runs again every time; to keep them, add to cache_dirs in " +
		config.ProjectFile + ": " + list(paths)
}

func changedWarning(files []string) string {
	return "the setup changes files of the project, which the next job gets back as they were, so it runs again every time; " +
		"make it leave them alone, or commit what it writes: " + list(files)
}

func list(paths []string) string {
	more := ""
	if n := len(paths) - maxUndeclared; n > 0 {
		paths, more = paths[:maxUndeclared], fmt.Sprintf(" and %d more", n)
	}
	return strings.Join(paths, ", ") + more
}

func infra(stage string, cause model.Cause, reason string) Result {
	return Result{ExitCode: model.ExitInfra, Stage: stage, Cause: cause, Reason: reason}
}

func misconfigured(stage string, err error) Result {
	return Result{ExitCode: model.ExitConfig, Cause: model.CauseConfig, Stage: stage, Reason: err.Error()}
}

// command starts a process in its own group, so a timeout or a cancel also
// reaches everything it spawned.
func (e *execution) command(dir, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(e.ctx, name, args...) //nolint:gosec // G204: running the job command is the purpose
	cmd.Dir = dir
	// Clipped: the suites build their commands at the same time.
	cmd.Env = append(slices.Clip(e.env), "PWD="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		platform.EndGroup(cmd.Process.Pid)
		// The command itself may have moved to another group. If it has ended,
		// as it nearly always has, this does nothing.
		_ = cmd.Process.Kill()
		return nil
	}
	return cmd
}

// startError means that a command did not start at all.
type startError struct {
	program, dir string
	err          error
}

func (e *startError) Error() string { return e.program + " did not start: " + e.err.Error() }

func (e *startError) Unwrap() error { return e.err }

// result blames whoever can mend it. cwd is the folder as the job writes it.
func (e *startError) result(stage, cwd, node string) Result {
	// The error of the system would not tell the folder from the program.
	if info, err := os.Stat(e.dir); err != nil || !info.IsDir() {
		return misconfigured(stage, fmt.Errorf("cwd: %q is not a folder of the project: fix it in %s", cwd, config.ProjectFile))
	}
	reason := fmt.Sprintf("%s did not start on %s: %v", e.program, cmp.Or(node, "this node"), e.err)
	if errors.Is(e.err, exec.ErrNotFound) || errors.Is(e.err, fs.ErrNotExist) {
		reason += fmt.Sprintf(": install it there, or declare it under needs.tools in %s so that only a node that has it gets this job", config.ProjectFile)
	}
	return infra(stage, model.CauseTool, reason)
}

// run is how every job command is executed. The result is that of the command
// itself; what it leaves running in its group is stopped when it ends. The error
// is a *startError if there was no command.
func (e *execution) run(dir, name string, args ...string) error {
	// A pipe of its own: with that of exec, Wait would first wait for whoever
	// still holds the output.
	out, in, err := os.Pipe()
	if err != nil {
		return &startError{name, dir, err}
	}
	cmd := e.command(dir, name, args...)
	cmd.Stdout, cmd.Stderr = in, in
	e.heard()
	err = cmd.Start()
	_ = in.Close()
	if err != nil {
		_ = out.Close()
		return &startError{name, dir, err}
	}
	pgid := cmd.Process.Pid
	forget, recordErr := e.ws.RecordGroup(pgid)
	// A mask for each command: it would not know a value that comes in two pieces
	// with the output of another command in between.
	masked := Mask(e.log, e.secrets)
	copied := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.MultiWriter(e, masked, &diskWatcher{workspace: e.dir, full: &e.disk}), out)
		_ = out.Close()
		copied <- errors.Join(err, masked.Close())
	}()
	if recordErr != nil {
		e.say("warning: if stormo is killed, this command may go on running: %v", recordErr)
	}

	err = cmd.Wait()
	// What handles the output, like tee, ends by itself a moment later.
	for end := time.Now().Add(settleTime); e.ctx.Err() == nil && time.Now().Before(end) && platform.GroupAlive(pgid); {
		time.Sleep(5 * time.Millisecond)
	}
	left := e.ctx.Err() == nil && platform.GroupAlive(pgid)
	ended := platform.EndGroup(pgid)
	if ended {
		forget()
	} else {
		e.say("warning: process group %d is still running after SIGKILL", pgid)
	}
	// A process that left the group may still hold the output.
	limit := time.AfterFunc(outputDelay, func() { _ = out.Close() })
	defer limit.Stop()
	copyErr := <-copied
	if left && ended { // after the output of the command
		e.say("ended what the command left running in the background")
	}
	if err == nil && !errors.Is(copyErr, os.ErrClosed) {
		err = copyErr
	}
	return err
}

func (e *execution) shell(script, dir string) error {
	return e.run(dir, "sh", "-c", script)
}

func notStarted(err error) bool {
	var start *startError
	return errors.As(err, &start)
}

// exitDetails returns the exit code of a command and the signal that ended it,
// if one did: the code is then the one a shell gives, but -1 for SIGKILL.
func exitDetails(err error) (int, string) {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return -1, ""
	}
	if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		if ws.Signal() == syscall.SIGKILL {
			return -1, "killed"
		}
		return 128 + int(ws.Signal()), ws.Signal().String()
	}
	return exit.ExitCode(), ""
}

// stageFailure turns a failed command into a result. Whether to try again is
// the coordinator's decision, taken from the cause.
func stageFailure(parent, ctx context.Context, stage string, err error, req Request, e *execution) Result {
	if parent.Err() != nil {
		return Result{ExitCode: model.ExitJobFailed, Stage: stage, Cancelled: true, Reason: "cancelled"}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		reason := fmt.Sprintf("timeout in %s after %s", stage, jobTimeout(req))
		// Services start without a command of the job, so there is nothing to hear.
		if last, end := e.last.Load(), deadlineOf(ctx); last != 0 && stage != StageServices {
			reason += fmt.Sprintf(", %s after the last output", end.Sub(time.Unix(0, last)).Round(time.Second))
		}
		return infra(stage, model.CauseTimeout, reason)
	}
	var start *startError
	if errors.As(err, &start) {
		return start.result(stage, req.Job.Cwd, req.Node)
	}
	code, signal := exitDetails(err)
	cause, reason := Classify(stage, code, signal, e.disk.Load())
	if cause.Infra() {
		return infra(stage, cause, reason)
	}
	reason = model.ExitReason(stage, code)
	if signal != "" {
		reason += " (" + signal + ")"
	}
	return Result{ExitCode: model.ExitJobFailed, Stage: stage, Cause: cause, Reason: reason}
}

func deadlineOf(ctx context.Context) time.Time {
	end, _ := ctx.Deadline()
	return end
}

func jobTimeout(req Request) time.Duration {
	if req.Job.Timeout != 0 {
		return req.Job.Timeout
	}
	return model.DefaultTimeout
}

// runSuite runs every package even after a failure, so the agent sees all the
// errors at once, then lets the reports decide.
func (e *execution) runSuite(parent context.Context, req Request) Result {
	s := req.Job.Suite
	packages, err := report.Packages(e.dir, s)
	if err != nil {
		return Result{ExitCode: model.ExitConfig, Cause: model.CauseConfig, Stage: StageRun, Reason: err.Error()}
	}
	files := map[string][]string{} // to repeat, by package: none for all of them
	if len(req.Only) > 0 {
		some := *s
		some.Filter, some.RequireExecuted = nil, nil
		packages = slices.DeleteFunc(packages, func(p report.Package) bool {
			args, selected := report.Files(p, req.Only)
			if selected {
				files[p.Dir], some.Filter = args, append(some.Filter, p.Dir)
			}
			return !selected
		})
		s = &some
	}
	// Outside the workspace and new for each run: a stale report must never
	// count as this run's.
	reportDir, err := os.MkdirTemp("", "stormo-reports-")
	if err != nil {
		return infra(StageRun, model.CauseDisk, err.Error())
	}
	defer func() { _ = os.RemoveAll(reportDir) }()

	reports := make(map[string]string, len(packages))
	for i, p := range packages {
		reports[p.Dir] = filepath.Join(reportDir, fmt.Sprintf("%d.xml", i))
	}
	slots := make(chan struct{}, suiteParallelism)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var fault error // of the machine, whatever the reports say
	exits := make(map[string]int)
	for _, p := range packages {
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			args := append(report.Command(p, reports[p.Dir], workersPerPackage(runtime.NumCPU())), files[p.Dir]...)
			err := e.run(e.dir, args[0], args[1:]...)
			if err == nil {
				return
			}
			code, signal := exitDetails(err)
			mu.Lock()
			defer mu.Unlock()
			exits[p.Dir] = code
			// 137 is a shell or pnpm reporting that a child of theirs was killed.
			if signal == "killed" || code == 137 || notStarted(err) {
				fault = err
			}
		}()
	}
	wg.Wait()

	if e.ctx.Err() != nil || fault != nil {
		return stageFailure(parent, e.ctx, StageRun, cmp.Or(fault, e.ctx.Err()), req, e)
	}
	v := report.Verify(e.dir, s, reports, e.secrets)
	for _, f := range req.Only {
		_, selected := files[f.Package]
		if gone := fmt.Sprintf("package %s, which had failures to repeat, is not in the suite any more", f.Package); !selected && !slices.Contains(v.Problems, gone) {
			v.Problems = append(v.Problems, gone)
			v.Passed, v.Incomplete = false, true
		}
	}
	// A runner can fail with a clean report: unhandled rejection, coverage
	// threshold, broken teardown.
	for _, p := range packages {
		if code, failed := exits[p.Dir]; failed && !slices.Contains(v.FailedPackages, p.Dir) {
			v.Problems = append(v.Problems, fmt.Sprintf("%s: test command exited with code %d but its report has no failures", p.Dir, code))
			v.Passed, v.Incomplete = false, true
		}
	}
	return e.judged(v, req.Only)
}

// judged turns the verdict of a suite into a result. All the tests in only must
// have run.
func (e *execution) judged(v report.Verdict, only []model.Failure) Result {
	if missing := v.Missing(only); missing != "" {
		v.Problems = append([]string{missing}, v.Problems...)
		v.Passed, v.Incomplete = false, true
	}
	r := Result{Verdict: &v, ExitCode: model.ExitOK, Stage: StageDone}
	if !v.Passed {
		r.ExitCode = model.ExitJobFailed
		r.Cause = model.CauseCommand
		r.Stage = StageVerify
		if e.disk.Load() {
			return infra(StageRun, model.CauseDisk, "node ran out of disk")
		}
	}
	return r
}

// runJUnit runs the command of a junit suite and lets its exit code and its
// reports decide: either one can fail the job.
func (e *execution) runJUnit(parent context.Context, req Request) Result {
	s := req.Job.Suite
	script := s.Run
	if len(req.Only) > 0 {
		again, names, err := report.Rerun(s, req.Job.Cwd, req.Only)
		if err != nil {
			return misconfigured(StageRun, err)
		}
		script, e.env = again, append(slices.Clip(e.env), names...)
	}
	// After the setup: whatever is read later was written by this run.
	if err := removeReports(e.dir, s.Reports, req.Job.CacheDirs, req.Manifest); err != nil {
		var copied *copiedReport
		if errors.As(err, &copied) {
			return misconfigured(StageRun, err)
		}
		var at *fs.PathError
		if errors.As(err, &at) {
			if in, linkErr := platform.Inside(e.dir, filepath.Join(e.dir, filepath.Dir(at.Path))); linkErr == nil && !in {
				return misconfigured(StageRun, fmt.Errorf("suite.reports: %q is reached through a link that leaves the project: write the reports inside it", at.Path))
			}
		}
		return infra(StageRun, model.CauseDisk, "cannot remove the old reports: "+err.Error())
	}
	err := e.shell(script, filepath.Join(e.dir, req.Job.Cwd))
	code, signal := exitDetails(err)
	// 137 is a shell reporting that a child of its was killed.
	if e.ctx.Err() != nil || signal == "killed" || code == 137 || notStarted(err) {
		return stageFailure(parent, e.ctx, StageRun, cmp.Or(err, e.ctx.Err()), req, e)
	}
	var problems, files, matched []string
	for _, pattern := range s.Reports {
		found, findErr := findReports(e.dir, pattern, req.Job.CacheDirs)
		if findErr != nil {
			problems = append(problems, fmt.Sprintf("cannot look for reports %q: %v", pattern, findErr))
		}
		if len(found) > 0 {
			matched = append(matched, pattern)
		}
		for _, f := range found {
			if !slices.Contains(files, f) {
				files = append(files, f)
			}
		}
	}
	if len(req.Only) > 0 && matched != nil {
		// What the others would report on may have nothing to repeat.
		some := *s
		some.Reports, some.RequireExecuted = matched, nil
		s = &some
	}
	unclear := len(problems) > 0
	v := report.VerifyJUnit(e.dir, req.Job.Cwd, s, files, e.secrets)
	var exit *exec.ExitError
	switch {
	case err == nil:
	case !errors.As(err, &exit):
		unclear = true
		problems = append(problems, "suite.run: "+err.Error())
	case signal != "":
		unclear = true
		problems = append(problems, "suite.run was ended by a signal: see the log")
	case v.Failed > 0 && !v.Incomplete && !unclear: // the reports explain it
	default:
		problems = append(problems, model.ExitReason("suite.run", code)+": see the log")
	}
	v.Problems = append(problems, v.Problems...)
	v.Passed = v.Passed && len(problems) == 0
	v.Incomplete = v.Incomplete || unclear || err != nil && v.Failed == 0
	return e.judged(v, req.Only)
}

// expectArtifacts fails a job that succeeded without producing what it
// declares; one that already failed only says what is missing. unread is why
// some could not be looked for.
func expectArtifacts(r *Result, patterns []string, unread error) {
	var missing []string
	for _, pattern := range patterns {
		re := report.Glob(strings.TrimPrefix(pattern, "./"))
		if !slices.ContainsFunc(r.Artifacts, re.MatchString) {
			missing = append(missing, strconv.Quote(pattern))
		}
	}
	var line string
	switch {
	case unread != nil:
		line = "cannot look for all the artifacts: " + unread.Error()
	case missing != nil:
		line = "no file matches the artifacts pattern " + strings.Join(missing, ", ") +
			": fix it (paths from the project root, dir/** for a folder) or remove it from artifacts"
	default:
		return
	}
	if r.ExitCode == model.ExitOK {
		r.ExitCode, r.Cause, r.Stage, r.Reason = model.ExitJobFailed, model.CauseArtifacts, "artifacts", line
		return
	}
	r.Summary = strings.TrimSpace(summarize(*r) + "\n" + line)
}

// workersPerPackage keeps the suite at about one process per core overall.
func workersPerPackage(cpus int) int {
	return max(1, cpus/suiteParallelism)
}

// collect lists the artifacts it finds, also when it returns an error.
func collect(root string, patterns []string) ([]string, error) {
	var found []string
	var failed error
	for _, pattern := range patterns {
		pattern = strings.TrimPrefix(pattern, "./")
		// The repository that Stormo made is no result, unless it is asked for.
		files, err := find(root, pattern, func(dir string) bool {
			return dir == ".git" && !slices.Contains(strings.Split(pattern, "/"), dir)
		})
		var at *fs.PathError
		if errors.As(err, &at) {
			if rel, relErr := filepath.Rel(root, at.Path); relErr == nil {
				err = fmt.Errorf("%s: %w", rel, at.Err)
			}
		}
		failed = cmp.Or(failed, err)
		for _, f := range files {
			if !slices.Contains(found, f) {
				found = append(found, f)
			}
		}
	}
	return found, failed
}

// find lists the files under root that match pattern, entering no directory
// that skip names, by its path from root. A missing directory holds none.
func find(root, pattern string, skip func(dir string) bool) ([]string, error) {
	re := report.Glob(pattern)
	base, _, _ := strings.Cut(pattern, "*")
	start := filepath.Join(root, filepath.Dir(base+"x"))
	var found []string
	var failed error
	err := filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR):
		case err != nil:
			// Go on: the rest still counts, the error too.
			failed = err
		case d.IsDir():
			if rel, err := filepath.Rel(root, p); err == nil && p != start && skip(filepath.ToSlash(rel)) {
				return filepath.SkipDir
			}
		default:
			rel, err := filepath.Rel(root, p)
			if err == nil && re.MatchString(filepath.ToSlash(rel)) {
				found = append(found, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	return found, errors.Join(err, failed)
}

func summarize(r Result) string {
	var lines []string
	if v := r.Verdict; v != nil && len(v.Problems) > model.MaxProblems {
		lines = append(lines, fmt.Sprintf("and %d more problems with the suite", len(v.Problems)-model.MaxProblems))
	}
	if v := r.Verdict; v != nil && v.Alone == 1 {
		lines = append(lines, "1 file is counted as one test: node does not say whether it holds any")
	} else if v != nil && v.Alone > 1 {
		lines = append(lines, fmt.Sprintf("%d files are counted as one test each: node does not say whether they hold any", v.Alone))
	}
	if r.Reason != "" {
		lines = append(lines, r.Reason)
	}
	return strings.Join(lines, "\n")
}
