package report

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

type pkg struct{ dir, script string }

func repo(t *testing.T, pkgs ...pkg) string {
	t.Helper()
	root := t.TempDir()
	write(t, root, "package.json", `{"name":"root","scripts":{"test":"pnpm -r test"}}`)
	for _, p := range pkgs {
		scripts := ""
		if p.script != "" {
			scripts = fmt.Sprintf(`,"scripts":{"test":%q}`, p.script)
		}
		write(t, root, p.dir+"/package.json", fmt.Sprintf(`{"name":"@o/%s"%s}`, filepath.Base(p.dir), scripts))
	}
	return root
}

func write(t *testing.T, root, rel, content string) string {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

const passing = `<testsuites tests="2"><testsuite name="test/a.test.ts">
<testcase classname="test/a.test.ts" name="one"></testcase>
<testcase classname="test/a.test.ts" name="two"></testcase>
</testsuite></testsuites>`

const allSkipped = `<testsuites tests="1"><testsuite name="test/integration/db.test.ts">
<testcase classname="test/integration/db.test.ts" name="uses db"><skipped/></testcase>
</testsuite></testsuites>`

const integrationRan = `<testsuites tests="2"><testsuite name="test/integration/db.test.ts">
<testcase classname="test/integration/db.test.ts" name="uses db"></testcase>
<testcase classname="test/workflow/flow.test.ts" name="flow"><skipped/></testcase>
</testsuite></testsuites>`

const failing = `<testsuites tests="1"><testsuite name="test/balance.e2e.test.ts">
<testcase classname="test/balance.e2e.test.ts" name="balance &gt; returns 200">
<failure message="expected 200, got 403" type="AssertionError">AssertionError: expected 200, got 403
 ❯ test/balance.e2e.test.ts:88:5</failure>
</testcase></testsuite></testsuites>`

func one(dir string) *config.Suite {
	return &config.Suite{Type: "pnpm-packages", Filter: []string{"./" + dir}}
}

func TestPackagesMatchPnpmTestScope(t *testing.T) {
	root := repo(t,
		pkg{"apps/api", "vitest run"},
		pkg{"apps/frontend/web", "vitest run"},
		pkg{"apps/frontend", ""},
		pkg{"libs/modules/auth", "vitest run"},
		pkg{"tools/ci", "vitest run"},
		pkg{"other/x", "vitest run"},
	)
	s := &config.Suite{Filter: []string{"./libs/**", "./apps/*", "./apps/frontend/web", "./tools/*"}}
	got, err := Packages(root, s)
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, p := range got {
		dirs = append(dirs, p.Dir)
	}
	want := []string{"apps/api", "apps/frontend/web", "libs/modules/auth", "tools/ci"}
	if !slices.Equal(dirs, want) {
		t.Fatalf("got %v", dirs)
	}
}

func TestPackagesIgnoreNodeModules(t *testing.T) {
	root := repo(t, pkg{"libs/a", "vitest run"}, pkg{"libs/a/node_modules/x", "vitest run"})
	got, err := Packages(root, &config.Suite{Filter: []string{"./libs/**"}})
	if err != nil || len(got) != 1 {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestCommandRequestsJunitReport(t *testing.T) {
	got := strings.Join(Command(Package{Dir: "apps/api"}, "/tmp/r.xml", 2), " ")
	for _, want := range []string{"--filter ./apps/api", "run test", "--reporter=junit", "--outputFile.junit=/tmp/r.xml", "--reporter=default", "--maxWorkers=2"} {
		if !strings.Contains(got, want) {
			t.Fatalf("%q missing from %q", want, got)
		}
	}
}

func TestVerifyPassesCompleteRun(t *testing.T) {
	root := repo(t, pkg{"libs/a", "vitest run"})
	report := write(t, t.TempDir(), "a.xml", passing)
	v := Verify(root, one("libs/a"), map[string]string{"libs/a": report}, nil)
	if !v.Passed || v.Executed != 2 || v.Failed != 0 || len(v.Problems) != 0 {
		t.Fatalf("got %+v", v)
	}
}

func TestVerifyFailsWhenPackageReportMissing(t *testing.T) {
	root := repo(t, pkg{"libs/a", "vitest run"})
	v := Verify(root, one("libs/a"), map[string]string{}, nil)
	if v.Passed || !strings.Contains(strings.Join(v.Problems, " "), "libs/a") {
		t.Fatalf("got %+v", v)
	}
}

func TestVerifyFailsWhenReportFileAbsent(t *testing.T) {
	root := repo(t, pkg{"libs/a", "vitest run"})
	v := Verify(root, one("libs/a"), map[string]string{"libs/a": filepath.Join(t.TempDir(), "none.xml")}, nil)
	if v.Passed {
		t.Fatalf("got %+v", v)
	}
}

func TestVerifyFailsWhenPackageHasZeroExecuted(t *testing.T) {
	root := repo(t, pkg{"libs/a", "vitest run"})
	report := write(t, t.TempDir(), "a.xml", `<testsuites tests="0"></testsuites>`)
	v := Verify(root, one("libs/a"), map[string]string{"libs/a": report}, nil)
	if v.Passed || !strings.Contains(strings.Join(v.Problems, " "), "no tests") {
		t.Fatalf("got %+v", v)
	}
}

func TestVerifyAcceptsNoTestsPackage(t *testing.T) {
	root := repo(t, pkg{"libs/a", "echo none"}, pkg{"libs/b", "vitest run"})
	s := &config.Suite{Filter: []string{"./libs/**"}, NoTests: []string{"libs/a"}}
	report := write(t, t.TempDir(), "b.xml", passing)
	if v := Verify(root, s, map[string]string{"libs/b": report}, nil); !v.Passed {
		t.Fatalf("got %+v", v)
	}
}

func TestVerifyCountsTestsInNoTestsPackage(t *testing.T) {
	root := repo(t, pkg{"libs/a", "vitest run"})
	s := one("libs/a")
	s.NoTests = []string{"libs/a"}
	report := write(t, t.TempDir(), "a.xml", failing)
	if v := Verify(root, s, map[string]string{"libs/a": report}, nil); v.Passed || v.Failed != 1 {
		t.Fatalf("failure hidden by no_tests: %+v", v)
	}
}

func TestVerifyFailsWhenRequiredPathSkipped(t *testing.T) {
	root := repo(t, pkg{"libs/a", "vitest run"})
	s := one("libs/a")
	s.RequireExecuted = []config.Requirement{{Match: "**/test/integration/**"}}
	report := write(t, t.TempDir(), "a.xml", allSkipped+"")
	v := Verify(root, s, map[string]string{"libs/a": report}, nil)
	if v.Passed || !strings.Contains(strings.Join(v.Problems, " "), "test/integration") {
		t.Fatalf("got %+v", v)
	}
}

func TestVerifyFailsWhenRequiredPathNeverSeen(t *testing.T) {
	root := repo(t, pkg{"libs/a", "vitest run"})
	s := one("libs/a")
	s.RequireExecuted = []config.Requirement{{Match: "**/test/integration/**"}}
	report := write(t, t.TempDir(), "a.xml", passing)
	if v := Verify(root, s, map[string]string{"libs/a": report}, nil); v.Passed {
		t.Fatalf("got %+v", v)
	}
}

func TestVerifyAcceptsSkippedOutsideRequired(t *testing.T) {
	root := repo(t, pkg{"libs/a", "vitest run"})
	s := one("libs/a")
	s.RequireExecuted = []config.Requirement{{Match: "**/test/integration/**"}}
	report := write(t, t.TempDir(), "a.xml", integrationRan)
	v := Verify(root, s, map[string]string{"libs/a": report}, nil)
	if !v.Passed || v.Executed != 1 || v.Skipped != 1 {
		t.Fatalf("got %+v", v)
	}
}

func TestVerifyReportsFailuresWithFileAndLine(t *testing.T) {
	root := repo(t, pkg{"apps/api", "vitest run"})
	report := write(t, t.TempDir(), "a.xml", failing)
	v := Verify(root, one("apps/api"), map[string]string{"apps/api": report}, nil)
	if v.Passed || v.Failed != 1 || len(v.Failures) != 1 {
		t.Fatalf("got %+v", v)
	}
	want := "apps/api/test/balance.e2e.test.ts:88"
	got := v.Failures[0].String()
	if !strings.Contains(got, want) || !strings.Contains(got, "expected 200, got 403") {
		t.Fatalf("got %q", got)
	}
	if (v.Failures[0] != model.Failure{Key: model.TestKey("test", "apps/api", "apps/api/test/balance.e2e.test.ts", "balance > returns 200"), Package: "apps/api", File: "apps/api/test/balance.e2e.test.ts", Line: 88,
		Test: "balance > returns 200", Message: "expected 200, got 403"}) {
		t.Fatalf("got %+v", v.Failures[0])
	}
}

func TestVerifyFailsOnMalformedReport(t *testing.T) {
	root := repo(t, pkg{"libs/a", "vitest run"})
	report := write(t, t.TempDir(), "a.xml", "<testsuites><oops")
	if v := Verify(root, one("libs/a"), map[string]string{"libs/a": report}, nil); v.Passed {
		t.Fatalf("got %+v", v)
	}
}

func TestVerifyFailsWhenPackageWithTestsHasNoScript(t *testing.T) {
	root := repo(t, pkg{"libs/a", "vitest run"}, pkg{"libs/b", ""})
	write(t, root, "libs/b/test/x.test.ts", "")
	s := &config.Suite{Filter: []string{"./libs/**"}}
	report := write(t, t.TempDir(), "a.xml", passing)
	v := Verify(root, s, map[string]string{"libs/a": report}, nil)
	if v.Passed || !strings.Contains(strings.Join(v.Problems, " "), "libs/b") {
		t.Fatalf("got %+v", v)
	}
}

func TestVerifyFailsWhenNothingSelected(t *testing.T) {
	root := repo(t)
	if v := Verify(root, one("libs/a"), map[string]string{}, nil); v.Passed {
		t.Fatalf("empty suite passed: %+v", v)
	}
}

func TestVerifyFailsWhenNothingExecuted(t *testing.T) {
	root := repo(t, pkg{"libs/a", "echo none"})
	s := one("libs/a")
	s.NoTests = []string{"libs/a"}
	s.RequireExecuted = nil
	report := write(t, t.TempDir(), "a.xml", allSkipped)
	v := Verify(root, s, map[string]string{"libs/a": report}, nil)
	if v.Skipped != 1 {
		t.Fatalf("got %+v", v)
	}
	if v.Passed {
		t.Fatal("suite with zero executed tests passed")
	}
}

func TestFailureTextIsSanitized(t *testing.T) {
	root := repo(t, pkg{"apps/api", "vitest run"})
	long := strings.Repeat("x", 2000)
	report := write(t, t.TempDir(), "a.xml", `<testsuites><testsuite><testcase classname="test/a.test.ts" name="line one&#10;line two">
<failure message="`+long+`&#127;">❯ ../../../etc/passwd:1:1</failure></testcase></testsuite></testsuites>`)
	v := Verify(root, one("apps/api"), map[string]string{"apps/api": report}, nil)
	got := v.Failures[0].String()
	if strings.Contains(got, "etc/passwd") || !strings.HasPrefix(got, "apps/api/test/a.test.ts") {
		t.Fatalf("stack path trusted: %q", got)
	}
	if strings.ContainsAny(got, "\n\x7f") || len(got) > maxFailureText+100 {
		t.Fatalf("not sanitized: %d %q", len(got), got[:80])
	}
}

func TestFailureLocationIsSanitized(t *testing.T) {
	root := repo(t, pkg{"apps/api", "vitest run"})
	report := write(t, t.TempDir(), "a.xml", `<testsuites><testsuite><testcase classname="a&#10;b.test.ts" name="t">
<failure message="m"></failure></testcase></testsuite></testsuites>`)
	v := Verify(root, one("apps/api"), map[string]string{"apps/api": report}, nil)
	if strings.Contains(v.Failures[0].String(), "\n") {
		t.Fatalf("%q", v.Failures[0])
	}
}

// The file is that of the test, also when it fails somewhere else: it is what
// tells one test from another.
func TestFailureNamesTheFileOfTheTest(t *testing.T) {
	root := repo(t, pkg{"apps/api", "vitest run"})
	fail := func(stack string) string {
		return `<testsuites><testsuite><testcase classname="test/a.test.ts" name="t"><failure message="m">` + stack + `</failure></testcase></testsuite></testsuites>`
	}
	for stack, line := range map[string]int{
		" ❯ src/helper.ts:12:3\n ❯ test/a.test.ts:7:1": 7,
		" ❯ src/helper.ts:12:3":                        0,
		" ❯ " + root + "/apps/api/src/helper.ts:3:1\n ❯ " + root + "/apps/api/test/a.test.ts:9:1": 9,
	} {
		v := Verify(root, one("apps/api"), map[string]string{"apps/api": write(t, t.TempDir(), "a.xml", fail(stack))}, nil)
		if len(v.Failures) != 1 || v.Failures[0].File != "apps/api/test/a.test.ts" || v.Failures[0].Line != line {
			t.Errorf("%q: %+v", stack, v.Failures)
		}
	}
}
