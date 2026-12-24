package store

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

func (e *env) node(id string) model.Node {
	e.t.Helper()
	nodes, err := e.s.Nodes(e.t.Context())
	if err != nil {
		e.t.Fatal(err)
	}
	for _, n := range nodes {
		if n.ID == id {
			return n
		}
	}
	e.t.Fatalf("node %s not listed", id)
	return model.Node{}
}

func TestAddNode(t *testing.T) {
	e := newEnv(t) // registers n1, n2, n3 with tokens h-n1, h-n2, h-n3
	ctx := t.Context()
	if err := e.s.AddNode(ctx, "n1", "other", false); !errors.Is(err, ErrExists) {
		t.Errorf("err = %v", err)
	}
	if n, err := e.s.NodeByToken(ctx, "h-n1"); err != nil || n.ID != "n1" {
		t.Errorf("node = %v, %v", n, err)
	}
	if err := e.s.AddNode(ctx, "n1", "other", true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.NodeByToken(ctx, "h-n1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("replaced token still works: %v", err)
	}
	if n, err := e.s.NodeByToken(ctx, "other"); err != nil || n.ID != "n1" {
		t.Errorf("node = %v, %v", n, err)
	}
	if err := e.s.RemoveNode(ctx, "n1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.NodeByToken(ctx, "other"); !errors.Is(err, ErrNotFound) {
		t.Errorf("removed node still known: %v", err)
	}
	if _, err := e.s.Heartbeat(ctx, "n1", model.NodeInfo{}, nil, nil, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("heartbeat of a removed node: %v", err)
	}
	if err := e.s.RemoveNode(ctx, "n1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("second removal: %v", err)
	}
}

func TestDrainUnknownNode(t *testing.T) {
	e := newEnv(t)
	if err := e.s.SetDrained(t.Context(), "nope", true); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
}

func TestResumeAfterDrain(t *testing.T) {
	e := newEnv(t)
	for _, drained := range []bool{true, false} {
		if err := e.s.SetDrained(t.Context(), "n1", drained); err != nil {
			t.Fatal(err)
		}
		e.beat("n1")
		if e.node("n1").Drained != drained {
			t.Errorf("drained != %v after a heartbeat", drained)
		}
	}
}

func TestNodeReportsAndOnline(t *testing.T) {
	e := newEnv(t)
	if n := e.node("n1"); n.Online || !n.LastSeen.IsZero() {
		t.Errorf("never seen but %+v", n)
	}
	info := model.NodeInfo{Arch: "arm64", CPUs: 10, Tools: map[string]string{"go": "1.27"}}
	if _, err := e.s.Heartbeat(t.Context(), "n1", info, []string{"b", "a"}, nil, ""); err != nil {
		t.Fatal(err)
	}
	n := e.node("n1")
	if !n.Online || !reflect.DeepEqual(n.Info, info) || !reflect.DeepEqual(n.Projects, []string{"b", "a"}) {
		t.Errorf("node = %+v", n)
	}
	e.clk.add(model.LeasePeriod)
	if !e.node("n1").Online {
		t.Error("offline within the lease period")
	}
	e.clk.add(time.Second)
	if e.node("n1").Online {
		t.Error("online after the lease period")
	}
}

func TestClockGoingBackDoesNotKeepNodesOnline(t *testing.T) {
	e := newEnv(t)
	e.beat("n1")
	e.advance(time.Hour) // n1 is dead, n2 is not
	e.beat("n2")
	e.sleep(-time.Hour)
	e.sweep()
	for range 24 { // the clock passes the time n1 was last seen at
		if e.node("n1").Online {
			t.Fatal("a dead node is online after the clock went back")
		}
		e.advance(5 * time.Second)
	}
	if e.node("n2").Online {
		t.Error("a node silent since the clock went back is still online")
	}
	e.beat("n1")
	if !e.node("n1").Online {
		t.Error("offline right after a heartbeat")
	}
}

func TestSleepDoesNotMoveLastSeen(t *testing.T) {
	e := newEnv(t)
	e.beat("n1")
	seen := e.node("n1").LastSeen
	e.sleep(5 * time.Hour)
	e.sweep()
	if n := e.node("n1"); !n.LastSeen.Equal(seen) || n.Online {
		t.Errorf("node = %+v", n)
	}
}

func TestNodeCountsAttemptsByWeight(t *testing.T) {
	e := newEnv(t)
	light := config.Job{Run: "true", Weight: config.WeightLight}
	e.assign(e.enqueue(NewJob{Spec: light}), "n1")
	e.start(e.enqueue(NewJob{Spec: light}), "n1")
	e.start(e.enqueue(NewJob{}), "n1")
	if n := e.node("n1"); n.Heavy != 1 || n.Light != 2 {
		t.Errorf("heavy %d, light %d", n.Heavy, n.Light)
	}
	if n := e.node("n2"); n.Heavy != 0 || n.Light != 0 {
		t.Errorf("n2: heavy %d, light %d", n.Heavy, n.Light)
	}
}

// A node that comes back without the lease it had must not look busy with it,
// or a single-node setup waits for the deadline.
func TestSuspectAttemptDoesNotOccupyItsNode(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	old := e.start(id, "n1")
	e.advance(time.Minute)
	e.beat("n1")
	if n := e.node("n1"); !n.Online || n.Heavy != 0 {
		t.Errorf("node = %+v", n)
	}
	lease := e.start(id, "n1")
	e.wantAttempt(old, "superseded", "node_lost")
	e.complete("n1", lease, success)
	e.wantJob(id, "succeeded")
}

// The machine that takes the place of a node is not the old one, and what
// the old one said no longer holds.
func TestReplacedNodeForgetsTheOldMachine(t *testing.T) {
	e := newEnv(t)
	info := model.NodeInfo{OS: []string{"macos"}, CPUs: 8}
	_, err := e.s.Heartbeat(t.Context(), "n1", info, []string{"example"}, nil, "h-n1")
	e.must(err)
	e.must(e.s.SetDrained(t.Context(), "n1", true))
	e.must(e.s.AddNode(t.Context(), "n1", "new", true))
	n := e.node("n1")
	if n.Online || !n.LastSeen.IsZero() || len(n.Info.OS) != 0 || len(n.Projects) != 0 || !n.Drained {
		t.Fatalf("node %+v", n)
	}
	// A heartbeat of the old machine whose token was checked before.
	if _, err := e.s.Heartbeat(t.Context(), "n1", info, []string{"example"}, nil, "h-n1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("old token: %v", err)
	}
	if n := e.node("n1"); n.Online || len(n.Info.OS) != 0 {
		t.Errorf("the old machine was written: %+v", n)
	}
}

// A scheduling pass can hold a list of nodes read before a drain.
func TestDrainedNodeIsNotAssigned(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	e.must(e.s.SetDrained(t.Context(), "n1", true))
	if _, err := e.s.Assign(t.Context(), id, "n1"); !errors.Is(err, ErrNotQueued) {
		t.Fatalf("assigned to a drained node: %v", err)
	}
	e.wantJob(id, model.JobQueued)
}

// The audit log tells changes, not requests.
func TestDrainingTwiceIsOneChange(t *testing.T) {
	e := newEnv(t)
	rows := len(e.events())
	for _, drained := range []bool{false, true, true, true, false, false} {
		e.must(e.s.SetDrained(t.Context(), "n1", drained))
	}
	want := []string{"coordinator node.drained node:n1 ok", "coordinator node.resumed node:n1 ok"}
	if got := e.events()[rows:]; !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
}

// Who asks whether the coordinator works gets an answer also when
// the database has none.
func TestPingHasALimit(t *testing.T) {
	e := newEnv(t)
	e.must(e.s.Ping(t.Context()))
	held, err := e.s.db.Conn(t.Context())
	e.must(err)
	answer := make(chan error, 1)
	go func() { answer <- e.s.Ping(t.Context()) }()
	select {
	case err := <-answer:
		if err == nil {
			t.Error("the database is held, and it answers")
		}
	case <-time.After(10 * time.Second):
		t.Error("no answer")
	}
	e.must(held.Close())
	e.must(e.s.Ping(t.Context()))
}

// Who may use a computer grows only with an administrator.
func TestNodeThatLetsInMoreIsDrained(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	beat := func(only ...string) {
		t.Helper()
		info := model.NodeInfo{OS: []string{"macos"}, Limits: model.NodeLimits{Only: only}}
		if _, err := e.s.Heartbeat(ctx, "n1", info, nil, nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	rows := func(action string) (details []string) {
		events, _, err := e.s.Audit(ctx, time.Time{}, time.Time{}, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range events {
			if ev.Action == action && ev.Object == "node:n1" && ev.Outcome == "ok" {
				details = append(details, ev.Detail)
			}
		}
		return details
	}
	want := func(drained bool, widened ...string) {
		t.Helper()
		if got := rows("node.widened"); e.node("n1").Drained != drained || !slices.Equal(got, widened) {
			t.Fatalf("drained %v, rows %q; want %v, %q", e.node("n1").Drained, got, drained, widened)
		}
	}
	resume := func() {
		t.Helper()
		if err := e.s.SetDrained(ctx, "n1", false); err != nil {
			t.Fatal(err)
		}
	}
	beat("ana", "bob") // never seen before
	beat("ana")
	beat("ana.agent")
	want(false)
	beat("ana")
	first := "ana.agent -> ana"
	want(true, first)
	beat("ana")
	want(true, first)
	resume()
	beat("ana")
	want(false, first)
	beat() // everybody's
	second := "ana -> everybody"
	want(true, first, second)
	beat("ana") // going back does not give it back
	want(true, first, second)

	// One row for each time it is drained, however often the list changes.
	resume()
	for range 10 {
		beat("bob")
		beat("ana")
	}
	third := "ana -> bob"
	want(true, first, second, third)
	resume()

	// Drained by hand, it widens without a row: what gives it back says for whom.
	if err := e.s.SetDrained(ctx, "n1", true); err != nil {
		t.Fatal(err)
	}
	beat()
	want(true, first, second, third)
	resume()
	if got, all := rows("node.resumed"), []string{"for ana", "for ana", "for ana", "for everybody"}; !slices.Equal(got, all) {
		t.Errorf("resumed %q, want %q", got, all)
	}

	// Another machine in its place has a list of its own.
	if err := e.s.AddNode(ctx, "n1", "h2", true); err != nil {
		t.Fatal(err)
	}
	// The machine that was there cannot drain it any more.
	if _, err := e.s.Heartbeat(ctx, "n1", model.NodeInfo{}, nil, nil, "h-n1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v", err)
	}
	beat("bob")
	want(false, first, second, third)
}
