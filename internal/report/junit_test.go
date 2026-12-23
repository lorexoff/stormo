package report

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

func junit(required ...config.Requirement) *config.Suite {
	return &config.Suite{Type: config.SuiteJUnit, Run: "x", Reports: []string{"r/*.xml"}, RequireExecuted: required}
}

// judge writes each report in the tree and verifies them together.
func judge(t *testing.T, s *config.Suite, reports ...string) Verdict {
	t.Helper()
	root := t.TempDir()
	var files []string
	for i, text := range reports {
		name := "r/" + string(rune('a'+i)) + ".xml"
		write(t, root, name, text)
		files = append(files, name)
	}
	return VerifyJUnit(root, "", s, files, nil)
}

func problems(v Verdict) string { return strings.Join(v.Problems, "\n") }

func texts(v Verdict) string {
	var all []string
	for _, f := range v.Failures {
		all = append(all, f.String())
	}
	return strings.Join(all, "|")
}

func TestEveryRunnerReport(t *testing.T) {
	for name, c := range map[string]struct {
		required config.Requirement
		failure  []string
	}{
		"gotestsum": {config.Requirement{Field: "classname", Match: "**/integration"}, []string{"TestFail", "a_test.go:9: expected 200, got 403"}},
		"vitest":    {config.Requirement{Field: "classname", Match: "test/**"}, []string{"test/a.test.js:4", "group > fail", "expected 403 to be 200"}},
		"pytest":    {config.Requirement{Field: "classname", Match: "tests.*"}, []string{"test_fail", "assert 403 == 200"}},
		"node":      {config.Requirement{Field: "suite", Match: "group"}, []string{"fail", "strictly equal"}},
		"surefire":  {config.Requirement{Field: "classname", Match: "**.integration.**"}, []string{"BalanceTest", "expected: <200> but was: <403>"}},
		"bun":       {config.Requirement{Field: "classname", Match: "group"}, []string{"fail", "AssertionError"}},
		"jest":      {config.Requirement{Field: "file", Match: "test/**"}, []string{"group fail", "Expected: 200"}},
		"mocha":     {config.Requirement{Field: "suite", Match: "group"}, []string{"group fail", "403 !== 200"}},
	} {
		b, err := os.ReadFile(filepath.Join("testdata", name+".xml"))
		if err != nil {
			t.Fatal(err)
		}
		v := judge(t, junit(c.required), string(b))
		if v.Passed || v.Executed != 2 || v.Failed != 1 || v.Skipped != 1 || len(v.Problems) != 0 || len(v.Failures) != 1 {
			t.Errorf("%s: %+v", name, v)
			continue
		}
		for _, want := range c.failure {
			if !strings.Contains(v.Failures[0].String(), want) {
				t.Errorf("%s: %q lacks %q", name, v.Failures[0], want)
			}
		}
	}
}

// What real runners write that the plain reading of a report does not cover.
func TestRealReportsSayWhy(t *testing.T) {
	for name, c := range map[string]struct {
		executed int
		reason   string
	}{
		// The message is only "collection failure".
		"pytest-collection": {1, "ModuleNotFoundError: No module named 'nothing_like_this'"},
		// Characters that XML forbids, as the reporter of Node writes them.
		"node-control": {2, "bell ? and nul ?"},
		// The nameless suite around a hook of Node, which it writes as <undefined>.
		"node-root-hook": {2, "top teardown raises"},
	} {
		b, err := os.ReadFile(filepath.Join("testdata", name+".xml"))
		if err != nil {
			t.Fatal(err)
		}
		v := judge(t, junit(), string(b))
		if v.Passed || v.Executed != c.executed || v.Failed != 1 || len(v.Problems) != 0 || len(v.Failures) != 1 ||
			!strings.Contains(v.Failures[0].Message, c.reason) {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

// Node writes a file that declares no test, or ends before them, as a passed
// test named as the file. No report of another runner is taken for that.
func TestFilesThatNodeCountsAsTests(t *testing.T) {
	reports, err := filepath.Glob(filepath.Join("testdata", "*.xml"))
	if err != nil || len(reports) < 2 {
		t.Fatal(reports, err)
	}
	for _, name := range reports {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		v, want := judge(t, junit(), string(b)), 0
		if filepath.Base(name) == "node-file.xml" {
			want = 1
			if !v.Passed || v.Executed != 2 {
				t.Errorf("%s: %+v", name, v)
			}
		}
		if v.Alone != want || v.Warnings != want {
			t.Errorf("%s: %d files as tests, %d warnings, want %d", name, v.Alone, v.Warnings, want)
		}
	}
}

const ok = `<testsuites><testsuite name="s" tests="1"><testcase classname="c" name="n"/></testsuite></testsuites>`

func TestJUnitPasses(t *testing.T) {
	nested := `<testsuites tests="2" failures="0"><testsuite name="Outer" tests="2"><testsuite name="inner" tests="2" file="./test/x.php">` +
		`<testcase classname="c" name="a"/><testcase classname="c" name="b" status="run" result="completed"/>` +
		`</testsuite></testsuite></testsuites>`
	v := judge(t, junit(config.Requirement{Field: "suite", Match: "Outer"}, config.Requirement{Field: "file", Match: "test/*.php"},
		config.Requirement{Field: "name", Match: "b"}), nested, ok)
	if !v.Passed || v.Executed != 3 || v.Failed+v.Skipped != 0 {
		t.Fatalf("%+v", v)
	}
}

// A report that leaves a doubt is never a success.
func TestJUnitDoubtsFail(t *testing.T) {
	suite := func(attrs, body string) string { return "<testsuite " + attrs + ">" + body + "</testsuite>" }
	const tc = `<testcase classname="c" name="n"/>`
	for name, c := range map[string]struct{ report, want string }{
		"empty file":            {"", "invalid report"},
		"truncated":             {`<testsuites><testsuite>` + tc, "invalid report"},
		"second document":       {ok + `<testsuite><testcase name="x"><failure/></testcase></testsuite>`, "invalid report"},
		"trailing text":         {ok + "panic: boom", "invalid report"},
		"not junit":             {"<html/>", "invalid report"},
		"fewer than announced":  {suite(`tests="3"`, tc), "3 tests"},
		"root announces more":   {`<testsuites tests="2">` + suite("", tc) + `</testsuites>`, "2 tests"},
		"failures not listed":   {suite(`failures="1"`, tc), "1 failures or errors"},
		"errors not listed":     {`<testsuites errors="1">` + suite("", tc) + `</testsuites>`, "1 failures or errors"},
		"total not a number":    {suite(`tests="many"`, tc), "many"},
		"unknown case child":    {suite("", `<testcase name="n"><crashed/></testcase>`), "crashed"},
		"unknown suite child":   {suite("", tc+`<aborted/>`), "aborted"},
		"rerun without failure": {suite("", `<testcase name="n"><rerunFailure/></testcase>`), "rerunFailure"},
		"failed status":         {suite("", `<testcase name="n" status="fail"/>`), "status"},

		// Only the suite that Node makes up around its hooks is known, and it holds something.
		"another undefined":  {suite("", tc+`<undefined name="a test"/>`), "unknown element <undefined>"},
		"empty root of Node": {suite("", tc+`<undefined name="root"><!-- c --></undefined>`), "holds no test"},

		"skipped not listed":  {suite(`skipped="2"`, tc+`<testcase name="s"><skipped/></testcase>`), "2 skipped"},
		"disabled not listed": {suite(`disabled="1"`, tc), "1 skipped"},
		"skipped on the root": {`<testsuites skipped="1">` + suite("", tc) + `</testsuites>`, "1 skipped"},
		"FAILED status":       {suite("", `<testcase name="n" status="FAILED"/>`), `status="FAILED"`},
		"failed result":       {suite("", `<testcase name="n" result="failed"/>`), `result="failed"`},
		"Error result":        {suite("", `<testcase name="n" status="run" result="Error"/>`), `result="Error"`},
		"failure result":      {suite("", `<testcase name="n" result="failure"/>`), `result="failure"`},
		"all Skipped":         {suite("", `<testcase name="n" status="Skipped"/>`), "no test"},
		"all ignored":         {suite("", `<testcase name="n" status="ignored"/><testcase name="m" result="Ignored"/>`), "no test"},
		"nothing":             {"<testsuites/>", "no test"},
		"all skipped":         {suite("", `<testcase name="n"><skipped/></testcase>`), "no test"},
		"all not run":         {suite("", `<testcase name="n" status="notrun"/><testcase name="m" result="suppressed"/>`), "no test"},
	} {
		if v := judge(t, junit(), c.report); v.Passed || !strings.Contains(problems(v), c.want) {
			t.Errorf("%s: %+v lacks %q", name, v, c.want)
		}
	}
}

// Totals that say what is there leave no doubt.
func TestJUnitTotalsOfSkippedTests(t *testing.T) {
	v := judge(t, junit(), `<testsuites skipped="2" disabled="1"><testsuite tests="4" skipped="2" disabled="1"><testcase name="a"/><testcase name="b"><skipped/></testcase>`+
		`<testcase name="c" result="skipped"><skipped/></testcase><testcase name="d" status="notrun" result="suppressed"/></testsuite></testsuites>`)
	if !v.Passed || v.Executed != 1 || v.Skipped != 3 {
		t.Fatalf("%+v", v)
	}
}

// The elements decide, whatever the attributes say.
func TestJUnitCountsFailureElements(t *testing.T) {
	for name, report := range map[string]string{
		"zero announced":     `<testsuites failures="0"><testsuite failures="0"><testcase name="n"><failure message="boom"/></testcase></testsuite></testsuites>`,
		"error":              `<testsuite><testcase name="n"><error message="boom"/></testcase></testsuite>`,
		"skipped and failed": `<testsuite><testcase name="n"><skipped/><failure message="boom"/></testcase></testsuite>`,
		"on the suite":       `<testsuite><testcase name="m"/><error message="boom"/></testsuite>`,
		"on the root":        `<testsuites><testsuite><testcase name="m"/></testsuite><failure message="boom"/></testsuites>`,
	} {
		v := judge(t, junit(), report, ok)
		if v.Passed || v.Failed != 1 || len(v.Failures) != 1 || !strings.Contains(v.Failures[0].String(), "boom") {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

func TestJUnitRequiredMustHaveRun(t *testing.T) {
	report := `<testsuite name="s"><testcase classname="pkg/integration" name="db"><skipped/></testcase><testcase classname="pkg/unit" name="u"/></testsuite>`
	v := judge(t, junit(config.Requirement{Field: "classname", Match: "**/integration"}), report)
	if v.Passed || !strings.Contains(problems(v), "**/integration") {
		t.Fatalf("%+v", v)
	}
	// "*" stops at a slash.
	if v := judge(t, junit(config.Requirement{Field: "classname", Match: "*"}), report); v.Passed {
		t.Fatalf("%+v", v)
	}
	v = judge(t, junit(config.Requirement{Field: "file", Match: "**"}), report)
	if v.Passed || !strings.Contains(problems(v), "no testcase has a file") {
		t.Fatalf("%+v", v)
	}
}

func TestJUnitEveryPatternNeedsAReport(t *testing.T) {
	root := t.TempDir()
	write(t, root, "a/r.xml", ok)
	s := junit()
	s.Reports = []string{"./a/*.xml", "b/*.xml"}
	v := VerifyJUnit(root, "", s, []string{"a/r.xml"}, nil)
	if v.Passed || !strings.Contains(problems(v), "b/*.xml") || strings.Contains(problems(v), "a/*.xml") {
		t.Fatalf("%+v", v)
	}
}

func TestJUnitReportOutsideTheTree(t *testing.T) {
	root := t.TempDir()
	outside := write(t, t.TempDir(), "o.xml", ok)
	if err := os.Symlink(outside, filepath.Join(root, "r.xml")); err != nil {
		t.Fatal(err)
	}
	s := junit()
	s.Reports = []string{"r.xml"}
	if v := VerifyJUnit(root, "", s, []string{"r.xml"}, nil); v.Passed || v.Executed != 0 {
		t.Fatalf("%+v", v)
	}
}

// Files that runners write as absolute paths are the project's own again.
func TestJUnitFileRelativeToTheTree(t *testing.T) {
	root := t.TempDir()
	write(t, root, "r.xml", `<testsuite><testcase name="n" classname="C" file="`+root+`/test/C.php" line="7"><failure message="m"/></testcase></testsuite>`)
	s := junit()
	s.Reports = []string{"r.xml"}
	v := VerifyJUnit(root, "", s, []string{"r.xml"}, nil)
	if len(v.Failures) != 1 || !strings.HasPrefix(v.Failures[0].String(), "test/C.php:7  ") {
		t.Fatalf("%+v", v)
	}
}

// The secret is hidden before the text is cut or put on one line.
func TestFailureTextHidesSecrets(t *testing.T) {
	root := t.TempDir()
	long := strings.Repeat("x", maxFailureText-20) + "s3cret-value-that-is-cut"
	write(t, root, "r.xml", `<testsuite><testcase name="first&#10;second"><failure message="`+long+`"/></testcase>`+
		`<testcase name="first&#10;second"><failure message="m"/></testcase></testsuite>`)
	s := junit()
	s.Reports = []string{"r.xml"}
	v := VerifyJUnit(root, "", s, []string{"r.xml"}, []string{"s3cret-value-that-is-cut", "first\nsecond"})
	got := texts(v)
	if v.Failed != 2 || len(v.Failures) != 2 || strings.Contains(got, "s3cr") || strings.Contains(got, "second") || slices.Contains(strings.Split(got, "|"), "") {
		t.Fatalf("%q", got)
	}
}

// PHPUnit marks a test this way and exits with 0. The exit code
// tells whether the project wants it to fail.
func TestWarningsDoNotFail(t *testing.T) {
	const report = `<testsuite tests="4" warnings="2"><testcase name="a"><warning type="x">deprecated</warning><risky/></testcase>` +
		`<testcase name="b"><risky/></testcase><testcase name="c"/><testcase name="d"><warning/><skipped/></testcase></testsuite>`
	for kind, v := range both(t, report, nil) {
		if !v.Passed || v.Executed != 3 || v.Failed != 0 || v.Skipped != 1 || v.Warnings != 3 {
			t.Errorf("%s: %+v", kind, v)
		}
	}
	v := judge(t, junit(), `<testsuite><testcase name="n"><warning/><failure message="boom"/></testcase></testsuite>`)
	if v.Passed || v.Failed != 1 || v.Warnings != 1 {
		t.Errorf("%+v", v)
	}
}

// Every path of this machine in what a report says is one of the project again.
func TestPathsOfTheNodeBecomeThoseOfTheProject(t *testing.T) {
	root := t.TempDir()
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	write(t, root, "test/C.php", "")
	for _, r := range []string{root, real} {
		write(t, root, "r.xml", `<testsuite><testcase name="reads `+r+`/x" classname="C" file="`+r+`/test/C.php" line="7">`+
			`<failure message="open `+r+`/data/a.txt: no such file, in file://`+r+`/b.js:3 with cwd `+r+`"/></testcase>`+
			`<testcase name="n"><skipped/></testcase></testsuite>`)
		s := junit()
		s.Reports = []string{"r.xml"}
		v := VerifyJUnit(root, "", s, []string{"r.xml"}, nil)
		want := model.Failure{Package: "C", Test: "reads x", File: "test/C.php", Line: 7, Key: model.TestKey("test", "C", "test/C.php", "reads x"), Cut: "test",
			Message: "open data/a.txt: no such file, in b.js:3 with cwd ."}
		if len(v.Failures) != 1 || v.Failures[0] != want {
			t.Errorf("%s: %+v", r, v.Failures)
		}
	}
}

// Only whole paths are rewritten: the workspace of one lane is the start of the
// name of another.
func TestPathsNextToTheWorkspaceStayAsTheyAre(t *testing.T) {
	root := filepath.Join(t.TempDir(), "0")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	local := Relative(root)
	for in, want := range map[string]string{
		"R/x": "x", "R": ".", "at R.": "at ..", "(R/x:3) R/y": "(x:3) y", "R R": ". .", `"R"`: `"."`, "file://R/x": "x", "cwd=R, R/": "cwd=., ",
		"R-extra/x": "R-extra/x", "R0/x": "R0/x", "R.bak/x": "R.bak/x", "/dataR/y": "/dataR/y", "../R/y": "../R/y", "Rè": "Rè",
	} {
		if got := local(strings.ReplaceAll(in, "R", root)); got != strings.ReplaceAll(want, "R", root) {
			t.Errorf("%s: %q", in, strings.ReplaceAll(got, root, "R"))
		}
	}
}

// All of them are counted; the first ones are told.
func TestFailuresAreCapped(t *testing.T) {
	v := judge(t, junit(), "<testsuite>"+strings.Repeat(`<testcase name="n"><failure message="m"/></testcase>`, 1000)+"</testsuite>")
	if v.Failed != 1000 || len(v.Failures) != model.MaxFailures {
		t.Fatalf("%d failed, %d told", v.Failed, len(v.Failures))
	}
}
