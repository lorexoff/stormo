package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/report"
)

// onlyFailed limits w to the tests that failed in the last run of the job from
// this folder, or in those of its parts: all of them, or it says why not and
// returns another code than ExitOK.
func (a *App) onlyFailed(ctx context.Context, w *work) int {
	refuse := func(format string, args ...any) int {
		return a.failNext(model.ExitConfig, fmt.Errorf(format, args...),
			&api.Next{Kind: api.NextRun, Command: shellLine("stormo", "run", w.name)})
	}
	if w.job.Suite == nil {
		return refuse("job %s has no suite, so its tests are not known: --failed needs one in %s", w.name, config.ProjectFile)
	}
	source := a.source(w.project)
	last, found := a.lastLocal(*w, source)
	var parts []model.Job // the last run of each, if the job has them
	if !w.staysHere() {
		c, ok := a.client()
		if !ok {
			return model.ExitConfig
		}
		j, there, err := c.lastRun(ctx, *w, w.name, source)
		// limit: two clocks; a run is seldom so close to one on the other side.
		if there && (!found || j.Finished.After(last.Finished)) {
			last, found = j, true
		}
		names, _ := config.Parts(w.name, w.job)
		var without []string
		for _, name := range names {
			if err != nil {
				break
			}
			if j, there, err = c.lastRun(ctx, *w, name, source); there {
				parts = append(parts, j)
			} else {
				without = append(without, name)
			}
		}
		var silent *noAnswer
		// Else runs go on here meanwhile, and so does this. Parts never run here.
		if err != nil && (!errors.As(err, &silent) || !found || names != nil) {
			return a.fail(exitCode(err), err)
		}
		// A run of the job itself repeated what the parts before it left, unless one
		// of them ran later.
		switch {
		case found && !slices.ContainsFunc(parts, func(j model.Job) bool { return !last.Finished.After(j.Finished) }):
			parts = nil
		case len(parts) > 0 && without != nil:
			return refuse("%s has no finished run from this folder with a result of its tests", strings.Join(without, ", "))
		}
	}
	runs := parts
	if len(parts) == 0 {
		if !found {
			return refuse("job %s has no finished run from this folder with a result of its tests", w.name)
		}
		runs = []model.Job{last}
	} else if err := sameRun(w.name, parts); err != nil {
		return refuse("%w", err)
	}
	var from []string
	failed := 0
	seen := map[[2]string]bool{}
	for _, j := range runs {
		j.Outcome.Bound()
		plainJob(&j)
		t := j.Outcome.Tests
		switch {
		case t == nil || t.Incomplete:
			return refuse("the failed tests in the result of job %s may not be all of them", j.ID)
		case t.Failed > len(t.Failures):
			return refuse("%d tests failed in job %s, and only the first %d are kept", t.Failed, j.ID, len(t.Failures))
		case t.Failed > 0:
			from = append(from, j.ID)
		}
		failed += t.Failed
		for _, f := range t.Failures {
			// Tests of two files can share a key: then both have to run.
			if id := [2]string{f.Key, f.File}; f.Key == "" || !seen[id] {
				seen[id] = true
				w.only = append(w.only, model.Failure{Package: f.Package, Test: f.Test, File: f.File, Key: f.Key, Cut: f.Cut, Suite: f.Suite})
			}
		}
	}
	if failed == 0 {
		if len(parts) > 0 {
			return refuse("the last run of %s from this folder has no failed test", w.name)
		}
		return refuse("job %s, the last run of %s from this folder, has no failed test", last.ID, w.name)
	}
	which := "job " + strings.Join(from, ", ")
	if len(from) > 1 {
		which = "jobs " + strings.Join(from, ", ")
	}
	// The coordinator takes no more than an outcome can hold.
	asked := model.Outcome{Tests: &model.Tests{Failures: w.only}}
	if asked.Bound(); len(asked.Tests.Failures) < len(w.only) {
		return refuse("%d tests failed in %s, too many to repeat them alone", len(w.only), which)
	}
	// Here, before anything is sent, and again where it runs.
	if w.job.Suite.Type == config.SuiteJUnit {
		if _, _, err := report.Rerun(w.job.Suite, w.job.Cwd, w.only); err != nil {
			return refuse("cannot repeat the failed tests of %s: %w", which, err)
		}
	}
	a.notice("repeating the %s that failed in %s", model.Count(len(w.only), "test"), which)
	return model.ExitOK
}

// lastRun is the last run of a job, or of a part of it, from a folder, if there is
// one that has a result of its tests.
func (c *client) lastRun(ctx context.Context, w work, name, source string) (j model.Job, found bool, err error) {
	q := url.Values{"project": {w.Name}, "name": {name}, "source": {source}}
	err = c.call(ctx, callLimit, "GET", "/v1/last-run?"+q.Encode(), nil, &j)
	if unknown(err) {
		return model.Job{}, false, nil
	}
	return j, err == nil, err
}

// sameRun says why the last runs of the parts of a job do not make one of it: with
// a part of an earlier code, a test that fails now could be in none of them.
func sameRun(name string, jobs []model.Job) error {
	parts := make([]part, len(jobs))
	for i, j := range jobs {
		parts[i] = part{id: j.ID, view: api.JobView{Job: j}}
		if j.SnapshotID == "" || j.SnapshotID != jobs[0].SnapshotID {
			return fmt.Errorf("the last runs of the parts of %s are not on the same code, such as jobs %s and %s: one did not end, or has no result", name, jobs[0].ID, j.ID)
		}
	}
	all := shardedAmong(parts)
	if len(all) != 1 || all[0].base != name || len(all[0].parts) != len(jobs) {
		return fmt.Errorf("the coordinator does not answer with the parts of %s", name)
	}
	return all[0].complete()
}

// lastLocal is the last run of the job from this folder that this machine did
// without the coordinator, if it has a result of its tests.
func (a *App) lastLocal(w work, source string) (model.Job, bool) {
	entries, _ := os.ReadDir(filepath.Join(a.Home, "runs"))
	for _, e := range slices.Backward(entries) { // the id is the time it started
		if !strings.HasPrefix(e.Name(), localPrefix) {
			continue
		}
		var v api.JobView
		b, err := nowait.ReadFile(filepath.Join(a.Home, "runs", e.Name(), "job.json"))
		if err != nil || json.Unmarshal(b, &v) != nil {
			continue // killed, or it has just started
		}
		j := v.Job
		if j.Project == w.Name && j.Name == w.name && j.Source == source && j.Outcome.Tests != nil &&
			(j.State == model.JobSucceeded || j.State == model.JobFailed) {
			return j, true
		}
	}
	return model.Job{}, false
}
