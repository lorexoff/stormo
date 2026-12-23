package snapshot

import (
	"path/filepath"
	"testing"
)

func TestHead(t *testing.T) {
	dir := t.TempDir()
	run(t, dir, "git", "init", "-q")
	run(t, dir, "git", "config", "status.showUntrackedFiles", "no")
	write(t, dir, "sub/a.txt", "a")
	write(t, dir, ".gitignore", "ignored\n")
	want := func(what, root string, dirty bool) string {
		t.Helper()
		commit, got := Head(root)
		if got != dirty {
			t.Errorf("%s: dirty is %v", what, got)
		}
		return commit
	}
	sub := filepath.Join(dir, "sub")
	run(t, dir, "git", "add", ".")
	if c := want("no commit", dir, true); c != "" {
		t.Errorf("commit %q", c)
	}
	run(t, dir, "git", "-c", "user.name=n", "-c", "user.email=e@example.com", "commit", "-qm", "m")
	if c := want("clean", dir, false); len(c) != 40 {
		t.Errorf("commit %q", c)
	}
	write(t, dir, "ignored", "x")
	want("ignored file", dir, false)
	write(t, dir, "new.txt", "x")
	want("new file", dir, true)
	want("new file outside the project", sub, false)
	write(t, dir, "sub/a.txt", "b")
	want("change", sub, true)
	run(t, dir, "git", "add", ".")
	want("staged change", sub, true)
	if c := want("no repository", t.TempDir(), true); c != "" {
		t.Errorf("commit %q", c)
	}
}
