package report

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/nowait"
)

// readReport parses the report file name under root, which links cannot leave.
func readReport(root *os.Root, name string, secrets []string) (junitReport, error) {
	// Without O_NONBLOCK, opening a pipe waits for its other end.
	f, err := root.OpenFile(filepath.FromSlash(name), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return junitReport{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return junitReport{}, err
	}
	if !info.Mode().IsRegular() {
		return junitReport{}, errors.New("not a regular file")
	}
	return parseReport(f, secrets)
}

// VerifyJUnit judges a junit suite from files, the reports that the command wrote
// under root when it ran in cwd. secrets are hidden in what the failures say.
func VerifyJUnit(root, cwd string, s *config.Suite, files []string, secrets []string) Verdict {
	v := Verdict{Ran: map[string]int{}}
	for _, pattern := range s.Reports {
		re := Glob(strings.TrimPrefix(pattern, "./"))
		if !slices.ContainsFunc(files, re.MatchString) {
			v.Problems = append(v.Problems, fmt.Sprintf("no report matches %q: make suite.run write it there, or fix suite.reports (paths from the project root)", pattern))
		}
	}
	dir, err := nowait.Root(root)
	if err != nil {
		v.Problems, v.Incomplete = append(v.Problems, err.Error()), true
		return v
	}
	defer dir.Close()

	whole, local := unabridged(root, secrets), Relative(root)
	say := func(s string) string { return clip(whole(s)) }
	at := places{dir, cwd, local}
	required := requirements(s)
	for _, name := range files {
		report, err := readReport(dir, name, secrets)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				err = errors.New("it is gone")
			}
			v.Problems = append(v.Problems, say(name)+": invalid report: "+say(err.Error()))
			continue
		}
		for _, p := range report.Problems {
			v.Problems = append(v.Problems, say(name)+": "+p)
		}
		for _, f := range report.SuiteFailures {
			v.fail(model.Failure{Test: "suite", File: name, Message: said(f), Suite: true}, "", whole)
		}
		for _, c := range report.Cases {
			file := strings.TrimPrefix(local(c.File), "./")
			// The file only as the report has it: any other would change with the
			// failure, or when the file is gone.
			key := model.TestKey("test", whole(c.ClassName), whole(file), whole(c.Name))
			v.count(c, key, required, map[string][]string{"file": {file}, "classname": {c.ClassName}, "suite": c.Suites, "name": {c.Name}})
			if f := c.Failure; f != nil {
				failure := model.Failure{Package: c.ClassName, Test: c.Name, Message: said(*f)}
				if len(v.Failures) < model.MaxFailures { // the others are only counted
					var sure bool
					if failure.File, failure.Line, sure = at.of(file, c, local(f.Text)); !sure && failure.File != "" {
						failure.Cut = "file"
					}
				}
				v.fail(failure, key, whole)
			}
		}
	}
	if v.Executed == 0 {
		v.Problems = append(v.Problems, "no test executed: make suite.run select tests that are not skipped")
	}
	for _, r := range required {
		switch {
		case r.ran:
		case v.Executed > 0 && !r.filled:
			v.Problems = append(v.Problems, fmt.Sprintf("no testcase has a %s in these reports: use another field in require_executed", r.Field))
		default:
			v.Problems = append(v.Problems, fmt.Sprintf("no test executed with %s matching %q: run the required tests or fix require_executed", r.Field, r.Match))
		}
	}
	return v.closed()
}

// said is the message of a failure, or its text where the message says nothing.
func said(f junitFailure) string {
	if f.Message == "" || f.Message == "Failed" { // gotestsum's only message
		return strings.TrimSpace(f.Text)
	}
	// pytest says only this of a file it cannot import: the errors are in the
	// lines that start with E.
	if f.Message == "collection failure" {
		var errs []string
		for _, line := range strings.Split(f.Text, "\n") {
			if e, ok := strings.CutPrefix(line, "E "); ok {
				errs = append(errs, strings.TrimSpace(e))
			}
		}
		if len(errs) > 0 {
			return strings.Join(errs, " ")
		}
		return f.Text
	}
	return f.Message
}

// places finds the files of tests in the project. A report names them from where
// its command ran, cwd, or from the root, and not every runner has an attribute
// for them: whatever name is that of a file is taken as one.
type places struct {
	root  *os.Root // links cannot leave it
	cwd   string
	local func(string) string
}

// find returns the path of a file from the root, "" if there is none.
func (p places) find(name string) string {
	if name == "" {
		return ""
	}
	at := []string{path.Join(p.cwd, name), path.Clean(name)}
	if inside := p.local(name); inside != name { // it was a whole path
		at = []string{path.Clean(inside)}
	}
	for _, file := range at {
		if info, err := p.root.Stat(filepath.FromSlash(file)); err == nil && info.Mode().IsRegular() {
			return file
		}
	}
	return ""
}

// of is the file to open for a failed test, "" if the report does not tell, and
// the line, 0 if unknown. reported is the file of the report, from root if it
// was a whole path. Only if sure is it certainly that of the test.
func (p places) of(reported string, c testCase, text string) (file string, line int, sure bool) {
	names := []string{c.File}
	if c.File == "" {
		names = append([]string{c.ClassName}, c.Suites...)
	}
	for _, name := range names {
		if file = p.find(name); file != "" {
			// The place in the text comes first: it is where the test failed, and
			// pytest counts the lines of the attribute from 0.
			line = lineIn(text, file, strings.TrimPrefix(name, "./"))
			if line == 0 && c.File != "" {
				line, _ = strconv.Atoi(c.Line)
			}
			return file, line, true
		}
	}
	if reported != "" {
		line, _ = strconv.Atoi(c.Line)
		return reported, line, false
	}
	file, line, _ = frame(text, c.ClassName)
	if at := p.find(file); at != "" {
		file = at
	}
	return file, line, false
}

// lineIn is the line of the first place in text that is in a file with one of
// these names, 0 if there is none.
func lineIn(text string, names ...string) int {
	for _, name := range names {
		re := regexp.MustCompile(`(?:^|[^\w./-]|[^\w./-]\./|^\./)` + regexp.QuoteMeta(name) + `:(\d+)`)
		if m := re.FindStringSubmatch(text); m != nil {
			n, _ := strconv.Atoi(m[1]) // digits; 0 if there are too many
			return n
		}
	}
	return 0
}
