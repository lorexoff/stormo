package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/snapshot"
)

// atOnce fails if f waits, as it would for the other end of a pipe.
func atOnce(t *testing.T, what string, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatalf("%s waits", what)
		return nil
	}
}

// pipeAt puts a pipe in the place of name, with the date of what was there.
func pipeAt(t *testing.T, name string) {
	t.Helper()
	date := time.Now()
	if info, err := os.Lstat(name); err == nil {
		date = info.ModTime()
	}
	if err := errors.Join(os.RemoveAll(name), syscall.Mkfifo(name, 0o644), os.Chmod(name, 0o644), os.Chtimes(name, date, date)); err != nil {
		t.Fatal(err)
	}
}

func TestAPipeStopsNoCopy(t *testing.T) {
	for _, name := range []string{
		"src", "src/a", "src/a/x", "src/empty", "src/cache", "src/cache/deep", "src/cache/deep/y",
		"src/.git", "src/.git/objects", "src/.git/index",
		"meta/git", "meta/git/known.json", "meta/git/pack", "meta/state.json", "meta/setup.json", "meta/group-1000000",
	} {
		t.Run(name, func(t *testing.T) {
			w, s := open(t), source{}
			m := manifest(s.entry("a/x", "x"), s.entry("empty", ""), s.entry("cache/deep/y", "y"))
			syncGit(t, w, s, m, "cache")
			done, err := w.BeginSetup(Setup{CacheDirs: []string{"cache"}})
			if err := errors.Join(err, done()); err != nil {
				t.Fatal(err)
			}
			at := filepath.Join(filepath.Dir(w.Dir()), filepath.FromSlash(name))
			if name == "meta/git/pack" {
				at = filepath.Join(w.storePath(), stored(t, w).Files[0].Name)
			}
			pipeAt(t, at)
			err = atOnce(t, "the next job", func() error {
				again, err := Open(w.Root(), "example", 0)
				if err != nil {
					return err
				}
				unlock, err := again.Lock()
				if err != nil {
					return err
				}
				defer unlock()
				if err := again.Sync(m, s.fetch, []string{"cache"}); err != nil {
					return err
				}
				return again.Git(m, []string{"cache"})
			})
			if err != nil {
				t.Fatal(err)
			}
			checkGit(t, w, m)
			if read(t, w, "a/x")+read(t, w, "empty")+read(t, w, "cache/deep/y") != "xy" {
				t.Error("wrong content")
			}
		})
	}
}

// After Sync, a setup or a process left behind can still put a pipe anywhere.
func TestAPipeStopsNoLook(t *testing.T) {
	s := source{}
	m := manifest(s.entry("a/x", "x"), s.entry("empty", ""))
	for name, want := range map[string][]string{"a": {"a/x"}, "a/x": {"a/x"}, "empty": {"empty"}} {
		t.Run(name, func(t *testing.T) {
			w := open(t)
			if err := w.Sync(m, s.fetch, nil); err != nil {
				t.Fatal(err)
			}
			pipeAt(t, filepath.Join(w.Dir(), name))
			var changed []string
			err := atOnce(t, "Changed", func() (err error) { changed, err = w.Changed(m); return err })
			if err != nil || !slices.Equal(changed, want) {
				t.Errorf("got %v %v", changed, err)
			}
			if err := atOnce(t, "Git", func() error { return w.Git(m, nil) }); err == nil {
				t.Error("a commit of a pipe")
			}
		})
	}
}

// What was looked at can be replaced before it is opened.
func TestAPipeInTheLastMoment(t *testing.T) {
	w := open(t)
	if err := errors.Join(syscall.Mkfifo(filepath.Join(w.Dir(), "pipe"), 0o600), syscall.Mkfifo(filepath.Join(w.meta, "group-1"), 0o600)); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(w.Dir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for what, f := range map[string]func() error{
		"folder.open": func() error { _, err := (&folder{root: root}).open("pipe"); return err },
		"addFile": func() error {
			_, err := (&packer{}).addFile(&folder{root: root}, snapshot.Entry{Path: "pipe"})
			return err
		},
		"putCopy": func() error { return putCopy(root, "pipe", snapshot.Entry{}, nil) },
		"sound": func() error {
			if sound(filepath.Join(w.Dir(), "pipe")) {
				return nil
			}
			return errors.New("not sound")
		},
	} {
		if err := atOnce(t, what, f); err == nil {
			t.Errorf("%s takes a pipe", what)
		}
	}
	err = atOnce(t, "RecordGroup", func() error {
		forget, err := w.RecordGroup(1)
		if err == nil {
			forget()
		}
		return err
	})
	if err != nil {
		t.Error(err)
	}
}
