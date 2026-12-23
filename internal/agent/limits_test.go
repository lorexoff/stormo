package agent

import (
	"context"
	"slices"
	"testing"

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
