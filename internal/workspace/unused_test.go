package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"
)

const day = 24 * time.Hour

// oldLane makes a lane as a job leaves it, last used so long ago. It is not taken
// with Lock: this process must not remember it.
func oldLane(t *testing.T, root, folder string, lane int, ago time.Duration) string {
	t.Helper()
	base := filepath.Join(root, folder, "lane-"+string(rune('0'+lane)))
	for _, file := range []string{"src/cache/f", "meta/state.json", "meta/lock"} {
		name := filepath.Join(base, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	age(t, base, ago)
	return base
}

func age(t *testing.T, base string, ago time.Duration) {
	t.Helper()
	then := time.Now().Add(-ago)
	if err := os.Chtimes(filepath.Join(base, "meta"), then, then); err != nil {
		t.Fatal(err)
	}
}

func full(base string) bool {
	_, err := os.Stat(filepath.Join(base, "src", "cache", "f"))
	return err == nil
}

func names(lanes []Lane) (out []string) {
	for _, l := range lanes {
		if l.Err == nil {
			out = append(out, l.Name())
		}
	}
	slices.Sort(out)
	return out
}

func TestUnusedLanesAreEmptied(t *testing.T) {
	root := t.TempDir()
	old := oldLane(t, root, "web", 0, 31*day)
	theirs := oldLane(t, root, "web@bob", 1, 40*day)
	fresh := oldLane(t, root, "web@ana", 0, 29*day)
	ahead := oldLane(t, root, "api", 0, -365*day) // the clock went back
	if got := RemoveUnused(root, 0, true); got != nil {
		t.Fatalf("with 0: %v", got)
	}
	if got := names(RemoveUnused(root, 30*day, false)); !slices.Equal(got, []string{"web/lane-0", "web@bob/lane-1"}) {
		t.Fatalf("emptied %v", got)
	}
	if full(old) || full(theirs) || !full(fresh) || !full(ahead) {
		t.Fatal("the wrong folders were emptied")
	}
	if _, err := os.Stat(filepath.Join(old, "meta", "lock")); err != nil {
		t.Fatal("the lock file went:", err)
	}
	if got := RemoveUnused(root, 30*day, false); got != nil {
		t.Fatalf("again: %v", got)
	}
}

func TestLaneInUseStays(t *testing.T) {
	root := t.TempDir()
	base := oldLane(t, root, "web", 0, 60*day)
	w, err := Open(root, "web", 0)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := w.lock() // as another process holds it
	if err != nil {
		t.Fatal(err)
	}
	if got := RemoveUnused(root, 30*day, true); got != nil || !full(base) {
		t.Fatalf("a lane in use: %v", got)
	}
	unlock()

	// Processes of a killed agent that nothing proves to be gone or of the job.
	sleep := exec.Command("sleep", "60")
	sleep.Dir, sleep.SysProcAttr = "/", &syscall.SysProcAttr{Setpgid: true}
	if err := sleep.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sleep.Process.Kill(); _ = sleep.Wait() }()
	record := filepath.Join(base, "meta", groupPrefix+strconv.Itoa(sleep.Process.Pid))
	if err := os.WriteFile(record, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	age(t, base, 60*day)
	if got := RemoveUnused(root, 30*day, true); got != nil || !full(base) {
		t.Fatalf("a lane with processes: %v", got)
	}
}

// A job starts and ends between the list and the lock.
func TestLaneUsedSinceItWasListedStays(t *testing.T) {
	root := t.TempDir()
	base := oldLane(t, root, "web", 0, 60*day)
	defer func() { beforeLock = func(Lane) {} }()
	beforeLock = func(Lane) { age(t, base, 0) }
	if got := RemoveUnused(root, 30*day, true); got != nil || !full(base) {
		t.Fatalf("%v", got)
	}
}

// Whatever the date on the disk says, what this process used is recent.
func TestClockThatJumpsDoesNotAgeALaneJustUsed(t *testing.T) {
	root := t.TempDir()
	base := oldLane(t, root, "web", 0, 0)
	w, err := Open(root, "web", 0)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := w.Lock()
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	age(t, base, 400*day)
	if got := RemoveUnused(root, 30*day, true); got != nil || !full(base) {
		t.Fatalf("%v", got)
	}
}

func TestShortDiskTakesTheOldestOne(t *testing.T) {
	root := t.TempDir()
	older := oldLane(t, root, "web", 0, 5*day)
	newer := oldLane(t, root, "web", 1, 2*day)
	today := oldLane(t, root, "api", 0, 23*time.Hour)
	got := RemoveUnused(root, 30*day, true)
	if !slices.Equal(names(got), []string{"web/lane-0"}) || !got[0].Short || full(older) || !full(newer) {
		t.Fatalf("%+v", got)
	}
	if got := names(RemoveUnused(root, 30*day, true)); !slices.Equal(got, []string{"web/lane-1"}) {
		t.Fatalf("next round: %v", got)
	}
	if got := RemoveUnused(root, 30*day, true); got != nil || !full(today) {
		t.Fatalf("one of today: %v", got)
	}
}

func TestNothingOutsideTheRootIsEmptied(t *testing.T) {
	away, root := t.TempDir(), t.TempDir()
	// Each looks like an old lane, so that only the link keeps it.
	folder := oldLane(t, away, "web", 0, 60*day)
	lane := oldLane(t, away, "api", 0, 60*day)
	meta := oldLane(t, away, "cli", 0, 60*day)
	link := func(target, name string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
	}
	link(filepath.Join(away, "web"), filepath.Join(root, "web"))
	link(lane, filepath.Join(root, "api", "lane-0"))
	link(filepath.Join(meta, "meta"), filepath.Join(root, "cli", "lane-0", "meta"))
	if got := RemoveUnused(root, 30*day, true); got != nil {
		t.Fatalf("%+v", got)
	}
	for _, base := range []string{folder, lane, meta} {
		if !full(base) {
			t.Errorf("%s was emptied", base)
		}
	}

	// A link where the code was goes, and what it points to stays.
	real := oldLane(t, root, "db", 0, 60*day)
	if err := os.RemoveAll(filepath.Join(real, "src")); err != nil {
		t.Fatal(err)
	}
	link(filepath.Join(folder, "src"), filepath.Join(real, "src"))
	age(t, real, 60*day)
	if got := names(RemoveUnused(root, 30*day, false)); !slices.Equal(got, []string{"db/lane-0"}) || !full(folder) {
		t.Fatalf("%v", got)
	}
}

func TestFolderThatCannotBeEmptiedIsTriedADayLater(t *testing.T) {
	root := t.TempDir()
	base := oldLane(t, root, "web", 0, 60*day)
	// A folder where the record of the setup goes cannot be removed as a file.
	if err := os.MkdirAll(filepath.Join(base, "meta", "setup.json", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	age(t, base, 60*day)
	got := RemoveUnused(root, 30*day, false)
	if len(got) != 1 || got[0].Err == nil {
		t.Fatalf("%+v", got)
	}
	if got := RemoveUnused(root, 30*day, true); got != nil {
		t.Fatalf("at once: %+v", got)
	}
	age(t, base, 25*time.Hour)
	if got := RemoveUnused(root, 30*day, true); len(got) != 1 {
		t.Fatalf("a day later: %+v", got)
	}
}

func TestUsage(t *testing.T) {
	root := t.TempDir()
	if got, all := Usage(t.Context(), root); got != nil || !all {
		t.Fatalf("%v %v", got, all)
	}
	base := oldLane(t, root, "web", 0, 0)
	big := filepath.Join(base, "src", "big")
	if err := os.WriteFile(big, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(big, big+"2"); err != nil {
		t.Fatal(err)
	}
	got, all := Usage(t.Context(), root)
	if !all || len(got) != 1 || got[0].Bytes < 1<<20 || got[0].Bytes >= 2<<20 {
		t.Fatalf("%+v %v", got, all)
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if got, all := Usage(ended, root); all || len(got) != 1 {
		t.Fatalf("out of time: %+v %v", got, all)
	}
}
