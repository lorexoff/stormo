package server

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// compare marks each failed test of a finished job as new or known: whether it
// failed too in the last complete run of the same suite on the same commit
// without changes. It returns nil if there is nothing to compare. In doubt there
// is no comparison, or no status for that failure: it must never be called known
// by mistake.
func (c *Core) compare(ctx context.Context, j *model.Job) (*api.Comparison, error) {
	t := j.Outcome.Tests
	if t == nil || len(t.Failures) == 0 {
		return nil, nil
	}
	for i := range t.Failures {
		t.Failures[i].Status = "" // not for the node to say
	}
	out := &api.Comparison{Commit: j.Commit}
	switch {
	case j.Commit == "":
		out.Reason = "the commit of this run is not known"
		return out, nil
	case !j.Dirty:
		out.Reason = "this run has no changes since its commit, so there is nothing to compare it with"
		return out, nil
	case !named(t):
		out.Reason = "the node runs an older stormo, which does not tell the tests apart"
		return out, nil
	}
	bases, err := c.store.Bases(ctx, *j)
	if err != nil {
		return nil, err
	}
	for _, base := range bases {
		b := base.Outcome.Tests
		if b == nil || b.Incomplete || b.Failed != len(b.Failures) || !named(b) || !sameSuite(j.Spec, base.Spec) {
			continue
		}
		before, now := byKey(b.Failures), byKey(t.Failures)
		out.Available, out.Base = true, base.ID
		for i := range t.Failures {
			f := &t.Failures[i]
			failed, there := before[f.Key]
			switch {
			case failed.Shared || now[f.Key].Shared: // maybe the other one
				out.Unclear++
			case there:
				f.Status = model.StatusKnown
				out.Known++
			default:
				f.Status = model.StatusNew
				out.New++
			}
		}
		return out, nil
	}
	out.Reason = "no complete run of this suite on this commit without changes"
	if len(bases) > 0 { // the commit is the same: another run of it would say the same
		out.Base = bases[0].ID
		out.Reason = "job " + out.Base + ", a run of this commit without changes, is of another suite, or does not tell all of its failures"
	}
	return out, nil
}

// byKey finds a failure by its key. Two of them in the list share it for sure.
func byKey(all []model.Failure) map[string]model.Failure {
	out := map[string]model.Failure{}
	for _, f := range all {
		_, twice := out[f.Key]
		f.Shared = f.Shared || twice
		out[f.Key] = f
	}
	return out
}

func named(t *model.Tests) bool {
	for _, f := range t.Failures {
		if f.Key == "" {
			return false
		}
	}
	return true
}

// sameSuite tells whether two jobs run the same tests in the same way.
func sameSuite(a, b config.Job) bool {
	what := func(j config.Job) []byte {
		if j.Suite == nil {
			return nil
		}
		s := *j.Suite
		s.Rerun = ""
		out, _ := json.Marshal([]any{s, j.Cwd, j.Env}) // it never fails
		return out
	}
	x := what(a)
	return x != nil && bytes.Equal(x, what(b))
}
