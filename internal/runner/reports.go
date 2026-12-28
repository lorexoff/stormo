package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/report"
	"github.com/lorexoff/stormo/internal/snapshot"
	"github.com/lorexoff/stormo/internal/workspace"
)

// copiedReport is a junit pattern that matches a file of the project, which
// would be removed with the old reports, or be read as a report of this run.
type copiedReport struct{ pattern, file string }

func (e *copiedReport) Error() string {
	return fmt.Sprintf("suite.reports: %q matches %q, a file of the project, which is never removed: "+
		"write a pattern for a folder that only the run writes, such as \"reports/*.xml\" (an old report: delete it or add it to .gitignore)",
		e.pattern, e.file)
}

// skippedDir tells the directories a report pattern does not enter, unless it
// names them: dependencies, git's own files and the declared caches.
func skippedDir(pattern, dir string, caches []string) bool {
	name := path.Base(dir)
	if name == "node_modules" || name == ".git" {
		return !strings.Contains(pattern, name)
	}
	return workspace.Cached(dir, caches) && !slices.Contains(strings.Split(pattern, "/"), name)
}

// CheckReports refuses a junit suite whose report patterns match a file of the
// copy.
func CheckReports(s *config.Suite, m snapshot.Manifest) error {
	if s == nil || s.Type != config.SuiteJUnit {
		return nil
	}
	for _, written := range s.Reports {
		pattern := strings.TrimPrefix(written, "./")
		re := report.Glob(pattern)
		for _, e := range m.Entries {
			searched := !slices.ContainsFunc(strings.Split(path.Dir(e.Path), "/"), func(dir string) bool {
				return skippedDir(pattern, dir, nil)
			})
			if searched && re.MatchString(e.Path) {
				return &copiedReport{written, e.Path}
			}
		}
	}
	return nil
}

// findReports leaves dependencies, caches and git's own files alone, unless the
// pattern names them: what matches is removed before the run.
func findReports(root, pattern string, caches []string) ([]string, error) {
	pattern = strings.TrimPrefix(pattern, "./")
	return find(root, pattern, func(dir string) bool { return skippedDir(pattern, dir, caches) })
}

// removeReports goes through root, which refuses to leave the workspace. It
// removes nothing if a match is a file of the copy under another name, through
// a link or in another case, which CheckReports cannot see.
func removeReports(root string, patterns, caches []string, m snapshot.Manifest) error {
	dir, err := nowait.Root(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	copied := make(map[string]fs.FileInfo, len(m.Entries))
	for _, e := range m.Entries {
		if info, err := dir.Lstat(filepath.FromSlash(e.Path)); err == nil {
			copied[e.Path] = info
		}
	}
	var old []string
	for _, pattern := range patterns {
		found, err := findReports(root, pattern, caches)
		if err != nil {
			return err
		}
		for _, name := range found {
			info, err := dir.Lstat(filepath.FromSlash(name))
			if err != nil {
				return err
			}
			for file, c := range copied {
				if os.SameFile(info, c) {
					return &copiedReport{pattern, file}
				}
			}
			old = append(old, name)
		}
	}
	for _, name := range old {
		// Two patterns may find the same file.
		if err := dir.Remove(filepath.FromSlash(name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
