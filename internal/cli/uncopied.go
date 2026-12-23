package cli

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/report"
	"github.com/lorexoff/stormo/internal/runner"
	"github.com/lorexoff/stormo/internal/snapshot"
)

// snapshot captures the tree as the jobs of the project receive it. With hidden,
// it may have changes that git does not tell.
func (p project) snapshot(home string, warn func(string, ...any)) (m snapshot.Manifest, hidden bool, err error) {
	m, err = snapshot.Build(p.root, snapshot.Options{
		Exclude: p.Snapshot.Exclude, Allow: p.Snapshot.Allow, Warn: warn, Hidden: func() { hidden = true },
		Index: filepath.Join(home, "cache", "index", p.rootHash()),
	})
	return m, hidden, err
}

// notCopied is fail for an error of snapshot.
func (a *App) notCopied(root string, err error) int {
	if errors.Is(err, snapshot.ErrNoRepository) {
		return a.failNext(model.ExitConfig, fmt.Errorf("%s is not in a git repository, which a job needs to be copied: git init makes one", root),
			&api.Next{Kind: api.NextFix, Command: shellLine("git", "-C", root, "init")})
	}
	var forbidden *snapshot.ForbiddenError
	if errors.As(err, &forbidden) { // whether a key may leave this machine is for a person
		return a.fail(model.ExitConfig, err)
	}
	return a.mistake(err)
}

// uncopied refuses a suite with a selected test package that the copy lacks,
// whatever the reason: a verdict must never count fewer packages than the
// user's tree has.
func uncopied(root string, s *config.Suite, m snapshot.Manifest) error {
	if s == nil || s.Type != config.SuitePnpm {
		return runner.CheckReports(s, m)
	}
	packages, err := report.Packages(root, s)
	if err != nil {
		return err
	}
	dirs := make([]string, 0, len(packages))
	for _, p := range packages {
		dirs = append(dirs, p.Dir)
	}
	// Packages with test files and no script fail the verdict: they count too.
	owners, err := config.TestPackages(root)
	if err != nil {
		return err
	}
	for _, dir := range owners {
		if dir != "." && config.InSuite(s, dir) && !slices.Contains(s.NoTests, dir) && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	slices.Sort(dirs)
	var errs []error
	for _, dir := range dirs {
		file := dir + "/package.json"
		if !slices.ContainsFunc(m.Entries, func(e snapshot.Entry) bool { return e.Path == file }) {
			errs = append(errs, fmt.Errorf("%s is not copied (ignored by git, excluded or outside the repository), but the suite selects its package", file))
		}
	}
	return errors.Join(errs...)
}
