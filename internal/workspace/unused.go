package workspace

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// shortAfter is how long a lane is left alone, however short the disk is.
const shortAfter = 24 * time.Hour

// held is when this process last took or left each lane, by its meta. It goes by
// the monotonic clock: a clock that jumps cannot make such a lane look old.
var held sync.Map

// beforeLock is changed by tests only.
var beforeLock = func(Lane) {}

// Lane is one lane that holds the work of earlier jobs.
type Lane struct {
	Folder string // of the project: a project, or a project and a person
	Number int
	Unused time.Duration // since a job last used it
	Short  bool          // emptied because the disk is short
	Err    error         // why it could not be emptied
	Bytes  uint64        // on the disk; only Usage fills it
}

// Name is the lane as the log and doctor write it.
func (l Lane) Name() string { return fmt.Sprintf("%s/lane-%d", l.Folder, l.Number) }

// lanes lists the lanes below root that a job has used. What is reached through a
// link is left out: it may be anywhere on this computer.
func lanes(root string) []Lane {
	var out []Lane
	states, _ := fs.Glob(os.DirFS(root), "*/lane-*/meta/state.json") // only a bad pattern is an error
next:
	for _, state := range states {
		part := strings.Split(state, "/")
		n, err := strconv.Atoi(strings.TrimPrefix(part[1], "lane-"))
		if err != nil || n < 0 || part[1] != "lane-"+strconv.Itoa(n) || !ValidFolder(part[0]) {
			continue
		}
		for i := 1; i < len(part); i++ {
			info, err := os.Lstat(filepath.Join(root, filepath.Join(part[:i]...)))
			if err != nil || !info.IsDir() {
				continue next
			}
		}
		l := Lane{Folder: part[0], Number: n}
		lock, err := os.Lstat(filepath.Join(root, part[0], part[1], "meta", lockName))
		if err == nil && !lock.Mode().IsRegular() {
			continue // a lock that is a link holds nobody off
		}
		if l.Unused, err = unused(filepath.Join(root, part[0], part[1], "meta")); err != nil {
			continue
		}
		out = append(out, l)
	}
	return out
}

// unused is how long ago a job used the lane of meta. Its date changes when a job
// starts and at the end of each command.
func unused(meta string) (time.Duration, error) {
	info, err := os.Lstat(meta)
	if err != nil {
		return 0, err
	}
	d := time.Since(info.ModTime())
	if at, ok := held.Load(meta); ok {
		d = min(d, time.Since(at.(time.Time)))
	}
	return d, nil
}

// RemoveUnused empties the lanes below root that no job used for keep. If there
// is none and the disk is short, it empties the one unused for longest, if for a
// day at least: one only, because a disk can give space back late. With keep 0
// it does nothing. It returns the lanes it emptied, or tried to.
func RemoveUnused(root string, keep time.Duration, short bool) []Lane {
	if keep <= 0 {
		return nil
	}
	all := lanes(root)
	slices.SortFunc(all, func(a, b Lane) int { return cmp.Compare(b.Unused, a.Unused) })
	var out []Lane
	for _, l := range all {
		if l.Unused >= keep && removeUnused(root, &l, keep) {
			out = append(out, l)
		}
	}
	if !short || len(out) > 0 {
		return out
	}
	for _, l := range all {
		if l.Unused >= shortAfter && removeUnused(root, &l, shortAfter) {
			l.Short = true
			return []Lane{l}
		}
	}
	return nil
}

// removeUnused empties one lane, unless it turns out to be in use or used since
// it was listed. It reports whether it tried.
func removeUnused(root string, l *Lane, least time.Duration) bool {
	beforeLock(*l)
	w, err := Open(root, l.Folder, l.Number)
	if err != nil {
		return false
	}
	unlock, err := w.lock()
	if err != nil {
		return false // in use, or the next round says it
	}
	defer unlock()
	// A record that stays is of processes that may still run here.
	groups, err := filepath.Glob(filepath.Join(w.meta, groupPrefix+"*"))
	if err != nil || len(groups) > 0 {
		return false
	}
	if l.Unused, err = unused(w.meta); err != nil || l.Unused < least {
		return false
	}
	if l.Err = w.Reset(); l.Err != nil {
		now := time.Now() // not to be tried at every round
		_ = os.Chtimes(w.meta, now, now)
	}
	return true
}

// Usage lists the lanes below root with what each takes on the disk. A file with
// several names counts its share for each. It reports false if ctx ended first:
// then there is at least as much.
func Usage(ctx context.Context, root string) ([]Lane, bool) {
	all := lanes(root)
	for i := range all {
		l := &all[i]
		_ = filepath.WalkDir(filepath.Join(root, l.Folder, "lane-"+strconv.Itoa(l.Number)), func(_ string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return filepath.SkipAll
			}
			if err != nil {
				return nil // what cannot be read is not counted
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				names := uint64(1)
				if !d.IsDir() {
					names = max(uint64(st.Nlink), 1) //nolint:unconvert // its type differs by system
				}
				l.Bytes += uint64(st.Blocks) * 512 / names //nolint:gosec // G115: never negative
			}
			return nil
		})
	}
	return all, ctx.Err() == nil
}
