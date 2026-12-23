package cli

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/server"
)

// "stormo run" removes the runs that are 30 days old, and nothing else.
func TestPruneRuns(t *testing.T) {
	a := &App{Home: t.TempDir(), Stdout: io.Discard, Stderr: io.Discard}
	runs := filepath.Join(a.Home, "runs")
	outside := t.TempDir()
	write(t, filepath.Join(outside, "job.json"), "{}", 0o600)
	old := time.Now().Add(-31 * 24 * time.Hour)
	age := func(paths ...string) {
		for _, p := range paths {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	dir := func(name string, files ...string) string {
		d := filepath.Join(runs, name)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			write(t, filepath.Join(d, f), "x", 0o600)
			age(filepath.Join(d, f))
		}
		age(d)
		return d
	}
	gone := []string{dir("5", "saved.json", "lock"), dir("1", "saved.json", "log", "lock"), dir("local-2", "job.json", "log")}
	kept := []string{dir("3", "job.json", "lock"), dir("notes", "readme"), dir("4", "something"),
		dir("a.b", "job.json")}
	// recently written
	recent := dir("6", "job.json")
	write(t, filepath.Join(recent, "log"), "new", 0o600)
	kept = append(kept, recent)
	// running
	held, err := platform.TryLock(filepath.Join(runs, "3", "lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer held()
	age(filepath.Join(runs, "3", "lock"), filepath.Join(runs, "3"))
	// links are not followed, neither as a run nor inside one
	write(t, filepath.Join(outside, "lock"), "", 0o600)
	age(filepath.Join(outside, "job.json"), filepath.Join(outside, "lock"), outside)
	if err := os.Symlink(outside, filepath.Join(runs, "7")); err != nil {
		t.Fatal(err)
	}

	a.pruneRuns() // the first time only says that this is now
	for _, d := range append(gone, kept...) {
		if _, err := os.Lstat(d); err != nil {
			t.Fatalf("%s was removed before the clock could be trusted", d)
		}
	}
	a.pruneRuns()

	for _, d := range gone {
		if _, err := os.Lstat(d); !os.IsNotExist(err) {
			t.Errorf("%s is still there", d)
		}
	}
	for _, d := range append(kept, filepath.Join(runs, "7"), filepath.Join(outside, "job.json")) {
		if _, err := os.Lstat(d); err != nil {
			t.Errorf("%s was removed", d)
		}
	}
}

// The results of local runs are nowhere else, and a clock that is
// wrong for one command must not delete them.
func TestPruneRunsDoesNotTrustAJumpOfTheClock(t *testing.T) {
	const day = 24 * time.Hour
	for _, tt := range []struct {
		ago  time.Duration // the last "stormo run"
		gone bool
	}{{31 * day, false}, {8 * day, false}, {-8 * day, false}, {-400 * day, false}, {6 * day, true}, {-6 * day, true}, {0, true}} {
		a := &App{Home: t.TempDir(), Stdout: io.Discard, Stderr: io.Discard}
		run := filepath.Join(a.Home, "runs", "local-1")
		write(t, filepath.Join(run, "job.json"), "{}", 0o600)
		old := time.Now().Add(-31 * day)
		for _, p := range []string{filepath.Join(run, "job.json"), run} {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
		write(t, filepath.Join(a.Home, "last-run"), time.Now().Add(-tt.ago).Format(time.RFC3339)+"\n", 0o600)
		a.pruneRuns()
		if _, err := os.Stat(run); os.IsNotExist(err) != tt.gone {
			t.Errorf("last run %s ago: %v, want gone=%v", tt.ago, err, tt.gone)
		}
		a.pruneRuns() // the clock is still that: it was right
		if _, err := os.Stat(run); !os.IsNotExist(err) {
			t.Errorf("last run %s ago: never deleted", tt.ago)
		}
	}
}

func TestServerBackupCommand(t *testing.T) {
	s := newWorld(t)
	data := t.TempDir()
	core, err := server.NewCore(server.Config{DataDir: data, APIToken: "api-token", Unsynced: true, Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	file := filepath.Join(s.app.Cwd, "copy")
	s.want(model.ExitOK, "server", "backup", "copy", "--data", data) // relative to the current folder
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", info, err)
	}
	contains(t, s.errs.String(), file, "no token", "submit again", "--with-files")
	s.want(model.ExitOK, "server", "backup", "--with-files", "--data", data, "all.tar")
	if strings.Contains(s.errs.String(), "submit again") {
		t.Errorf("nothing is missing: %s", s.errs)
	}
	s.want(model.ExitConfig, "server", "backup", "--data", filepath.Join(data, "nowhere"), "x")
	s.want(model.ExitConfig, "server", "backup")
}
