package snapshot

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// TestMain lets the test binary stand in for stormo inside a git hook: it saves
// the manifest of its directory.
func TestMain(m *testing.M) {
	if out := os.Getenv("SNAPSHOT_TEST_MANIFEST"); out != "" {
		manifest, err := Build(".", Options{})
		if err != nil {
			panic(err)
		}
		b, err := json.Marshal(manifest)
		if err != nil {
			panic(err)
		}
		if err := os.WriteFile(out, b, 0o600); err != nil {
			panic(err)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// A hook of a linked worktree gets GIT_DIR and GIT_INDEX_FILE: with them git
// takes the project's folder for the top of the tree, and files drop out of the
// copy without a word.
func TestBuildInAGitHookGivesTheSameCopy(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	main := gitRepo(t)
	// Files are lost with a rule in the project's folder, and gained with one
	// above it, which git no longer reads.
	write(t, main, ".gitignore", "*.log\n")
	write(t, main, "app/.gitignore", "*.cfg\n")
	write(t, main, "app/kept.cfg", "tracked and ignored")
	write(t, main, "app/a.txt", "x")
	run(t, main, "git", "add", "-A")
	run(t, main, "git", "add", "-f", "app/kept.cfg")
	run(t, main, "git", "commit", "-qm", "app")
	linked := filepath.Join(t.TempDir(), "linked")
	run(t, main, "git", "worktree", "add", "-q", "-b", "work", linked)

	// Staged for the first time, and ignored: only the index says it belongs.
	write(t, linked, "app/new.cfg", "staged")
	run(t, linked, "git", "add", "-f", "app/new.cfg")
	write(t, linked, "app/junk.log", "ignored above the project")
	app := filepath.Join(linked, "app")
	outside, err := Build(app, Options{})
	if err != nil || find(outside, "kept.cfg") == nil || find(outside, "new.cfg") == nil {
		t.Fatalf("outside the hook: %v %+v", err, outside)
	}

	hooks, got := t.TempDir(), filepath.Join(t.TempDir(), "manifest")
	write(t, hooks, "pre-commit", "#!/bin/sh\ncd app && SNAPSHOT_TEST_MANIFEST='"+got+"' exec '"+os.Args[0]+"'\n")
	if err := os.Chmod(filepath.Join(hooks, "pre-commit"), 0o700); err != nil {
		t.Fatal(err)
	}
	run(t, linked, "git", "-c", "core.hooksPath="+hooks, "commit", "-qm", "user")
	b, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	var inside Manifest
	if err := json.Unmarshal(b, &inside); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(inside, outside) {
		t.Fatalf("in the hook\n%+v\noutside\n%+v", inside, outside)
	}
}
