package store

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

func (e *env) finish(id string, o model.Outcome) string {
	e.t.Helper()
	e.clk.add(time.Second)
	e.complete("n1", e.start(id, "n1"), o)
	return id
}

func TestLastRunOfAFolder(t *testing.T) {
	e := newEnv(t)
	j := NewJob{Project: "p", Name: "test", Submitter: "a", Source: "s", Commit: "c1", Dirty: true,
		Only: []model.Failure{{Test: "t", Key: "k"}}}
	failed := model.Outcome{Cause: model.CauseCommand, ExitCode: 1, Tests: &model.Tests{Failed: 1}}
	last := func(j NewJob) string {
		t.Helper()
		got, err := e.s.LastRun(t.Context(), j.Submitter, j.Project, j.Name, j.Source)
		if errors.Is(err, ErrNotFound) {
			return ""
		}
		e.must(err)
		return got.ID
	}
	if got := last(j); got != "" {
		t.Errorf("job %s of an empty database", got)
	}
	first := e.finish(e.enqueue(j), failed)
	if got := e.job(first); got.Commit != "c1" || !got.Dirty || !reflect.DeepEqual(got.Only, j.Only) || !got.Outcome.Partial {
		t.Errorf("%+v", got)
	}
	// These say nothing about the tests of this folder.
	e.must(e.s.Cancel(t.Context(), e.enqueue(j)))
	e.finish(e.enqueue(j), model.Outcome{Cause: model.CauseConfig, ExitCode: 4})
	e.enqueue(j)
	for _, change := range []func(*NewJob){func(j *NewJob) { j.Project = "q" }, func(j *NewJob) { j.Name = "x" },
		func(j *NewJob) { j.Submitter = "b" }, func(j *NewJob) { j.Source = "x" }} {
		other := j
		change(&other)
		id := e.finish(e.enqueue(other), failed)
		if got := last(other); got != id {
			t.Errorf("last is %s, want %s", got, id)
		}
	}
	if got := last(j); got != first {
		t.Errorf("last is %s, want %s", got, first)
	}
	if id := e.finish(e.enqueue(j), model.Outcome{Success: true, Tests: &model.Tests{}}); last(j) != id {
		t.Errorf("last is %s, want the green %s", last(j), id)
	}
}

func TestBases(t *testing.T) {
	e := newEnv(t)
	base := NewJob{Project: "p", Name: "test", Commit: "c1"}
	red := model.Outcome{Cause: model.CauseCommand, ExitCode: 1}
	want := []string{e.finish(e.enqueue(base), red), e.finish(e.enqueue(base), model.Outcome{Success: true})}
	for _, change := range []func(*NewJob){func(j *NewJob) { j.Project = "q" }, func(j *NewJob) { j.Name = "x" },
		func(j *NewJob) { j.Commit = "c2" }, func(j *NewJob) { j.Commit = "" }, func(j *NewJob) { j.Dirty = true },
		func(j *NewJob) { j.Only = []model.Failure{{Test: "t"}} }} {
		other := base
		change(&other)
		e.finish(e.enqueue(other), red)
	}
	e.finish(e.enqueue(base), model.Outcome{Cause: model.CauseTimeout, ExitCode: 2})
	job := base
	job.Dirty = true
	id := e.finish(e.enqueue(job), red)
	e.finish(e.enqueue(base), red) // later than the job
	got, err := e.s.Bases(t.Context(), e.job(id))
	e.must(err)
	if len(got) != 2 || got[0].ID != want[1] || got[1].ID != want[0] {
		t.Errorf("%d bases: %+v", len(got), got)
	}
	job.Commit = ""
	if got, err := e.s.Bases(t.Context(), e.job(e.finish(e.enqueue(job), red))); err != nil || len(got) != 0 {
		t.Errorf("%d bases without a commit, %v", len(got), err)
	}
}

// The jobs of an earlier version stay readable, and are no base for anything.
func TestJobsBeforeTheComparison(t *testing.T) {
	e := newEnv(t)
	e.must(e.s.Close())
	path := e.path + ".old"
	s, err := open(path, e.clk.now, migrations[:2], "")
	e.must(err)
	_, err = s.db.Exec(`INSERT INTO jobs (project, name, snapshot_id, key, idempotency_key, submitter, source, setup, forced_node, fresh, spec,
		state, wait_since, outcome, created, finished) VALUES ('p', 'test', 's', 'k', '', 'a', 'w', '', '', 0, '{}', 'failed', 1, '{"exit_code":1,"tests":{"failed":1}}', 1, 2)`)
	e.must(err)
	e.must(s.Close())
	e.s, err = OpenUnsynced(path, e.clk.now)
	e.must(err)
	if j := e.job("1"); j.Commit != "" || !j.Dirty || j.Only != nil || j.Outcome.Partial {
		t.Errorf("%+v", j)
	}
	if j, err := e.s.LastRun(t.Context(), "local", "p", "test", "w"); err != nil || j.ID != "1" {
		t.Errorf("%+v %v", j, err)
	}
	if _, err := e.s.LastRun(t.Context(), "a", "p", "test", "w"); !errors.Is(err, ErrNotFound) {
		t.Errorf("still of the old submitter: %v", err)
	}
}
