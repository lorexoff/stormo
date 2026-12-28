package live

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// atOnce fails if f waits, as the opening of a pipe does for ever.
func atOnce(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s waits for a pipe", what)
	}
}

func TestStateIsReadBack(t *testing.T) {
	home := t.TempDir()
	if _, err := ReadAgent(home); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("without a file: %v", err)
	}
	self := Self("v0.3.1")
	self.Started = self.Started.Round(0) // the file has no monotonic clock
	must(t, WriteServer(home, Server{Process: self, Ready: true}))
	must(t, WriteAgent(home, Agent{Process: self, Jobs: 2}))
	must(t, WriteAgent(home, Agent{Process: self, Jobs: 1, Held: "x"}))
	s, err := ReadServer(home)
	if err != nil || !s.Ready || s.Version != "v0.3.1" || !s.Started.Equal(self.Started) || !s.Alive() {
		t.Errorf("%+v, %v", s, err)
	}
	a, err := ReadAgent(home)
	if err != nil || a.Jobs != 1 || a.Held != "x" || !a.Heartbeat.IsZero() || !a.Alive() {
		t.Errorf("%+v, %v", a, err)
	}
	left, _ := filepath.Glob(filepath.Join(home, "run", "*"))
	if len(left) != 2 {
		t.Errorf("left %q", left)
	}
	for _, f := range left {
		if info, err := os.Stat(f); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", f, info, err)
		}
	}
	for _, pid := range []int{0, -1} { // a signal to these goes to other processes
		if (Process{PID: pid}).Alive() {
			t.Errorf("process %d is alive", pid)
		}
	}
}

// What a job puts in place of the files is replaced, or refused at once.
func TestPipesAreNotWaitedFor(t *testing.T) {
	home := t.TempDir()
	must(t, errors.Join(os.Mkdir(filepath.Join(home, "run"), 0o700), os.Mkdir(filepath.Join(home, "agent"), 0o700)))
	for _, name := range []string{"run/server.json", "run/agent.json", "run/agent.json.part", "agent/hold"} {
		must(t, syscall.Mkfifo(filepath.Join(home, name), 0o600))
	}
	atOnce(t, "reading", func() {
		if _, err := ReadServer(home); err == nil {
			t.Error("read a server from a pipe")
		}
		if _, err := ReadAgent(home); err == nil {
			t.Error("read an agent from a pipe")
		}
	})
	atOnce(t, "writing", func() {
		if err := errors.Join(WriteServer(home, Server{}), WriteAgent(home, Agent{})); err != nil {
			t.Error(err)
		}
	})
	atOnce(t, "the hold", func() {
		if _, held := Held(home); held {
			t.Error("a pipe holds the agent")
		}
		if h, err := TakeHold(home); err == nil {
			h.Free()
			t.Error("took a pipe")
		}
	})
}

// An old state would be taken for the present one: it goes, if the new one cannot
// be written.
func TestNoStateIsBetterThanAnOldOne(t *testing.T) {
	home := t.TempDir()
	must(t, WriteAgent(home, Agent{Process: Self("v0.3.1")}))
	must(t, os.MkdirAll(filepath.Join(home, "run", "agent.json.part", "x"), 0o700))
	if err := WriteAgent(home, Agent{Process: Self("v0.3.1"), Jobs: 1}); err == nil {
		t.Fatal("written")
	}
	if a, err := ReadAgent(home); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%+v, %v", a, err)
	}
}

func TestHold(t *testing.T) {
	home := t.TempDir()
	if _, held := Held(home); held {
		t.Error("held without a file")
	}
	h, err := TakeHold(home)
	must(t, err)
	if id, held := Held(home); !held || id != h.ID || id == "" {
		t.Errorf("held %v by %q, not by %q", held, id, h.ID)
	}
	if _, err := TakeHold(home); !errors.Is(err, ErrHeld) {
		t.Errorf("taken twice: %v", err)
	}
	h.Free()
	if id, held := Held(home); held {
		t.Errorf("still held by %q", id)
	}

	// The agent looks all the time, and does not get in the way.
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-stop:
				return
			default:
				Held(home)
			}
		}
	}()
	for range 50 {
		again, err := TakeHold(home)
		must(t, err)
		if again.ID == h.ID {
			t.Fatal("the same ID twice")
		}
		again.Free()
	}
	close(stop)
	<-stopped

	now := Agent{Process: Self("v0.3.1"), Held: h.ID}
	busy, other, gone := now, now, now
	busy.Jobs, other.Held, gone.PID = 1, "another", 0
	if !now.Idle(h) || busy.Idle(h) || other.Idle(h) || gone.Idle(h) {
		t.Error("Idle is wrong")
	}
}
