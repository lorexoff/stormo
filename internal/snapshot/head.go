package snapshot

import (
	"os/exec"
	"strings"

	"github.com/lorexoff/stormo/internal/platform"
)

// Head returns the commit that the tree under root starts from, "" if it is not
// known, and whether the tree differs from it in anything that Build copies. It
// does not know of the changes that git was told to hide: Options.Hidden does.
func Head(root string) (commit string, dirty bool) {
	// Without the lock: nobody else working in the tree is disturbed.
	out, err := git(root, "--no-optional-locks", "status", "--porcelain=v2", "--branch", "--untracked-files=normal",
		"--ignore-submodules=none", "-z", "--", ".")
	if err != nil {
		return "", true
	}
	for record := range strings.SplitSeq(out, "\x00") {
		oid, isCommit := strings.CutPrefix(record, "# branch.oid ")
		switch {
		case isCommit && oid != "(initial)":
			commit = oid
		case record != "" && !strings.HasPrefix(record, "# "):
			dirty = true
		}
	}
	return commit, dirty || commit == ""
}

// Prefix is the path of root from the top of its repository, "" at the top.
func Prefix(root string) (string, error) {
	out, err := git(root, "rev-parse", "--show-prefix")
	return strings.TrimSuffix(out, "\n"), err
}

// Show returns a file of a commit, by its path from the top of the repository.
func Show(root, commit, path string) ([]byte, error) {
	out, err := git(root, "show", commit+":"+path)
	return []byte(out), err
}

func git(root string, args ...string) (string, error) {
	cmd := exec.Command("git", args...) //nolint:gosec // G204: fixed binary and arguments, no shell
	cmd.Dir = root
	cmd.Env = platform.WithoutGit(cmd.Environ())
	out, err := cmd.Output()
	return string(out), err
}
