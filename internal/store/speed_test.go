package store

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/sched"
)

func (e *env) running(node string, j NewJob) string {
	e.t.Helper()
	j.Project, j.Name = "web", "test"
	return e.start(e.enqueue(j), node)
}

// run is a job of n1 that succeeds after d.
func (e *env) run(j NewJob, d time.Duration) {
	e.t.Helper()
	lease := e.running("n1", j)
	e.clk.add(d)
	e.complete("n1", lease, success)
}

// others records n attempts of another computer, without the time they take.
func (e *env) others(n int) {
	e.t.Helper()
	id := e.enqueue(NewJob{Fresh: true})
	e.must(e.s.write(e.t.Context(), func(t *txn) error {
		for i := range n {
			if err := t.exec(`INSERT INTO attempts (lease, job_id, node_id, state, assigned, expires)
				VALUES (?, ?, 'n3', 'superseded', 0, 0)`, fmt.Sprint("other", i), id); err != nil {
				return err
			}
		}
		return nil
	}))
}

func (e *env) cleanRuns() []time.Duration {
	e.t.Helper()
	got, err := e.s.CleanRuns(e.t.Context())
	e.must(err)
	var took []time.Duration
	for _, r := range got {
		if r.Node != "n1" || r.Job != "web/test" {
			e.t.Errorf("run %+v", r)
		}
		took = append(took, r.Took)
	}
	return took
}

// beside runs a job on n1 for 20 s with another one next to it for d of them.
func (e *env) beside(d time.Duration) {
	e.t.Helper()
	main := e.running("n1", NewJob{})
	other := e.running("n1", NewJob{Fresh: true}) // does not count itself
	e.clk.add(d)
	e.complete("n1", other, success)
	e.clk.add(20*time.Second - d)
	e.complete("n1", main, success)
}

func TestCleanRuns(t *testing.T) {
	const took = 20 * time.Second
	one := []time.Duration{took}
	for name, c := range map[string]struct {
		do   func(e *env)
		want []time.Duration
	}{
		"succeeded": {func(e *env) { e.run(NewJob{}, took) }, one},
		"failed": {func(e *env) {
			lease := e.running("n1", NewJob{})
			e.clk.add(took)
			e.complete("n1", lease, failure(model.CauseCommand))
		}, nil},
		"only some tests": {func(e *env) { e.run(NewJob{Only: []model.Failure{{Test: "t"}}}, took) }, nil},
		"fresh":           {func(e *env) { e.run(NewJob{Fresh: true}, took) }, nil},
		"not over":        {func(e *env) { e.running("n1", NewJob{}); e.clk.add(took) }, nil},
		"no time":         {func(e *env) { e.run(NewJob{}, 0) }, nil},
		"the coordinator slept": {func(e *env) {
			lease := e.running("n1", NewJob{})
			e.sleep(2 * time.Minute)
			e.complete("n1", lease, success)
		}, nil},
		"slept before the start": {func(e *env) {
			e.sweep()
			lease := e.assign(e.enqueue(NewJob{Project: "web", Name: "test"}), "n1")
			e.sleep(2 * time.Minute)
			e.must(e.s.Confirm(e.t.Context(), "n1", lease))
			e.clk.add(took)
			e.complete("n1", lease, success)
		}, one},
		"a timeout of its own": {func(e *env) { e.run(NewJob{Spec: config.Job{Timeout: 5 * time.Minute}}, took) }, one},
		"beside for a quarter": {func(e *env) { e.beside(5 * time.Second) }, one},
		"beside for more":      {func(e *env) { e.beside(5*time.Second + time.Nanosecond) }, nil},
		"two at once count twice": {func(e *env) {
			main := e.running("n1", NewJob{})
			a, b := e.running("n1", NewJob{Fresh: true}), e.running("n1", NewJob{Fresh: true})
			e.clk.add(3 * time.Second)
			e.complete("n1", a, success)
			e.complete("n1", b, success)
			e.clk.add(17 * time.Second)
			e.complete("n1", main, success)
		}, nil},
		"one still live": {func(e *env) {
			main := e.running("n1", NewJob{})
			e.clk.add(took / 2)
			e.running("n1", NewJob{Fresh: true})
			e.clk.add(took / 2)
			e.complete("n1", main, success)
		}, nil},
		"beside on another computer": {func(e *env) {
			e.running("n2", NewJob{Fresh: true})
			e.run(NewJob{}, took)
		}, one},
		"the 41st last attempt": {func(e *env) {
			e.run(NewJob{}, took)
			for range 40 {
				e.run(NewJob{Fresh: true}, took)
			}
		}, nil},
		"the 40th": {func(e *env) {
			e.run(NewJob{}, took)
			for range 39 {
				e.run(NewJob{Fresh: true}, took)
			}
		}, one},
		"assignments that never started": {func(e *env) {
			e.run(NewJob{}, took)
			for range 40 { // each one offered to n1 and let go
				e.assign(e.enqueue(NewJob{Fresh: true}), "n1")
				e.advance(model.StartConfirm)
			}
		}, one},
		"5000 attempts of all ago": {func(e *env) {
			e.run(NewJob{}, took)
			e.others(speedWindow)
		}, nil},
		"one less than 5000 ago": {func(e *env) {
			e.run(NewJob{}, took)
			e.others(speedWindow - 1)
		}, one},
		// Nor is what ran beside looked for further back.
		"beside one of 5000 attempts ago": {func(e *env) {
			e.running("n1", NewJob{Fresh: true})
			e.others(speedWindow)
			e.run(NewJob{}, took)
		}, one},
		"a removed computer": {func(e *env) {
			e.run(NewJob{}, took)
			e.must(e.s.RemoveNode(e.t.Context(), "n1"))
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			c.do(e)
			if got := e.cleanRuns(); !slices.Equal(got, c.want) {
				t.Errorf("%v, want %v", got, c.want)
			}
		})
	}
}

// What status costs with a long history: 200,000 attempts on 5 computers, and one without runs.
func BenchmarkSpeeds(b *testing.B) {
	clk := newClock()
	s, err := OpenUnsynced(b.TempDir()+"/stormo.db", clk.now)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	for n := range 6 {
		if err := s.AddNode(b.Context(), fmt.Sprint("n", n), fmt.Sprint("h", n), false); err != nil {
			b.Fatal(err)
		}
	}
	err = s.write(b.Context(), func(t *txn) error {
		for i := range 200_000 {
			start := int64(i) * int64(time.Minute)
			if err := t.exec(`INSERT INTO jobs (id, project, name, snapshot_id, key, idempotency_key, submitter, source, setup,
				forced_node, fresh, spec, state, wait_since, created) VALUES (?, 'web', ?, '', '', '', '', '', '', '', 0, '{"run":"true"}', 'succeeded', 0, 0)`,
				i+1, fmt.Sprint("job", i%7)); err != nil {
				return err
			}
			if err := t.exec(`INSERT INTO attempts (lease, job_id, node_id, number, state, outcome, assigned, started, expires, deadline, ended)
				VALUES (?, ?, ?, 1, 'done', '{"success":true}', ?, ?, 0, ?, ?)`, fmt.Sprint(i), i+1, fmt.Sprint("n", i%5), start, start,
				start+int64(model.DefaultTimeout+model.DeliveryGrace), start+int64(time.Minute)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		runs, err := s.CleanRuns(b.Context())
		if err != nil || len(sched.Speeds(runs)) != 5 {
			b.Fatal(len(runs), err)
		}
	}
}
