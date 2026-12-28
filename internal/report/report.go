// Package report reads the reports of a test suite and decides, from them alone,
// whether it really ran.
package report

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
)

// Package is one workspace package with a test script.
type Package struct {
	Name string
	Dir  string
}

// Verdict is the outcome of a suite.
type Verdict struct {
	Passed   bool `json:"passed"`
	Executed int  `json:"executed"`
	Failed   int  `json:"failed"`
	Skipped  int  `json:"skipped"`
	Warnings int  `json:"warnings,omitempty"` // tests with one, or risky, or that are Alone
	// Alone counts the files that Node counts as one test: see testCase.Alone.
	Alone    int      `json:"-"`
	Problems []string `json:"problems,omitempty"`
	// Failures are the first model.MaxFailures; Failed counts them all.
	Failures []model.Failure `json:"failures,omitempty"`
	// Incomplete is that of model.Tests.
	Incomplete bool `json:"incomplete,omitempty"`
	// Ran counts the executed tests with each key.
	Ran map[string]int `json:"-"`
	// Off are the keys of the skipped ones.
	Off []string `json:"-"`
	// FailedPackages are the dirs whose report holds at least one failure.
	FailedPackages []string `json:"failed_packages,omitempty"`
}

// Set is a hash of the keys of the tests that ran, empty if none did: it tells
// whether two runs ran the same ones.
func (v Verdict) Set() string {
	return hashOf(slices.Collect(maps.Keys(v.Ran)))
}

// All is Set with the tests that were skipped too.
func (v Verdict) All() string {
	return hashOf(slices.AppendSeq(slices.Clone(v.Off), maps.Keys(v.Ran)))
}

func hashOf(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	slices.Sort(keys)
	return model.TestKey(slices.Compact(keys)...)
}

// Packages lists what `pnpm -r test` would run for the suite's filters.
func Packages(root string, s *config.Suite) ([]Package, error) {
	var out []Package
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "node_modules" || d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "package.json" {
			return nil
		}
		rel, err := filepath.Rel(root, filepath.Dir(p))
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "." || !config.InSuite(s, rel) {
			return nil
		}
		b, err := nowait.ReadFile(p)
		if err != nil {
			return err
		}
		var manifest struct {
			Name    string            `json:"name"`
			Scripts map[string]string `json:"scripts"`
		}
		if err := json.Unmarshal(b, &manifest); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		if manifest.Scripts["test"] != "" {
			out = append(out, Package{Name: manifest.Name, Dir: rel})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Dir < out[j].Dir })
	return out, nil
}

// Command runs a package's own test script, adding the JUnit report. workers
// caps the runner's processes: left alone, each package takes every core.
func Command(p Package, reportPath string, workers int) []string {
	return []string{
		"pnpm", "--filter", "./" + p.Dir, "run", "test",
		"--reporter=default", "--reporter=junit", "--outputFile.junit=" + reportPath,
		fmt.Sprintf("--maxWorkers=%d", workers),
	}
}

// Verify judges the suite from its reports. Exit codes are not enough: a
// package with --passWithNoTests exits 0 without running anything. reports maps
// package dirs to report files.
func Verify(root string, s *config.Suite, reports map[string]string, secrets []string) Verdict {
	v := Verdict{Ran: map[string]int{}}
	packages, err := Packages(root, s)
	if err != nil {
		v.Problems = append(v.Problems, err.Error())
		return v
	}
	if len(packages) == 0 {
		v.Problems = append(v.Problems, "suite selects no packages")
	}
	// Scripts say what runs, test files what should: a package with tests and
	// no script would otherwise vanish from the suite without a trace.
	owners, err := config.TestPackages(root)
	if err != nil {
		v.Problems = append(v.Problems, err.Error())
	}
	for _, dir := range owners {
		selected := slices.ContainsFunc(packages, func(p Package) bool { return p.Dir == dir })
		if config.InSuite(s, dir) && !selected && !slices.Contains(s.NoTests, dir) {
			v.Problems = append(v.Problems, "package "+dir+" has tests but no test script")
		}
	}
	whole, local := unabridged(root, secrets), Relative(root)
	required := requirements(s)
	for _, p := range packages {
		exempt := slices.Contains(s.NoTests, p.Dir)
		path, ok := reports[p.Dir]
		if !ok || !exists(path) {
			if !exempt {
				v.Problems = append(v.Problems, "package "+p.Dir+" produced no test report")
			}
			continue
		}
		report, err := readPackageReport(path, secrets)
		if err != nil {
			v.Problems = append(v.Problems, "package "+p.Dir+": invalid report: "+clip(whole(err.Error())))
			continue
		}
		executedBefore, failedBefore := v.Executed, v.Failed
		for _, problem := range report.Problems {
			v.Problems = append(v.Problems, "package "+p.Dir+": report: "+problem)
		}
		for _, f := range report.SuiteFailures {
			v.fail(model.Failure{Package: p.Dir, Test: "suite", Message: firstLine(f), Suite: true}, "", whole)
		}
		for _, c := range report.Cases {
			file := p.Dir + "/" + c.ClassName
			key := model.TestKey("test", p.Dir, whole(file), whole(c.Name))
			v.count(c, key, required, map[string][]string{"": {file}})
			if f := c.Failure; f != nil {
				_, line, own := frame(local(f.Text), c.ClassName, file)
				if !own {
					line = 0
				}
				v.fail(model.Failure{Package: p.Dir, Test: c.Name, File: file, Line: line, Message: firstLine(*f)}, key, whole)
			}
		}
		if v.Failed > failedBefore {
			v.FailedPackages = append(v.FailedPackages, p.Dir)
		}
		if v.Executed == executedBefore && !exempt {
			v.Problems = append(v.Problems, "package "+p.Dir+" ran no tests")
		}
	}
	for _, r := range required {
		if !r.ran {
			v.Problems = append(v.Problems, "no test executed under "+r.Match+": required tests were skipped")
		}
	}
	if v.Executed == 0 && len(packages) > 0 {
		v.Problems = append(v.Problems, "suite executed no tests")
	}
	return v.closed()
}

// requirement is a test that must have run, with what the reports say of it.
type requirement struct {
	config.Requirement
	pattern *regexp.Regexp
	filled  bool // some test has its field
	ran     bool // some test that ran matches it
}

func requirements(s *config.Suite) []*requirement {
	out := make([]*requirement, len(s.RequireExecuted))
	for i, r := range s.RequireExecuted {
		out[i] = &requirement{Requirement: r, pattern: Glob(r.Match)}
	}
	return out
}

// count adds a test to the numbers and to the requirements it meets, which one that
// was skipped does not. key is that of the test, values are its fields by the names
// that a requirement gives them.
func (v *Verdict) count(c testCase, key string, required []*requirement, values map[string][]string) {
	if c.Warning || c.Alone {
		v.Warnings++
	}
	if c.Alone {
		v.Alone++
	}
	if c.Failure == nil && c.Skipped {
		v.Skipped++
		v.Off = append(v.Off, key)
		return
	}
	v.Executed++
	v.Ran[key]++
	for _, r := range required {
		for _, value := range values[r.Field] {
			if value != "" {
				r.filled = true
				r.ran = r.ran || r.pattern.MatchString(value)
			}
		}
	}
}

// closed completes a verdict once every report is read.
func (v Verdict) closed() Verdict {
	for i, f := range v.Failures {
		v.Failures[i].Shared = v.Ran[f.Key] > 1
	}
	v.Passed = v.Failed == 0 && len(v.Problems) == 0
	v.Incomplete = len(v.Problems) > 0
	return v
}

// fail counts a failure and keeps it, if there are not too many. f has the names
// of the report, with files from the root of the project; whole takes out of
// them what must not be told. key is that of the test: a failure of a suite has
// none, and is the same only if it says the same.
func (v *Verdict) fail(f model.Failure, key string, whole func(string) string) {
	v.Failed++
	if len(v.Failures) == model.MaxFailures {
		return
	}
	if f.Suite {
		key = model.TestKey("suite", whole(f.Package), whole(f.File), whole(f.Message))
	}
	f.Key = key
	var cut []string
	for _, n := range []struct {
		what string
		name *string
	}{{"package", &f.Package}, {"test", &f.Test}, {"file", &f.File}} {
		told := clip(whole(*n.name))
		if told != *n.name || f.Cut == n.what {
			cut = append(cut, n.what)
		}
		*n.name = told
	}
	f.Cut, f.Message = strings.Join(cut, ","), clip(whole(f.Message))
	v.Failures = append(v.Failures, f)
}

func readPackageReport(path string, secrets []string) (junitReport, error) {
	f, err := nowait.Open(path)
	if err != nil {
		return junitReport{}, err
	}
	defer f.Close()
	return parseReport(f, secrets)
}

// firstLine is the message of a failure, or the first line of its text.
func firstLine(f junitFailure) string {
	if f.Message != "" {
		return f.Message
	}
	line, _, _ := strings.Cut(strings.TrimSpace(f.Text), "\n")
	return line
}

func exists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// Glob turns a pattern with ** and * into an anchored expression.
func Glob(pattern string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); {
		switch {
		case strings.HasPrefix(pattern[i:], "**/"):
			b.WriteString("(.*/)?")
			i += 3
		case strings.HasPrefix(pattern[i:], "**"):
			b.WriteString(".*")
			i += 2
		case pattern[i] == '*':
			b.WriteString("[^/]*")
			i++
		default:
			b.WriteString(regexp.QuoteMeta(pattern[i : i+1]))
			i++
		}
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}
