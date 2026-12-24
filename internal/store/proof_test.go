package store

import (
	"encoding/json"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

var junit = config.Job{Suite: &config.Suite{Type: config.SuiteJUnit}}

func reported(t model.Tests) model.Outcome { return model.Outcome{Success: true, Tests: &t} }

func TestSuccessNeedsItsTests(t *testing.T) {
	cases := map[string]struct {
		spec    config.Job
		only    bool
		o       model.Outcome
		refused bool
	}{
		"no tests":        {spec: junit, o: model.Outcome{Success: true}, refused: true},
		"none executed":   {spec: junit, o: reported(model.Tests{}), refused: true},
		"failed tests":    {spec: junit, o: reported(model.Tests{Executed: 9, Failed: 5}), refused: true},
		"a failure":       {spec: junit, o: reported(model.Tests{Executed: 9, Failures: []model.Failure{{Test: "x"}}}), refused: true},
		"a problem":       {spec: junit, o: reported(model.Tests{Executed: 9, Problems: []string{"no report"}}), refused: true},
		"incomplete":      {spec: junit, o: reported(model.Tests{Executed: 9, Incomplete: true}), refused: true},
		"exit code 1":     {spec: never, o: model.Outcome{Success: true, ExitCode: 1}, refused: true},
		"exit 1, a suite": {spec: junit, o: model.Outcome{Success: true, ExitCode: 1, Tests: &model.Tests{Executed: 1}}, refused: true},

		"skipped and warnings": {spec: junit, o: reported(model.Tests{Executed: 1, Skipped: 200, Warnings: 3})},
		"no suite":             {spec: config.Job{Run: "true"}, o: model.Outcome{Success: true}},
		"some of the tests": {spec: junit, only: true,
			o: model.Outcome{Success: true, Partial: true, Tests: &model.Tests{Executed: 1}}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			j := NewJob{Spec: c.spec}
			if c.only {
				j.Only = []model.Failure{{Test: "x"}}
			}
			id := e.enqueue(j)
			lease := e.start(id, "n1")
			o := c.o
			o.Tools = map[string]string{"go": "1.26"}
			e.complete("n1", lease, o)
			e.checkInvariants()
			if !c.refused {
				e.wantJob(id, model.JobSucceeded)
				if e.job(id).Outcome.Partial != c.only {
					t.Errorf("partial = %v", !c.only)
				}
				return
			}
			if e.job(id).State == model.JobSucceeded {
				t.Fatal("the job succeeded")
			}
			got := e.attempt(lease)
			var recorded string
			e.must(e.s.db.QueryRow(`SELECT outcome FROM attempts WHERE lease = ?`, lease).Scan(&recorded))
			why := "reported a success that its tests do not show"
			if o.ExitCode != 0 {
				why = "reported a success with exit code 1"
			}
			var r model.Outcome
			e.must(json.Unmarshal([]byte(recorded), &r))
			if got.Cause != model.CauseTool || r.Success || r.ExitCode != model.ExitInfra || r.Stage != "verify" ||
				r.Reason != "node n1 "+why ||
				(r.Tests == nil) != (o.Tests == nil) || r.Tools["go"] != "1.26" {
				t.Errorf("attempt %s: %+v", got.Cause, r)
			}
		})
	}
}

func TestUnprovedSuccessTwice(t *testing.T) {
	bad := reported(model.Tests{Executed: 9, Failed: 5})
	for _, retry := range []string{"", config.RetryNever} {
		t.Run("retry "+retry, func(t *testing.T) {
			e := newEnv(t)
			spec := junit
			spec.Retry = retry
			id := e.enqueue(NewJob{Spec: spec})
			lease := e.start(id, "n1")
			e.complete("n1", lease, bad)
			e.complete("n1", lease, bad) // the answer got lost
			e.checkInvariants()
			if n := e.s.Counters().Failed[model.CauseTool]; n != 1 {
				t.Errorf("failures counted: %d", n)
			}
			e.wantLost(e.s.Complete(t.Context(), "n1", lease, reported(model.Tests{Executed: 9})))
			if retry != config.RetryNever {
				e.wantJob(id, model.JobQueued)
				return
			}
			e.wantJob(id, model.JobInfraFailed)
			if code := e.job(id).Outcome.ExitCode; code != model.ExitInfra {
				t.Errorf("exit code %d", code)
			}
		})
	}
}
