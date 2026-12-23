package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

// A cache that the setup left and a job deleted is made again.
func TestSetupRepeatsWhenACacheIsGone(t *testing.T) {
	w, s := open(t), source{}
	setup := Setup{Command: "install", CacheDirs: []string{"node_modules", "target"}}
	mustSync(t, w, s, setup.CacheDirs, s.entry("apps/web/main", "x"))
	done, err := w.BeginSetup(setup)
	if err != nil {
		t.Fatal(err)
	}
	put(t, w, "node_modules/a/i.js")
	put(t, w, "apps/web/node_modules/b")
	if err := done(); err != nil {
		t.Fatal(err)
	}
	// What a job adds or removes inside a cache is its business, and so is one
	// that the setup did not make.
	put(t, w, "target/out")
	for _, rel := range []string{"node_modules/a", "target"} {
		if err := os.RemoveAll(filepath.Join(w.Dir(), rel)); err != nil {
			t.Fatal(err)
		}
	}
	if !w.SetupDone(setup) {
		t.Fatal("repeated with every cache of the setup there")
	}
	if err := os.RemoveAll(filepath.Join(w.Dir(), "apps/web/node_modules")); err != nil {
		t.Fatal(err)
	}
	if w.SetupDone(setup) {
		t.Fatal("not repeated without one of its caches")
	}
}
