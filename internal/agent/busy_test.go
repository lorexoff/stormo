package agent

import (
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// Too many requests at once cost a node some time, and no job its result.
func TestBusyCoordinatorCostsNoAttempt(t *testing.T) {
	c := newCoordinator(t)
	routes := []string{"/poll", "/heartbeat", "/confirm", "/snapshots/", "/blobs", "/log", "/artifacts/", "/complete"}
	refused := map[string]bool{}
	var mu sync.Mutex
	c.hook(func(w http.ResponseWriter, r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, route := range routes {
			if strings.Contains(r.URL.Path, route) && !refused[route] {
				refused[route] = true
				answer(w, http.StatusTooManyRequests, model.ExitInfra)
				return true
			}
		}
		return false
	})
	c.start(c.config())
	eventually(t, "the node", func() bool { return len(c.beats()) > 1 })
	id := c.submit(config.Job{Run: `test "$(cat a.txt)" = hello && echo x >out`, Artifacts: []string{"out"}})
	if j := c.finished(id); j.State != model.JobSucceeded || len(c.job(id).Attempts) != 1 {
		t.Fatalf("got %s %+v", j.State, j.Outcome)
	}
	if got := c.file(id, "artifacts", "out"); got != "x\n" {
		t.Errorf("artifact %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(refused) != len(routes) {
		t.Errorf("refused only %v", refused)
	}
}
