package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// The setup depends on the versions this node has of the needed tools.
func TestJobsGetTheToolVersions(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	cfg.Detect = func(context.Context) model.NodeInfo {
		info := healthy()
		info.Tools = map[string]string{"node": "24.1", "go": "1.26"}
		return info
	}
	c.start(cfg)
	spec := config.Job{Run: "true", Weight: config.WeightLight, Needs: config.Needs{Tools: map[string]string{"node": "*"}}}
	first := c.finished(c.submit(spec))
	r, err := c.core.Submit(t.Context(), "test", api.SubmitRequest{Project: "example", Name: "setup", SnapshotID: first.SnapshotID, Setup: "true", Spec: spec})
	must(t, err)
	if job := c.finished(r.ID); job.State != model.JobSucceeded {
		t.Fatalf("got %+v", job)
	}
	b, err := os.ReadFile(filepath.Join(cfg.WorkRoot, "example@test", "lane-0", "meta", "setup.json"))
	must(t, err)
	if !strings.Contains(string(b), `"tools":{"node":"24.1"}`) {
		t.Fatalf("setup recorded as %s", b)
	}
}
