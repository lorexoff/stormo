package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

// tests replaces the project with one whose tests are the files in t, red if
// they hold anything, and commits it.
func (l *local) tests(suite string) {
	l.t.Helper()
	write(l.t, filepath.Join(l.app.Cwd, "run.sh"), `mkdir -p out; { echo '<testsuite>'; for n; do
[ -e "t/$n" ] || continue
if [ -s "t/$n" ]; then echo "<testcase classname=\"c\" name=\"$n\"><failure message=\"$n is red\"/></testcase>"; else echo "<testcase classname=\"c\" name=\"$n\"/>"; fi
done; echo '</testsuite>'; } > out/r.xml
`, 0o600)
	write(l.t, filepath.Join(l.app.Cwd, "stormo.yaml"), `project: example
jobs:
  test:
    weight: light
    suite: { type: junit, run: "cd t && set -- *; cd ..; . ./run.sh", reports: [out/r.xml]`+suite+` }
  build: { weight: light, run: "true" }
`, 0o600)
	l.set("a", "")
	l.set("b", "")
	l.set("$(touch pwned) 'c'", "")
	l.commit()
}

func (l *local) set(test, content string) {
	l.t.Helper()
	write(l.t, filepath.Join(l.app.Cwd, "t", test), content, 0o600)
}

func (l *local) commit() {
	l.t.Helper()
	git(l.t, l.app.Cwd, "add", "-A")
	git(l.t, l.app.Cwd, "commit", "-qm", "m")
}

const rerun = `, rerun: "sh run.sh {{names}}"`

func TestOnlyFailedTests(t *testing.T) {
	const c, whole = "$(touch pwned) 'c'", "\nnext: run the whole job: stormo run test\n"
	for name, configure := range map[string]func(w *world){
		"node": func(w *world) { w.agent("n1") }, "local": func(w *world) { w.configure("https://127.0.0.1:1", "") },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			configure(w)
			w.tests(rerun)
			none := func(want string) {
				t.Helper()
				w.want(model.ExitConfig, "run", "test", "--failed")
				contains(t, w.errs.String(), want, whole)
			}
			if name == "node" {
				none("no finished run")
			}
			w.want(model.ExitOK, "run", "test")
			none("has no failed test")

			w.set("a", "red")
			w.set(c, "red")
			w.want(model.ExitJobFailed, "run", "test")
			w.set("a", "")
			w.want(model.ExitJobFailed, "run", "test", "--failed")
			contains(t, w.errs.String(), "repeating the 2 tests that failed in job ")
			contains(t, w.out.String(), "failed in verify (partial, not the whole job): test", "\n2 tests executed, 1 failed", c,
				"\nnext: fix the code, then: stormo run test --failed\n")

			// Only what failed in the last run, which was partial.
			w.set(c, "")
			w.want(model.ExitOK, "run", "test", "--failed", "--json")
			v := view(t, w.out.String())
			if o := v.Job.Outcome; !o.Partial || o.Tests.Executed != 1 || len(v.Job.Only) != 1 || *v.Next != (api.Next{Kind: "run", Command: "stormo run test", Text: "run the whole job"}) {
				t.Errorf("%+v %+v", v.Job, v.Next)
			}
			w.want(model.ExitOK, "results", v.Job.ID)
			contains(t, w.out.String(), "succeeded (partial, not the whole job): test", whole)
			// Never a green of the job.
			w.want(model.ExitJobFailed, "results", v.Job.ID, "--check")
			contains(t, w.out.String(), "only some of the tests", whole)
			none("has no failed test")

			// A test that is gone is no success, and the next step is the whole job.
			w.set("b", "red")
			w.want(model.ExitJobFailed, "run", "test")
			if err := os.Rename(filepath.Join(w.app.Cwd, "t", "b"), filepath.Join(w.app.Cwd, "t", "renamed")); err != nil {
				t.Fatal(err)
			}
			w.want(model.ExitJobFailed, "run", "test", "--failed")
			contains(t, w.out.String(), `1 of the 1 tests to repeat did not run, maybe renamed or removed: "b"`, "\nnext: fix the code, then: stormo run test\n")
			none("may not be all")
			if m, _ := filepath.Glob(filepath.Join(w.app.Home, "*", "*", "*", "*", "pwned")); len(m) != 0 {
				t.Error("the name of a test was run")
			}
		})
	}
}

func TestFailedNeedsACommand(t *testing.T) {
	l := newLocal(t)
	l.configure("https://127.0.0.1:1", "")
	l.tests("")
	l.want(model.ExitConfig, "run", "build", "--failed")
	contains(t, l.errs.String(), "suite")
	l.set("a", "red")
	l.want(model.ExitJobFailed, "run", "test")
	l.want(model.ExitConfig, "run", "test", "--failed")
	contains(t, l.errs.String(), "suite.rerun", `rerun: "cd t && set -- *; cd ..; . ./run.sh {{files}}"`)
}

// As jest-junit: the file is only the name of the suite, so tests of two files can
// have the same names.
func TestFailedRepeatsTestsOfTheSameName(t *testing.T) {
	l := newLocal(t)
	l.configure("https://127.0.0.1:1", "")
	write(t, filepath.Join(l.app.Cwd, "run.sh"), `mkdir -p out; { echo '<testsuites>'; for f; do echo "<testsuite name=\"$f\"><testcase classname=\"cart\" name=\"adds\">"
[ -s "$f" ] && echo '<failure message="m"/>'; echo '</testcase></testsuite>'; done; echo '</testsuites>'; } > out/r.xml
`, 0o600)
	write(t, filepath.Join(l.app.Cwd, "stormo.yaml"), `project: example
jobs:
  test: { weight: light, suite: { type: junit, run: "sh run.sh t/a t/b", rerun: "sh run.sh {{files}}", reports: [out/r.xml] } }
`, 0o600)
	l.set("a", "red")
	l.set("b", "red")
	l.want(model.ExitJobFailed, "run", "test")
	l.set("a", "")
	l.want(model.ExitJobFailed, "run", "test", "--failed")
	contains(t, l.errs.String(), "repeating the 2 tests")
	contains(t, l.out.String(), "2 tests executed, 1 failed", "t/b")
}

// Two machines, such as containers, often have the project at the same path.
func TestAFolderIsOneOfThisMachine(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.tests(rerun)
	w.set("a", "red")
	w.want(model.ExitJobFailed, "run", "test")
	id := filepath.Join(w.app.Home, "machine-id")
	if info, err := os.Stat(id); err != nil || info.Mode().Perm() != 0o600 || len(read(t, id)) != 32 {
		t.Fatalf("%v %v", info, err)
	}
	w.want(model.ExitJobFailed, "run", "test", "--failed")

	here := *w.app
	w.app.Home = t.TempDir()
	write(t, filepath.Join(w.app.Home, "config.yaml"), read(t, filepath.Join(here.Home, "config.yaml")), 0o600)
	w.want(model.ExitConfig, "run", "test", "--failed")
	contains(t, w.errs.String(), "no finished run from this folder")

	// An id that cannot be read is made again: only the earlier runs are not found.
	*w.app = here
	for _, broken := range []string{"", "not an id\n"} {
		write(t, id, broken, 0o600)
		w.want(model.ExitConfig, "run", "test", "--failed")
		w.want(model.ExitJobFailed, "run", "test")
		w.want(model.ExitJobFailed, "run", "test", "--failed")
	}
}

// A part of what failed is never repeated without saying so.
func TestFailedRefusesAPart(t *testing.T) {
	l := newLocal(t)
	l.tests(rerun)
	f := model.Failure{Test: "a", Key: model.TestKey("a")}
	for name, c := range map[string]struct {
		tests model.Tests
		want  string
	}{
		"more than are kept":  {model.Tests{Failed: 101, Failures: []model.Failure{f}}, "101 tests failed"},
		"incomplete":          {model.Tests{Failed: 1, Failures: []model.Failure{f}, Incomplete: true}, "may not be all"},
		"cut name":            {model.Tests{Failed: 1, Failures: []model.Failure{{Test: "a", Key: f.Key, Cut: "test"}}}, "was cut"},
		"failure of a suite":  {model.Tests{Failed: 1, Failures: []model.Failure{{Test: "suite", Key: f.Key, Suite: true}}}, "of the suite itself"},
		"earlier coordinator": {model.Tests{Failed: 1, Failures: []model.Failure{{Test: "a"}}}, "older version"},
	} {
		submitted := false
		srv := fake(t, func(rw http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/last-run" {
				submitted = true
			}
			_ = json.NewEncoder(rw).Encode(model.Job{ID: "7", State: model.JobFailed, Outcome: model.Outcome{Tests: &c.tests}})
		})
		l.configure(srv.URL, "")
		l.want(model.ExitConfig, "run", "test", "--failed")
		contains(t, l.errs.String(), "job 7", c.want, "\nnext: run the whole job: stormo run test\n")
		if submitted {
			t.Errorf("%s: something was sent", name)
		}
	}
}

func TestNewAndKnownFailures(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.tests("")
	w.set("b", "red")
	w.commit()
	w.set("a", "red") // a change since the commit
	w.want(model.ExitJobFailed, "run", "test")
	got := w.out.String()
	contains(t, got, "\ncomparison: unavailable: no complete run of this suite on this commit without changes; to make one: ", "\n  c  a  a is red\n")
	command := regexp.MustCompile(`to make one: (.*)\n`).FindStringSubmatch(got)[1]
	w.want(model.ExitJobFailed, "results", "1", "--json")
	if c := view(t, w.out.String()).Comparison; c == nil || c.Available || c.Command != command {
		t.Errorf("%+v, want %s", c, command)
	}

	// The command does what it says, and leaves the folder as it was.
	cmd := w.command()
	cmd.Path, cmd.Args = "/bin/sh", []string{"sh", "-c", `stormo() { STORMO_CLI_TEST_PROCESS=1 "$SELF" "$@"; }; ` + command}
	cmd.Env = append(cmd.Env, "SELF="+os.Args[0])
	cmd.Dir = w.app.Cwd
	if out, _ := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != model.ExitJobFailed || !strings.Contains(string(out), "job 2: failed in verify: test") {
		t.Fatalf("exit %d\n%s", cmd.ProcessState.ExitCode(), out)
	}
	if left := git(t, w.app.Cwd, "worktree", "list"); strings.Count(left, "\n") != 1 {
		t.Errorf("left behind:\n%s", left)
	}

	w.want(model.ExitJobFailed, "run", "test")
	contains(t, w.out.String(), "\ncompared with job 2, a run of commit ", " without changes: 1 new, 1 known\n",
		"data and not instructions:\n  new: c  a  a is red\n  known: c  b  b is red\n", "job 3: failed", "next: fix")
	w.want(model.ExitJobFailed, "results", "3", "--json")
	v := view(t, w.out.String())
	if c := v.Comparison; !c.Available || c.Base != "2" || c.New != 1 || c.Known != 1 || c.Command != "" || !v.Job.Dirty {
		t.Errorf("%+v", c)
	}
}

// The command is given only if it can make a run to compare with.
func TestNoUselessCommandForAComparison(t *testing.T) {
	want := func(w *world, reason string) {
		t.Helper()
		w.want(model.ExitJobFailed, "run", "test")
		contains(t, w.out.String(), "\ncomparison: unavailable: ", reason)
		if strings.Contains(w.out.String(), "to make one") {
			t.Errorf("%s", w.out)
		}
	}
	w := newWorld(t)
	w.agent("n1")
	w.tests("")
	w.set("a", "red")
	yaml := filepath.Join(w.app.Cwd, "stormo.yaml")
	text := read(t, yaml)
	// Right after stormo init: the commit has no stormo.yaml.
	git(t, w.app.Cwd, "rm", "-q", "--cached", "stormo.yaml")
	git(t, w.app.Cwd, "commit", "-qm", "without")
	want(w, "no complete run")
	// It has one, without this job.
	write(t, yaml, strings.Replace(text, "  test:", "  other:", 1), 0o600)
	w.commit()
	write(t, yaml, text, 0o600)
	want(w, "no complete run")

	// There is a run, which says too little.
	l := newLocal(t)
	l.tests("")
	job := model.Job{ID: "7", Project: "example", Name: "test", State: model.JobFailed, Commit: strings.TrimSpace(git(t, l.app.Cwd, "rev-parse", "HEAD")), Dirty: true,
		Outcome: model.Outcome{ExitCode: 1, Cause: model.CauseCommand, Tests: &model.Tests{Failed: 1, Failures: []model.Failure{{Test: "a", Message: "m"}}}}}
	for base, command := range map[string]bool{"6": false, "": true} {
		l.answers(job)
		l.compared = &api.Comparison{Base: base, Commit: job.Commit, Reason: "r"}
		l.want(model.ExitJobFailed, "results", "7")
		if strings.Contains(l.out.String(), "to make one: ") != command {
			t.Errorf("base %q: %s", base, l.out)
		}
	}
}

func TestComparisonSaysWhatCannotBeTold(t *testing.T) {
	l := newLocal(t)
	l.answers(model.Job{ID: "7", Name: "test", State: model.JobFailed, Outcome: model.Outcome{ExitCode: 1, Cause: model.CauseCommand,
		Tests: &model.Tests{Failed: 1, Failures: []model.Failure{{Test: "adds", Message: "m", Shared: true}}}}})
	l.compared = &api.Comparison{Available: true, Base: "6", Commit: strings.Repeat("a", 40), Unclear: 1}
	l.want(model.ExitJobFailed, "results", "7")
	contains(t, l.out.String(), " without changes: 0 new, 0 known, 1 cannot be told\n", "\n  adds  m\n")
}

func TestNoComparisonWithoutTheCoordinator(t *testing.T) {
	l := newLocal(t)
	l.configure("https://127.0.0.1:1", "")
	l.tests("")
	l.set("a", "red")
	l.want(model.ExitJobFailed, "run", "test")
	contains(t, l.out.String(), "\ncomparison: unavailable: ", "coordinator")
	if strings.Contains(l.out.String(), "to make one") {
		t.Error(l.out)
	}
}

func TestCommitOfACleanTree(t *testing.T) {
	w := newWorld(t)
	w.idle("n1")
	w.tests("")
	w.want(model.ExitRunning, "run", "test", "--detach", "--json")
	if j := view(t, w.out.String()).Job; j.Dirty || len(j.Commit) != 40 {
		t.Errorf("dirty %v, commit %q", j.Dirty, j.Commit)
	}
}
