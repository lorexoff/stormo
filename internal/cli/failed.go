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
	"github.com/lorexoff/stormo/internal/report"
)

// onlyFailed limits w to the tests that failed in the last run of the job from
// this folder: all of them, or it says why not and returns another code than
// ExitOK.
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
	if !w.staysHere() {
		c, ok := a.client()
		if !ok {
			return model.ExitConfig
		}
		q := url.Values{"project": {w.Name}, "name": {w.name}, "source": {source}}
		var j model.Job
		err := c.call(ctx, callLimit, "GET", "/v1/last-run?"+q.Encode(), nil, &j)
		var silent *noAnswer
		switch {
		case err == nil:
			// limit: two clocks; a run is seldom so close to one on the other side.
			if !found || j.Finished.After(last.Finished) {
				last, found = j, true
			}
		case unknown(err):
		case errors.As(err, &silent) && found: // runs go on here meanwhile, and so does this
		default:
			return a.fail(exitCode(err), err)
		}
	}
	if !found {
		return refuse("job %s has no finished run from this folder with a result of its tests", w.name)
	}
	last.Outcome.Bound()
	plainJob(&last)
	t := last.Outcome.Tests
	switch {
	case t == nil || t.Incomplete:
		return refuse("the failed tests in the result of job %s may not be all of them", last.ID)
	case t.Failed == 0:
		return refuse("job %s, the last run of %s from this folder, has no failed test", last.ID, w.name)
	case t.Failed > len(t.Failures):
		return refuse("%d tests failed in job %s, and only the first %d are kept", t.Failed, last.ID, len(t.Failures))
	}
	seen := map[[2]string]bool{}
	for _, f := range t.Failures {
		// Tests of two files can share a key: then both have to run.
		if id := [2]string{f.Key, f.File}; f.Key == "" || !seen[id] {
			seen[id] = true
			w.only = append(w.only, model.Failure{Package: f.Package, Test: f.Test, File: f.File, Key: f.Key, Cut: f.Cut, Suite: f.Suite})
		}
	}
	// Here, before anything is sent, and again where it runs.
	if w.job.Suite.Type == config.SuiteJUnit {
		if _, _, err := report.Rerun(w.job.Suite, w.job.Cwd, w.only); err != nil {
			return refuse("cannot repeat the failed tests of job %s: %w", last.ID, err)
		}
	}
	a.notice("repeating the %s that failed in job %s", model.Count(len(w.only), "test"), last.ID)
	return model.ExitOK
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
		b, err := os.ReadFile(filepath.Join(a.Home, "runs", e.Name(), "job.json"))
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
