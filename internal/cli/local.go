package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lorexoff/stormo/internal/agent"
	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/runner"
	"github.com/lorexoff/stormo/internal/sched"
	"github.com/lorexoff/stormo/internal/services"
	"github.com/lorexoff/stormo/internal/snapshot"
	"github.com/lorexoff/stormo/internal/workspace"
)

const (
	// localPrefix tells the runs without the coordinator from its jobs, which
	// have a number.
	localPrefix = "local-"
	localLanes  = 3
	thisMachine = "local"
)

// meets checks this machine as the scheduler checks a node. The load, memory
// and disk limits only decide when a node gets work, so they are off.
func meets(job config.Job, info model.NodeInfo) error {
	job.Needs.Location = "" // this is the submitting machine
	// Read next, with a better error.
	job.Secrets, job.SetupSecrets, job.ProjectSetupSecrets = nil, nil, nil
	d := sched.Choose(model.Job{Spec: job}, []model.Node{{ID: "this machine", Info: info, Online: true}},
		func(string) bool { return true }, time.Now(),
		sched.Limits{MaxLoadPerCPU: math.Inf(1), MaxLight: 1})
	if d.Verdict != sched.Assign {
		return errors.New(strings.ReplaceAll(d.Reason, " of its agent", "")) // there is none here
	}
	return nil
}

func (a *App) localWork() string { return filepath.Join(a.Home, "local-work") }

func (a *App) localLane(project string) (*workspace.Workspace, func(), error) {
	for lane := range localLanes {
		ws, err := workspace.Open(a.localWork(), project, lane)
		if err != nil {
			return nil, nil, err
		}
		unlock, err := ws.Lock()
		if errors.Is(err, workspace.ErrLocked) {
			continue
		}
		return ws, unlock, err
	}
	return nil, nil, fmt.Errorf("every local workspace of %s is in use", project)
}

// runLocal runs a job on this machine, without the coordinator.
func (a *App) runLocal(ctx context.Context, w work, o runOptions) int {
	if len(w.job.Needs.Services) > 0 && !o.localServices {
		return a.fail(model.ExitNoNode, errors.New("this job needs services; to start them on this machine pass --allow-local-services"))
	}
	info := a.detect(ctx)
	if ctx.Err() != nil {
		return a.fail(model.ExitInfra, errors.New("interrupted, nothing ran"))
	}
	info.Commands = platform.Commands(slices.Collect(maps.Keys(w.job.Needs.Tools)))
	if err := meets(w.job, info); err != nil {
		return a.fail(model.ExitNoNode, err)
	}
	secrets, err := agent.PickSecrets(a.secretsDir(), w.Name, w.job.SecretNames())
	if err != nil {
		return a.fail(model.ExitNoNode, err)
	}
	if err := os.MkdirAll(a.Home, 0o700); err != nil {
		return a.fail(model.ExitInfra, err)
	}
	if a.waitLimit > 0 {
		a.notice("the wait limit does not apply here: the job ends with this command")
	}
	if w.job.Weight != config.WeightLight {
		release, err := a.lock(ctx, filepath.Join(a.Home, "local.lock"), "another local job to end")
		if err != nil {
			err = fmt.Errorf("%w, nothing ran", err)
			return a.fail(model.ExitInfra, err)
		}
		defer release()
	}
	ws, unlock, err := a.localLane(w.Name)
	if err != nil {
		return a.fail(model.ExitInfra, err)
	}
	defer unlock()

	if info.DockerRunning {
		a.pruneLocal(ctx)
	}
	id := localPrefix + strconv.FormatInt(time.Now().UnixNano(), 10)
	dir, err := a.runDir(id)
	if err != nil {
		return a.fail(model.ExitInfra, err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return a.fail(model.ExitInfra, err)
	}
	// Held while the job runs: without it and without a result, it was killed.
	running, err := platform.TryLock(filepath.Join(dir, "lock"))
	if err != nil {
		return a.fail(model.ExitInfra, err)
	}
	defer running()
	logFile, err := nowait.OpenFile(filepath.Join(dir, "log"), os.O_CREATE|os.O_WRONLY)
	if err != nil {
		return a.fail(model.ExitInfra, err)
	}
	defer logFile.Close()
	var out io.Writer = logFile
	if o.follow {
		out = io.MultiWriter(logFile, a.followWriter())
	}
	a.notice("job %s: %s running on this machine", id, w.name)

	commit, dirty := w.tree()
	started := time.Now()
	v := api.JobView{
		Job: model.Job{
			ID: id, Project: w.Name, Name: w.name, SnapshotID: w.manifest.ID(), Submitter: thisMachine, Source: a.source(w.project),
			State: model.JobRunning, Spec: w.job, Setup: w.Setup, Fresh: o.fresh, NodeID: thisMachine, Created: started,
			Commit: commit, Dirty: dirty, Only: w.only,
		},
		Attempts: []model.Attempt{{
			JobID: id, NodeID: thisMachine, Number: 1, State: model.AttemptStarted, Assigned: started, Started: started,
		}},
	}
	save := func() error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return writeFile(filepath.Join(dir, "job.json"), b)
	}
	if err := save(); err != nil {
		return a.fail(model.ExitInfra, err)
	}
	r := runner.Run(ctx, ws, runner.Request{
		JobID: id, Node: "this machine", Setup: w.Setup, Job: w.job, Manifest: w.manifest, Fetch: localFetch(w.root, w.manifest),
		Tools: info.Tools, Fresh: o.fresh, Secrets: secrets, Hide: a.ownSecrets(), Log: out, Only: w.only,
		Commit: commit, Dirty: dirty,
	})
	outcome := r.Outcome()
	keepArtifacts(ws.Dir(), dir, r.Artifacts, &outcome)

	state := model.FailedState(outcome.Cause)
	switch {
	case r.Cancelled:
		state = model.JobCancelled
	case outcome.Success:
		state = model.JobSucceeded
	}
	v.Job.State, v.Job.Outcome, v.Job.Finished = state, outcome, time.Now()
	at := &v.Attempts[0]
	at.State, at.Cause, at.Ended = model.AttemptDone, outcome.Cause, v.Job.Finished
	if err := save(); err != nil {
		a.notice("result not saved, \"stormo results %s\" will not find it: %v", id, err)
	}
	code := a.show(v, dir, nil)
	// After the result, which nobody waits for longer. The lane of this run is
	// locked, and so left alone.
	if ctx.Err() == nil {
		workspace.RemoveUnused(a.localWork(), keepFolders, false)
	}
	return code
}

func localFetch(root string, m snapshot.Manifest) workspace.Fetch {
	paths := make(map[string]string, len(m.Entries))
	for _, e := range m.Entries {
		paths[e.SHA256] = filepath.Join(root, filepath.FromSlash(e.Path))
	}
	return func(shas []string, save func(string, io.Reader) error) error {
		for _, sha := range shas {
			f, err := nowait.Open(paths[sha])
			if err != nil {
				return err
			}
			if err := errors.Join(save(sha, f), f.Close()); err != nil {
				return err
			}
		}
		return nil
	}
}

// keepArtifacts copies the produced files out of the workspace, which the next
// job rewrites. As on a node, one that cannot be kept turns a success into a
// failure.
func keepArtifacts(workspace, dir string, names []string, o *model.Outcome) {
	if len(names) == 0 {
		return
	}
	var missing []string
	from, err := nowait.Root(workspace)
	if err == nil {
		defer from.Close()
		var to *os.Root
		if to, err = os.OpenRoot(dir); err == nil {
			defer to.Close()
			for _, name := range names {
				if err := copyArtifact(from, to, name); err != nil {
					missing = append(missing, name+": "+err.Error())
				}
			}
		}
	}
	if err != nil {
		missing = []string{err.Error()}
	}
	if len(missing) == 0 {
		return
	}
	line := "not delivered: " + strings.Join(missing, "; ")
	if o.Success {
		o.Success, o.Cause, o.ExitCode, o.Stage, o.Reason = false, model.CauseArtifacts, model.ExitJobFailed, "artifacts", line
	}
	o.Summary = strings.TrimSpace(o.Summary + "\n" + line)
}

// copyArtifact goes through the roots, which refuse links that leave them.
func copyArtifact(from, to *os.Root, name string) error {
	// Without O_NONBLOCK, opening a pipe waits for its other end.
	in, err := from.OpenFile(filepath.FromSlash(name), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	return saveArtifact(to, name, io.LimitReader(in, info.Size()))
}

// tryRun returns what taking the lock of the local run in dir answers: ErrLocked
// while the run is alive. Those who look take turns, so that one never takes
// another for the run.
func (a *App) tryRun(ctx context.Context, dir string) (lockErr, err error) {
	turn, err := a.lock(ctx, filepath.Join(dir, "read.lock"), "")
	if err != nil {
		return nil, err
	}
	defer turn()
	unlock, lockErr := platform.TryLock(filepath.Join(dir, "lock"))
	if lockErr == nil {
		unlock()
	}
	return lockErr, nil
}

// pruneLocal removes the services of the local runs that were killed: no agent
// does. The lock of each run tells, not its number.
func (a *App) pruneLocal(ctx context.Context) {
	err := services.PruneLocal(ctx, a.localWork(), func(id string) bool {
		dir, err := a.runDir(id)
		if err != nil {
			return false
		}
		// Without its lock file nothing tells whether the run is alive.
		if _, err := os.Stat(filepath.Join(dir, "lock")); err != nil {
			return false
		}
		lockErr, err := a.tryRun(ctx, dir)
		return err == nil && lockErr == nil
	})
	// If docker does not answer, a job that needs it will say so.
	var left *services.LeftoverError
	if errors.As(err, &left) {
		a.notice("warning: %v", err)
	}
}

// localResults shows a run made without the coordinator, or checks it.
func (a *App) localResults(ctx context.Context, id string, check bool) int {
	dir, err := a.runDir(id)
	if err != nil {
		return a.unknownJob(id)
	}
	if _, err := os.Stat(dir); err != nil {
		return a.unknownJob(id)
	}
	v, running, code := a.localJob(ctx, id, dir)
	switch {
	case code != model.ExitOK:
		return code
	case running:
		return a.unfinished(id, v)
	case check:
		return a.check([]part{{id: id, view: v}})
	}
	return a.show(v, dir, nil)
}

// localWait waits for a run that goes on in another process. With follow it
// copies its log.
func (a *App) localWait(ctx context.Context, id string, follow bool) int {
	dir, err := a.runDir(id)
	if err != nil {
		return a.unknownJob(id)
	}
	log, err := nowait.Open(filepath.Join(dir, "log")) // a job on this computer can replace it
	if errors.Is(err, fs.ErrNotExist) {
		return a.unknownJob(id)
	}
	if err != nil {
		return a.fail(model.ExitInfra, err)
	}
	defer log.Close()
	out := a.followWriter()
	began := time.Now()
	for {
		late := a.late()
		v, running, code := a.localJob(ctx, id, dir)
		if code != model.ExitOK {
			return code
		}
		if follow { // after the look: the result is saved when the log is whole
			_, _ = io.Copy(out, log)
		}
		switch {
		case !running:
			return a.show(v, dir, nil)
		case late:
			return a.unfinished(id, v)
		case !a.pause(ctx, lookAgain(began, v.Job.Created)):
			return a.stopWaiting(id, v)
		}
	}
}

// localJob reads a run made without the coordinator. Unless code is ExitOK, it
// has said why. While the run goes on, v can be empty.
func (a *App) localJob(ctx context.Context, id, dir string) (v api.JobView, running bool, code int) {
	// Looked at before reading: if the lock is free, whoever ran the job has
	// written all it ever will.
	lockErr, err := a.tryRun(ctx, dir)
	if err != nil {
		return v, false, a.fail(model.ExitInfra, err)
	}
	b, err := nowait.ReadFile(filepath.Join(dir, "job.json"))
	if err == nil {
		err = json.Unmarshal(b, &v)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return v, false, a.fail(model.ExitInfra, err)
	}
	switch {
	case err == nil && v.Job.ID == id && v.Job.State.Final():
		return v, false, model.ExitOK
	case !errors.Is(lockErr, platform.ErrLocked):
		next := &api.Next{Kind: api.NextRetry} // of what, is not known
		if v.Job.Name != "" {
			next = &api.Next{Kind: api.NextRetry, Command: runAgain(v.Job)}
		}
		return v, false, a.failNext(model.ExitInfra, fmt.Errorf("job %s was killed before it could save its result, see %s", id, dir), next)
	}
	return v, true, model.ExitOK
}
