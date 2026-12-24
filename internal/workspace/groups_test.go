package workspace

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/platform"
)

// A group is stopped if its leader started when the record says or, without
// a leader to ask, if it works inside the lane.
func TestLockStopsOnlyTheRecordedProcesses(t *testing.T) {
	for name, c := range map[string]struct {
		script string
		inLane bool                              // its directory is a folder of the lane, else that of this test
		change func(w *Workspace, record string) // after RecordGroup
		killed bool
		record bool   // still there after Lock
		logged string // empty: nothing
	}{
		"same process": {script: "exec sleep 60", killed: true, logged: "stopped the processes"},
		"number used again": {script: "exec sleep 60", change: func(_ *Workspace, record string) {
			os.WriteFile(record, []byte("1.000001"), 0o600)
		}},
		"half a record": {script: "exec sleep 60", record: true, logged: "nothing proves", change: func(_ *Workspace, record string) {
			os.WriteFile(record, nil, 0o600)
		}},
		// Without the leader, the directory of what is left of the group tells.
		"leader gone":              {script: "sleep 60 & read x", record: true, logged: "nothing proves"},
		"leader gone, in the lane": {script: "sleep 60 & read x", inLane: true, killed: true, logged: "stopped the processes"},
		"number used again, in the lane": {script: "exec sleep 60", inLane: true, change: func(_ *Workspace, record string) {
			os.WriteFile(record, []byte("1.000001"), 0o600)
		}},
		"kept by a full reset": {script: "exec sleep 60", killed: true, logged: "stopped the processes", change: func(w *Workspace, _ string) { w.Reset() }},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			defer slog.SetDefault(old)

			w, err := Open(filepath.Join(t.TempDir(), "è"), "example", 0)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "-c", c.script)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if c.inLane {
				put(t, w, "sub/f")
				cmd.Dir = filepath.Join(w.Dir(), "sub")
			}
			in, err := cmd.StdinPipe()
			if err == nil {
				err = cmd.Start()
			}
			if err != nil {
				t.Fatal(err)
			}
			pgid := cmd.Process.Pid
			t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
			if _, err := w.RecordGroup(pgid); err != nil {
				t.Fatal(err)
			}
			record := filepath.Join(w.meta, groupPrefix+strconv.Itoa(pgid))
			if c.change != nil {
				c.change(w, record)
			}
			if strings.Contains(c.script, "read") {
				time.Sleep(100 * time.Millisecond) // its child has started
				_ = in.Close()
				_ = cmd.Wait()
			} else {
				go func() { _ = cmd.Wait() }()
			}

			unlock, err := w.Lock()
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			if alive := platform.GroupAlive(pgid); alive == c.killed {
				t.Errorf("alive: %v\n%s", alive, &log)
			}
			if _, err := os.Stat(record); (err == nil) != c.record {
				t.Errorf("record: %v", err)
			}
			if c.logged == "" && log.Len() > 0 || !strings.Contains(log.String(), c.logged) {
				t.Errorf("log: %q", &log)
			}
		})
	}
}

// The lane may not have another job for days.
func TestEndLeftoversLooksInEveryLane(t *testing.T) {
	root := t.TempDir()
	start := func(project string, lane int) (*Workspace, int) {
		w, err := Open(root, project, lane)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sleep", "60")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pgid := cmd.Process.Pid
		go func() { _ = cmd.Wait() }()
		t.Cleanup(func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) })
		if _, err := w.RecordGroup(pgid); err != nil {
			t.Fatal(err)
		}
		return w, pgid
	}
	_, a := start("example", 1)
	_, b := start("other", 0)
	held, running := start("other", 2)
	unlock, err := platform.TryLock(filepath.Join(held.meta, lockName))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	EndLeftovers(root)
	if platform.GroupAlive(a) || platform.GroupAlive(b) {
		t.Error("what a killed agent left still runs")
	}
	if !platform.GroupAlive(running) {
		t.Error("a job of a lane in use was stopped")
	}
	for _, lane := range []string{"example/lane-1", "other/lane-0"} {
		if unlock, err := platform.TryLock(filepath.Join(root, lane, "meta", lockName)); err != nil {
			t.Errorf("%s: %v", lane, err)
		} else {
			unlock()
		}
	}
}

// The folder of a person has an @: it is opened and gone over like the others,
// and nothing else with one passes.
func TestFoldersOfPeople(t *testing.T) {
	root := t.TempDir()
	for _, bad := range []string{"", "..", "a/b", "web@", "@ana", "web@..", "web@a/b", "web@ana@bob"} {
		if _, err := Open(root, bad, 0); err == nil {
			t.Errorf("opened %q", bad)
		}
	}
	w, err := Open(root, "web@ana", 0)
	if err != nil {
		t.Fatal(err)
	}
	// Of a group that has ended.
	record := filepath.Join(w.meta, groupPrefix+"999999999")
	if err := os.WriteFile(record, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	EndLeftovers(root)
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Errorf("the record of a person's lane was not gone over: %v", err)
	}
}
