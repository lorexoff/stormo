package report

import (
	"strings"
	"testing"
	"unicode"

	"github.com/lorexoff/stormo/internal/config"
)

// both judges the same report as a junit suite and as a pnpm package.
func both(t *testing.T, text string, secrets []string) map[string]Verdict {
	t.Helper()
	root := repo(t, pkg{"libs/a", "vitest run"})
	path := write(t, root, "r.xml", text)
	s := junit()
	s.Reports = []string{"r.xml"}
	return map[string]Verdict{
		"junit": VerifyJUnit(root, "", s, []string{"r.xml"}, secrets),
		"pnpm": Verify(root, &config.Suite{Type: config.SuitePnpm, Filter: []string{"./libs/a"}},
			map[string]string{"libs/a": path}, secrets),
	}
}

// What a report says is masked as it is written, before it is cut or put
// on one line.
func TestFailuresAreMaskedBeforeTheCut(t *testing.T) {
	fail := func(attrs, failure string) string {
		return "<testsuite><testcase " + attrs + ">" + failure + "</testcase></testsuite>"
	}
	const secret = "s3cr3t-0123456789"
	for name, c := range map[string]struct{ report, secret string }{
		"across byte 300":       {fail(`name="n"`, `<failure message="`+strings.Repeat("x", maxFailureText-11)+secret+`"/>`), secret},
		"newline in message":    {fail(`name="n"`, `<failure message="got s3cr3t&#10;0123456789"/>`), "s3cr3t\n0123456789"},
		"newline in text":       {fail(`name="n"`, "<failure>got s3cr3t\n0123456789</failure>"), "s3cr3t\n0123456789"},
		"two blanks":            {fail(`name="n"`, `<failure message="got s3cr3t  0123456789"/>`), "s3cr3t  0123456789"},
		"leading blank in text": {fail(`name="n"`, "<failure>  s3cr3t-0123456789</failure>"), "  " + secret},
		"test name":             {fail(`name="`+secret+`"`, `<failure message="m"/>`), secret},
		"classname":             {fail(`name="n" classname="`+secret+`"`, `<failure message="m"/>`), secret},
		"file":                  {fail(`name="n" file="`+secret+`.py" line="3"`, `<failure message="m"/>`), secret},
		"suite failure":         {`<testsuite><testcase name="n"/><error message="got s3cr3t&#10;0123456789"/></testsuite>`, "s3cr3t\n0123456789"},
	} {
		for kind, v := range both(t, c.report, []string{c.secret}) {
			got := texts(v)
			if len(v.Failures) != 1 || strings.Contains(got, "s3cr") || strings.Contains(got, "0123456789") {
				t.Errorf("%s, %s: %q", kind, name, got)
			}
		}
	}
}

func TestProblemsAreMaskedAndCleaned(t *testing.T) {
	// ESC is not allowed in XML: CSI, its one character form, is.
	const raw = "s3cr3t&#10;value&#x9b;31m&#127;"
	secrets := []string{"s3cr3t\nvalue"}
	long := strings.Repeat("y", 2000)
	for name, c := range map[string]struct {
		report string
		masked bool
	}{
		"test name":         {`<testsuite><testcase name="` + raw + `"><odd/></testcase></testsuite>`, true},
		"status":            {`<testsuite><testcase name="` + raw + `" status="fail"/></testsuite>`, true},
		"rerun":             {`<testsuite><testcase name="` + raw + `"><rerunError/></testcase></testsuite>`, true},
		"total":             {`<testsuite tests="` + raw + `"><testcase name="n"/></testsuite>`, true},
		"escape":            {"<testsuite><testcase name=\"\x1b[31ms3cr3t\nvalue\"><odd/></testcase></testsuite>", false},
		"long element name": {`<testsuite><testcase name="n"/><` + long + `/></testsuite>`, false},
		"long root name":    {`<` + long + `/>`, false},
	} {
		for kind, v := range both(t, c.report, secrets) {
			got := strings.Join(v.Problems, "|")
			if v.Passed || strings.Contains(got, "s3cr") || c.masked && !strings.Contains(got, "***") ||
				strings.IndexFunc(got, unicode.IsControl) >= 0 || len(got) > 3*maxFailureText {
				t.Errorf("%s, %s: %q", kind, name, got)
			}
		}
	}
}
