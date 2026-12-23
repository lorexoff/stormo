package workspace

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lorexoff/stormo/internal/snapshot"
)

func finish(t *testing.T, w *Workspace, s Setup) {
	t.Helper()
	done, err := w.BeginSetup(s)
	if err == nil {
		err = done()
	}
	if err != nil {
		t.Fatal(err)
	}
	if !w.SetupDone(s) {
		t.Fatal("a setup just done has to be repeated")
	}
}

func TestSetupRepeatsWhenALockfileChanges(t *testing.T) {
	for _, name := range []string{"pnpm-lock.yaml", "apps/api/package-lock.json", "a/b/c/go.sum", "bun.lock", "bun.lockb", "uv.lock",
		"poetry.lock", "Pipfile.lock", "requirements.txt", "Gemfile.lock", "gradle.lockfile", "packages.lock.json", "deno.lock"} {
		w, s := open(t), source{}
		setup := Setup{Command: "install", Manifest: manifest(s.entry(name, "v1"), s.entry("main.go", "1"))}
		if w.SetupDone(setup) {
			t.Fatal("first setup not required")
		}
		finish(t, w, setup)
		setup.Manifest = manifest(s.entry("main.go", "2"), s.entry(name, "v1"))
		if !w.SetupDone(setup) {
			t.Errorf("%s: repeated although it is the same", name)
		}
		setup.Manifest = manifest(s.entry(name, "v2"), s.entry("main.go", "1"))
		if w.SetupDone(setup) {
			t.Errorf("%s: change ignored", name)
		}
		setup.Manifest = manifest(s.entry("moved/"+name, "v1"), s.entry("main.go", "1"))
		if w.SetupDone(setup) {
			t.Errorf("%s: move ignored", name)
		}
	}
}

func TestSetupRepeatsWhenAToolChanges(t *testing.T) {
	w := open(t)
	node := Setup{Command: "install", Tools: map[string]string{"node": "24.1"}}
	both := Setup{Command: "install", Tools: map[string]string{"node": "24.1", "flutter": "3.1"}}
	finish(t, w, node)
	if w.SetupDone(both) {
		t.Fatal("a tool with an unknown version was ignored")
	}
	finish(t, w, both)
	// Two jobs with different tools must not make each other repeat it.
	if !w.SetupDone(node) {
		t.Fatal("repeated for a job that needs fewer tools")
	}
	finish(t, w, node)
	if !w.SetupDone(both) {
		t.Fatal("the versions known before were forgotten")
	}
	node.Tools = map[string]string{"node": "26.0"}
	if w.SetupDone(node) {
		t.Fatal("changed version ignored")
	}
}

// Only the last setup counts: the one before was for another state of the caches.
func TestSetupRepeatsWhenGoingBack(t *testing.T) {
	w := open(t)
	a, b := Setup{Command: "a", Tools: map[string]string{"x": "1"}}, Setup{Command: "b"}
	finish(t, w, a)
	finish(t, w, b)
	if w.SetupDone(a) {
		t.Fatal("the setup of another command was taken for this one")
	}
	if _, err := w.BeginSetup(a); err != nil {
		t.Fatal(err)
	}
	if w.SetupDone(a) || w.SetupDone(b) {
		t.Fatal("a setup that did not end counts as done")
	}
}

// What Sync takes from the caches, only a setup can bring back.
func TestSyncThatTouchesACacheRepeatsTheSetup(t *testing.T) {
	keep := func(s source) snapshot.Entry { return s.entry("a.txt", "x") }
	for name, second := range map[string]struct {
		caches []string
		repeat bool
	}{
		"same":           {[]string{"node_modules", "vendor"}, false},
		"one more":       {[]string{"node_modules", "other", "vendor"}, false},
		"one is missing": {[]string{"vendor"}, true},
	} {
		w, s := open(t), source{}
		setup := Setup{Command: "install", CacheDirs: []string{"node_modules", "vendor"}}
		mustSync(t, w, s, setup.CacheDirs, keep(s))
		finish(t, w, setup)
		mustSync(t, w, s, second.caches, keep(s))
		if w.SetupDone(setup) == second.repeat {
			t.Errorf("%s: repeat should be %v", name, second.repeat)
		}
	}

	w, s := open(t), source{}
	setup := Setup{Command: "install", CacheDirs: []string{"vendor"}}
	mustSync(t, w, s, setup.CacheDirs, keep(s), s.entry("vendor/x", "x"))
	finish(t, w, setup)
	mustSync(t, w, s, setup.CacheDirs, keep(s))
	if w.SetupDone(setup) {
		t.Error("not repeated after a file left a cache")
	}
}

func TestUndeclared(t *testing.T) {
	w, s := open(t), source{}
	m := manifest(s.entry("apps/api/main.go", "x"), s.entry("apps/web/main.go", "x"), s.entry("one/main.go", "x"))
	caches := []string{"node_modules", ".plugins"}
	mustSync(t, w, s, caches, m.Entries...)
	for _, rel := range []string{"node_modules/a/i.js", "apps/api/node_modules/b", "apps/api/.plugins"} {
		put(t, w, rel)
	}
	got, err := w.Undeclared(m, caches)
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, rel := range []string{"vendor/a/b", "vendor/c", "apps/api/dist/x/y", "apps/web/dist/z", "one/gen/deep/f", "one/loose.txt"} {
		put(t, w, rel)
	}
	got, err = w.Undeclared(m, caches)
	want := []string{"dist", "one/gen", "one/loose.txt", "vendor"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v, %v", got, err)
	}
	// Declared as told, they stay and nothing is left to declare.
	caches = append(caches, want...)
	mustSync(t, w, s, caches, m.Entries...)
	for _, rel := range []string{"vendor/a/b", "apps/web/dist/z", "one/gen/deep/f", "one/loose.txt"} {
		if !exists(w, filepath.FromSlash(rel)) {
			t.Errorf("%s was removed", rel)
		}
	}
	if got, err = w.Undeclared(m, caches); err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
}
