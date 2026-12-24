package store

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

func TestCancelReachesWhatTheNameCovers(t *testing.T) {
	e := newEnv(t)
	of := func(who string) string { return e.enqueue(NewJob{Project: "web", Name: "test", Submitter: who}) }
	if err := e.s.CancelOwn(t.Context(), of("ana"), "ana.agent"); !errors.Is(err, ErrNotOwner) {
		t.Errorf("ana.agent cancels for ana: %v", err)
	}
	if err := e.s.CancelOwn(t.Context(), of("anna"), "ana"); !errors.Is(err, ErrNotOwner) {
		t.Errorf("ana cancels for anna: %v", err)
	}
	e.must(e.s.CancelOwn(t.Context(), of("ana.agent"), "ana"))
}

func TestRevokingEndsTheJobs(t *testing.T) {
	e := newEnv(t)
	for _, name := range []string{"ana", "ana.agent", "bob"} {
		e.access(name, model.RoleUser, 0)
	}
	of := func(who string) string { return e.enqueue(NewJob{Project: "web", Name: who, Submitter: who}) }
	running, queued, other, child := of("ana"), of("ana"), of("bob"), of("ana.agent")
	lease := e.start(running, "n1")
	r := e.revoke("ana")
	if !slices.Equal(r.Jobs, []string{running, queued}) || !slices.Equal(r.Others, []string{"ana.agent"}) {
		t.Errorf("%+v", r)
	}
	for id, want := range map[string]model.JobState{running: model.JobCancelled, queued: model.JobCancelled,
		other: model.JobQueued, child: model.JobQueued} {
		j, err := e.s.Job(t.Context(), id)
		e.must(err)
		if j.State != want {
			t.Errorf("job %s is %s, want %s", id, j.State, want)
		}
	}
	if stop := e.beat("n1", lease); !slices.Equal(stop, []string{lease}) {
		t.Errorf("the node goes on: %v", stop)
	}
	events, _, err := e.s.Audit(t.Context(), time.Time{}, time.Time{}, 100)
	e.must(err)
	var cancelled []string
	for _, ev := range events {
		if ev.Action == "job.cancelled" && ev.Who == "access:root" {
			cancelled = append(cancelled, ev.Object)
		}
	}
	if !slices.Equal(cancelled, []string{"job:" + running, "job:" + queued}) {
		t.Errorf("audit: %v", cancelled)
	}
	e.checkInvariants()
}

// Both orders of a submission and a revocation: the job stored first is cancelled
// (above), and the one that comes after is not stored.
func TestARevokedAccessStoresNoJob(t *testing.T) {
	e := newEnv(t)
	e.access("ana", model.RoleUser, 0)
	e.access("tmp", model.RoleUser, time.Hour)
	job := NewJob{Project: "web", Name: "test", Submitter: "ana", IdempotencyKey: "once", Key: "same"}
	first := e.enqueue(job)
	if r := e.revoke("ana"); !slices.Equal(r.Jobs, []string{first}) {
		t.Errorf("%+v", r)
	}
	for _, j := range []NewJob{job, {Project: "web", Name: "test", Submitter: "ana", Fresh: true}} {
		if id, _, err := e.s.Enqueue(As(t.Context(), "access:ana"), j); !errors.Is(err, ErrRevoked) {
			t.Errorf("job %q: %v", id, err)
		}
	}
	if queued, running, err := e.s.Counts(t.Context()); err != nil || queued+running != 0 {
		t.Error(queued, running, err)
	}
	e.clk.add(2 * time.Hour) // expiry changes nothing for jobs on their way
	e.enqueue(NewJob{Project: "web", Name: "test", Submitter: "tmp"})
}

func TestRevokingNamesTheNodesLeftToNobody(t *testing.T) {
	e := newEnv(t)
	for _, name := range []string{"ana.agent", "ana.2", "bob"} {
		e.access(name, model.RoleUser, 0)
	}
	only := func(node string, names ...string) {
		_, err := e.s.Heartbeat(t.Context(), node, model.NodeInfo{Limits: model.NodeLimits{Only: names}}, nil, nil, "")
		e.must(err)
	}
	only("n1", "ana")
	only("n2", "ana.2", "bob")
	only("n3", "carl") // had nobody before: no news
	if r := e.revoke("ana.agent"); len(r.Nodes) != 0 {
		t.Errorf("ana.2 is still there: %+v", r)
	}
	if r := e.revoke("ana.2"); !slices.Equal(r.Nodes, []string{"n1"}) || r.Others != nil {
		t.Errorf("%+v", r)
	}
}
