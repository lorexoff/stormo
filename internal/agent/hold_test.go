package agent

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/live"
	"github.com/lorexoff/stormo/internal/model"
)

// state waits until the agent of a home says what ok wants.
func state(t *testing.T, home, what string, ok func(live.Agent) bool) (last live.Agent) {
	t.Helper()
	eventually(t, what, func() bool {
		s, err := live.ReadAgent(home)
		last = s
		return err == nil && ok(s)
	})
	return last
}

// Once the state says that the agent is held and idle, no job starts until the
// hold is gone, whatever is in the queue and on its way.
func TestNoJobStartsWhileHeld(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		cfg := c.config()
		cfg.Home, cfg.HeartbeatEvery = t.TempDir(), time.Second
		c.start(cfg)
		eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
		marks := t.TempDir()
		ran := func() int {
			files, err := os.ReadDir(marks)
			must(t, err)
			return len(files)
		}
		sent := 0
		submit := func() {
			sent++
			c.submit(config.Job{Run: fmt.Sprintf("touch %s/%d", marks, sent)})
		}
		for round := range 6 {
			for range 3 {
				submit()
			}
			time.Sleep(time.Duration(round%4) * time.Millisecond) // the hold comes at different moments
			h, err := live.TakeHold(cfg.Home)
			must(t, err)
			for end := time.Now().Add(2 * pollLimit); ; time.Sleep(100 * time.Millisecond) {
				if s, err := live.ReadAgent(cfg.Home); err == nil && s.Idle(h) {
					break
				}
				if time.Now().After(end) {
					t.Fatal("never held and idle")
				}
			}
			before, confirmed := ran(), len(c.got("/confirm"))
			submit()
			time.Sleep(2 * time.Minute) // also a job that was refused is offered again by then
			if s, err := live.ReadAgent(cfg.Home); err != nil || !s.Idle(h) {
				t.Fatalf("%+v, %v", s, err)
			}
			if ran() != before || len(c.got("/confirm")) != confirmed {
				t.Fatalf("round %d: %d jobs started while held", round, ran()-before)
			}
			h.Free()
			eventually(t, "every job", func() bool { return ran() == sent })
		}
	})
}

// A job that is being confirmed when the hold begins starts, and the state does not
// say that the agent is held before it counts that job.
func TestHoldDuringAConfirmation(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		cfg := c.config()
		cfg.Home, cfg.HeartbeatEvery = t.TempDir(), time.Second
		holds := make(chan *live.Hold, 1)
		c.hook(func(_ http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/confirm") {
				return false
			}
			h, err := live.TakeHold(cfg.Home)
			if err != nil {
				t.Error(err)
				return false
			}
			time.Sleep(5 * time.Second) // heartbeats and looks go on
			if s, err := live.ReadAgent(cfg.Home); err != nil || s.Held != "" {
				t.Errorf("held with a job that is about to start: %+v, %v", s, err)
			}
			holds <- h
			return false
		})
		c.start(cfg)
		eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
		if j := c.finished(c.submit(config.Job{Run: "true"})); j.State != model.JobSucceeded {
			t.Errorf("%s %+v", j.State, j.Outcome)
		}
		h := <-holds
		defer h.Free()
		state(t, cfg.Home, "held and idle", func(s live.Agent) bool { return s.Idle(h) })
	})
}

// A job that comes to the request for work still open when the hold begins is left
// to the others, and has lost no attempt.
func TestHoldRefusesTheJobOnItsWay(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		cfg := c.config()
		cfg.Home, cfg.HeartbeatEvery = t.TempDir(), time.Second
		c.start(cfg)
		eventually(t, "a request for work", func() bool { return len(c.got("/poll")) > 0 })
		h, err := live.TakeHold(cfg.Home)
		must(t, err)
		id := c.submit(config.Job{Run: "true", Retry: config.RetryNever})
		time.Sleep(time.Minute)
		if n := len(c.got("/confirm")); n != 0 || c.startedAttempts(id) != 0 {
			t.Errorf("%d confirmations, %d attempts", n, c.startedAttempts(id))
		}
		h.Free()
		time.Sleep(offeredAgain)
		if j := c.job(id).Job; j.State != model.JobSucceeded || c.startedAttempts(id) != 1 {
			t.Errorf("%s after %d attempts: %s", j.State, c.startedAttempts(id), j.WaitReason)
		}
	})
}

// The hold ends with its process, however it ends. An agent that starts meanwhile
// is held from the first moment, also without a coordinator that answers.
func TestHoldEndsWithItsProcess(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	cfg.Home = t.TempDir()
	exe, err := os.Executable()
	must(t, err)
	holder := exec.Command(exe)
	holder.Env = append(os.Environ(), "STORMO_TEST_HOLD="+cfg.Home)
	must(t, holder.Start())
	t.Cleanup(func() { _ = holder.Process.Kill(); _ = holder.Wait() })
	eventually(t, "the hold", func() bool { id, held := live.Held(cfg.Home); return held && id != "" })

	c.start(cfg)
	id := c.submit(config.Job{Run: "true"})
	state(t, cfg.Home, "held", func(s live.Agent) bool { return s.Held != "" })
	if n := len(c.got("/poll")); n != 0 {
		t.Errorf("%d requests for work", n)
	}
	must(t, holder.Process.Kill())
	if j := c.finished(id); j.State != model.JobSucceeded {
		t.Errorf("%s %+v", j.State, j.Outcome)
	}
}

func TestAgentTellsItsState(t *testing.T) {
	c := newCoordinator(t)
	var version atomic.Value
	version.Store("v0.3.1")
	c.hook(func(w http.ResponseWriter, _ *http.Request) bool {
		if v := version.Load().(string); v != "" {
			w.Header().Set(api.HeaderVersion, v)
		}
		return false
	})
	cfg := c.config()
	cfg.Home, cfg.Version = t.TempDir(), "v0.3.0"
	began := time.Now()
	c.start(cfg)
	s := state(t, cfg.Home, "a heartbeat", func(s live.Agent) bool { return !s.Heartbeat.IsZero() })
	if s.Version != "v0.3.0" || s.PID != os.Getpid() || s.Coordinator != "v0.3.1" || s.Jobs != 0 || s.Heartbeat.Before(began.Round(0)) {
		t.Errorf("%+v", s)
	}
	gate := filepath.Join(t.TempDir(), "gate")
	id := c.submit(config.Job{Run: "while [ ! -e " + gate + " ]; do sleep 0.05; done"})
	state(t, cfg.Home, "the job", func(s live.Agent) bool { return s.Jobs == 1 })
	must(t, os.WriteFile(gate, nil, 0o600))
	c.finished(id)
	state(t, cfg.Home, "no job", func(s live.Agent) bool { return s.Jobs == 0 })

	version.Store("") // it went back to an earlier version
	state(t, cfg.Home, "no version", func(s live.Agent) bool { return s.Coordinator == "" })

	c.refuse("/heartbeat", http.StatusServiceUnavailable, model.ExitInfra)
	time.Sleep(10 * cfg.HeartbeatEvery)
	last := state(t, cfg.Home, "the last heartbeat", func(live.Agent) bool { return true })
	time.Sleep(10 * cfg.HeartbeatEvery)
	if s, err := live.ReadAgent(cfg.Home); err != nil || !s.Heartbeat.Equal(last.Heartbeat) {
		t.Errorf("a refused heartbeat counts: %+v, %v", s, err)
	}
}

// A coordinator of another protocol refuses the agent and says its version, which is
// kept: "stormo update" goes there.
func TestAgentKeepsTheVersionOfWhoRefusesIt(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		cfg := c.config()
		cfg.Home, cfg.HeartbeatEvery = t.TempDir(), time.Second
		c.start(cfg)
		eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
		c.hook(func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set(api.HeaderVersion, "v0.4.0")
			answer(w, http.StatusUpgradeRequired, model.ExitConfig)
			return true
		})
		time.Sleep(5 * time.Minute)
		if s, err := live.ReadAgent(cfg.Home); err != nil || s.Coordinator != "v0.4.0" || time.Since(s.Heartbeat) < 4*time.Minute {
			t.Errorf("%+v, %v", s, err)
		}
		n := len(c.beats())
		c.refuse("/", http.StatusUpgradeRequired, model.ExitConfig) // one that says no version
		time.Sleep(5 * time.Minute)
		if s, err := live.ReadAgent(cfg.Home); err != nil || s.Coordinator != "v0.4.0" || len(c.beats()) == n {
			t.Errorf("%+v, %v, %d more requests", s, err, len(c.beats())-n)
		}
	})
}

// A result that is only in memory would be lost with the agent: it counts as a job.
func TestUnsavedResultCountsAsAJob(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	cfg.Home = t.TempDir()
	a, err := newAgent(cfg)
	must(t, err)
	defer a.unlock()
	a.attempts["saved"], a.attempts["unsaved"] = &attempt{}, &attempt{unsaved: true}
	defer c.running(a.tellState)()
	state(t, cfg.Home, "one job", func(s live.Agent) bool { return s.Jobs == 1 })
}

// On a full disk, or with a file in the way, the agent does its work and says once
// what is missing. The state comes back by itself.
func TestAgentWorksWithoutItsState(t *testing.T) {
	c := newCoordinator(t)
	var log lockedBuffer
	cfg := c.config()
	cfg.Home, cfg.Log = t.TempDir(), newTextLog(&log)
	inTheWay := filepath.Join(cfg.Home, "run")
	must(t, os.WriteFile(inTheWay, nil, 0o600))
	c.start(cfg)
	eventually(t, "the node", func() bool { return len(c.beats()) > 20 })
	if j := c.finished(c.submit(config.Job{Run: "true"})); j.State != model.JobSucceeded {
		t.Errorf("%s %+v", j.State, j.Outcome)
	}
	if n := strings.Count(log.String(), "cannot say in a file"); n != 1 {
		t.Errorf("said %d times: %s", n, log.String())
	}
	must(t, os.Remove(inTheWay))
	state(t, cfg.Home, "the state", func(live.Agent) bool { return true })
}
