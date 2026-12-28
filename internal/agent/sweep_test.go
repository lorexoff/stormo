package agent

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

// The coordinator stops calling the node warm for a folder that was emptied.
func TestHeartbeatWithoutTheEmptiedFolder(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	cfg.KeepFolders = 30 * 24 * time.Hour
	for _, folder := range []string{"web", "api"} {
		meta := filepath.Join(cfg.WorkRoot, folder, "lane-0", "meta")
		must(t, os.MkdirAll(meta, 0o700))
		must(t, os.WriteFile(filepath.Join(meta, "state.json"), []byte("{}"), 0o600))
		must(t, os.WriteFile(filepath.Join(meta, "lock"), nil, 0o600))
		if folder == "web" {
			then := time.Now().Add(-31 * 24 * time.Hour)
			must(t, os.Chtimes(meta, then, then))
		}
	}
	log := &lockedBuffer{}
	cfg.Log = slog.New(slog.NewTextHandler(log, nil))
	c.start(cfg)
	eventually(t, "the heartbeat", func() bool {
		beats := c.beats()
		return strings.Contains(log.String(), "emptied") && len(beats) > 0 && slices.Equal(beats[len(beats)-1].Projects, []string{"api"})
	})
	if got := log.String(); !strings.Contains(got, `used" folder=web/lane-0 days=31`) {
		t.Error(got)
	}
}

// A sweep holds a lane while it empties it: the job takes one more.
func TestJobGetsALaneWhileOneIsEmptied(t *testing.T) {
	a := &agent{cfg: Config{WorkRoot: t.TempDir(), MaxJobs: 1}}
	job := model.Job{Project: "web", Submitter: "local"}
	_, held, err := a.lane(job)
	must(t, err)
	defer held()
	ws, unlock, err := a.lane(job)
	must(t, err)
	unlock()
	if !strings.HasSuffix(filepath.ToSlash(ws.Dir()), "web/lane-1/src") {
		t.Error(ws.Dir())
	}
}
