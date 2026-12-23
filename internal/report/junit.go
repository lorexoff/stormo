package report

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/lorexoff/stormo/internal/mask"
	"github.com/lorexoff/stormo/internal/model"
)

// maxFailureText bounds the message of one failure in an agent's context.
const maxFailureText = model.MaxMessage

// maxDepth is how deep the suites of a report can be nested.
const maxDepth = 1000

// maxReport is the size of the largest report that is read. Tests lower it.
var maxReport int64 = 512 << 20

type junitFailure struct{ Message, Text string }

type testCase struct {
	ClassName, Name, File, Line string
	Suites                      []string // the names of the suites around it
	Failure                     *junitFailure
	Skipped, Warning            bool
	// Alone is a passed test that is its whole file, as Node writes a file that
	// declares none, or that ends the process with 0 before they are told.
	Alone bool
}

// junitReport is what one file says. Problems are the doubts it leaves: any
// of them fails the run, whatever the tests show.
type junitReport struct {
	Cases []testCase
	// SuiteFailures are failures of a suite itself, such as of its teardown.
	SuiteFailures []junitFailure
	Problems      []string

	secrets []string
}

// show is how what a report says reaches a result: the secrets are hidden in
// the raw value, because cutting or joining lines would leave parts of them.
func show(s string, secrets []string) string {
	return model.OneLine(mask.String(s, secrets), maxFailureText)
}

// unabridged returns what hides the secrets in a text and makes the paths under
// root relative to it. clip then makes it one line that is not too long.
func unabridged(root string, secrets []string) func(string) string {
	local := Relative(root)
	return func(s string) string { return local(mask.String(s, secrets)) }
}

func clip(s string) string { return model.OneLine(s, maxFailureText) }

// Relative returns what rewrites the paths under root, wherever they are in a
// text, into paths from root. A longer path that only holds the letters of root
// is another one.
func Relative(root string) func(string) string {
	roots := []string{root}
	if real, err := filepath.EvalSymlinks(root); err == nil && real != root {
		roots = append(roots, real)
	}
	return func(s string) string {
		var out strings.Builder
		for i := 0; i < len(s); {
			if n, local := underRoot(s[i:], roots); n > 0 && (i == 0 || !inPath(s[i-1]) && s[i-1] != '/') {
				out.WriteString(local)
				i += n
				continue
			}
			out.WriteByte(s[i])
			i++
		}
		return out.String()
	}
}

// underRoot returns how much of s is one of the roots, with the slash after it,
// and what to write instead. It is 0 if s starts with another path.
func underRoot(s string, roots []string) (n int, local string) {
	for _, root := range roots {
		rest, isRoot := strings.CutPrefix(strings.TrimPrefix(s, "file://"), root)
		switch {
		case !isRoot:
		case strings.HasPrefix(rest, "/"):
			return len(s) - len(rest) + 1, ""
		case rest == "" || !inPath(rest[0]) || rest[0] == '.' && (len(rest) == 1 || !inPath(rest[1])):
			return len(s) - len(rest), "."
		}
	}
	return 0, ""
}

// inPath tells whether a byte can be inside the name of a file. The others that
// can nearly always end it.
func inPath(c byte) bool {
	return c == '_' || c == '-' || c == '.' || c >= utf8.RuneSelf || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// problem adds a doubt. Every string among args comes from the report.
func (r *junitReport) problem(format string, args ...any) {
	for i, a := range args {
		if s, ok := a.(string); ok {
			args[i] = show(s, r.secrets)
		}
	}
	r.Problems = append(r.Problems, fmt.Sprintf(format, args...))
}

// parser reads a report as a stream: what the tests printed can be most of it,
// and is never kept.
// limit: the decoder holds one piece of text at a time, so an output in a
// single piece takes its size in memory for a moment.
type parser struct {
	junitReport
	d     *xml.Decoder
	depth int // of suite inside itself, whatever the elements are
}

func attr(e xml.StartElement, name string) string {
	for _, a := range e.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// parseReport reads one JUnit file. It counts elements and trusts attributes
// only to tell that something is missing.
func parseReport(r io.Reader, secrets []string) (junitReport, error) {
	limited := &io.LimitedReader{R: r, N: maxReport + 1}
	p := parser{junitReport{secrets: secrets}, xml.NewDecoder(printable{limited}), 0}
	p.d.CharsetReader = charset
	err := readable(p.document())
	if limited.N <= 0 {
		err = fmt.Errorf("larger than %d MB: make the tests print less, or keep their output out of the report", maxReport>>20)
	}
	if err != nil {
		return junitReport{}, err
	}
	return p.junitReport, nil
}

func (p *parser) document() error {
	found := false
	for {
		token, err := p.d.Token()
		switch {
		case errors.Is(err, io.EOF) && found:
			return nil
		case errors.Is(err, io.EOF):
			return errors.New("no XML in it")
		case err != nil:
			return err
		}
		switch t := token.(type) {
		case xml.StartElement:
			if found {
				return fmt.Errorf("a second <%s> follows the first", t.Name.Local)
			}
			if n := t.Name.Local; n != "testsuites" && n != "testsuite" {
				return fmt.Errorf("root element <%s> is not testsuites or testsuite", n)
			}
			found = true
			if _, err := p.suite(t, nil, ""); err != nil {
				return err
			}
		case xml.CharData:
			if found && len(bytes.TrimSpace(t)) > 0 {
				return errors.New("text follows the end of the report")
			}
		}
	}
}

// children gives f each element inside the current one, up to its end. f must
// read all of what it gets.
func (p *parser) children(f func(xml.StartElement) error) error {
	for {
		token, err := p.d.Token()
		if err != nil {
			return err
		}
		switch t := token.(type) {
		case xml.StartElement:
			if err := f(t); err != nil {
				return err
			}
		case xml.EndElement:
			return nil
		}
	}
}

// failure reads one. It is masked here, before anything trims it or takes one
// line of it.
func (p *parser) failure(e xml.StartElement) (junitFailure, error) {
	var text strings.Builder
	for {
		token, err := p.d.Token()
		if err != nil {
			return junitFailure{}, err
		}
		switch t := token.(type) {
		case xml.CharData:
			text.Write(t)
		case xml.StartElement:
			if err := p.d.Skip(); err != nil {
				return junitFailure{}, err
			}
		case xml.EndElement:
			message := attr(e, "message")
			// Bun says nothing but the type of the error.
			if message == "" && strings.TrimSpace(text.String()) == "" {
				message = attr(e, "type")
			}
			return junitFailure{mask.String(message, p.secrets), mask.String(text.String(), p.secrets)}, nil
		}
	}
}

// counts is what a suite holds.
type counts struct{ tests, failures, skipped int }

// suite adds what e holds.
func (p *parser) suite(e xml.StartElement, names []string, file string) (n counts, err error) {
	// A stack overflow cannot be recovered: every call counts.
	if p.depth > maxDepth {
		return n, fmt.Errorf("more than %d nested suites", maxDepth)
	}
	p.depth++
	defer func() { p.depth-- }()
	if e.Name.Local == "testsuite" {
		names = append(slices.Clip(names), attr(e, "name"))
		if f := attr(e, "file"); f != "" {
			file = f
		}
	}
	err = p.children(func(c xml.StartElement) error {
		var in counts
		var err error
		switch c.Name.Local {
		case "testsuite":
			in, err = p.suite(c, names, file)
		case "testcase":
			in, err = p.testCase(c, names, file)
		case "failure", "error":
			var f junitFailure
			f, err = p.failure(c)
			p.SuiteFailures = append(p.SuiteFailures, f)
			in.failures = 1
		case "properties", "system-out", "system-err":
			err = p.d.Skip()
		default:
			// The reporter of Node 24.12.0 makes up a suite named "root" for a
			// result that comes after every test has ended, such as that of an
			// after() hook outside every suite, and writes it as <undefined>
			// since it never ends. Only with that name, and holding a result: a
			// test that never ended would be written as <undefined> too.
			if c.Name.Local != "undefined" || attr(c, "name") != "root" {
				p.problem("unknown element <%s> in a suite", c.Name.Local)
				err = p.d.Skip()
				break
			}
			in, err = p.suite(c, names, file)
			if err == nil && in.tests == 0 && in.failures == 0 {
				p.problem("<undefined> holds no test")
			}
		}
		n.tests += in.tests
		n.failures += in.failures
		n.skipped += in.skipped
		return err
	})
	if err != nil {
		return n, err
	}
	p.total(e, n.tests, "tests", "tests")
	p.total(e, n.failures, "failures or errors", "failures", "errors")
	p.total(e, n.skipped, "skipped tests", "skipped", "disabled")
	return n, nil
}

// total reports a suite that announces more than it holds.
func (p *parser) total(e xml.StartElement, found int, unit string, attrs ...string) {
	announced := 0
	for _, name := range attrs {
		v := attr(e, name)
		if v == "" {
			continue
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			p.problem("%s=\"%s\" is not a number", name, v)
			return
		}
		announced += n
	}
	if announced > found {
		p.problem("announces %d %s but holds %d: it is incomplete", announced, unit, found)
	}
}

// testCase adds one test. All the failures it lists count, the first one is told.
func (p *parser) testCase(e xml.StartElement, names []string, file string) (n counts, err error) {
	c := testCase{ClassName: attr(e, "classname"), Name: attr(e, "name"), File: attr(e, "file"), Line: attr(e, "line"), Suites: names}
	if c.File == "" {
		c.File = file
	}
	n.tests = 1
	rerun := ""
	err = p.children(func(child xml.StartElement) error {
		switch name := child.Name.Local; name {
		case "failure", "error":
			n.failures++
			if c.Failure == nil {
				f, err := p.failure(child)
				c.Failure = &f
				return err
			}
		case "skipped":
			c.Skipped = true
		// flaky: passed when run again. rerun: kept failing, next to a failure.
		case "rerunFailure", "rerunError":
			rerun = name
		// PHPUnit. The exit code tells whether the project wants these to fail.
		case "warning", "risky":
			c.Warning = true
		case "flakyFailure", "flakyError", "properties", "system-out", "system-err":
		default:
			p.problem("unknown element <%s> in testcase %s", name, c.Name)
		}
		return p.d.Skip()
	})
	if err != nil {
		return n, err
	}
	// Some runners mark a test that did not run with an attribute alone.
	for _, name := range []string{"status", "result"} {
		value := attr(e, name)
		switch strings.ToLower(value) {
		case "notrun", "disabled", "skipped", "suppressed", "ignored":
			c.Skipped = true
		case "fail", "failed", "failure", "error":
			if c.Failure == nil {
				p.problem("testcase %s has "+name+"=\"%s\" but no failure", c.Name, value)
			}
		}
	}
	if c.Skipped {
		n.skipped = 1
	}
	if rerun != "" && c.Failure == nil {
		p.problem("testcase %s has <%s> but no failure", c.Name, rerun)
	}
	// The name is the file, from where the tests ran.
	own := attr(e, "file")
	c.Alone = c.Failure == nil && !c.Skipped && c.ClassName == "test" && c.Name != "" &&
		(own == c.Name || strings.HasSuffix(own, "/"+c.Name))
	p.Cases = append(p.Cases, c)
	return n, nil
}

var stackLine = regexp.MustCompile(`❯\s+(\S+?):(\d+)(?::\d+)?`)

// frame looks in a stack for a line of one of the own files, else returns the
// first one inside the package.
func frame(text string, own ...string) (file string, line int, isOwn bool) {
	for _, m := range stackLine.FindAllStringSubmatch(text, -1) {
		if !insidePackage(m[1]) {
			continue
		}
		n, _ := strconv.Atoi(m[2]) // digits; 0 if there are too many
		if slices.Contains(own, m[1]) {
			return m[1], n, true
		}
		if file == "" {
			file, line = m[1], n
		}
	}
	return file, line, false
}

func insidePackage(p string) bool {
	return !path.IsAbs(p) && path.Clean(p) == p && p != ".." && !strings.HasPrefix(p, "../")
}
