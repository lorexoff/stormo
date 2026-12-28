package workspace

import (
	"context"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/platform"
)

const groupPrefix = "group-"

// RecordGroup notes the process group that pid leads, just started in the
// lane. If the agent is killed, the next holder of the lane ends the group.
// Forget is for when the group has ended.
func (w *Workspace) RecordGroup(pid int) (forget func(), err error) {
	name := filepath.Join(w.meta, groupPrefix+strconv.Itoa(pid))
	start, _ := platform.ProcessStart(pid) // empty: endGroups looks at the directories
	// New: a job can have left a pipe there, and to write to it would wait.
	_ = os.Remove(name)
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // G304: a file of the lane
	if err != nil {
		return func() {}, err
	}
	if _, err := f.WriteString(start); err != nil {
		_ = f.Close()
		return func() {}, err
	}
	if err := f.Close(); err != nil {
		return func() {}, err
	}
	return func() { _ = os.Remove(name) }, nil // if it stays, the group is not found
}

// EndLeftovers ends what the jobs of a killed agent left running, in every lane
// that nobody holds: the next job of a lane can be days away.
func EndLeftovers(root string) {
	records, _ := fs.Glob(os.DirFS(root), "*/lane-*/meta/"+groupPrefix+"*") // only a bad pattern is an error
	for _, record := range records {
		folder, rest, _ := strings.Cut(record, "/")
		number, _, _ := strings.Cut(strings.TrimPrefix(rest, "lane-"), "/")
		lane, err := strconv.Atoi(number)
		if err != nil {
			continue
		}
		w, err := Open(root, folder, lane)
		if err != nil {
			continue // a job there will say it
		}
		if unlock, err := w.Lock(); err == nil {
			unlock()
		}
	}
}

// endGroups ends what is left of the jobs of an agent that was killed.
func (w *Workspace) endGroups() {
	names, _ := filepath.Glob(filepath.Join(w.meta, groupPrefix+"*")) // never a bad pattern: nothing to report
	for _, name := range names {
		if pgid, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(name), groupPrefix)); err == nil && !w.endGroup(pgid, name) {
			continue // for the next holder of the lane
		}
		_ = os.Remove(name)
	}
}

// endGroup reports whether nothing is left of a recorded group. Its number may
// belong to another program by now. The start time of the leader decides,
// whatever its directory. Without it, as when the leader died with the agent
// that read its output, one process that works inside the lane is the proof.
func (w *Workspace) endGroup(pgid int, record string) bool {
	log := slog.With("group", pgid, "workspace", w.src)
	recorded, _ := nowait.ReadFile(record)
	start, err := platform.ProcessStart(pgid)
	switch {
	case err == nil && len(recorded) > 0:
		if start != string(recorded) {
			return true
		}
	case !platform.GroupAlive(pgid):
		return true
	case !slices.ContainsFunc(platform.GroupDirs(context.Background(), pgid), w.contains):
		log.Warn("processes of an interrupted job may still be running: not stopped, because nothing proves that they are of that job")
		return false
	}
	ended := platform.EndGroup(pgid)
	// The leader may have moved to another group.
	if len(recorded) > 0 {
		ended = platform.EndProcess(pgid, string(recorded)) && ended
	}
	if !ended {
		log.Warn("processes of an interrupted job are still running after SIGKILL")
		return false
	}
	log.Info("stopped the processes of an interrupted job")
	return true
}

// contains reports whether dir is src, meta or below them. It compares files,
// not names, which links and letter case can change.
func (w *Workspace) contains(dir string) bool {
	if !filepath.IsAbs(dir) {
		return false
	}
	for ; ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil {
			for _, own := range []string{w.src, w.meta} {
				if o, err := os.Stat(own); err == nil && os.SameFile(info, o) {
					return true
				}
			}
		}
		if dir == filepath.Dir(dir) {
			return false
		}
	}
}
