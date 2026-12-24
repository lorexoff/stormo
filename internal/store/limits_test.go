package store

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

func TestAnAccessHasSoManyUnfinishedJobs(t *testing.T) {
	e := newEnv(t)
	of := func(who, key string) NewJob {
		return NewJob{Project: "web", Name: "test", Submitter: who, Key: key, IdempotencyKey: key}
	}
	first := e.enqueue(of("ana", "0"))
	for n := 1; n < MaxUnfinished; n++ {
		e.enqueue(of("ana", fmt.Sprint(n)))
	}
	e.start(first, "n1") // a running one counts too
	if id, _, err := e.s.Enqueue(t.Context(), of("ana", "more")); !errors.Is(err, ErrTooMany) {
		t.Fatalf("job %q: %v", id, err)
	}
	if id, existed, err := e.s.Enqueue(t.Context(), of("ana", "0")); err != nil || !existed || id != first {
		t.Errorf("repeated: %q %v %v", id, existed, err)
	}
	e.enqueue(of("bob", "0"))
	e.must(e.s.Cancel(t.Context(), first))
	e.enqueue(of("ana", "more"))
}

// A request can wait for the database while its access is revoked.
func TestARevokedAccessWritesNothing(t *testing.T) {
	e := newEnv(t)
	for _, name := range []string{"eve", "root"} {
		e.access(name, model.RoleAdmin, 0)
	}
	job := e.enqueue(NewJob{Project: "web", Name: "test", Submitter: "bob"})
	eve := As(t.Context(), "access:eve")
	if _, err := e.s.RevokeAccess(eve, "eve"); err != nil {
		t.Fatalf("her own access: %v", err)
	}
	before := len(e.events())
	for what, write := range map[string]func() error{
		"access": func() error { return e.s.AddAccess(eve, "eve.2", "h", model.RoleAdmin, 0) },
		"code":   func() error { return e.s.AddCode(eve, "h", "n9", false, time.Hour) },
		"drain":  func() error { return e.s.SetDrained(eve, "n1", true) },
		"node":   func() error { return e.s.RemoveNode(eve, "n1") },
		"cancel": func() error { return e.s.Cancel(eve, job) },
		"revoke": func() error { _, err := e.s.RevokeAccess(eve, "root"); return err },
	} {
		if err := write(); !errors.Is(err, ErrRevoked) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if after := len(e.events()); after != before {
		t.Errorf("%d rows more in the audit log", after-before)
	}
	// The name of a node is its own, whatever the accesses are called.
	e.must(e.s.AddNode(t.Context(), "eve", "h-eve", false))
	_, err := e.s.Heartbeat(As(t.Context(), "node:eve"), "eve", model.NodeInfo{}, nil, nil, "")
	e.must(err)
	e.must(e.s.Cancel(t.Context(), job)) // the coordinator's own
}
