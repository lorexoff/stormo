package config

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

// An entry of cache_dirs that can never match is refused, and the others
// are read as written by hand.
func TestCacheDirs(t *testing.T) {
	p, s, err := loadText(t, "project: p\ncache_dirs: [node_modules/, ./target]\njobs:\n  t:\n    run: x\n    cache_dirs: [./apps/web//.venv/]\n")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"apps/web/.venv", "node_modules", "target"}; !slices.Equal(p.Jobs["t"].CacheDirs, want) ||
		!slices.Equal(p.CacheDirs, []string{"node_modules", "target"}) {
		t.Fatal(p.CacheDirs, p.Jobs["t"].CacheDirs)
	}
	if errs := Validate(p, s, t.TempDir()); len(errs) > 0 {
		t.Fatal(errs)
	}
	for _, entry := range []string{"", ".", "./", "/tmp/x", "../x", "a/../b/..", "apps/*/node_modules", `a\b`} {
		for _, where := range []string{"cache_dirs: [%]\njobs:\n  t: { run: x }\n", "jobs:\n  t: { run: x, cache_dirs: [%] }\n"} {
			text := "project: p\n" + strings.Replace(where, "%", strconv.Quote(entry), 1)
			p, s, err := loadText(t, text)
			if err != nil {
				t.Fatal(err)
			}
			if errs := Validate(p, s, t.TempDir()); len(errs) != 1 || !errorsContain(errs, "cache_dirs") {
				t.Errorf("%q: %v", text, errs)
			}
		}
	}
}
