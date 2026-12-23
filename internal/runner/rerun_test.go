package runner

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

func asked(names ...string) (only []model.Failure) {
	for _, n := range names {
		only = append(only, model.Failure{Package: "c", Test: n, Key: model.TestKey("test", "c", "", n)})
	}
	return only
}

// reporter leaves a report with a test for each argument.
const reporter = `mkdir -p out; { echo '<testsuite>'; for n; do printf '<testcase classname="c" name="%s"/>' "$n"; done; echo '</testsuite>'; } > out/a.xml`

func TestOnlyTheFailedTestsOfAJUnitSuite(t *testing.T) {
	run := func(only []model.Failure, rerun string) Result {
		job := junitJob(writes("a.xml", green), "out/a.xml", "out/of-another-module.xml")
		job.Suite.Rerun = rerun
		job.Suite.RequireExecuted = []config.Requirement{{Field: "name", Match: "integration*"}}
		ws, req, _ := request(t, files{"x": "", "reporter": reporter}, job)
		req.Only = only
		return Run(context.Background(), ws, req)
	}
	r := run(asked("a b", "$(touch x)"), "sh reporter {{names}}")
	if o := r.Outcome(); !o.Success || !o.Partial || o.Tests.Executed != 2 {
		t.Errorf("%+v %s", o, told(r))
	}
	// A green needs every test that was asked for.
	for name, rerun := range map[string]string{
		"one did not run": "sh reporter 'a b'; : {{names}}",
		"none did":        "sh reporter; : {{names}}",
		"one was skipped": writes("a.xml", `<testsuite><testcase classname="c" name="a b"/><testcase classname="c" name="gone"><skipped/></testcase></testsuite>`) + "; : {{names}}",
		"no report":       ": {{names}}",
	} {
		r := run(asked("a b", "gone"), rerun)
		if o := r.Outcome(); o.Success || !o.Partial || !o.Tests.Incomplete || !strings.Contains(told(r), "did not run") || !strings.Contains(told(r), `"gone"`) {
			t.Errorf("%s: %+v", name, o)
		}
	}
	// A script of the project that joins its arguments for a second shell, as a
	// package script does, changes the name: that is not the test asked for.
	const joins = `again() { sh -c "sh reporter $*"; }; again {{names}}`
	if o := run(asked("plain"), joins).Outcome(); !o.Success {
		t.Errorf("a plain name: %+v", o)
	}
	r = run(asked(`costs $5 "now"`), joins)
	if o := r.Outcome(); o.Success || o.Tests.Executed != 2 || !strings.Contains(told(r), "1 of the 1 tests to repeat did not run") {
		t.Errorf("%+v %s", o, told(r))
	}
	r = run([]model.Failure{{Test: "x", Cut: "test", Key: "k"}}, "sh reporter {{names}}")
	if r.ExitCode != model.ExitConfig {
		t.Errorf("%+v", r)
	}
}

// As vitest: the file is only in the classname, from the folder of the command.
func TestOnlyTheFailedFilesInAFolder(t *testing.T) {
	const script = `mkdir -p out; { echo '<testsuite>'; for f; do [ -f "$f" ] && printf '<testcase classname="%s" name="t"><failure message="m"/></testcase>' "$f"; done; echo '</testsuite>'; } > out/a.xml`
	run := func(f files, only []model.Failure) model.Outcome {
		job := junitJob("sh ../reporter src/*.ts", "web/out/a.xml")
		job.Cwd, job.Suite.Rerun = "web", "sh ../reporter {{files}}"
		f["reporter"] = script
		ws, req, _ := request(t, f, job)
		req.Only = only
		return Run(context.Background(), ws, req).Outcome()
	}
	whole := run(files{"web/src/a.ts": "", "web/src/b.ts": ""}, nil)
	if len(whole.Tests.Failures) != 2 || whole.Tests.Failures[1].File != "web/src/b.ts" {
		t.Fatalf("%+v", whole.Tests)
	}
	only := whole.Tests.Failures[1:]
	if o := run(files{"web/src/a.ts": "", "web/src/b.ts": ""}, only); o.Tests.Executed != 1 || o.Tests.Incomplete || o.Tests.Failures[0].Key != only[0].Key {
		t.Errorf("%+v", o.Tests)
	}
	// Renamed: it did not run, whatever else is there.
	if o := run(files{"web/src/a.ts": "", "web/src/c.ts": ""}, only); o.Success || !o.Tests.Incomplete || o.Tests.Executed != 0 {
		t.Errorf("%+v", o.Tests)
	}
}

func TestOnlyTheFailedFilesOfThePackages(t *testing.T) {
	f := suiteRepo()
	f["libs/c/package.json"] = `{"name":"c","scripts":{"test":"vitest run"}}`
	key := func(dir, file, name string) model.Failure {
		return model.Failure{Package: dir, File: dir + "/" + file, Test: name, Key: model.TestKey("test", dir, dir+"/"+file, name)}
	}
	suite := model.Failure{Package: "libs/b", Test: "suite", Suite: true, Key: "k"}
	for name, c := range map[string]struct {
		only []model.Failure
		args []string // of each package that runs
		ok   bool
	}{
		"files":              {[]model.Failure{key("libs/a", "a.test.ts", "ok"), key("libs/c", "a.test.ts", "ok")}, []string{"a: a.test.ts", "c: a.test.ts"}, true},
		"failure of a suite": {[]model.Failure{suite}, []string{"b:"}, true},
		"renamed":            {[]model.Failure{key("libs/a", "a.test.ts", "old")}, []string{"a: a.test.ts"}, false},
		"package is gone":    {[]model.Failure{key("libs/x", "a.test.ts", "ok")}, nil, false},
		"one of two packages is gone": {[]model.Failure{key("libs/a", "a.test.ts", "ok"), {Package: "libs/x", Test: "suite", Suite: true, Key: "k"}},
			[]string{"a: a.test.ts"}, false},
		// Some versions of pnpm put arguments between double quotes in a script.
		"file for a shell": {[]model.Failure{key("libs/a", "$(reboot).test.ts", "ok")}, []string{"a:"}, false},
		"option":           {[]model.Failure{key("libs/a", "--config=x", "ok")}, []string{"a:"}, false},
	} {
		dir := t.TempDir()
		fakePnpm(t, "CALLS='"+dir+"'\n"+`p=${2##*/}; for a; do case "$a" in --maxWorkers*) break;; esac; done
printf '%s:' "$p" > "$CALLS/$p"; seen=; for a; do [ -n "$seen" ] && printf ' %s' "$a" >> "$CALLS/$p"; case "$a" in --maxWorkers*) seen=1;; esac; done
`+reportScript)
		ws, req, _ := request(t, f, config.Job{Suite: &config.Suite{Type: "pnpm-packages", Filter: []string{"./libs/**"},
			RequireExecuted: []config.Requirement{{Match: "libs/b/integration/**"}}}})
		req.Only = c.only
		r := Run(context.Background(), ws, req)
		var calls []string
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			b, _ := os.ReadFile(dir + "/" + e.Name())
			calls = append(calls, string(b))
		}
		if o := r.Outcome(); strings.Join(calls, "|") != strings.Join(c.args, "|") || o.Success != c.ok || !o.Partial {
			t.Errorf("%s: calls %q, %+v", name, calls, o)
		}
	}
}

// Two tests with one key: a green needs both, and one may stand in for the other
// only if nothing tells them apart.
func TestTestsThatShareAKeyAllRun(t *testing.T) {
	two := asked("adds", "adds")
	two[0].File, two[1].File = "t/a", "t/b"
	for script, ok := range map[string]bool{"sh reporter adds; : {{names}}": false, "sh reporter adds adds; : {{names}}": true} {
		job := junitJob("true")
		job.Suite.Rerun = script
		ws, req, _ := request(t, files{"reporter": reporter}, job)
		req.Only = two
		r := Run(context.Background(), ws, req)
		if o := r.Outcome(); o.Success != ok || strings.Contains(told(r), "1 of the 2 tests to repeat did not run") == ok {
			t.Errorf("%s: %+v %s", script, o, told(r))
		}
	}
}

// Whether the failures of a run are all there are.
func TestIncompleteVerdict(t *testing.T) {
	for run, want := range map[string]bool{
		writes("a.xml", red):                                        false,
		writes("a.xml", red) + "; exit 1":                           false,
		writes("a.xml", green) + "; exit 1":                         true,
		writes("a.xml", red) + "; kill -9 $$":                       true,
		writes("a.xml", red) + "; " + writes("b.xml", "<x/>"):       true,
		writes("a.xml", `<testsuite tests="3">`+red+"</testsuite>"): true,
		writes("a.xml", red) + "; kill -TERM $$":                    true,
	} {
		r := runJob(t, files{"x": ""}, junitJob(run))
		if o := r.Outcome(); o.Success || o.Tests != nil && o.Tests.Incomplete != want {
			t.Errorf("%s: %+v", run, o.Tests)
		}
	}
}
