package report

import (
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// Rerun returns the command that repeats only some tests of a junit suite in cwd,
// and the variables it needs. The names come from a report, so they never become
// part of the command: it gets them from variables, each as one word.
func Rerun(s *config.Suite, cwd string, only []model.Failure) (script string, env []string, err error) {
	if s.Rerun == "" {
		example := " {{files}}"
		if strings.Contains(s.Run, "go test") || strings.Contains(s.Run, "gotestsum") {
			example = " -run {{regex}}"
		}
		return "", nil, fmt.Errorf("the suite does not say how to run only some tests: add suite.rerun in %s, for example\n"+
			"rerun: %s\nwith {{files}}, {{names}} or {{regex}} where the command takes them, outside quotes",
			config.ProjectFile, strconv.Quote(strings.TrimSpace(s.Run)+example))
	}
	uses := func(placeholder string) bool { return strings.Contains(s.Rerun, placeholder) }
	var files, names, patterns []string
	add := func(list *[]string, word string) {
		if !slices.Contains(*list, word) {
			*list = append(*list, word)
		}
	}
	for _, f := range only {
		cut := strings.Split(f.Cut, ",")
		name := strconv.Quote(model.OneLine(f.Test, 100))
		switch {
		case f.Key == "":
			return "", nil, fmt.Errorf("the name of test %s was recorded by an older version, which may have cut it", name)
		case f.Suite:
			return "", nil, errors.New("one of the failures is of the suite itself, not of a test")
		case uses("{{files}}") && slices.Contains(cut, "file"):
			return "", nil, fmt.Errorf("the file of test %s is not known for sure, so it cannot be asked for again: use {{names}} or {{regex}} in suite.rerun", name)
		case uses("{{files}}") && f.File == "":
			return "", nil, fmt.Errorf("the report does not tell the file of test %s: use {{names}} or {{regex}} in suite.rerun", name)
		case (uses("{{names}}") || uses("{{regex}}")) && slices.Contains(cut, "test"):
			return "", nil, fmt.Errorf("the name of test %s was cut or cleaned in the result, so it cannot be asked for again", name)
		case uses("{{names}}") && strings.HasPrefix(f.Test, "-"):
			return "", nil, fmt.Errorf("the name of test %s would be taken for an option: use {{files}} or {{regex}} in suite.rerun", name)
		}
		file := f.File
		if rel, err := filepath.Rel(filepath.FromSlash(path.Clean(cwd)), filepath.FromSlash(file)); err == nil && file != "" {
			file = filepath.ToSlash(rel) // the command runs there
		}
		if strings.HasPrefix(file, "-") {
			file = "./" + file
		}
		if uses("{{files}}") && !plainFile.MatchString(file) {
			return "", nil, fmt.Errorf("the file of test %s has a name that a shell would read as more than a name: run the whole job", name)
		}
		add(&files, file)
		add(&names, f.Test)
		add(&patterns, regexp.QuoteMeta(f.Test))
	}
	script = s.Rerun
	for placeholder, values := range map[string][]string{
		"{{files}}": files, "{{names}}": names, "{{regex}}": {"^(" + strings.Join(patterns, "|") + ")$"},
	} {
		if !uses(placeholder) {
			continue
		}
		words := make([]string, len(values))
		for i, v := range values {
			name := "STORMO_RERUN_" + strconv.Itoa(len(env))
			env = append(env, name+"="+v)
			words[i] = `"$` + name + `"`
		}
		script = strings.ReplaceAll(script, placeholder, strings.Join(words, " "))
	}
	return script, env, nil
}

// plainFile is a path that means itself also between double quotes in a shell,
// where a script of the project, or some versions of pnpm, can put it.
var plainFile = regexp.MustCompile(`^[^-"$\x60\\!][^"$\x60\\!]*$`)

// Files are the arguments that limit package p to the failed tests in only.
// Without any the whole package runs: a failure is not of a test, or has a file
// that cannot be passed on. selected tells whether p is concerned at all.
func Files(p Package, only []model.Failure) (args []string, selected bool) {
	whole := false
	for _, f := range only {
		if f.Package != p.Dir {
			continue
		}
		selected = true
		file, inside := strings.CutPrefix(f.File, p.Dir+"/")
		switch {
		case f.Suite || !inside || strings.Contains(f.Cut, "file") || path.Clean(file) != file || !plainFile.MatchString(file):
			whole = true
		case !slices.Contains(args, file):
			args = append(args, file)
		}
	}
	if whole {
		return nil, selected
	}
	return args, selected
}

// Missing says which of the tests that were asked for did not run, "" if none.
func (v *Verdict) Missing(only []model.Failure) string {
	var names []string
	asked := map[string]int{}
	for _, f := range only {
		asked[f.Key]++
		if !f.Suite && v.Ran[f.Key] < asked[f.Key] {
			names = append(names, strconv.Quote(model.OneLine(f.Test, 60)))
		}
	}
	if names == nil {
		return ""
	}
	return fmt.Sprintf("%d of the %d tests to repeat did not run, maybe renamed or removed: %s",
		len(names), len(only), strings.Join(names[:min(3, len(names))], ", "))
}
