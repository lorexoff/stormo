package report

import (
	"io"
	"runtime"
	"strings"
	"testing"
)

// repeated gives text n times, without holding it all.
type repeated struct {
	text string
	n    int
	left string
}

func (r *repeated) Read(p []byte) (int, error) {
	if r.left == "" {
		if r.n == 0 {
			return 0, io.EOF
		}
		r.n, r.left = r.n-1, r.text
	}
	n := copy(p, r.left)
	r.left = r.left[n:]
	return n, nil
}

// What the tests printed is read, not kept.
func TestOutputInAReportIsNotKept(t *testing.T) {
	const size = 8 << 20
	line := strings.Repeat("x", 1023) + "\n"
	output := "<system-out><![CDATA[" + strings.Repeat(line, 64) + "]]></system-out>"
	one := `<testcase name="n">` + output + strings.ReplaceAll(output, "system-out", "system-err") + "</testcase>"
	report := io.MultiReader(strings.NewReader("<testsuite>"), &repeated{text: one + output, n: size / len(one+output)}, strings.NewReader("</testsuite>"))
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	r, err := parseReport(report, nil)
	runtime.ReadMemStats(&after)
	if err != nil || len(r.Cases) != size/len(one+output) {
		t.Fatalf("%d cases, %v", len(r.Cases), err)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > size/8 {
		t.Errorf("%d MB allocated for a report of %d MB", got>>20, size>>20)
	}
}

func TestReportThatIsTooLarge(t *testing.T) {
	old := maxReport
	t.Cleanup(func() { maxReport = old })
	maxReport = int64(len(ok))
	if v := judge(t, junit(), ok); !v.Passed {
		t.Errorf("at the limit: %+v", v)
	}
	maxReport--
	for kind, v := range both(t, ok, nil) {
		if v.Passed || !strings.Contains(problems(v), "larger than") {
			t.Errorf("%s: %+v", kind, v)
		}
	}
}

// A report cannot exhaust the stack, which would end the agent.
func TestDeeplyNestedSuites(t *testing.T) {
	const depth = 2_000_000
	const suite, root = "<testsuite>", `<undefined name="root">`
	for name, c := range map[string]struct{ open, close string }{
		"suites": {suite, "</testsuite>"},
		"root":   {root, "</undefined>"},
		"mixed":  {suite + root, "</undefined></testsuite>"},
	} {
		deep := io.MultiReader(strings.NewReader("<testsuites>"), &repeated{text: c.open, n: depth},
			&repeated{text: c.close, n: depth}, strings.NewReader("</testsuites>"))
		if _, err := parseReport(deep, nil); err == nil || !strings.Contains(err.Error(), "nested") {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

// The encodings of older runners are read, any other is refused
// with what to do.
func TestReportEncodings(t *testing.T) {
	report := func(encoding, message string) string {
		return `<?xml version="1.0" encoding="` + encoding + `"?><testsuite><testcase name="n"><failure message="` + message + `"/></testcase></testsuite>`
	}
	for encoding, c := range map[string]struct{ in, want string }{
		"US-ASCII":     {"plain", "plain"},
		"ISO-8859-1":   {"caff\xe8 \xa3", "caffè £"},
		"latin1":       {"\xff", "ÿ"},
		"windows-1252": {"\x80 \x93caff\xe8\x94", "€ “caffè”"},
		"Windows-1252": {strings.Repeat("\xe8", 100), strings.Repeat("è", 100)},
		"UTF-8":        {"caffè", "caffè"},
	} {
		if v := judge(t, junit(), report(encoding, c.in)); len(v.Problems) != 0 || len(v.Failures) != 1 || !strings.Contains(v.Failures[0].String(), c.want) {
			t.Errorf("%s: %+v", encoding, v)
		}
	}
	utf16 := func(first, second string, bom string) string {
		var b strings.Builder
		b.WriteString(bom)
		for _, c := range []byte(ok) {
			b.WriteString(first + string(rune(c)) + second)
		}
		return b.String()
	}
	for name, text := range map[string]string{
		"declared":                    report("Shift_JIS", "x"),
		"UTF-16, big end":             utf16("\x00", "", "\xfe\xff"),
		"UTF-16, little end":          utf16("", "\x00", "\xff\xfe"),
		"bytes without a declaration": "<testsuite><testcase name=\"caff\xe8\"/></testsuite>",
	} {
		v := judge(t, junit(), text)
		if v.Passed || !strings.Contains(problems(v), "write the report in UTF-8") || strings.Contains(problems(v), "CharsetReader") {
			t.Errorf("%s: %+v", name, v)
		}
	}
}
