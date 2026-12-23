package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

// A job left in a cache something of the wrong shape where a file of the
// copy goes.
func TestSyncRemovesWhatIsInTheWayInACache(t *testing.T) {
	for name, spoil := range map[string]func(w *Workspace, outside string) error{
		"file for a folder": func(w *Workspace, _ string) error {
			return replace(w, "vendor/a", func(p string) error { return os.WriteFile(p, nil, 0o600) })
		},
		"link for a folder": func(w *Workspace, outside string) error {
			return replace(w, "vendor/a", func(p string) error { return os.Symlink(outside, p) })
		},
		"folder for a file": func(w *Workspace, outside string) error {
			return replace(w, "vendor/a/f", func(p string) error {
				if err := os.MkdirAll(filepath.Join(p, "closed"), 0o700); err != nil {
					return err
				}
				if err := os.Symlink(outside, filepath.Join(p, "link")); err != nil {
					return err
				}
				if err := os.WriteFile(filepath.Join(p, "closed", "g"), nil, 0o600); err != nil {
					return err
				}
				return os.Chmod(filepath.Join(p, "closed"), 0o500)
			})
		},
	} {
		w, s := open(t), source{}
		m := manifest(s.entry("vendor/a/f", "x"), s.entry("main", "1"))
		caches := []string{"vendor"}
		mustSync(t, w, s, caches, m.Entries...)
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "precious"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := spoil(w, outside); err != nil {
			t.Fatal(name, err)
		}
		if err := w.Sync(m, s.fetch, caches); err != nil {
			t.Fatal(name, err)
		}
		if got := read(t, w, "vendor/a/f"); got != "x" {
			t.Errorf("%s: %q", name, got)
		}
		if entries, _ := os.ReadDir(outside); len(entries) != 1 {
			t.Errorf("%s: outside has %v", name, entries)
		}
	}
}

func replace(w *Workspace, rel string, put func(string) error) error {
	p := filepath.Join(w.Dir(), filepath.FromSlash(rel))
	if err := os.RemoveAll(p); err != nil {
		return err
	}
	return put(p)
}
