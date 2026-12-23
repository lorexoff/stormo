package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/snapshot"
)

func TestClash(t *testing.T) {
	for _, tt := range []struct {
		names string
		a, b  string
		more  int
	}{
		{"README.md lib/a lib/b readme.txt", "", "", 0},
		{"README.md lib/a readme.md", "README.md", "readme.md", 0},
		{"lib/A.go lib/a.go lib/a.GO x/a.go", "lib/A.go", "lib/a.go", 1},
		{"Lib/a lib/a", "Lib/a", "lib/a", 0},
		{"Lib/a lib/b", "", "", 0}, // one folder with both files
		{"LIB lib/b", "lib", "LIB", 0},
		{"\u00c9t\u00e9 \u00e9t\u00c9", "\u00c9t\u00e9", "\u00e9t\u00c9", 0},
		{"\u0131 i I", "i", "I", 0}, // the first one is another letter
	} {
		var m snapshot.Manifest
		for name := range strings.FieldsSeq(tt.names) {
			m.Entries = append(m.Entries, snapshot.Entry{Path: name})
		}
		_, parents := index(m)
		err := clash(m, parents)
		var c *snapshot.ClashError
		switch {
		case tt.a == "" && err != nil:
			t.Errorf("%s: %v", tt.names, err)
		case tt.a != "" && (!errors.As(err, &c) || *c != snapshot.ClashError{A: tt.a, B: tt.b, More: tt.more}):
			t.Errorf("%s: %v", tt.names, err)
		}
	}
}

// The disk decides, not the system: a Mac can have one that tells the names apart.
func TestSyncRefusesNamesThatDifferByCase(t *testing.T) {
	w, s := open(t), source{}
	probe := t.TempDir()
	if err := os.WriteFile(filepath.Join(probe, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(probe, "X"))
	ignores := err == nil
	if w.ignoresCase() != ignores {
		t.Fatalf("the disk ignores case: %v", ignores)
	}
	mustSync(t, w, s, nil, s.entry("kept", "1"))
	err = w.Sync(manifest(s.entry("A.txt", "upper"), s.entry("a.txt", "lower")), s.fetch, nil)
	if !ignores {
		if err != nil || read(t, w, "A.txt") != "upper" || read(t, w, "a.txt") != "lower" {
			t.Fatal(err)
		}
		return
	}
	var c *snapshot.ClashError
	if !errors.As(err, &c) || !strings.Contains(err.Error(), `"A.txt" and "a.txt"`) || !strings.Contains(err.Error(), "os: [linux]") {
		t.Fatalf("got %v", err)
	}
	if !exists(w, "kept") || exists(w, "A.txt") {
		t.Error("the workspace was touched")
	}
}

// foldedNames are pairs that some disks take for the same name, and not only
// for the case.
var foldedNames = []struct{ a, b string }{
	{"caf\u00e9.txt", "cafe\u0301.txt"}, {"cafe\u0301.txt", "caf\u00e9.txt"}, {"caf\u00e9/a", "cafe\u0301/a"},
	{"stra\u00dfe.txt", "strasse.txt"}, {"\ufb01n", "fin"}, {"\u0130", "i\u0307"},
}

// sameName asks the disk of the tests.
func sameName(t *testing.T, a, b string) bool {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, filepath.FromSlash(a))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(b)))
	return err == nil
}

func TestSyncRefusesNamesTheDiskFolds(t *testing.T) {
	for _, tt := range foldedNames {
		same := sameName(t, tt.a, tt.b)
		for _, contents := range [][2]string{{"one", "two"}, {"equal", "equal"}} {
			w, s := open(t), source{}
			m := manifest(s.entry("other", "0"), s.entry(tt.a, contents[0]), s.entry(tt.b, contents[1]))
			for range 3 { // it never gets through, and never by turns
				err := w.Sync(m, s.fetch, nil)
				if !same {
					if err != nil || read(t, w, tt.a) != contents[0] || read(t, w, tt.b) != contents[1] {
						t.Fatalf("%+q and %+q: %v", tt.a, tt.b, err)
					}
					continue
				}
				var c *snapshot.ClashError
				if !errors.As(err, &c) || min(c.A, c.B) != min(tt.a, tt.b) || max(c.A, c.B) != max(tt.a, tt.b) ||
					!strings.Contains(err.Error(), "os: [linux]") {
					t.Fatalf("%+q and %+q: %v", tt.a, tt.b, err)
				}
				state := w.loadState()
				if state[tt.a] != (fileState{}) || state[tt.b] != (fileState{}) {
					t.Fatalf("%+q and %+q: the state says %+v and %+v", tt.a, tt.b, state[tt.a], state[tt.b])
				}
			}
			// With one of them renamed the lane is good again.
			mustSync(t, w, s, nil, s.entry("other", "0"), s.entry(tt.a, "one"), s.entry("renamed", "two"))
			if read(t, w, tt.a) != "one" || read(t, w, "renamed") != "two" || !same && exists(w, tt.b) {
				t.Errorf("%+q and %+q: wrong after a rename", tt.a, tt.b)
			}
		}
	}
}

// A lane that an earlier version left with the content of the second name.
func TestSyncRefusesALaneFilledBefore(t *testing.T) {
	tt := foldedNames[0]
	if !sameName(t, tt.a, tt.b) {
		return // the disk tells them apart
	}
	w, s := open(t), source{}
	mustSync(t, w, s, nil, s.entry(tt.a, "one"))
	state := w.loadState()
	other := state[tt.a]
	other.SHA = s.entry(tt.b, "two").SHA256
	if err := os.WriteFile(filepath.Join(w.Dir(), tt.b), []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(w.Dir(), tt.b))
	if err != nil {
		t.Fatal(err)
	}
	other.MTime = info.ModTime()
	state[tt.b] = other
	if err := w.saveState(state); err != nil {
		t.Fatal(err)
	}
	var c *snapshot.ClashError
	if err := w.Sync(manifest(s.entry(tt.a, "one"), s.entry(tt.b, "two")), s.fetch, nil); !errors.As(err, &c) {
		t.Fatalf("got %v", err)
	}
}

// A job may make hard links of files of the copy, as tools that save space do.
func TestSyncAcceptsHardLinksOfAJob(t *testing.T) {
	w, s := open(t), source{}
	m := []snapshot.Entry{s.entry("a", "same"), s.entry("b", "same"), s.entry("sub/c", "same")}
	mustSync(t, w, s, nil, m...)
	for _, name := range []string{"b", "sub/c"} {
		p := filepath.Join(w.Dir(), name)
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(filepath.Join(w.Dir(), "a"), p); err != nil {
			t.Fatal(err)
		}
	}
	m[1] = s.entry("b", "new")
	mustSync(t, w, s, nil, m...)
	if read(t, w, "a") != "same" || read(t, w, "b") != "new" || read(t, w, "sub/c") != "same" {
		t.Error("wrong content")
	}
}
