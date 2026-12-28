package agent

import (
	"context"
	"time"

	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/sched"
	"github.com/lorexoff/stormo/internal/workspace"
)

// sweeps empties the folders that no job uses any more.
func (a *agent) sweeps(ctx context.Context) {
	for ctx.Err() == nil {
		a.sweep()
		if !sleep(ctx, pruneEvery) {
			return
		}
	}
}

func (a *agent) sweep() {
	// Only the field that nobody writes: whose jobs to take changes meanwhile.
	least := sched.DefaultLimits().For(model.NodeLimits{MinDiskFree: a.cfg.Limits.MinDiskFree}).MinDisk
	free, err := platform.DiskFree(a.cfg.WorkRoot)
	emptied := workspace.RemoveUnused(a.cfg.WorkRoot, a.cfg.KeepFolders, err == nil && free < least)
	for _, l := range emptied {
		log := a.log.With("folder", l.Name(), "days", int(l.Unused/(24*time.Hour)))
		if l.Short {
			log = log.With("why", "the disk is short")
		}
		if l.Err != nil {
			log.Warn("cannot empty the folder of a project", "err", l.Err)
		} else {
			log.Info("emptied the folder of a project that no job used")
		}
	}
	if len(emptied) > 0 {
		a.refreshProjects() // the coordinator stops calling the node warm
	}
}
