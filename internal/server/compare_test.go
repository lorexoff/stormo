package server

import (
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

const commit = "3f9a1c20b7de3f9a1c20b7de3f9a1c20b7de3f9a"

func broken(names ...string) *model.Tests {
	tests := &model.Tests{Executed: 9, Failed: len(names)}
	for _, n := range names {
		// The node has no say in what is known.
		tests.Failures = append(tests.Failures, model.Failure{Test: n, Key: model.TestKey(n), Status: model.StatusKnown})
	}
	return tests
}

// ran submits a job and ends it with these tests.
func (e *env) ran(r api.SubmitRequest, tests *model.Tests) api.JobView {
	e.t.Helper()
	r.IdempotencyKey = ""
	id := e.submit(r)
	e.clk.add(time.Second)
	e.beat("n1")
	o := model.Outcome{Cause: model.CauseCommand, ExitCode: 1, Stage: "verify", Tests: tests}
	if tests != nil && tests.Failed == 0 {
		o = model.Outcome{Success: true, Tests: tests}
	}
	e.must(e.c.Complete(e.t.Context(), "n1", e.start("n1"), o))
	return e.job(id)
}

func (e *env) suite() (clean, dirty api.SubmitRequest) {
	clean = e.request("test")
	clean.Spec.Run = ""
	clean.Spec.Suite = &config.Suite{Type: config.SuiteJUnit, Run: "x", Reports: []string{"r.xml"}, Rerun: "x {{names}}"}
	clean.Commit = commit
	dirty = clean
	dirty.Dirty = true
	return clean, dirty
}

func statuses(v api.JobView) string {
	var all []string
	for _, f := range v.Job.Outcome.Tests.Failures {
		all = append(all, f.Test+" "+f.Status)
	}
	return strings.Join(all, ", ")
}

func TestFailuresAreNewOrKnown(t *testing.T) {
	e := newEnv(t, "n1")
	clean, dirty := e.suite()
	first := e.ran(clean, broken("old", "twice"))
	if c := first.Comparison; c == nil || c.Available || c.Base != "" || c.Commit != commit || c.Reason == "" {
		t.Errorf("the first run is compared: %+v", c)
	}
	v := e.ran(dirty, broken("old", "twice", "mine", "twice"))
	if c := v.Comparison; c == nil || !c.Available || c.Base != first.Job.ID || c.New != 1 || c.Known != 1 || c.Unclear != 2 || c.Reason != "" {
		t.Errorf("%+v", c)
	}
	// Two tests with one name, of which one failed before: which one is not known.
	if got := statuses(v); got != "old known, twice , mine new, twice " {
		t.Error(got)
	}
	if v.Job.State != model.JobFailed {
		t.Errorf("known failures do not make it %s", v.Job.State)
	}
	// A later base does not change what was said.
	e.ran(clean, broken("old", "twice", "mine"))
	if got := e.job(v.Job.ID); got.Comparison.Base != first.Job.ID {
		t.Errorf("%+v", got.Comparison)
	}
	if v := e.ran(dirty, broken("mine")); statuses(v) != "mine known" {
		t.Error(statuses(v))
	}
	e.ran(clean, broken())
	if v := e.ran(dirty, broken("old")); statuses(v) != "old new" {
		t.Error(statuses(v))
	}
	// Nothing to compare.
	if v := e.ran(dirty, broken()); v.Comparison != nil {
		t.Errorf("%+v", v.Comparison)
	}
	if v := e.ran(dirty, nil); v.Comparison != nil {
		t.Errorf("%+v", v.Comparison)
	}
}

// A run of the commit itself says nothing about who caused a failure, however
// many times it is repeated.
func TestACommitIsNotComparedWithItself(t *testing.T) {
	e := newEnv(t, "n1")
	clean, dirty := e.suite()
	for range 2 {
		v := e.ran(clean, broken("mine"))
		if c := v.Comparison; c == nil || c.Available || c.Base != "" || !strings.Contains(c.Reason, "no changes since its commit") || statuses(v) != "mine " {
			t.Errorf("%+v, %s", c, statuses(v))
		}
	}
	if v := e.ran(dirty, broken("mine")); statuses(v) != "mine known" {
		t.Error(statuses(v))
	}
}

// Of two tests with one name one failed before and the other fails now. Only the
// node knows that there are two: the lists hold one each.
func TestFailureOfATestThatSharesItsName(t *testing.T) {
	for _, shared := range []struct{ base, now bool }{{true, true}, {false, true}, {true, false}} {
		e := newEnv(t, "n1")
		clean, dirty := e.suite()
		before, now := broken("adds", "old"), broken("adds", "old")
		before.Failures[0].Shared, now.Failures[0].Shared = shared.base, shared.now
		e.ran(clean, before)
		v := e.ran(dirty, now)
		if c := v.Comparison; statuses(v) != "adds , old known" || !c.Available || c.New != 0 || c.Known != 1 || c.Unclear != 1 {
			t.Errorf("%+v: %s, %+v", shared, statuses(v), c)
		}
	}
}

// What cannot be compared is never called known, nor new.
func TestNoComparisonWithoutAGoodBase(t *testing.T) {
	for name, c := range map[string]struct {
		base func(*api.SubmitRequest)
		ran  func(*model.Tests)
		job  func(*api.SubmitRequest)
		with func(*model.Tests)
	}{
		"dirty tree":      {base: func(r *api.SubmitRequest) { r.Dirty = true }},
		"another commit":  {base: func(r *api.SubmitRequest) { r.Commit = strings.Repeat("a", 40) }},
		"unknown commit":  {base: func(r *api.SubmitRequest) { r.Commit = "" }, job: func(r *api.SubmitRequest) { r.Commit = "" }},
		"partial":         {base: func(r *api.SubmitRequest) { r.Only = broken("old").Failures }},
		"another suite":   {base: func(r *api.SubmitRequest) { s := *r.Spec.Suite; s.Run = "y"; r.Spec.Suite = &s }},
		"another cwd":     {base: func(r *api.SubmitRequest) { r.Spec.Cwd = "web" }},
		"another env":     {base: func(r *api.SubmitRequest) { r.Spec.Env = map[string]string{"A": "b"} }},
		"incomplete":      {ran: func(t *model.Tests) { t.Incomplete = true }},
		"more failures":   {ran: func(t *model.Tests) { t.Failed = 200 }},
		"no names":        {ran: func(t *model.Tests) { t.Failures[0].Key = "" }},
		"no names of its": {with: func(t *model.Tests) { t.Failures[0].Key = "" }},
	} {
		e := newEnv(t, "n1")
		clean, dirty := e.suite()
		before, now := broken("old"), broken("old")
		for _, change := range []func(*api.SubmitRequest){c.base} {
			if change != nil {
				change(&clean)
			}
		}
		if c.ran != nil {
			c.ran(before)
		}
		if c.job != nil {
			c.job(&dirty)
		}
		if c.with != nil {
			c.with(now)
		}
		e.ran(clean, before)
		v := e.ran(dirty, now)
		if v.Comparison == nil || v.Comparison.Available || v.Comparison.Reason == "" || statuses(v) != "old " {
			t.Errorf("%s: %+v, %s", name, v.Comparison, statuses(v))
			continue
		}
		// Another run of that commit would be no better: it is named.
		useless := c.ran != nil || strings.HasPrefix(name, "another ") && name != "another commit"
		if (v.Comparison.Base == "1") != useless || strings.Contains(v.Comparison.Reason, "job 1") != useless {
			t.Errorf("%s: %+v", name, v.Comparison)
		}
	}
	// How to repeat tests, and how long a job may take, do not change what it says.
	e := newEnv(t, "n1")
	clean, dirty := e.suite()
	s := *clean.Spec.Suite
	s.Rerun, clean.Spec.Timeout = "", time.Minute
	clean.Spec.Suite = &s
	e.ran(clean, broken("old"))
	if v := e.ran(dirty, broken("old")); statuses(v) != "old known" {
		t.Error(statuses(v), v.Comparison)
	}
}

func TestRequestOfSomeTests(t *testing.T) {
	e := newEnv(t, "n1")
	clean, _ := e.suite()
	whole := e.submit(clean)
	some := clean
	some.Only = broken("a").Failures
	if id := e.submit(some); id == whole {
		t.Error("some tests are the same job as all of them")
	}
	e = newEnv(t, "n1")
	some.SnapshotID = e.snapshot("x")
	many := make([]model.Failure, 101)
	for i := range many {
		many[i] = some.Only[0]
	}
	for name, change := range map[string]func(*api.SubmitRequest){
		"suite":  func(r *api.SubmitRequest) { r.Spec.Run, r.Spec.Suite = "x", nil },
		"rerun":  func(r *api.SubmitRequest) { s := *r.Spec.Suite; s.Rerun = ""; r.Spec.Suite = &s },
		"tests":  func(r *api.SubmitRequest) { r.Only = many },
		"tests ": func(r *api.SubmitRequest) { r.Only = []model.Failure{{Test: "a\nb", Key: some.Only[0].Key}} },
		"commit": func(r *api.SubmitRequest) { r.Commit = "$(reboot)" },
	} {
		r := some
		change(&r)
		e.refused(r, model.ExitConfig, strings.TrimSpace(name))
	}
}
