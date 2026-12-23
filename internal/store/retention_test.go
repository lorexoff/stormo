package store

import (
	"errors"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

func TestForgetKeepsWhatIsLiveOrRecent(t *testing.T) {
	const day = 24 * time.Hour
	clk := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s, err := OpenUnsynced(t.TempDir()+"/db", func() time.Time { return clk })
	must(t, err)
	t.Cleanup(func() { _ = s.Close() })
	ctx := t.Context()
	must(t, s.AddNode(ctx, "n1", "h", false))
	add := func(key string) string {
		id, _, err := s.Enqueue(ctx, NewJob{Project: "example", Name: key, Key: key, SnapshotID: key, Submitter: "local"})
		must(t, err)
		return id
	}
	run := func(id string, fail bool) string {
		a, err := s.Assign(ctx, id, "n1")
		must(t, err)
		must(t, s.Confirm(ctx, "n1", a.Lease))
		if fail { // an infrastructure failure: an attempt and a failure row, and queued again
			must(t, s.Complete(ctx, "n1", a.Lease, model.Outcome{Cause: model.CauseDisk}))
		} else {
			must(t, s.Complete(ctx, "n1", a.Lease, model.Outcome{Success: true}))
		}
		return a.Lease
	}
	// days go by as they do while a coordinator runs: no jump
	pass := func(d time.Duration) {
		for ; d > 0; d -= 12 * time.Hour {
			clk = clk.Add(min(d, 12*time.Hour))
			must(t, s.Sweep(ctx))
		}
	}
	old, waiting := add("old"), add("waiting")
	oldLease := run(old, false)
	run(waiting, true)
	pass(100 * day)
	recent := add("recent")
	run(recent, false)
	pass(81 * day)

	_, settled, err := s.Forget(ctx, 180*day, 365*day)
	must(t, err)
	if !settled {
		t.Fatal("not settled without a jump")
	}
	if _, err := s.Job(ctx, old); !errors.Is(err, ErrNotFound) {
		t.Errorf("old job: %v", err)
	}
	if _, err := s.Attempt(ctx, oldLease); !errors.Is(err, ErrNotFound) {
		t.Errorf("old attempt: %v", err)
	}
	if _, err := s.Job(ctx, recent); err != nil {
		t.Errorf("recent job: %v", err)
	}
	if a, err := s.Attempts(ctx, waiting); err != nil || len(a) != 1 {
		t.Errorf("the queued job and its attempt: %d, %v", len(a), err)
	}
	events, _, err := s.Audit(ctx, time.Time{}, time.Time{}, 100)
	must(t, err)
	n := len(events)
	pass(200 * day)
	_, _, err = s.Forget(ctx, 180*day, 365*day)
	must(t, err)
	if events, _, err = s.Audit(ctx, time.Time{}, time.Time{}, 100); err != nil || len(events) == 0 || len(events) >= n {
		t.Errorf("audit: %d events of %d, %v", len(events), n, err)
	}
}

// A clock that jumps ahead, set wrong for example, deletes nothing: for a day of
// running it has the time to be set right.
func TestForgetWaitsAfterAJump(t *testing.T) {
	const day = 24 * time.Hour
	clk := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s, err := OpenUnsynced(t.TempDir()+"/db", func() time.Time { return clk })
	must(t, err)
	t.Cleanup(func() { _ = s.Close() })
	ctx := t.Context()
	id, _, err := s.Enqueue(ctx, NewJob{Project: "example", Name: "j", Key: "k", Submitter: "local"})
	must(t, err)
	must(t, s.Cancel(ctx, id))
	forget := func() bool {
		_, ok, err := s.Forget(ctx, 180*day, 365*day)
		must(t, err)
		return ok
	}
	kept := func() bool {
		_, err := s.Job(ctx, id)
		return err == nil
	}
	clk = clk.Add(400 * day)
	for range 2 {
		if forget() || !kept() {
			t.Fatal("deleted right after a jump")
		}
		clk = clk.Add(11 * time.Hour)
	}
	// Set right: nothing is old any more.
	clk = clk.Add(-400 * day)
	if forget(); !kept() {
		t.Fatal("deleted after the clock was set right")
	}
	// A jump that stays is the time that went by.
	clk = clk.Add(400 * day)
	for range 3 {
		forget()
		clk = clk.Add(11 * time.Hour)
	}
	if !forget() || kept() {
		t.Error("never deleted")
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// A coordinator on a laptop that is used for two hours every other day
// never runs for a whole day after a gap, and still has to delete.
func TestForgetOnALaptopThatIsOftenOff(t *testing.T) {
	const day = 24 * time.Hour
	clk := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s, err := OpenUnsynced(t.TempDir()+"/db", func() time.Time { return clk })
	must(t, err)
	t.Cleanup(func() { _ = s.Close() })
	ctx := t.Context()
	first := clk
	id, _, err := s.Enqueue(ctx, NewJob{Project: "example", Name: "j", Key: "k", Submitter: "local"})
	must(t, err)
	must(t, s.Cancel(ctx, id))
	for clk.Sub(first) < 200*day {
		for range 2 {
			_, _, err := s.Forget(ctx, 180*day, 365*day)
			must(t, err)
			clk = clk.Add(30 * time.Second)
			must(t, s.Sweep(ctx))
		}
		clk = clk.Add(46 * time.Hour)
		if _, err := s.Job(ctx, id); clk.Sub(first) < 180*day && err != nil {
			t.Fatalf("deleted after %s: %v", clk.Sub(first), err)
		}
	}
	if _, err := s.Job(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Errorf("never deleted: %v", err)
	}
}
