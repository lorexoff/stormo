package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// The limits of a node travel with what it says about itself, and are kept for
// "stormo doctor".
func TestAgentSendsItsLimits(t *testing.T) {
	c := newCoordinator(t)
	free := uint64(1 << 30)
	cfg := c.config()
	cfg.Limits = model.NodeLimits{MinDiskFree: &free, Power: model.PowerIgnore}
	cfg.Detect = func(context.Context) model.NodeInfo {
		info := healthy()
		info.PowerIssues = []string{"closing the lid puts the node to sleep", "running on battery"}
		return info
	}
	stop := c.start(cfg)
	defer stop()
	eventually(t, "a heartbeat", func() bool { return len(c.beats()) > 0 })
	got := c.beats()[0].Info
	if got.Limits.MinDiskFree == nil || *got.Limits.MinDiskFree != free || got.Limits.Power != model.PowerIgnore {
		t.Errorf("sent %+v", got.Limits)
	}
	if !slices.Equal(got.PowerIssues, []string{"closing the lid puts the node to sleep"}) {
		t.Errorf("with ignore, sent %v", got.PowerIssues)
	}
	eventually(t, "the saved limits", func() bool { return SavedLimits(cfg.SpoolDir).Power == model.PowerIgnore })
}

// beatHook changes what the coordinator hears and answers of the list of a node.
func (c *coordinator) beatHook(unheard, repeated bool) {
	c.hook(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/heartbeat") {
			return false
		}
		var req api.HeartbeatRequest
		must(c.t, json.NewDecoder(r.Body).Decode(&req))
		only := req.Info.Limits.Only
		if unheard {
			req.Info.Limits.Only = nil
		}
		res, err := c.core.Heartbeat(r.Context(), "n1", req)
		if err != nil {
			answer(w, http.StatusServiceUnavailable, model.ExitInfra)
			return true
		}
		if res.Only = nil; repeated {
			res.Only = only
		}
		_ = json.NewEncoder(w).Encode(res)
		return true
	})
}

// startedAttempts counts the attempts of a job that began.
func (c *coordinator) startedAttempts(id string) (n int) {
	c.t.Helper()
	for _, a := range c.job(id).Attempts {
		if a.Number > 0 {
			n++
		}
	}
	return n
}

// offeredAgain is when a node has had a job a second time that it did not confirm.
const offeredAgain = model.StartConfirm + model.FailedNodeDelay + 20*time.Second

// The owner of a computer decides whose jobs it runs, whatever the coordinator
// says. A job that is refused has lost nothing: it runs once it may, also one that
// is never tried again.
func TestAgentRefusesTheJobsOfOthers(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		c.beatHook(true, true) // it repeats the list, and does not follow it
		var log lockedBuffer
		cfg := c.config()
		cfg.Log = newTextLog(&log)
		cfg.Limits = model.NodeLimits{Only: []string{"ana"}}
		stop := c.start(cfg)
		mark := filepath.Join(t.TempDir(), "ran")
		eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
		id := c.submit(config.Job{Run: "touch " + mark, Retry: config.RetryNever}) // of the access "test"
		eventually(t, "the refusal", func() bool { return strings.Contains(log.String(), "takes only the jobs of ana") })
		stop()
		if n := len(c.got("/confirm")) + len(c.got("/snapshots/")); n != 0 || c.startedAttempts(id) != 0 || exists(mark) {
			t.Errorf("%d requests about the job, %d attempts", n, c.startedAttempts(id))
		}
		// The same computer, with another list, while the job still waits.
		cfg.Limits.Only = []string{"ana", "test"}
		c.start(cfg)
		time.Sleep(offeredAgain)
		if j := c.job(id).Job; j.State != model.JobSucceeded || c.startedAttempts(id) != 1 || !exists(mark) {
			t.Errorf("%s after %d attempts: %s", j.State, c.startedAttempts(id), j.WaitReason)
		}
	})
}

// A coordinator of an earlier version does not repeat the list, and would give the
// node the jobs of everybody.
func TestAgentWaitsForACoordinatorThatKnowsItsList(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		c.beatHook(true, false)
		var log lockedBuffer
		cfg := c.config()
		cfg.Log = newTextLog(&log)
		cfg.HeartbeatEvery = time.Second
		cfg.Limits = model.NodeLimits{Only: []string{"test"}}
		c.start(cfg)
		eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
		id := c.submit(config.Job{Run: "true"})
		time.Sleep(time.Minute) // which a loop without a pause would never let pass
		if n := len(c.got("/poll")); n != 0 {
			t.Errorf("%d requests for work", n)
		}
		if n := strings.Count(log.String(), "update the coordinator first"); n != 1 {
			t.Errorf("said %d times: %s", n, log.String())
		}
		c.hook(nil) // updated
		if j := c.finished(id); j.State != model.JobSucceeded {
			t.Errorf("%s %+v", j.State, j.Outcome)
		}
	})
}

func TestAgentReadsItsListAgain(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		var log lockedBuffer
		var mu sync.Mutex
		only, broken := []string{"test"}, error(nil)
		set := func(o []string, err error) { mu.Lock(); defer mu.Unlock(); only, broken = o, err }
		cfg := c.config()
		cfg.Log = newTextLog(&log)
		cfg.HeartbeatEvery = time.Second
		cfg.Limits.Only = only
		cfg.Only = func() ([]string, error) { mu.Lock(); defer mu.Unlock(); return only, broken }
		c.start(cfg)
		eventually(t, "a request for work", func() bool { return len(c.got("/poll")) > 0 })
		c.finished(c.submit(config.Job{Run: "true"}))

		// It cannot be read: also a job that comes to the request still open waits,
		// and the coordinator goes on hearing the old list.
		set(nil, errors.New("no such file"))
		id := c.submit(config.Job{Run: "true", Retry: config.RetryNever})
		time.Sleep(2 * time.Second)
		polls := len(c.got("/poll"))
		time.Sleep(40 * time.Second) // longer than a request for work stays open
		if n := len(c.got("/poll")); n != polls || c.startedAttempts(id) != 0 {
			t.Errorf("%d more requests for work, %d attempts", n-polls, c.startedAttempts(id))
		}
		for _, b := range c.beats() {
			if !slices.Equal(b.Info.Limits.Only, []string{"test"}) {
				t.Fatalf("reported %q", b.Info.Limits.Only)
			}
		}
		if n := strings.Count(log.String(), "cannot read whose jobs this node takes"); n != 1 {
			t.Errorf("said %d times: %s", n, log.String())
		}
		set([]string{"test"}, nil)
		time.Sleep(offeredAgain)
		if j := c.job(id).Job; j.State != model.JobSucceeded {
			t.Errorf("%s %+v", j.State, j.Outcome)
		}

		// Another list, without a restart: the coordinator knows it at once.
		set([]string{"ana"}, nil)
		eventually(t, "the new list", func() bool {
			b := c.beats()
			return slices.Equal(b[len(b)-1].Info.Limits.Only, []string{"ana"})
		})
		// It let in ana, whom "test" does not cover.
		if st, err := c.core.Status(t.Context()); err != nil || !st.Nodes[0].Drained {
			t.Errorf("%+v, %v", st.Nodes, err)
		}
	})
}
