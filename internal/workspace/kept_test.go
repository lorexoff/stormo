package workspace

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// What a setup changes in a file of the copy is lost at the next Sync.
func TestChangedFilesOfTheCopy(t *testing.T) {
	w, s := open(t), source{}
	link := s.entry("link", "")
	link.SHA256, link.Link, link.Mode = "", "same", 0o777
	m := manifest(s.entry("edited", "1"), s.entry("removed", "1"), s.entry("mode", "1"), s.entry("same", "1"),
		s.entry("rewritten", "1"), s.entry("vendor/x", "1"), link)
	mustSync(t, w, s, []string{"vendor"}, m.Entries...)
	if got, err := w.Changed(m); err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
	path := func(rel string) string { return filepath.Join(w.Dir(), rel) }
	later := time.Now().Add(time.Hour)
	for _, err := range []error{
		os.WriteFile(path("edited"), []byte("2"), 0o600),
		os.WriteFile(path("vendor/x"), []byte("2"), 0o600),
		os.Remove(path("removed")),
		os.Chmod(path("mode"), 0o700),
		os.Chtimes(path("rewritten"), later, later), // the same content again changes nothing
		os.Chtimes(path("edited"), later, later),
		os.Chtimes(path("vendor/x"), later, later),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := w.Changed(m)
	if want := []string{"edited", "mode", "removed", "vendor/x"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v, %v", got, err)
	}
}

// Permissions a job changed do not reach the next one.
func TestSyncRestoresPermissions(t *testing.T) {
	w, s := open(t), source{}
	script := s.entry("bin/script.sh", "x")
	script.Mode = 0o755
	entries := []struct {
		rel  string
		mode os.FileMode
	}{{"bin/script.sh", 0o644}, {"data", 0}, {"closed", 0o500}, {"bin", 0o500}, {".", 0o500}}
	m := manifest(script, s.entry("data", "x"), s.entry("closed/f", "x"))
	mustSync(t, w, s, nil, m.Entries...)
	for _, e := range entries {
		if err := os.Chmod(filepath.Join(w.Dir(), e.rel), e.mode); err != nil {
			t.Fatal(err)
		}
	}
	mustSync(t, w, s, nil, m.Entries...)
	for rel, want := range map[string]fs.FileMode{"bin/script.sh": 0o755, "data": 0o644, "closed": 0o700, "bin": 0o700, ".": 0o700} {
		info, err := os.Stat(filepath.Join(w.Dir(), rel))
		if err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v, %v, want %v", rel, info.Mode(), err, want)
		}
	}
}
