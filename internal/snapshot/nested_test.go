package snapshot

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// nestedRepo has a repository at libs/core inside the project, as a submodule
// (a gitlink in the index) or untracked.
func nestedRepo(t *testing.T, submodule bool) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	dir := gitRepo(t)
	core := filepath.Join(dir, "libs", "core")
	write(t, dir, "libs/core/a.test.ts", "x")
	write(t, dir, "libs/ok/a.test.ts", "x")
	run(t, core, "git", "init", "-q")
	run(t, core, "git", "add", "-A")
	run(t, core, "git", "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "c")
	if submodule {
		run(t, dir, "git", "add", "libs/core")
	}
	return dir
}

// What git lists as one directory must not vanish from the copy in silence.
func TestBuildRefusesSubmodulesAndNestedRepositories(t *testing.T) {
	for name, submodule := range map[string]bool{"submodule": true, "nested repository": false} {
		t.Run(name, func(t *testing.T) {
			dir := nestedRepo(t, submodule)
			_, err := Build(dir, Options{})
			var nested *NestedError
			if !errors.As(err, &nested) || !slices.Equal(nested.Paths, []string{"libs/core"}) {
				t.Fatalf("got %v", err)
			}
			for _, pattern := range []string{"libs/core", "./libs/core/", "libs/core/**", "**/core"} {
				m, err := Build(dir, Options{Exclude: []string{pattern}})
				if err != nil || find(m, "libs/ok/a.test.ts") == nil {
					t.Fatalf("excluded with %s: %v %+v", pattern, err, m)
				}
			}
		})
	}
}

// A submodule that was never initialised is an empty directory.
func TestBuildRefusesEmptySubmodule(t *testing.T) {
	dir := nestedRepo(t, true)
	core := filepath.Join(dir, "libs", "core")
	if err := os.RemoveAll(core); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(core, 0o700); err != nil {
		t.Fatal(err)
	}
	var nested *NestedError
	if _, err := Build(dir, Options{}); !errors.As(err, &nested) {
		t.Fatalf("got %v", err)
	}
}

// A tracked file that became a directory is only a deleted file.
func TestBuildAcceptsFileReplacedByDirectory(t *testing.T) {
	dir := gitRepo(t)
	write(t, dir, "d", "x")
	run(t, dir, "git", "add", "d")
	if err := os.Remove(filepath.Join(dir, "d")); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "d/new.txt", "y")
	m, err := Build(dir, Options{})
	if err != nil || find(m, "d/new.txt") == nil || find(m, "d") != nil {
		t.Fatalf("got %v %+v", err, m)
	}
}

func TestBuildExcludesByPattern(t *testing.T) {
	dir := gitRepo(t)
	write(t, dir, "docs/a/b.md", "x")
	write(t, dir, "keep.md", "x")
	write(t, dir, "x.log", "x")
	m, err := Build(dir, Options{Exclude: []string{"docs/**", "*.log"}})
	if err != nil || find(m, "keep.md") == nil || find(m, "docs/a/b.md") != nil || find(m, "x.log") != nil {
		t.Fatalf("got %v %+v", err, m)
	}
}
