package agent

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/lorexoff/stormo/internal/platform"
)

// maxCommands is how many commands a node keeps looking for. With more it forgets the
// old ones: the coordinator asks again about those it still needs.
const maxCommands = 200

// lookFor passes on what the coordinator asks. If looks is still at the answer before,
// this one is dropped, and comes again with the next.
func (a *agent) lookFor(names []string) {
	if len(names) == 0 {
		return
	}
	select {
	case a.asked <- names:
	default:
	}
}

// looks finds the commands that the coordinator asked about, and again at the pace of
// the heartbeats: a program can be installed, or removed. It is apart from them because
// a disk in the PATH that does not answer must not cost the leases.
func (a *agent) looks(ctx context.Context) {
	known := map[string]bool{}
	again := time.NewTicker(a.cfg.HeartbeatEvery)
	defer again.Stop()
	for {
		var names []string
		select {
		case <-ctx.Done():
			return
		case names = <-a.asked:
		case <-again.C:
		}
		all := slices.AppendSeq(slices.Clone(names), maps.Keys(known))
		slices.Sort(all)
		all = slices.Compact(all)
		full := len(all) > maxCommands
		if full {
			all = names[:min(len(names), maxCommands)]
		}
		now := platform.Commands(all)
		if maps.Equal(now, known) {
			continue
		}
		known = now
		a.mu.Lock()
		a.commands = now
		a.mu.Unlock()
		// Not after forgetting: with a queue that needs more than fit, each answer would
		// bring a question, without a pause.
		if !full {
			select {
			case a.found <- struct{}{}:
			default:
			}
		}
	}
}

// untilFound is the pause between two heartbeats. After one that arrived, it ends as
// soon as there is something new to tell: a job may be waiting for it.
func (a *agent) untilFound(ctx context.Context, pause time.Duration, arrived bool) bool {
	if !arrived || pause <= 0 {
		return sleep(ctx, pause)
	}
	t := time.NewTimer(pause)
	defer t.Stop()
	select {
	case <-t.C:
	case <-a.found:
	case <-ctx.Done():
		return false
	}
	return true
}
