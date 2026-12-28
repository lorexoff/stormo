package agent

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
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

func install(t *testing.T, dir, name string) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho it ran\n"), 0o755))
}

// pathFolder is a folder at the start of the PATH.
func pathFolder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func needs(names ...string) config.Job {
	spec := config.Job{Run: names[0], Needs: config.Needs{Tools: map[string]string{}}}
	for _, name := range names {
		spec.Needs.Tools[name] = "*"
	}
	return spec
}

func TestNodeLooksForCommands(t *testing.T) {
	dir := pathFolder(t)
	c := newCoordinator(t)
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	if first := c.beats()[0].Info.Commands; first == nil || len(first) != 0 {
		t.Fatalf("the first heartbeat says %v: missing is for older agents", first)
	}
	install(t, dir, "stormo-test-a")
	if j := c.finished(c.submit(needs("stormo-test-a"))); j.State != model.JobSucceeded {
		t.Fatalf("got %s %+v", j.State, j.Outcome)
	}
	if j := c.finished(c.submit(needs("stormo-test-b"))); j.State != model.JobNoNode || j.Outcome.Reason != "n1: stormo-test-b is not in the PATH of its agent" {
		t.Fatalf("got %s %+v", j.State, j.Outcome)
	}
	install(t, dir, "stormo-test-b") // without starting the agent again
	eventually(t, "the installed command", func() bool {
		beats := c.beats()
		return beats[len(beats)-1].Info.Commands["stormo-test-b"]
	})
	if j := c.finished(c.submit(needs("stormo-test-b"))); j.State != model.JobSucceeded {
		t.Fatalf("got %s %+v", j.State, j.Outcome)
	}
}

// answers has the coordinator ask what look says, and passes on what each heartbeat
// told about commands.
func (c *coordinator) answers(look func(told map[string]bool) []string) {
	c.hook(func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/heartbeat") {
			return false
		}
		beats := c.beats()
		b, _ := json.Marshal(api.HeartbeatResponse{Look: look(beats[len(beats)-1].Info.Commands)})
		_, _ = w.Write(b)
		return true
	})
}

// The answer does not wait for the next heartbeat, and names that are no command are
// never looked for, whatever the coordinator says.
func TestNodeAnswersAtOnce(t *testing.T) {
	dir := pathFolder(t)
	install(t, dir, "stormo-test-a")
	install(t, dir, "-x")
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		c.answers(func(told map[string]bool) []string {
			if len(told) > 0 {
				return nil
			}
			return []string{"stormo-test-a", "stormo-test-b", "../x", "-x", filepath.Join(dir, "stormo-test-a")}
		})
		cfg := c.config()
		cfg.HeartbeatEvery = model.HeartbeatEvery
		c.start(cfg)
		time.Sleep(time.Second)
		beats := c.beats()
		if len(beats) != 2 {
			t.Fatalf("%d heartbeats in the first second, want 2", len(beats))
		}
		if want := map[string]bool{"stormo-test-a": true, "stormo-test-b": false}; !maps.Equal(beats[1].Info.Commands, want) {
			t.Errorf("told %v, want %v", beats[1].Info.Commands, want)
		}
	})
}

// A coordinator that always asks for more gets neither an endless list nor heartbeats
// without a pause.
func TestCommandsOfANodeAreBounded(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		var mu sync.Mutex // the handler writes what the test reads
		next, most := 0, 0
		c.answers(func(told map[string]bool) (names []string) {
			mu.Lock()
			defer mu.Unlock()
			most = max(most, len(told))
			if next > 60*config.MaxCommands {
				return nil // without a pause the fake time would stand still
			}
			for range config.MaxCommands {
				names = append(names, fmt.Sprintf("stormo-test-%d", next))
				next++
			}
			return names
		})
		cfg := c.config()
		cfg.HeartbeatEvery = model.HeartbeatEvery
		c.start(cfg)
		time.Sleep(10*model.HeartbeatEvery + time.Second)
		if n := len(c.beats()); n > 50 {
			t.Errorf("%d heartbeats in the time of 11", n)
		}
		mu.Lock()
		defer mu.Unlock()
		if most != 3*config.MaxCommands {
			t.Errorf("told %d commands at once, want 192", most)
		}
	})
}

// A 0.2.0 coordinator never asks: the node works as before, at the same pace.
func TestOlderCoordinatorNeverAsks(t *testing.T) {
	withFakeTime(t, func(t *testing.T, c *coordinator) {
		c.answers(func(map[string]bool) []string { return nil })
		cfg := c.config()
		cfg.HeartbeatEvery = model.HeartbeatEvery
		c.start(cfg)
		time.Sleep(4*model.HeartbeatEvery + time.Second)
		beats := c.beats()
		if len(beats) != 5 || slices.ContainsFunc(beats, func(b api.HeartbeatRequest) bool { return len(b.Info.Commands) > 0 }) {
			t.Errorf("%d heartbeats, want 5: %+v", len(beats), beats)
		}
	})
}
