package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

// A job may replace a folder of the lane with a link or a file. What it
// points to is not ours to empty or to fill.
func TestFolderOfTheLaneReplaced(t *testing.T) {
	for _, act := range []string{"reset", "sync"} {
		for _, what := range []string{"src link", "meta link", "src file"} {
			w, s := open(t), source{}
			outside := t.TempDir()
			precious := filepath.Join(outside, "precious")
			if err := os.WriteFile(precious, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			dir := w.src
			if what == "meta link" {
				dir = w.meta
			}
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			err := os.Symlink(outside, dir)
			if what == "src file" {
				_ = os.Remove(dir)
				err = os.WriteFile(dir, nil, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if act == "reset" {
				err = w.Reset()
			} else if what != "meta link" {
				err = w.Sync(manifest(s.entry("a", "1")), s.fetch, nil)
			} else {
				continue
			}
			if err != nil {
				t.Errorf("%s, %s: %v", act, what, err)
			}
			if entries, _ := os.ReadDir(outside); len(entries) != 1 {
				t.Errorf("%s, %s: the folder outside has %v", act, what, entries)
			}
			if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
				t.Errorf("%s, %s: %v, %v", act, what, info, err)
			}
		}
	}
}

// Also when the link is the whole lane.
func TestLaneReplacedByALink(t *testing.T) {
	root := t.TempDir()
	w, err := Open(root, "example", 0)
	if err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	lane := filepath.Dir(w.src)
	for _, err := range []error{
		os.MkdirAll(filepath.Join(outside, "src"), 0o700),
		os.WriteFile(filepath.Join(outside, "src", "precious"), []byte("x"), 0o600),
		os.RemoveAll(lane),
		os.Symlink(outside, lane),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	// The next job of the lane opens it again.
	if w, err = Open(root, "example", 0); err == nil {
		err = w.Reset()
	}
	if err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "src", "precious")); err != nil {
		t.Error(err)
	}
}
