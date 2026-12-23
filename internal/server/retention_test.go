package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

// running moves the clock as time passes while a coordinator runs.
func (e *env) running(d time.Duration) {
	e.t.Helper()
	for ; d > 0; d -= 12 * time.Hour {
		e.clk.add(min(d, 12*time.Hour))
		e.must(e.c.store.Sweep(e.t.Context()))
	}
}

func TestRetention(t *testing.T) {
	const day = 24 * time.Hour
	e := newEnv(t, "n1")
	e.c.cfg.KeepFiles, e.c.cfg.KeepHistory = 2*day, 4*day
	id := e.submit(e.request("done"))
	lease := e.start("n1")
	e.must(e.c.writeLog(t.Context(), e.c.caller("n1"), lease, 0, []byte("x")))
	e.must(e.c.Complete(t.Context(), "n1", lease, model.Outcome{Success: true}))
	has := func() (files, row bool) {
		_, err := os.Stat(e.c.leaseDir(lease))
		_, jobErr := e.c.Job(t.Context(), id)
		return err == nil, jobErr == nil
	}
	want := func(files, row bool) {
		t.Helper()
		e.must(e.c.retain(t.Context()))
		if f, r := has(); f != files || r != row {
			t.Fatalf("files %v, row %v; want %v, %v", f, r, files, row)
		}
	}
	e.clk.add(400 * day) // a jump deletes nothing
	want(true, true)
	e.clk.add(-400 * day)
	e.running(3 * day)
	want(false, true)
	e.running(2 * day)
	want(false, false)
}

func TestDefaultRetention(t *testing.T) {
	e := newEnv(t)
	if c := e.c.cfg; c.KeepSnapshots != 7*24*time.Hour || c.KeepFiles != 30*24*time.Hour || c.KeepHistory != 180*24*time.Hour {
		t.Errorf("got %v %v %v", c.KeepSnapshots, c.KeepFiles, c.KeepHistory)
	}
}

// When the history forgets a job before its files are old, nobody
// can ask for them any more.
func TestFilesGoWithTheHistory(t *testing.T) {
	const day = 24 * time.Hour
	e := newEnv(t, "n1")
	e.c.cfg.KeepSnapshots, e.c.cfg.KeepHistory = day, 2*day
	leases := map[string]string{}
	for _, name := range []string{"old", "recent"} {
		e.submit(e.request(name))
		lease := e.start("n1")
		e.must(e.c.writeLog(t.Context(), e.c.caller("n1"), lease, 0, []byte("x")))
		e.must(e.c.Complete(t.Context(), "n1", lease, model.Outcome{Success: true}))
		leases[name] = lease
		if name == "old" {
			e.running(3 * day)
			e.beat("n1")
		}
	}
	e.must(e.c.retain(t.Context()))
	for name, lease := range leases {
		if _, err := os.Stat(e.c.leaseDir(lease)); (err == nil) != (name == "recent") {
			t.Errorf("files of the %s job: %v", name, err)
		}
	}
}

// The data folder is the one the user names. What is in it and was not made by the
// coordinator stays, however old.
func TestPruneLeavesTheFilesOfOthers(t *testing.T) {
	const day = 24 * time.Hour
	e := newEnv(t)
	old := e.clk.now().Add(-400 * day)
	var theirs []string
	for _, name := range []string{"leases/flat/contract.pdf", "leases/0123456789ABCDEF0123456789ABCDEF/x", "archive/tmp/notes.txt", "archive/blobs/photo.jpg", "archive/manifests/list.json"} {
		file := filepath.Join(e.c.cfg.DataDir, name)
		e.must(os.MkdirAll(filepath.Dir(file), 0o700))
		e.must(os.WriteFile(file, nil, 0o600))
		for _, path := range []string{file, filepath.Dir(file)} {
			e.must(os.Chtimes(path, old, old))
		}
		theirs = append(theirs, file)
	}
	// One of ours that the database does not know, as after a restore.
	lease := e.c.leaseDir(strings.Repeat("0a", 16))
	e.must(os.MkdirAll(lease, 0o700))
	e.must(os.Chtimes(lease, old, old))
	e.must(e.c.prune(t.Context()))
	for _, file := range theirs {
		if _, err := os.Stat(file); err != nil {
			t.Error(err)
		}
	}
	if _, err := os.Stat(lease); err == nil {
		t.Error("an old attempt stayed")
	}
}
