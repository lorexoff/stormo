package cli

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/platform"
)

const (
	// keepRuns is how long the folder of a run stays on this machine.
	keepRuns = 30 * 24 * time.Hour
	// trustedGap is how far from the last "stormo run" the clock is believed.
	trustedGap = 7 * 24 * time.Hour
)

// clockIsTrusted notes the time of this "stormo run" and tells whether the last one
// was near: after a longer time the clock can be wrong, and nothing is deleted once.
func (a *App) clockIsTrusted() bool {
	marker, now := filepath.Join(a.Home, "last-run"), time.Now()
	b, _ := nowait.ReadFile(marker)
	last, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b)))
	if writeFile(marker, []byte(now.Format(time.RFC3339)+"\n")) != nil {
		return false
	}
	return err == nil && now.Sub(last).Abs() <= trustedGap
}

// pruneRuns removes the folders of the runs that nothing was written in for
// keepRuns. It leaves alone whatever is not such a folder and the runs whose
// lock is held, and follows no link. What fails is tried again another time.
func (a *App) pruneRuns() {
	runs := filepath.Join(a.Home, "runs")
	root, err := os.OpenRoot(runs)
	if err != nil {
		return
	}
	defer root.Close()
	if !a.clockIsTrusted() {
		return
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return
	}
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || !jobID.MatchString(id) || !oldRun(root, id) {
			continue
		}
		lock := path.Join(id, "lock")
		if info, err := root.Lstat(lock); err == nil && !info.Mode().IsRegular() {
			continue
		}
		unlock, err := platform.TryLock(filepath.Join(runs, id, "lock"))
		if err != nil {
			continue
		}
		_ = root.RemoveAll(id)
		unlock()
	}
}

// oldRun reports a folder that holds what a run leaves, all of it old.
func oldRun(root *os.Root, id string) bool {
	entries, err := fs.ReadDir(root.FS(), id)
	if err != nil {
		return false
	}
	self, err := root.Lstat(id)
	if err != nil {
		return false
	}
	newest, run := self.ModTime(), false
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			return false
		}
		switch e.Name() {
		case "lock", "job.json", "saved.json":
			run = run || info.Mode().IsRegular()
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	return run && time.Since(newest) > keepRuns
}
