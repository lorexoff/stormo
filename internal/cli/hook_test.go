package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// stormo run from a pre-commit hook of a linked worktree. git gives the
// hook GIT_DIR and GIT_INDEX_FILE: a job that makes a repository of its own
// must not put its file into the user's commit.
func TestRunFromAGitHookLeavesTheRepositoryAlone(t *testing.T) {
	l := newLocal(t)
	main := l.app.Cwd
	write(t, filepath.Join(main, "stormo.yaml"), `project: example
jobs:
  fixture:
    needs: { location: local }
    run: >-
      cd "$(mktemp -d)" && git init -q && echo x > f && git add f &&
      git -c user.name=t -c user.email=t@example.com commit -qm "fixture commit from a test"
`, 0o600)
	git(t, main, "add", "-A")
	git(t, main, "commit", "-qm", "base")
	linked := filepath.Join(t.TempDir(), "linked")
	git(t, main, "worktree", "add", "-q", "-b", "work", linked)
	hooks := t.TempDir()
	write(t, filepath.Join(hooks, "pre-commit"), "#!/bin/sh\nexec \"$STORMO\" run fixture\n", 0o700)
	write(t, filepath.Join(linked, "a.txt"), "changed", 0o600)

	cmd := exec.Command("git", "-c", "user.name=t", "-c", "user.email=t@example.com",
		"-c", "core.hooksPath="+hooks, "commit", "-qam", "user")
	cmd.Dir = linked
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull,
		"STORMO="+os.Args[0], "STORMO_CLI_TEST_PROCESS=1", "STORMO_HOME="+l.app.Home)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "succeeded") {
		t.Fatalf("commit: %v\n%s", err, out)
	}
	if log := git(t, linked, "log", "--format=%s"); log != "user\nbase\n" {
		t.Errorf("commits %q", log)
	}
	if files := git(t, linked, "show", "--name-only", "--format=", "HEAD"); files != "a.txt\n" {
		t.Errorf("the user's commit holds %q", files)
	}
	if status := git(t, linked, "status", "--porcelain"); status != "" {
		t.Errorf("status %q", status)
	}
}
