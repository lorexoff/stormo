package snapshot

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Git has both names; what the disk makes of them decides. The answer is the
// same with a warm index.
func TestBuildRefusesTwoNamesForOneFile(t *testing.T) {
	for _, tt := range []struct{ a, b string }{{"docs/A.txt", "docs/a.txt"}, {"Docs/a.txt", "docs/a.txt"}, {"docs/L", "docs/l"}} {
		clock := useClock(t, false)
		dir, index := gitRepo(t), filepath.Join(t.TempDir(), "index")
		if tt.a == "docs/L" {
			if err := os.Mkdir(filepath.Join(dir, "docs"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("target", filepath.Join(dir, tt.a)); err != nil {
				t.Fatal(err)
			}
		} else {
			write(t, dir, tt.a, "one")
		}
		run(t, dir, "git", "add", "-A")
		clock.jump(3 * time.Second)
		build(t, dir, index)
		_, err := os.Lstat(filepath.Join(dir, tt.b))
		ignores := err == nil
		run(t, dir, "git", "-c", "core.ignorecase=false", "update-index", "--add", "--cacheinfo",
			"100644,e69de29bb2d1d6434b8b29ae775ad8c2e48c5391,"+tt.b)
		for range 2 {
			_, err := Build(dir, Options{Index: index})
			var c *ClashError
			if !ignores {
				if err != nil {
					t.Fatal(err)
				}
				continue // the second name is only a deleted file
			}
			if !errors.As(err, &c) || *c != (ClashError{A: tt.a, B: tt.b}) {
				t.Fatalf("%s: got %v", tt.a, err)
			}
		}
	}
}

func TestBuildAcceptsHardLinks(t *testing.T) {
	dir := gitRepo(t)
	write(t, dir, "a.txt", "one")
	names := []string{"b.txt", "sub/a.txt"}
	if _, err := os.Lstat(filepath.Join(dir, "A.txt")); err != nil { // the disk tells them apart
		names = append(names, "A.txt")
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if err := os.Link(filepath.Join(dir, "a.txt"), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	m, err := Build(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range append(names, "a.txt") {
		if find(m, name) == nil {
			t.Errorf("%s is missing", name)
		}
	}
}

// APFS takes more than the case for the same: two ways to write an accent, and
// letters that become two. The disk says it, no list of ours.
func TestBuildRefusesNamesTheDiskFolds(t *testing.T) {
	for _, tt := range []struct{ a, b string }{
		{"caf\u00e9.txt", "cafe\u0301.txt"}, {"cafe\u0301.txt", "caf\u00e9.txt"}, {"caf\u00e9/a", "cafe\u0301/a"},
		{"stra\u00dfe.txt", "strasse.txt"}, {"\ufb01n", "fin"}, {"\u0130", "i\u0307"},
	} {
		dir := gitRepo(t)
		write(t, dir, tt.a, "one")
		_, err := os.Lstat(filepath.Join(dir, tt.b))
		same := err == nil
		for _, name := range []string{tt.a, tt.b} {
			run(t, dir, "git", "-c", "core.precomposeunicode=false", "update-index", "--add", "--cacheinfo",
				"100644,e69de29bb2d1d6434b8b29ae775ad8c2e48c5391,"+name)
		}
		_, err = Build(dir, Options{})
		var c *ClashError
		if errors.As(err, &c) != same || err != nil && !same {
			t.Errorf("%+q and %+q, one name for the disk: %v; got %v", tt.a, tt.b, same, err)
		}
		if same && (c == nil || *c != (ClashError{A: min(tt.a, tt.b), B: max(tt.a, tt.b)})) {
			t.Errorf("%+q and %+q: %+v", tt.a, tt.b, c)
		}
	}
}

// Two accents that look the same must not be shown as twice the same name.
func TestClashErrorShowsTheDifference(t *testing.T) {
	for want, e := range map[string]ClashError{
		`takes "A.txt" and "a.txt" for the same name`:                          {A: "A.txt", B: "a.txt"},
		"takes \"stra\u00dfe\" and \"strasse\" (and 2 more) for the same name": {A: "stra\u00dfe", B: "strasse", More: 2},
		`takes "cafe\u0301" and "caf\u00e9" for the same name`:                 {A: "cafe\u0301", B: "caf\u00e9"},
	} {
		if !strings.Contains(e.Error(), want) {
			t.Errorf("got %s, want %s", e.Error(), want)
		}
	}
}

// Every file of a group of hard links is looked up in its folder once.
func TestBuildAcceptsManyHardLinks(t *testing.T) {
	dir := gitRepo(t)
	write(t, dir, "d/first", "one")
	for i := range 1500 {
		if err := os.Link(filepath.Join(dir, "d", "first"), filepath.Join(dir, "d", fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	if m, err := Build(dir, Options{}); err != nil || find(m, "d/1499") == nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}
