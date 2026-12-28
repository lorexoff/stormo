package report

import (
	"testing"

	"github.com/lorexoff/stormo/internal/config"
)

// Set tells which tests ran, whatever their order, their result and the folder
// of the node.
func TestSetOfTheExecutedTests(t *testing.T) {
	set := func(cases string) string {
		t.Helper()
		root := t.TempDir()
		write(t, root, "r.xml", `<testsuites><testsuite name="s">`+cases+`</testsuite></testsuites>`)
		v := VerifyJUnit(root, "", &config.Suite{Type: config.SuiteJUnit, Reports: []string{"r.xml"}}, []string{"r.xml"}, nil)
		return v.Set()
	}
	const a, b = `<testcase classname="c" name="a"/>`, `<testcase classname="c" name="b"/>`
	want := set(a + b)
	for name, got := range map[string]string{
		"another order and folder": set(b + a),
		"a skipped one":            set(a + b + `<testcase classname="c" name="d"><skipped/></testcase>`),
		"a repeated one":           set(a + b + a),
		"a failed one":             set(a + `<testcase classname="c" name="b"><failure message="m"/></testcase>`),
	} {
		if got != want || len(got) != 32 {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	if set(a) == want || set(a+b+`<testcase classname="c" name="d"/>`) == want {
		t.Error("another set of tests has the same hash")
	}
	if got := set(`<testcase classname="c" name="d"><skipped/></testcase>`); got != "" {
		t.Error("no test ran:", got)
	}
}

// All tells which tests the reports have, whatever became of them.
func TestSetOfAllTheTests(t *testing.T) {
	verdict := func(cases string) Verdict {
		t.Helper()
		root := t.TempDir()
		write(t, root, "r.xml", `<testsuites><testsuite name="s">`+cases+`</testsuite></testsuites>`)
		return VerifyJUnit(root, "", &config.Suite{Type: config.SuiteJUnit, Reports: []string{"r.xml"}}, []string{"r.xml"}, nil)
	}
	test := func(name, inside string) string {
		return `<testcase classname="c" name="` + name + `">` + inside + `</testcase>`
	}
	const skipped = "<skipped/>"
	whole := verdict(test("a", "") + test("b", ""))
	if whole.All() != whole.Set() || len(whole.All()) != 32 {
		t.Errorf("none skipped: %q and %q", whole.All(), whole.Set())
	}
	for _, cases := range []string{test("a", skipped) + test("b", ""), test("b", skipped) + test("a", ""), test("a", skipped) + test("b", skipped)} {
		if v := verdict(cases); v.All() != whole.All() || v.Set() == whole.Set() {
			t.Errorf("%s: %q and %q", cases, v.All(), v.Set())
		}
	}
	// The same test skipped once and run once has run.
	if v := verdict(test("a", skipped) + test("a", "") + test("b", "")); v.Set() != whole.Set() || v.All() != whole.All() {
		t.Errorf("%q and %q", v.All(), v.Set())
	}
	if verdict(test("a", "")+test("c", skipped)).All() == whole.All() || verdict("").All() != "" {
		t.Error("other tests have the same hash, or none has one")
	}
}
