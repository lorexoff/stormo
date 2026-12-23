package workspace

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lorexoff/stormo/internal/snapshot"
)

func put(t *testing.T, w *Workspace, rel string) {
	t.Helper()
	p := filepath.Join(w.Dir(), rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("made by a job"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustSync(t *testing.T, w *Workspace, s source, caches []string, entries ...snapshot.Entry) {
	t.Helper()
	if err := w.Sync(manifest(entries...), s.fetch, caches); err != nil {
		t.Fatal(err)
	}
}

func TestSyncRemovesDeletedFilesInsideACache(t *testing.T) {
	w, s := open(t), source{}
	caches := []string{"vendor"}
	keep := s.entry("a.txt", "x")
	mustSync(t, w, s, caches, keep, s.entry("vendor/patch/p.txt", "p"), s.entry("vendor/dir", "d"), s.entry("vendor/moved/f", "f"))
	put(t, w, "vendor/patch/installed")
	// What a job put in the place of a file, or of its parent, is not the file.
	os.Remove(filepath.Join(w.Dir(), "vendor/dir"))
	put(t, w, "vendor/dir/installed")
	os.RemoveAll(filepath.Join(w.Dir(), "vendor/moved"))
	put(t, w, "vendor/other/f")
	if err := os.Symlink("other", filepath.Join(w.Dir(), "vendor/moved")); err != nil {
		t.Fatal(err)
	}

	mustSync(t, w, s, caches, keep)
	if exists(w, "vendor/patch/p.txt") {
		t.Error("the deleted file is still there")
	}
	for _, rel := range []string{"vendor/patch/installed", "vendor/dir/installed", "vendor/other/f", "vendor/moved"} {
		if !exists(w, rel) {
			t.Errorf("%s is gone from the cache", rel)
		}
	}
}

// A copy that stopped halfway has written files too.
func TestSyncRemovesFilesOfAnInterruptedCopy(t *testing.T) {
	w, s := open(t), source{}
	caches := []string{"vendor"}
	bad := s.entry("z.txt", "z")
	fetch := func(shas []string, save func(string, io.Reader) error) error {
		if err := s.fetch(slices.DeleteFunc(shas, func(sha string) bool { return sha == bad.SHA256 }), save); err != nil {
			return err
		}
		return errors.New("coordinator gone")
	}
	if err := w.Sync(manifest(s.entry("vendor/new.txt", "n"), bad), fetch, caches); err == nil {
		t.Fatal("no error")
	}
	mustSync(t, w, s, caches, s.entry("a.txt", "x"))
	if exists(w, "vendor/new.txt") {
		t.Fatal("a file of the interrupted copy is still there")
	}
}

func chmod(t *testing.T, mode os.FileMode, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(p, 0o700) }) // for TempDir
	}
}

func TestReadOnlyLeftoversAreRemoved(t *testing.T) {
	for name, mode := range map[string]os.FileMode{"read-only": 0o500, "closed": 0, "not searchable": 0o600} {
		for _, reset := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				w, s := open(t), source{}
				outside := filepath.Join(t.TempDir(), "outside")
				if err := os.MkdirAll(filepath.Join(outside, "dir"), 0o700); err != nil {
					t.Fatal(err)
				}
				caches := []string{"cache"}
				mustSync(t, w, s, caches, s.entry("a.txt", "x"), s.entry("src/old.txt", "o"), s.entry("cache/in/old.txt", "o"))
				put(t, w, "out/deep/file")
				put(t, w, "cache/in/kept")
				for _, link := range []string{"out/deep/link", "link"} {
					if err := os.Symlink(outside, filepath.Join(w.Dir(), link)); err != nil {
						t.Fatal(err)
					}
				}
				chmod(t, 0o400, filepath.Join(w.Dir(), "out/deep/file"))
				chmod(t, mode, outside, filepath.Join(w.Dir(), "cache/in"), filepath.Join(w.Dir(), "out/deep"),
					filepath.Join(w.Dir(), "out"), filepath.Join(w.Dir(), "src"), w.Dir())

				if reset {
					if err := w.Reset(); err != nil {
						t.Fatal(err)
					}
					if left, err := os.ReadDir(w.Dir()); err != nil || len(left) != 0 {
						t.Fatalf("left %v, %v", left, err)
					}
				}
				// src/new.txt needs a directory that is not to be removed.
				mustSync(t, w, s, caches, s.entry("a.txt", "y"), s.entry("src/new.txt", "n"))
				if read(t, w, "a.txt") != "y" || read(t, w, "src/new.txt") != "n" {
					t.Error("wrong content")
				}
				for _, rel := range []string{"out", "link", "src/old.txt", "cache/in/old.txt"} {
					if exists(w, rel) {
						t.Errorf("%s is still there", rel)
					}
				}
				if exists(w, "cache/in/kept") == reset {
					t.Errorf("reset %v: wrong content of the cache", reset)
				}
				if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != mode {
					t.Errorf("a link was followed out of the workspace: %v %v", info.Mode(), err)
				}
			})
		}
	}
}

// A job may replace a cache with a link; the copy has files there.
func TestSyncReplacesALinkInThePlaceOfACache(t *testing.T) {
	w, s := open(t), source{}
	caches := []string{"vendor"}
	mustSync(t, w, s, caches, s.entry("vendor/a.txt", "a"))
	if err := os.RemoveAll(filepath.Join(w.Dir(), "vendor")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(w.Dir(), "vendor")); err != nil {
		t.Fatal(err)
	}
	mustSync(t, w, s, caches, s.entry("vendor/a.txt", "a"))
	if info, err := os.Lstat(filepath.Join(w.Dir(), "vendor")); err != nil || !info.IsDir() || read(t, w, "vendor/a.txt") != "a" {
		t.Fatalf("%v %v", info, err)
	}
}
