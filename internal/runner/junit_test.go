package runner

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

const (
	green = `<testsuite tests="1"><testcase classname="c" name="n"/></testsuite>`
	red   = `<testsuite failures="0"><testcase classname="c" name="broken"><failure message="boom"/></testcase></testsuite>`
)

func junitJob(run string, reports ...string) config.Job {
	if len(reports) == 0 {
		reports = []string{"out/*.xml"}
	}
	return config.Job{Suite: &config.Suite{Type: config.SuiteJUnit, Run: run, Reports: reports}}
}

// writes is a shell command that leaves text in a report.
func writes(name, text string) string {
	return "mkdir -p out && printf '%s' '" + text + "' > out/" + name
}

// told is all that an outcome says in words.
func told(r Result) string {
	o := r.Outcome()
	all := []string{o.Reason, o.Summary}
	if o.Tests != nil {
		for _, f := range o.Tests.Failures {
			all = append(all, f.String())
		}
		all = append(all, o.Tests.Problems...)
	}
	return strings.Join(all, "\n")
}

func runJob(t *testing.T, f files, job config.Job) Result {
	t.Helper()
	ws, req, _ := request(t, f, job)
	return Run(context.Background(), ws, req)
}

func TestJUnitSuitePasses(t *testing.T) {
	job := junitJob("test -f ../marker && mkdir -p ../out && printf '%s' '" + green + "' > ../out/a.xml")
	job.Cwd = "app"
	r := runJob(t, files{"marker": "", "app/x": ""}, job)
	if r.ExitCode != model.ExitOK || r.Verdict == nil || r.Verdict.Executed != 1 || r.Outcome().Tests.Executed != 1 || r.Summary != "" {
		t.Fatalf("%+v", r)
	}
}

// A file that Node counts as a test leaves the run green, and the result says it.
func TestJUnitSuiteSaysFilesCountedAsTests(t *testing.T) {
	const one = `<testcase classname="test" name="test/a.test.js" file="/p/test/a.test.js"/>`
	const two = one + `<testcase classname="test" name="b.test.js" file="/p/b.test.js"/>`
	for cases, want := range map[string]string{
		one: "1 file is counted as one test: node does not say whether it holds any",
		two: "2 files are counted as one test each: node does not say whether they hold any",
	} {
		r := runJob(t, files{"a": ""}, junitJob(writes("a.xml", "<testsuites>"+cases+"</testsuites>")))
		if o := r.Outcome(); r.ExitCode != model.ExitOK || o.Summary != want || o.Tests == nil || o.Tests.Warnings == 0 {
			t.Errorf("%+v", r)
		}
	}
}

// Nothing but a clean run with clean reports is green.
func TestJUnitSuiteNeverGreen(t *testing.T) {
	for name, c := range map[string]struct{ run, want string }{
		"exit code with a clean report": {writes("a.xml", green) + "; exit 3", "code 3"},
		"failure with exit 0":           {writes("a.xml", red), "boom"},
		"failure and exit code":         {writes("a.xml", red) + "; exit 1", "boom"},
		"exit 0 after a crash":          {writes("a.xml", `<testsuite tests="2"><testcase name="n"/>`), "invalid report"},
		"no report":                     {"true", "out/*.xml"},
		"all skipped":                   {writes("a.xml", `<testsuite><testcase name="n"><skipped/></testcase></testsuite>`), "no test executed"},
		"one bad report of two":         {writes("a.xml", green) + "; " + writes("b.xml", "<testsuite>"), "out/b.xml"},
		// A child that outlives the command and writes afterwards.
		"report written too late": {"mkdir -p out; (sleep 1; printf '%s' '" + green + "' > out/a.xml) >/dev/null 2>&1 &", "out/*.xml"},
		"command not found":       {"no-such-runner-here", "code 127"},
	} {
		r := runJob(t, files{"x": ""}, junitJob(c.run))
		if r.ExitCode != model.ExitJobFailed || !strings.Contains(told(r), c.want) {
			t.Errorf("%s: %d %q", name, r.ExitCode, told(r))
		}
	}
}

// Reports left by an earlier run on the node never count. The setup of the job
// runs before they are removed.
func TestJUnitStaleReportsAreRemoved(t *testing.T) {
	// Kept from one run to the next, as a cache is.
	job := junitJob("test -f out/go || exit 0; rm out/go; " + writes("a.xml", green))
	job.CacheDirs = []string{"out"}
	job.Setup = "mkdir -p out && touch out/go"
	ws, req, _ := request(t, files{"x": ""}, job)
	if r := Run(context.Background(), ws, req); r.ExitCode != model.ExitOK {
		t.Fatalf("%+v", r)
	}
	req.Job.Setup = writes("setup.xml", green)
	r := Run(context.Background(), ws, req)
	if r.ExitCode != model.ExitJobFailed || r.Verdict == nil || r.Verdict.Executed != 0 {
		t.Fatalf("%+v", r)
	}
	if _, err := os.Stat(filepath.Join(ws.Dir(), "out", "a.xml")); !os.IsNotExist(err) {
		t.Fatalf("old report still there: %v", err)
	}
}

// A file of the project is never removed to make room for a report.
func TestJUnitReportPatternOverTheProjectIsRefused(t *testing.T) {
	const fixture = "testdata/sub/a.xml"
	for name, c := range map[string]struct{ setup, pattern string }{
		"everything":     {"", "**/*.xml"},
		"the fixture":    {"", "./testdata/sub/*.xml"},
		"through a link": {"ln -sfn testdata linked", "linked/sub/*.xml"},
	} {
		job := junitJob("true", "out/*.xml", c.pattern)
		job.Setup = c.setup
		ws, req, _ := request(t, files{fixture: green}, job)
		r := Run(context.Background(), ws, req)
		if r.ExitCode != model.ExitConfig || r.Cause != model.CauseConfig || !strings.Contains(r.Reason, c.pattern) ||
			!strings.Contains(r.Reason, "a.xml") || !strings.Contains(r.Reason, "only the run writes") {
			t.Errorf("%s: %+v", name, r)
		}
		if b, err := os.ReadFile(filepath.Join(ws.Dir(), fixture)); c.setup != "" && (err != nil || string(b) != green) {
			t.Errorf("%s: fixture %q %v", name, b, err)
		}
	}
}

func TestJUnitRemovalStaysInTheWorkspace(t *testing.T) {
	outside := t.TempDir()
	kept := filepath.Join(outside, "a.xml")
	if err := os.WriteFile(kept, []byte(green), 0o600); err != nil {
		t.Fatal(err)
	}
	job := junitJob("true", "out/*.xml", "**/*.xml")
	job.Setup = "ln -s '" + outside + "' out; mkdir -p node_modules/p && touch node_modules/p/dep.xml"
	job.Suite.Run = "test -f node_modules/p/dep.xml && rm out && " + writes("a.xml", green)
	r := runJob(t, files{"x": ""}, job)
	if _, err := os.Stat(kept); err != nil || r.ExitCode != model.ExitOK {
		t.Fatalf("%v %+v", err, r)
	}
}

func TestJUnitUnreadableDirectoryFails(t *testing.T) {
	if os.Getuid() == 0 {
		t.Log("root reads any directory: nothing to check")
		return
	}
	job := junitJob(writes("a.xml", green)+"; mkdir -p out/more && chmod 000 out/more", "out/**/*.xml")
	ws, req, _ := request(t, files{"x": ""}, job)
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(ws.Dir(), "out", "more"), 0o700) })
	if r := Run(context.Background(), ws, req); r.ExitCode == model.ExitOK {
		t.Fatalf("%+v", r)
	}
}

func TestJUnitSecretsAreMasked(t *testing.T) {
	job := junitJob(writes("a.xml", `<testsuite><testcase name="n"><failure message="got s3cr3t-value"/></testcase></testsuite>`) + `; echo "$TOKEN"`)
	job.Secrets = []string{"TOKEN"}
	ws, req, log := request(t, files{"x": ""}, job)
	req.Secrets = map[string]string{"TOKEN": "s3cr3t-value"}
	r := Run(context.Background(), ws, req)
	all := told(r) + log.String()
	if strings.Contains(all, "s3cr3t") || !strings.Contains(told(r), "got ***") {
		t.Fatalf("%q", all)
	}
}

// A setup can leave its secret in the tree, where the tests read it.
func TestReportsHideTheSecretsOfTheSetups(t *testing.T) {
	job := junitJob(`mkdir -p out; echo "<testsuite><testcase name='n'><failure message='got $(cat project job)'/></testcase></testsuite>" >out/a.xml`)
	job.Setup, job.SetupSecrets, job.ProjectSetupSecrets = `echo "$DEPS_KEY" >job`, []string{"DEPS_KEY"}, []string{"NPM_TOKEN"}
	ws, req, log := request(t, files{"x": ""}, job)
	req.Setup = `echo "$NPM_TOKEN" >project`
	req.Secrets = map[string]string{"DEPS_KEY": "s3cr3t-job", "NPM_TOKEN": "s3cr3t-project"}
	r := Run(context.Background(), ws, req)
	if r.Verdict == nil {
		t.Fatalf("%+v\n%s", r, log)
	}
	all := told(r) + log.String()
	if strings.Contains(all, "s3cr3t") || strings.Count(told(r), "***") != 2 {
		t.Fatalf("%q", all)
	}
}

// Reports are read once nothing of the group can write them any more.
func TestJUnitReportsAreReadAfterTheGroupHasEnded(t *testing.T) {
	const half = `<testsuite tests="1"><testcase`
	for name, c := range map[string]struct {
		run  string
		exit int
		left string // in the report, also later
	}{
		"finished by a child":   {writes("a.xml", half) + "; (sleep 0.2; " + writes("a.xml", green) + ") &", model.ExitOK, green},
		"spoiled by a child":    {writes("a.xml", green) + "; (sleep 0.2; " + writes("a.xml", red) + ") &", model.ExitJobFailed, red},
		"child ended before it": {writes("a.xml", half) + "; (sleep 2; " + writes("a.xml", green) + ") &", model.ExitJobFailed, half},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ws, req, log := request(t, files{"x": ""}, junitJob(c.run))
			if r := Run(context.Background(), ws, req); r.ExitCode != c.exit {
				t.Fatalf("%+v\n%s", r, log)
			}
			time.Sleep(2500 * time.Millisecond)
			if b, err := os.ReadFile(filepath.Join(ws.Dir(), "out", "a.xml")); err != nil || string(b) != c.left {
				t.Errorf("the report is now %q, %v", b, err)
			}
		})
	}
}

// The exit code is told only when the reports do not explain it.
func TestExitCodeThatTheReportExplains(t *testing.T) {
	for run, want := range map[string]bool{
		writes("a.xml", red) + "; exit 1":                                  false,
		writes("a.xml", green) + "; exit 1":                                true,
		writes("a.xml", red) + "; " + writes("b.xml", "<x/>") + "; exit 1": true,
	} {
		r := runJob(t, files{"x": ""}, junitJob(run))
		if r.ExitCode != model.ExitJobFailed || strings.Contains(told(r), "suite.run exited with code 1: see the log") != want {
			t.Errorf("%s: %q", run, told(r))
		}
	}
}

func TestMissingArtifactFailsASuccess(t *testing.T) {
	job := config.Job{Run: "touch a.apk", Artifacts: []string{"./a.apk", "dist/**/*.ipa"}}
	r := runJob(t, files{"x": ""}, job)
	if r.ExitCode != model.ExitJobFailed || r.Cause != model.CauseArtifacts || !strings.Contains(r.Reason, "dist/**/*.ipa") ||
		strings.Contains(r.Reason, "a.apk") || !strings.Contains(r.Summary, "dist/**/*.ipa") || len(r.Artifacts) != 1 {
		t.Fatalf("%+v", r)
	}
}

func TestMissingArtifactOfAFailedJobIsOnlyTold(t *testing.T) {
	r := runJob(t, files{"x": ""}, config.Job{Run: "exit 1", Artifacts: []string{"none.txt"}})
	if r.Cause != model.CauseCommand || strings.Contains(r.Reason, "none.txt") ||
		!strings.Contains(r.Summary, "none.txt") || !strings.Contains(r.Summary, "exited with code 1") {
		t.Fatalf("%+v", r)
	}
}

func TestSummaryCapsProblems(t *testing.T) {
	cases := strings.Repeat(`<testcase name="n"><odd/></testcase>`, 1000)
	r := runJob(t, files{"many.xml": "<testsuite>" + cases + "</testsuite>"}, junitJob("mkdir -p out && cp many.xml out/a.xml"))
	all := told(r)
	if r.ExitCode == model.ExitOK || strings.Count(all, "\n") > model.MaxProblems+3 || !strings.Contains(all, "and 980 more problems") || len(all) > 4096 {
		t.Fatalf("%q", all)
	}
}

// The outcome says what ran and with what, also when it failed.
func TestOutcomeIsStructured(t *testing.T) {
	report := `<testsuite><testcase classname="c" name="ok"/><testcase classname="c" name="off"><skipped/></testcase>` +
		`<testcase classname="c" name="bad" file="$PWD/a_test.py" line="3"><failure message="cannot open $PWD/data/x"/></testcase></testsuite>`
	job := junitJob("mkdir -p out && cat >out/a.xml <<END\n" + report + "\nEND\nexit 1")
	job.Needs.Tools = map[string]string{"go": ">=1", "node": "*"}
	ws, req, log := request(t, files{"a_test.py": ""}, job)
	req.Tools = map[string]string{"go": "1.26.1", "python": "3.14"}
	o := Run(context.Background(), ws, req).Outcome()
	ran := []string{model.TestKey("test", "c", "", "ok"), model.TestKey("test", "c", "a_test.py", "bad")}
	all := append([]string{model.TestKey("test", "c", "", "off")}, ran...)
	slices.Sort(ran)
	slices.Sort(all)
	want := model.Outcome{
		Cause: model.CauseCommand, ExitCode: model.ExitJobFailed, Stage: StageVerify, Tools: map[string]string{"go": "1.26.1"},
		Tests: &model.Tests{Executed: 2, Failed: 1, Skipped: 1, Set: model.TestKey(ran...), All: model.TestKey(all...),
			Failures: []model.Failure{{Package: "c", Test: "bad", File: "a_test.py", Line: 3, Message: "cannot open data/x",
				Key: model.TestKey("test", "c", "a_test.py", "bad")}}},
	}
	if !reflect.DeepEqual(o, want) {
		t.Errorf("got  %+v %+v\nwant %+v %+v\n%s", o, o.Tests, want, want.Tests, log)
	}

	o = runJob(t, files{"x": ""}, config.Job{Run: "true"}).Outcome()
	if !reflect.DeepEqual(o, model.Outcome{Success: true, Stage: StageDone}) {
		t.Errorf("%+v", o)
	}
}

// A reason that names a file of the workspace names it as the project does.
func TestReasonHasNoPathOfTheNode(t *testing.T) {
	ws, req, _ := request(t, files{"stormo.services.yml": "services: ["}, config.Job{Run: "true", Needs: config.Needs{Services: []string{"db"}}})
	hideMe := filepath.Join(ws.Dir(), "sub", "x")
	r := Result{Reason: "open " + hideMe + ": gone", Summary: "warning: " + hideMe, Warning: hideMe}
	hideIn(&r, ws.Dir(), nil)
	if r.Reason != "open sub/x: gone" || r.Summary != "warning: sub/x" || r.Warning != "sub/x" {
		t.Errorf("%+v", r)
	}
	if o := Run(context.Background(), ws, req).Outcome(); o.Success || strings.Contains(o.Reason+o.Summary, ws.Dir()) {
		t.Errorf("%+v", o)
	}
}

// What is in a declared cache is not an old report.
func TestReportsLeaveTheCachesAlone(t *testing.T) {
	job := config.Job{CacheDirs: []string{"vendor", "apps/web/.venv"}, Suite: &config.Suite{Type: config.SuiteJUnit,
		Run:     `echo '<testsuite><testcase name="ok"/></testsuite>' >report.xml`,
		Reports: []string{"**/*.xml"}}}
	ws, req, log := request(t, files{"apps/web/main.py": "x"}, job)
	req.Setup = "mkdir -p vendor apps/web/.venv && echo '<a/>' >vendor/data.xml && echo '<a/>' >apps/web/.venv/data.xml"
	for i := range 2 {
		r := Run(t.Context(), ws, req)
		if r.ExitCode != 0 || r.Verdict == nil || r.Verdict.Executed != 1 {
			t.Fatal(i, r.Summary, log)
		}
		for _, name := range []string{"vendor/data.xml", "apps/web/.venv/data.xml"} {
			if _, err := os.Stat(filepath.Join(ws.Dir(), name)); err != nil {
				t.Error(i, err)
			}
		}
	}
}

// A pattern that names the cache still reaches it.
func TestReportsInANamedCache(t *testing.T) {
	job := config.Job{CacheDirs: []string{"build"}, Suite: &config.Suite{Type: config.SuiteJUnit,
		Run:     `mkdir -p app/build && echo '<testsuite><testcase name="ok"/></testsuite>' >app/build/report.xml`,
		Reports: []string{"**/build/*.xml"}}}
	ws, req, log := request(t, files{"app/main": "x"}, job)
	for i := range 2 {
		if r := Run(t.Context(), ws, req); r.ExitCode != 0 || r.Verdict == nil || r.Verdict.Executed != 1 {
			t.Fatal(i, r.Summary, log)
		}
	}
}

// Reports reached through a link that leaves the project are a
// mistake of the project, also when some are there already.
func TestJUnitReportsBehindALinkToTheOutside(t *testing.T) {
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(outside, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(outside, "sub", "a.xml")
	if err := os.WriteFile(kept, []byte(green), 0o600); err != nil {
		t.Fatal(err)
	}
	job := junitJob("true", "linked/sub/*.xml")
	job.Setup = "ln -sfn '" + outside + "' linked"
	r := runJob(t, files{"x": ""}, job)
	if r.ExitCode != model.ExitConfig || r.Cause != model.CauseConfig || !strings.Contains(r.Reason, "suite.reports") ||
		!strings.Contains(r.Reason, "linked/sub/a.xml") || strings.Contains(r.Reason, outside) {
		t.Fatalf("%+v", r)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Error(err)
	}
}

// Artifacts that cannot be read are missing, also when others of
// the same pattern are there.
func TestUnreadableArtifactsFailASuccess(t *testing.T) {
	if os.Getuid() == 0 {
		t.Log("root reads any directory: nothing to check")
		return
	}
	ws, req, _ := request(t, files{"x": ""}, config.Job{Run: "mkdir -p out/closed && touch out/a && chmod 000 out/closed", Artifacts: []string{"out/**"}})
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(ws.Dir(), "out", "closed"), 0o700) }) //nolint:gosec // G302: a directory
	r := Run(context.Background(), ws, req)
	if r.ExitCode != model.ExitJobFailed || r.Cause != model.CauseArtifacts || len(r.Artifacts) != 1 ||
		!strings.Contains(r.Reason, "out/closed") || !strings.Contains(r.Reason, "permission denied") || strings.Contains(r.Reason, ws.Dir()) {
		t.Fatalf("%+v", r)
	}
}

func TestWarningsAreInTheOutcome(t *testing.T) {
	r := runJob(t, files{"x": ""}, junitJob(writes("a.xml", `<testsuite><testcase name="n"><warning/></testcase></testsuite>`)))
	if r.ExitCode != model.ExitOK || !reflect.DeepEqual(r.Outcome().Tests, &model.Tests{Executed: 1, Warnings: 1, Set: model.TestKey(model.TestKey("test", "", "", "n")), All: model.TestKey(model.TestKey("test", "", "", "n"))}) {
		t.Errorf("%+v", r)
	}
	r = runJob(t, files{"x": ""}, junitJob(writes("a.xml", green)))
	if r.ExitCode != model.ExitOK || r.Outcome().Tests.Warnings != 0 {
		t.Errorf("%+v", r)
	}
}
