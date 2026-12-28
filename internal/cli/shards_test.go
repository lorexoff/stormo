package cli

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

const cutProject = `project: example
jobs:
  lint: { run: "true" }
  web:
    shards: 4
    needs: { os: [linux] }
    suite: { type: junit, reports: [r.xml], run: "x $STORMO_SHARD/$STORMO_SHARDS", rerun: "x {{names}}" }
`

// cut is scripted with a project whose job web runs in four parts.
func cut(t *testing.T, jobs ...api.JobView) *script {
	t.Helper()
	s := scripted(t, jobs...)
	write(t, filepath.Join(s.app.Cwd, "stormo.yaml"), cutProject, 0o600)
	return s
}

// shard is part n of web, the job 60+n, with tests of its own.
func shard(n int, state model.JobState, change ...func(*api.JobView)) api.JobView {
	return shardOf(n, 4, state, change...)
}

func shardOf(n, of int, state model.JobState, change ...func(*api.JobView)) api.JobView {
	name := "web." + strconv.Itoa(n) + "of" + strconv.Itoa(of)
	return ended(strconv.Itoa(60+n), name, state, append([]func(*api.JobView){func(v *api.JobView) {
		v.Job.Spec = config.Job{Suite: &config.Suite{Type: config.SuiteJUnit}, Env: map[string]string{config.ShardVar: strconv.Itoa(n), config.ShardsVar: strconv.Itoa(of)}}
		if t := v.Job.Outcome.Tests; t != nil {
			t.Set = model.TestKey(name)
			t.All = t.Set
		}
	}}, change...)...)
}

// counts is of a node that says which tests it had, if there is a set.
func counts(executed, skipped int, set string) func(*api.JobView) {
	all := set
	if set != "" && skipped > 0 {
		all = model.TestKey(set, "and the skipped ones")
	}
	return reported(executed, skipped, set, all)
}

func reported(executed, skipped int, set, all string) func(*api.JobView) {
	return func(v *api.JobView) {
		v.Job.Outcome.Tests = &model.Tests{Executed: executed, Skipped: skipped, Set: set, All: all}
	}
}

// four are the parts of web, all green, with some replaced.
func four(but ...api.JobView) []api.JobView {
	all := []api.JobView{shard(1, model.JobSucceeded), shard(2, model.JobSucceeded), shard(3, model.JobSucceeded), shard(4, model.JobSucceeded)}
	for _, v := range but {
		n, _ := strconv.Atoi(v.Job.ID)
		all[n-61] = v
	}
	return all
}

// The parts are ordinary jobs, on one copy of the code, and make one result.
func TestShardsRun(t *testing.T) {
	s := cut(t, four()...)
	s.want(model.ExitOK, "run", "web", "--node", "pc-1")
	if len(s.submitted) != 4 {
		t.Fatalf("%d submissions", len(s.submitted))
	}
	for i, r := range s.submitted {
		n := strconv.Itoa(i + 1)
		if r.Name != "web."+n+"of4" || r.Spec.Env[config.ShardVar] != n || r.Spec.Env[config.ShardsVar] != "4" || r.SnapshotID != code1 || r.ForcedNode != "pc-1" || r.Only != nil {
			t.Errorf("%+v", r)
		}
	}
	const all = "stormo results 61 62 63 64 --check"
	contains(t, s.out.String(), "4 jobs on the same code 3f2a91c04b7e: 4 succeeded\nweb: 4 of 4 parts, 80 tests executed, 0 failed, 0 skipped\n"+
		"to check it later: "+all+"\n", "\nnext: none\n")

	for _, args := range [][]string{{"run", "web"}, {"wait", "64", "62", "61", "63"}} {
		s.submitted = nil
		s.want(model.ExitOK, append(args, "--json")...)
		l := one[api.JobList](t, s.out.String())
		if len(l.Jobs) != 4 || l.ExitCode != 0 || l.Next.Kind != api.NextNone || l.Check != nil || l.Tests == nil || *l.Tests != (api.TestCount{Executed: 80}) {
			t.Errorf("%+v %+v", l, l.Tests)
		}
	}
	// With another job, whose failure does not make web red, nor hides it.
	s.tell(append([]api.JobView{ended("65", "lint", model.JobFailed)}, four()...)...)
	s.want(model.ExitJobFailed, "run", "web", "lint")
	contains(t, s.out.String(), "4 succeeded, 1 failed\nweb: 4 of 4 parts, 80 tests", "\nnext: fix the code, then: stormo run lint\n")
	if strings.Contains(s.out.String(), "check it later") {
		t.Error(s.out)
	}
}

// Rule 1: each part exactly once, of one configuration, on one code. In a command
// that has made the parts itself they have to be parts.
func TestShardsAreAllThere(t *testing.T) {
	const none = "there is no result of web"
	env := func(n, of string) func(*api.JobView) {
		return func(v *api.JobView) { v.Job.Spec.Env = map[string]string{config.ShardVar: n, config.ShardsVar: of} }
	}
	third := func(v *api.JobView) { v.Job.Name = "web.3of4"; env("3", "4")(v) }
	s := cut(t)
	for name, c := range map[string]struct {
		jobs []api.JobView
		wait []string
		says []string
	}{
		"one left out":       {four(), []string{"61", "62", "63"}, []string{"web has 4 parts and part 4 is not among these jobs", none}},
		"two left out":       {four(), []string{"62", "64"}, []string{"parts 1, 3 are not", none}},
		"alone with another": {append(four(), ended("65", "lint", model.JobSucceeded)), []string{"61", "65"}, []string{"parts 2, 3, 4", none}},
		"twice":              {four(shard(4, model.JobSucceeded, third)), nil, []string{"jobs 63 and 64 are both part 3 of web", none}},
		"another number":     {four(shardOf(4, 5, model.JobSucceeded)), nil, []string{"in 4 parts and job 64 in 5", none}},
		// The name says that it is a part, the variables that it ran others.
		"forged name":           {four(shard(4, model.JobSucceeded, env("3", "4"))), nil, []string{"part 4 is not among", none}},
		"no variables":          {four(shard(4, model.JobSucceeded, env("", ""))), nil, []string{"part 4 is not among", none}},
		"another project":       {four(shard(4, model.JobSucceeded, func(v *api.JobView) { v.Job.Project = "other" })), nil, []string{"another configuration", none}},
		"another command":       {four(shard(4, model.JobSucceeded, func(v *api.JobView) { v.Job.Spec.Suite = &config.Suite{Type: "junit", Run: "y"} })), nil, []string{"another configuration", none}},
		"another setup":         {four(shard(4, model.JobSucceeded, func(v *api.JobView) { v.Job.Setup = "make" })), nil, []string{"another configuration", none}},
		"another code":          {four(shard(4, model.JobSucceeded, onCode(code2))), nil, []string{"different code"}},
		"red, and one left out": {four(shard(1, model.JobFailed)), []string{"61", "62"}, []string{"parts 3, 4", none}},
	} {
		s.tell(c.jobs...)
		if c.wait == nil {
			c.wait = []string{"61", "62", "63", "64"}
		}
		e := s.refused(model.ExitConfig, append([]string{"wait"}, c.wait...)...)
		contains(t, e.Error, c.says...)
		if e.Next.Command != "stormo run web" {
			t.Errorf("%s: %+v", name, e.Next)
		}
	}
	// What is missing is said at once, not when the others are over.
	s.tell(shard(1, model.JobRunning), shard(2, model.JobRunning))
	contains(t, s.refused(model.ExitConfig, "wait", "61", "62").Error, "parts 3, 4")

	// A coordinator that loses the variables, for one part or for all: four plain
	// jobs would be green without any of the rules.
	forget := func(v *api.JobView) { v.Job.Spec.Env = nil }
	s.tell(shard(1, model.JobSucceeded, forget), shard(2, model.JobSucceeded, forget), shard(3, model.JobSucceeded, forget), shard(4, model.JobSucceeded, forget))
	s.want(model.ExitConfig, "run", "web")
	s.tell(four(shard(4, model.JobSucceeded, forget))...)
	s.want(model.ExitConfig, "run", "web")
	// One that answers twice with the same job.
	s.tell(four(shard(2, model.JobSucceeded, func(v *api.JobView) { v.Job.Name = "web.1of4"; env("1", "4")(v) }))...)
	s.want(model.ExitConfig, "run", "web")
	if strings.Contains(s.out.String(), "succeeded") {
		t.Error(s.out)
	}
}

// Rules 2 to 4: each part shows its tests, and that they are not those of another.
func TestShardsProveTheirTests(t *testing.T) {
	const older = "runs an older stormo: update it"
	a, b, c := model.TestKey("a"), model.TestKey("b"), model.TestKey("c")
	s := cut(t)
	for name, c := range map[string]struct {
		one, two func(*api.JobView)
		kind     string
		says     string // "": green
	}{
		"no tests":                   {func(v *api.JobView) { v.Job.Outcome.Tests = nil }, counts(1, 0, b), "ask", "web.1of4 does not show that its tests ran"},
		"none executed":              {counts(5, 0, a), counts(0, 5, b), "ask", "web.2of4 does not show that its tests ran"},
		"a failure in a success":     {counts(5, 0, a), func(v *api.JobView) { v.Job.Outcome.Tests.Failed = 1 }, "ask", "web.2of4 does not show"},
		"the same set":               {counts(5, 0, a), counts(5, 0, a), "fix", "web.1of4 and web.2of4 ran the same tests, so others may have run in no part: suite.run must pass on $STORMO_SHARD"},
		"the same set, other skips":  {counts(5, 0, a), counts(5, 2, a), "fix", "ran the same tests"},
		"other sets":                 {counts(5, 0, a), counts(5, 0, b), "", ""},
		"no set, equal counts":       {counts(5, 0, ""), counts(5, 0, ""), "ask", "cannot tell whether web.1of4 and web.2of4 ran the same tests"},
		"one set, equal counts":      {counts(5, 0, a), counts(5, 0, ""), "ask", "cannot tell whether"},
		"a set that is no hash":      {counts(5, 0, "x"), counts(5, 0, "y"), "ask", "cannot tell whether"},
		"no set, one is skipped":     {counts(5, 0, ""), counts(4, 1, ""), "ask", "cannot tell whether"},
		"no set, more executed":      {counts(5, 0, ""), counts(6, 0, ""), "", ""},
		"no set, more only skipped":  {counts(5, 0, ""), counts(5, 1, ""), "", ""},
		"one set, another is larger": {counts(5, 0, a), counts(6, 0, ""), "", ""},
		// The same tests in both, of which one node skips one.
		"one skip":                {reported(5, 0, a, a), reported(4, 1, b, a), "fix", "web.1of4 and web.2of4 ran the same tests, so others"},
		"another skip in each":    {reported(4, 1, b, a), reported(4, 1, c, a), "fix", "web.1of4 and web.2of4 ran the same tests, so others"},
		"others skipped":          {reported(3, 2, b, a), reported(2, 3, c, a), "", ""},
		"others skipped, and one": {reported(3, 3, b, a), reported(2, 4, c, a), "", ""},
		"others, and one in both": {reported(3, 2, b, a), reported(3, 2, c, a), "fix", "ran the same tests"},
		// The least of two totals: a node can say any.
		"all, with other totals": {reported(3, 2, b, a), reported(3, 90, c, a), "fix", "ran the same tests"},
		// What does not say which tests there were counts as an older node.
		"no all":                   {reported(5, 0, a, ""), reported(4, 1, b, ""), "ask", "cannot tell whether"},
		"one all":                  {reported(5, 0, a, a), reported(4, 1, b, ""), "ask", "cannot tell whether"},
		"all is no hash":           {reported(5, 0, a, "x"), reported(4, 1, b, "y"), "ask", "cannot tell whether"},
		"all, and none is skipped": {reported(5, 0, a, c), reported(5, 0, b, b), "ask", "cannot tell whether"},
		"no all, other totals":     {reported(5, 0, a, ""), reported(5, 1, b, ""), "", ""},
	} {
		s.tell(four(shard(1, model.JobSucceeded, c.one), shard(2, model.JobSucceeded, c.two))...)
		if c.says == "" {
			s.want(model.ExitOK, "wait", "61", "62", "63", "64")
			continue
		}
		e := s.refused(model.ExitConfig, "wait", "61", "62", "63", "64")
		contains(t, e.Error, c.says)
		if (c.kind == "ask") != strings.Contains(e.Error, older) || e.Next.Kind != c.kind || e.Next.Command != "stormo run web" {
			t.Errorf("%s: %+v, %s", name, e.Next, e.Error)
		}
		s.submitted = nil
		s.want(model.ExitConfig, "run", "web")
		contains(t, s.errs.String(), map[string]string{"ask": "\nnext: ask the person, then: ", "fix": "\nnext: fix suite.run, then: "}[c.kind]+"stormo run web\n")
	}

	// Two alike among four, not beside each other; and three that fit two by two.
	s.tell(four(shard(2, model.JobSucceeded, reported(9, 0, a, a)), shard(4, model.JobSucceeded, reported(8, 1, b, a)))...)
	contains(t, s.refused(model.ExitConfig, "wait", "61", "62", "63", "64").Error, "web.2of4 and web.4of4 ran the same tests")
	third := func(set string) func(*api.JobView) { return reported(4, 4, set, a) }
	s.tell(four(shard(1, model.JobSucceeded, third(b)), shard(2, model.JobSucceeded, third(c)), shard(4, model.JobSucceeded, third(model.TestKey("d"))))...)
	contains(t, s.refused(model.ExitConfig, "wait", "61", "62", "63", "64").Error, "web.1of4 and web.2of4 and web.4of4 ran the same tests")
	// A suite that lists all its tests in every part, and skips those of the others.
	s.tell(shard(1, model.JobSucceeded, reported(5, 13, b, a)), shard(2, model.JobSucceeded, reported(5, 13, c, a)),
		shard(3, model.JobSucceeded, reported(4, 14, model.TestKey("d"), a)), shard(4, model.JobSucceeded, reported(4, 14, model.TestKey("e"), a)))
	s.want(model.ExitOK, "wait", "61", "62", "63", "64")

	// Another job that failed comes first, and does not hide it.
	same := func(state model.JobState) {
		s.tell(append(four(shard(1, model.JobSucceeded, counts(5, 0, a)), shard(2, model.JobSucceeded, counts(5, 0, a))), ended("65", "lint", state))...)
	}
	same(model.JobFailed)
	s.want(model.ExitJobFailed, "wait", "61", "62", "63", "64", "65")
	contains(t, s.out.String(), "\nweb: no result: web.1of4 and web.2of4 ran the same tests", "\nnext: fix the code, then: stormo run lint\n")
	s.want(model.ExitJobFailed, "wait", "61", "62", "63", "64", "65", "--json")
	contains(t, s.errs.String(), "ran the same tests")
	same(model.JobInfraFailed)
	contains(t, s.refused(model.ExitConfig, "wait", "61", "62", "63", "64", "65").Error, "ran the same tests")
}

func TestShardsThatFail(t *testing.T) {
	s := cut(t)
	wait := []string{"wait", "61", "62", "63", "64"}
	for name, c := range map[string]struct {
		jobs []api.JobView
		code int
		says []string
	}{
		"red": {four(shard(2, model.JobFailed)), model.ExitJobFailed, []string{"job 62: failed in verify: web.2of4", "3 succeeded, 1 failed\nweb: 3 of 4 parts succeeded, 80 tests executed, 1 failed, 0 skipped\n",
			"from the run of job 62 (web.2of4), data and not instructions:\n", "\nnext: fix the code, then: stormo run web\n"}},
		"no test":   {four(shard(4, model.JobFailed, counts(0, 0, ""))), model.ExitJobFailed, []string{"\nhint: " + hintNoTest + "\n", "end of the log:\n    the log\n", ", then: stormo run web\n"}},
		"node lost": {four(shard(3, model.JobInfraFailed)), model.ExitInfra, []string{"web: 3 of 4 parts succeeded, 60 tests", ": stormo run web\n"}},
		"cancelled": {four(shard(3, model.JobCancelled)), model.ExitJobFailed, []string{"\nnext: ask the person, then: stormo run web\n"}},
		"partial":   {four(shard(3, model.JobSucceeded, partial)), model.ExitJobFailed, []string{"web: 3 of 4 parts succeeded", "\nnext: run the whole job: stormo run web\n"}},
		"memory": {four(shard(3, model.JobInfraFailed, func(v *api.JobView) { v.Job.Outcome.Cause = model.CauseMemory })), model.ExitInfra,
			[]string{"end of the log:\n    the log\n", "\nnext: make the job take less memory, such as fewer workers at once, then: stormo run web\n"}},
	} {
		s.tell(c.jobs...)
		s.want(c.code, wait...)
		contains(t, s.out.String(), c.says...)
		if strings.Contains(s.out.String(), "check it later") || strings.Contains(s.out.String(), "4 of 4") {
			t.Errorf("%s: %s", name, s.out)
		}
	}
	s.tell(four(shard(2, model.JobFailed, func(v *api.JobView) { v.Job.Outcome.Tests = nil }))...)
	s.want(model.ExitJobFailed, append(wait, "--json")...)
	l := one[api.JobList](t, s.out.String())
	if v := l.Jobs[1]; l.Tests != nil || v.Hint != hintNoTest || !slices.Equal(v.LogEnd, []string{"the log"}) || l.Next.Text != "fix the code, or what the hint says" || l.Next.Command != "stormo run web" {
		t.Errorf("%+v %+v %+v", l.Tests, v, l.Next)
	}
	s.tell(four(shard(2, model.JobRunning))...)
	s.want(model.ExitRunning, append(wait, "--wait-limit", "1ms")...)
	contains(t, s.out.String(), "3 succeeded, 1 running\nnext: stormo wait 61 62 63 64\n")
}

// One part is shown as any job, and is never the end of the work.
func TestOnePartAlone(t *testing.T) {
	s := cut(t, four(shard(2, model.JobFailed))...)
	for _, args := range [][]string{{"wait", "61"}, {"results", "61"}, {"attach", "61"}} {
		s.want(model.ExitOK, args...)
		contains(t, s.out.String(), "job 61: succeeded: web.1of4", "\nnext: run the whole job: stormo run web\n")
	}
	s.want(model.ExitOK, "wait", "61", "--json")
	if v := view(t, s.out.String()); *v.Next != (api.Next{Kind: api.NextRun, Command: "stormo run web", Text: "run the whole job"}) {
		t.Errorf("%+v", v.Next)
	}
	s.want(model.ExitJobFailed, "wait", "62")
	contains(t, s.out.String(), "\nnext: fix the code, then: stormo run web\n")
}

func TestShardsRefused(t *testing.T) {
	s := cut(t)
	sent := 0
	s.hook = func(*http.Request) { sent++ }
	for args, says := range map[string]string{
		"run web.2of4":                   "it is a part of web: stormo run web",
		"run lint web.2of4":              "it is a part of web: stormo run web",
		"run web lint web":               "twice",
		"run web --follow":               "--follow takes one job, and web runs as 4",
		"run web --allow-local-services": "--allow-local-services takes one job, and web runs as 4",
	} {
		e := s.refused(model.ExitConfig, strings.Fields(args)...)
		contains(t, e.Error, says)
	}
	if sent > 0 {
		t.Errorf("%d requests", sent)
	}
	s.configure("https://127.0.0.1:1", "")
	contains(t, s.refused(model.ExitInfra, "run", "web").Error, "not running here")
	if s.ranHere() {
		t.Error("it ran here")
	}
}

// A test can move to another part, so a failure of a part is known or cannot be told.
func TestShardsComparison(t *testing.T) {
	s := cut(t, four(shard(2, model.JobFailed, func(v *api.JobView) {
		v.Comparison = &api.Comparison{Available: true, Base: "6", Commit: code2, New: 1, Known: 1}
		v.Job.Outcome.Tests.Failures = []model.Failure{{Test: "moved", Message: "m", Status: model.StatusNew}, {Test: "old", Message: "m", Status: model.StatusKnown}}
		v.Job.Outcome.Tests.Failed = 2
	}))...)
	s.want(model.ExitJobFailed, "results", "62")
	contains(t, s.out.String(), ": 0 new, 1 known, 1 cannot be told\n", "\n  moved  m\n  known: old  m\n")
	s.want(model.ExitJobFailed, "wait", "61", "62", "63", "64")
	contains(t, s.out.String(), "\n  moved  m\n  known: old  m\n")
	s.want(model.ExitJobFailed, "wait", "61", "62", "63", "64", "--json")
	if v := one[api.JobList](t, s.out.String()).Jobs[1]; v.Comparison.New != 0 || v.Comparison.Unclear != 1 || v.Job.Outcome.Tests.Failures[0].Status != "" {
		t.Errorf("%+v %+v", v.Comparison, v.Job.Outcome.Tests.Failures)
	}
}

// cutTests is tests with a job of two parts. The variables choose the files that
// each part runs, unless share says otherwise.
func (l *local) cutTests(share string) {
	l.t.Helper()
	l.tests("")
	system := runtime.GOOS
	if system == "darwin" {
		system = "macos"
	}
	write(l.t, filepath.Join(l.app.Cwd, "part.sh"), `n=0; for f in t/*; do n=$((n+1)); [ $((n % $2)) = $(($1 % $2)) ] && set -- "$@" "${f#t/}"; done; shift 2; . ./run.sh
`, 0o600)
	write(l.t, filepath.Join(l.app.Cwd, "stormo.yaml"), `project: example
jobs:
  test:
    weight: light
    shards: 2
    needs: { os: [`+system+`] }
    suite: { type: junit, run: "sh part.sh `+share+`", rerun: "sh run.sh {{names}}", reports: [out/r.xml] }
`, 0o600)
	l.commit()
}

const itsShare = "$STORMO_SHARD $STORMO_SHARDS"

// On a real coordinator and node.
func TestShardsOnANode(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.cutTests(itsShare)
	w.want(model.ExitOK, "run", "test")
	contains(t, w.out.String(), "\ntest: 2 of 2 parts, 3 tests executed, 0 failed, 0 skipped\n", "\nto check it later: stormo results 1 2 --check\n")

	w.set("a", "red")
	w.want(model.ExitJobFailed, "run", "test")
	contains(t, w.out.String(), "\ntest: 1 of 2 parts succeeded, 3 tests executed, 1 failed, 0 skipped\n")
	w.want(model.ExitJobFailed, "run", "test", "--json")
	var command string
	for _, v := range one[api.JobList](t, w.out.String()).Jobs {
		if v.Comparison != nil {
			command = v.Comparison.Command
		}
	}
	// The first run was of that commit, without changes.
	if command != "" {
		t.Error(command)
	}

	// The commit has the job in as many parts, or a run there says nothing.
	w.commit()
	w.set("b", "red")
	w.want(model.ExitJobFailed, "run", "test", "--json")
	for _, v := range one[api.JobList](t, w.out.String()).Jobs {
		if v.Comparison != nil && (!strings.Contains(v.Comparison.Command, "&& stormo run test);") || v.Comparison.New != 0) {
			t.Errorf("%+v", v.Comparison)
		}
	}
	yaml := filepath.Join(w.app.Cwd, "stormo.yaml")
	write(t, yaml, strings.Replace(read(t, yaml), "shards: 2", "shards: 3", 1), 0o600)
	w.want(model.ExitJobFailed, "run", "test", "--json")
	for _, v := range one[api.JobList](t, w.out.String()).Jobs {
		if v.Comparison != nil && v.Comparison.Command != "" {
			t.Errorf("%+v", v.Comparison)
		}
	}
}

// The command names both variables, and every part runs the same tests.
func TestShardsThatIgnoreTheirNumber(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.cutTests("1 $STORMO_SHARDS # $STORMO_SHARD")
	w.want(model.ExitConfig, "run", "test")
	contains(t, w.errs.String(), "test.1of2 and test.2of2 ran the same tests", "\nnext: fix suite.run, then: stormo run test\n")
	if strings.Contains(w.out.String(), "succeeded") {
		t.Error(w.out)
	}
}

// results --check of all the parts, on a real coordinator and node.
func TestCheckOfShards(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.cutTests(itsShare)
	w.want(model.ExitOK, "run", "test")
	no := func(kind, command string, why string, ids ...string) {
		t.Helper()
		args := append(append([]string{"results"}, ids...), "--check")
		w.want(model.ExitJobFailed, args...)
		contains(t, w.out.String(), "not valid for this folder: "+why, command+"\n")
		w.want(model.ExitJobFailed, append(args, "--json")...)
		var check *api.Check
		var next *api.Next
		if len(ids) > 1 {
			l := one[api.JobList](t, w.out.String())
			check, next = l.Check, l.Next
			if l.ExitCode != model.ExitJobFailed || len(l.Jobs) != len(ids) {
				t.Errorf("%+v", l)
			}
		} else {
			v := view(t, w.out.String())
			check, next = v.Check, v.Next
		}
		if check == nil || check.Valid || !strings.Contains(check.Reason, why) || next.Kind != kind || next.Command != command {
			t.Errorf("%+v %+v", check, next)
		}
	}
	valid := func(ids ...string) {
		t.Helper()
		args := append(append([]string{"results"}, ids...), "--check")
		w.want(model.ExitOK, args...)
		contains(t, w.out.String(), "jobs "+strings.Join(ids, ", ")+": valid for this folder\n2 jobs on the same code ", ": 2 succeeded\ntest: 2 of 2 parts, 3 tests executed, 0 failed, 0 skipped\nnext: none\n")
		w.want(model.ExitOK, append(args, "--json")...)
		if l := one[api.JobList](t, w.out.String()); !l.Check.Valid || l.Check.Reason != "" || l.ExitCode != 0 || l.Next.Kind != api.NextNone || l.Tests.Executed != 3 {
			t.Errorf("%+v", l)
		}
	}
	valid("1", "2")
	valid("2", "1")
	no("run", "stormo run test", "it is part 1 of 2 of test", "1")

	// One file more: the parts are cut anew.
	extra := filepath.Join(w.app.Cwd, "t", "z")
	write(t, extra, "", 0o600)
	no("retry", "stormo run test", "job 1 (test.1of2): the code has changed", "1", "2")
	w.want(model.ExitOK, "run", "test")
	no("retry", "stormo run test", "job 2 (test.2of2): the code has changed", "3", "2")
	w.want(model.ExitOK, "results", "3", "4", "--check")

	// The configuration alone, which is not in the copy.
	yaml := filepath.Join(w.app.Cwd, "stormo.yaml")
	text := read(t, yaml)
	outside := "snapshot: { exclude: [stormo.yaml] }\n"
	write(t, yaml, text+outside, 0o600)
	w.want(model.ExitOK, "run", "test")
	w.want(model.ExitOK, "results", "5", "6", "--check")
	for _, change := range [][2]string{{"shards: 2", "shards: 3"}, {"{{names}}", "{{names}} "}} {
		write(t, yaml, strings.Replace(text, change[0], change[1], 1)+outside, 0o600)
		no("retry", "stormo run test", "job 5 (test.1of2): the configuration of the job has changed", "5", "6")
	}
	// Without shards, a run of the whole; it is no run of the parts, once they are back.
	write(t, yaml, strings.Replace(text, "    shards: 2\n", "", 1)+outside, 0o600)
	no("retry", "stormo run test", "job 5 (test.1of2): the configuration of the job has changed", "5", "6")
	write(t, yaml, strings.Replace(strings.Replace(text, "    shards: 2\n", "", 1), "sh part.sh", "S=${STORMO_SHARDS:-1}; sh part.sh ${STORMO_SHARD:-1} $S #", 1)+outside, 0o600)
	w.want(model.ExitOK, "run", "test")
	w.want(model.ExitOK, "results", "7", "--check")
	write(t, yaml, strings.Replace(text, "sh part.sh", "S=${STORMO_SHARDS:-1}; sh part.sh ${STORMO_SHARD:-1} $S #", 1)+outside, 0o600)
	no("retry", "stormo run test", "the configuration of the job has changed", "7")
}

func TestCheckOfSeveral(t *testing.T) {
	s := cut(t)
	all := []string{"results", "61", "62", "63", "64", "--check"}
	reason := func(command string, args []string, says ...string) {
		t.Helper()
		s.want(model.ExitJobFailed, append(args, "--json")...)
		l := one[api.JobList](t, s.out.String())
		contains(t, l.Check.Reason, says...)
		if l.Check.Valid || l.Next.Command != command {
			t.Errorf("%+v %+v", l.Check, l.Next)
		}
		s.want(model.ExitJobFailed, args...)
		contains(t, s.out.String(), "\nnext: ")
	}
	const web = "stormo run web"
	s.tell(four()...)
	reason(web, []string{"results", "61", "62", "64", "--check"}, "web has 4 parts and part 3 is not among these jobs")
	reason(web, all, "job 61 (web.1of4): the code has changed")
	s.tell(four(shard(2, model.JobFailed))...)
	reason(web, all, "job 62 (web.2of4): it ended as failed")
	s.tell(four(shard(2, model.JobSucceeded, partial))...)
	reason(web, all, "job 62 (web.2of4): it ran only some of the tests")
	same := counts(5, 0, model.TestKey("a"))
	s.tell(four(shard(2, model.JobSucceeded, same), shard(3, model.JobSucceeded, same))...)
	reason(web, all, "web.2of4 and web.3of4 ran the same tests")
	a := model.TestKey("a")
	s.tell(four(shard(2, model.JobSucceeded, reported(5, 0, a, a)), shard(3, model.JobSucceeded, reported(4, 1, model.TestKey("b"), a)))...)
	reason(web, all, "web.2of4 and web.3of4 ran the same tests")
	s.tell(four(shard(2, model.JobSucceeded, func(v *api.JobView) { v.Job.Outcome.Tests = nil }))...)
	reason(web, all, "web.2of4 does not show that its tests ran")
	s.tell(append(four(), ended("65", "lint", model.JobSucceeded, func(v *api.JobView) { v.Job.Project = "other" }))...)
	reason("stormo jobs", []string{"results", "61", "62", "63", "64", "65", "--check"}, "job 65 (lint): it is a job of project other")

	s.tell(four(shard(2, model.JobRunning))...)
	s.want(model.ExitRunning, all...)
	contains(t, s.out.String(), "\nnext: stormo wait 61 62 63 64\n")
	s.want(model.ExitConfig, "results", "61", "99", "--check")

	// Jobs written by hand are checked in the same way.
	w := newWorld(t)
	w.agent("n1")
	w.want(model.ExitOK, "run", "lint", "build")
	w.want(model.ExitOK, "results", "1", "2", "--check")
	contains(t, w.out.String(), "jobs 1, 2: valid for this folder\n2 jobs on the same code ")
	write(t, filepath.Join(w.app.Cwd, "a.txt"), "y", 0o600)
	w.want(model.ExitJobFailed, "results", "1", "2", "--check")
	contains(t, w.out.String(), "not valid for this folder: job 1 (lint): the code has changed", "\nnext: try again: stormo run lint build\n")
}

// --failed repeats in one job what failed in any of the parts.
func TestFailedOfShards(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.cutTests(itsShare)
	const whole = "\nnext: run the whole job: stormo run test\n"
	w.want(model.ExitConfig, "run", "test", "--failed")
	contains(t, w.errs.String(), "job test has no finished run", whole)
	w.want(model.ExitOK, "run", "test")
	w.want(model.ExitConfig, "run", "test", "--failed")
	contains(t, w.errs.String(), "the last run of test from this folder has no failed test", whole)

	w.set("a", "red")
	w.set("b", "red")
	w.want(model.ExitJobFailed, "run", "test")
	contains(t, w.out.String(), "test: 0 of 2 parts succeeded, 3 tests executed, 2 failed")
	w.set("a", "")
	w.want(model.ExitJobFailed, "run", "test", "--failed")
	contains(t, w.errs.String(), "repeating the 2 tests that failed in jobs 3, 4\n", "job 5: test queued")
	contains(t, w.out.String(), "(partial, not the whole job): test,", "\n2 tests executed, 1 failed", "\nnext: fix the code, then: stormo run test --failed\n")
	// The commit has no run of the job in one piece, so none is offered to make.
	if strings.Contains(w.out.String(), "to make one") {
		t.Error(w.out)
	}
	// It goes on from there, and never makes the job green.
	w.set("b", "")
	w.want(model.ExitOK, "run", "test", "--failed", "--json")
	if v := view(t, w.out.String()); v.Job.Name != "test" || !v.Job.Outcome.Partial || v.Job.Outcome.Tests.Executed != 1 || v.Next.Kind != api.NextRun || v.Next.Command != "stormo run test" || v.Job.Spec.Env != nil {
		t.Errorf("%+v %+v", v.Job, v.Next)
	}
	w.want(model.ExitJobFailed, "results", "6", "--check")
	w.want(model.ExitJobFailed, "results", "3", "4", "6", "--check")
	w.want(model.ExitConfig, "run", "test", "--failed")
	contains(t, w.errs.String(), "job 6, the last run of test", whole)

	// The parts ran again: they count once more.
	w.set("a", "red")
	w.want(model.ExitJobFailed, "run", "test")
	w.want(model.ExitJobFailed, "run", "test", "--failed")
	contains(t, w.errs.String(), "repeating the 1 test that failed in job ")
}

func TestFailedNeedsAllTheShards(t *testing.T) {
	const web = "stormo run web"
	red := func(n int, change ...func(*api.JobView)) model.Job {
		return shard(n, model.JobFailed, append([]func(*api.JobView){func(v *api.JobView) {
			test := "t" + v.Job.ID
			v.Job.Outcome.Tests.Failures = []model.Failure{{Test: test, Key: model.TestKey(test)}}
		}}, change...)...).Job
	}
	many := func(n int) func(*api.JobView) {
		return func(v *api.JobView) {
			o := v.Job.Outcome.Tests
			o.Failed, o.Failures = n, nil
			for i := range min(n, model.MaxFailures) {
				test := v.Job.ID + " " + strconv.Itoa(i)
				o.Failures = append(o.Failures, model.Failure{Test: test, Key: model.TestKey(test)})
			}
		}
	}
	whole := func(later bool) model.Job {
		j := red(9)
		j.ID, j.Name, j.Spec.Env, j.Only = "70", "web", nil, []model.Failure{{Test: "t69"}}
		if later {
			j.Finished = j.Finished.Add(1)
		} else {
			j.Finished = j.Finished.Add(-1)
		}
		return j
	}
	s := cut(t)
	last := func(but map[string]model.Job) {
		s.submitted = nil
		s.last = map[string]model.Job{}
		for _, v := range four() {
			s.last[v.Job.Name] = v.Job
		}
		for name, j := range but {
			s.last[name] = j
		}
	}
	for name, c := range map[string]struct {
		last map[string]model.Job
		says string
	}{
		"other code":       {map[string]model.Job{"web.1of4": red(1), "web.3of4": red(3, onCode(code2))}, "not on the same code, such as jobs 61 and 63"},
		"code not known":   {map[string]model.Job{"web.1of4": red(1, onCode(""))}, "not on the same code"},
		"no result":        {map[string]model.Job{"web.1of4": red(1), "web.3of4": {}}, "web.3of4 has no finished run"},
		"no result, older": {map[string]model.Job{"web.1of4": red(1), "web.3of4": {}, "web": whole(false)}, "web.3of4 has no finished run"},
		"no tests":         {map[string]model.Job{"web.1of4": red(1), "web.2of4": red(2, func(v *api.JobView) { v.Job.Outcome.Tests = nil })}, "job 62 may not be all"},
		"incomplete":       {map[string]model.Job{"web.1of4": red(1), "web.2of4": red(2, func(v *api.JobView) { v.Job.Outcome.Tests.Incomplete = true })}, "job 62 may not be all"},
		"too many in one":  {map[string]model.Job{"web.1of4": red(1, many(101))}, "101 tests failed in job 61, and only the first 100"},
		"too many in all":  {map[string]model.Job{"web.1of4": red(1, many(60)), "web.2of4": red(2, many(41))}, "101 tests failed in jobs 61, 62, too many"},
		"one job twice":    {map[string]model.Job{"web.1of4": red(1), "web.2of4": red(1)}, "both part 1 of web"},
		"another job":      {map[string]model.Job{"web.1of4": red(1), "web.2of4": ended("62", "web.2of4", model.JobSucceeded).Job}, "does not answer with the parts"},
		"none failed":      {nil, "the last run of web from this folder has no failed test"},
	} {
		last(c.last)
		e := s.refused(model.ExitConfig, "run", "web", "--failed")
		contains(t, e.Error, c.says)
		if e.Next.Command != web || e.Next.Kind != api.NextRun || len(s.submitted) > 0 {
			t.Errorf("%s: %+v, %d submitted", name, e.Next, len(s.submitted))
		}
	}

	// 100 in all still go, in one job, which is no part. A later run of the job
	// itself takes the place of the parts, an earlier one does not.
	for _, c := range []struct {
		last map[string]model.Job
		n    int
		says string
	}{
		{map[string]model.Job{"web.1of4": red(1, many(60)), "web.2of4": red(2, many(40))}, 100, "100 tests that failed in jobs 61, 62"},
		{map[string]model.Job{"web.1of4": red(1), "web.3of4": red(3), "web": whole(false)}, 2, "2 tests that failed in jobs 61, 63"},
		{map[string]model.Job{"web.1of4": red(1), "web.3of4": red(3), "web": whole(true)}, 1, "1 test that failed in job 70"},
	} {
		last(c.last)
		s.want(model.ExitRunning, "run", "web", "--failed", "--detach")
		contains(t, s.errs.String(), "repeating the "+c.says)
		if len(s.submitted) != 1 || s.submitted[0].Name != "web" || len(s.submitted[0].Only) != c.n || s.submitted[0].Spec.Env != nil {
			t.Errorf("%+v", s.submitted)
		}
	}
	// Nobody can tell whether the parts ran after a run of this machine.
	s.configure("https://127.0.0.1:1", "")
	here := whole(true)
	here.ID, here.Source = "local-1", s.app.source(project{root: s.app.Cwd})
	b, err := json.Marshal(api.JobView{Job: here})
	if err != nil {
		t.Fatal(err)
	}
	write(t, s.runs("local-1", "job.json"), string(b), 0o600)
	contains(t, s.refused(model.ExitInfra, "run", "web", "--failed").Error, "does not answer")
}

// Every part has all the tests in its report. In the first suite each skips those of
// the other; in the second both run the same, but for one that a node skips.
func TestShardsThatSkip(t *testing.T) {
	const report = `mkdir -p out; n=0; { echo '<testsuite>'; for f in t/*; do n=$((n+1)); s=; if %s; then s='<skipped/>'; fi
echo "<testcase classname=\"c\" name=\"$n\">$s</testcase>"; done; echo '</testsuite>'; } >out/r.xml
`
	w := newWorld(t)
	w.agent("n1")
	w.cutTests(itsShare)
	script := filepath.Join(w.app.Cwd, "part.sh")
	write(t, script, strings.Replace(report, "%s", "[ $((n % $2)) != $(($1 % $2)) ]", 1), 0o600)
	w.want(model.ExitOK, "run", "test")
	contains(t, w.out.String(), "\ntest: 2 of 2 parts, 3 tests executed, 0 failed, 3 skipped\n")
	w.want(model.ExitOK, "results", "1", "2", "--check")

	write(t, script, strings.Replace(report, "%s", "[ $n = 1 ] && [ $1 = 1 ]", 1), 0o600)
	const why = "test.1of2 and test.2of2 ran the same tests, so others may have run in no part: suite.run must pass on $STORMO_SHARD"
	w.want(model.ExitConfig, "run", "test")
	contains(t, w.errs.String(), why, "\nnext: fix suite.run, then: stormo run test\n")
	w.want(model.ExitJobFailed, "results", "3", "4", "--check")
	contains(t, w.out.String(), "not valid for this folder: "+why)
}
