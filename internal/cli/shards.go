package cli

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// partOf tells which part of which job of stormo.yaml j is, if it is one.
func partOf(j model.Job) (base string, n, of int, ok bool) {
	return config.PartOf(j.Name, j.Spec.Env)
}

// wholeName is the job of stormo.yaml that j is, or is a part of: the one that run
// takes.
func wholeName(j model.Job) string {
	if base, _, _, ok := partOf(j); ok {
		return base
	}
	return j.Name
}

// worksOf are the jobs that w stands for: its parts, or itself.
func worksOf(w work) []*work {
	names, jobs := config.Parts(w.name, w.job)
	if names == nil {
		return []*work{&w}
	}
	works := make([]*work, len(names))
	for i := range names {
		one := w
		one.name, one.job, one.shard = names[i], jobs[i], true
		works[i] = &one
	}
	return works
}

// sharded are the jobs, among several, that are parts of one job of stormo.yaml.
type sharded struct {
	base  string
	parts []part
}

func shardedAmong(parts []part) (all []sharded) {
	for _, p := range parts {
		base, _, _, ok := partOf(p.view.Job)
		if !ok {
			continue
		}
		i := slices.IndexFunc(all, func(s sharded) bool { return s.base == base })
		if i < 0 {
			i, all = len(all), append(all, sharded{base: base})
		}
		all[i].parts = append(all[i].parts, p)
	}
	return all
}

// name is that of the job, for a line that a person reads.
func (s sharded) name() string { return model.OneLine(s.base, 100) }

// again runs the whole job, all its parts.
func (s sharded) again(kind, text string) *api.Next {
	return &api.Next{Kind: kind, Command: shellLine("stormo", "run", s.base), Text: text}
}

// complete says why the parts are not all those of the job, each exactly once and
// of the same configuration. That their code is the same is for sameCode to see.
func (s sharded) complete() error {
	first := s.parts[0]
	_, _, of, _ := partOf(first.view.Job)
	ids := make([]string, of+1) // by the number of the part
	for _, p := range s.parts {
		_, n, its, _ := partOf(p.view.Job)
		switch {
		case its != of:
			return fmt.Errorf("job %s is a part of %s in %d parts and job %s in %d: there is no result of %s", first.id, s.name(), of, p.id, its, s.name())
		case !sameWhole(first.view.Job, p.view.Job):
			return fmt.Errorf("jobs %s and %s are parts of %s with another configuration: there is no result of %s", first.id, p.id, s.name(), s.name())
		case ids[n] != "":
			return fmt.Errorf("jobs %s and %s are both part %d of %s: there is no result of %s", ids[n], p.id, n, s.name(), s.name())
		}
		ids[n] = p.id
	}
	var missing []string
	for n := 1; n <= of; n++ {
		if ids[n] == "" {
			missing = append(missing, strconv.Itoa(n))
		}
	}
	switch len(missing) {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("%s has %d parts and part %s is not among these jobs: there is no result of %s", s.name(), of, missing[0], s.name())
	}
	return fmt.Errorf("%s has %d parts and parts %s are not among these jobs: there is no result of %s", s.name(), of, strings.Join(missing, ", "), s.name())
}

// sameWhole tells whether two parts are of the same job, but for their number.
func sameWhole(a, b model.Job) bool {
	x, y := a.Spec, b.Spec
	x.Env, y.Env = maps.Clone(x.Env), maps.Clone(y.Env)
	delete(x.Env, config.ShardVar)
	delete(y.Env, config.ShardVar)
	return a.Project == b.Project && a.Setup == b.Setup && sameSpec(x, y)
}

// allComplete refuses jobs among which are parts that do not make their job. It
// takes only jobs that are all known.
func (a *App) allComplete(parts []part) int {
	for _, s := range shardedAmong(parts) {
		if err := s.complete(); err != nil {
			return a.failNext(model.ExitConfig, err, s.again(api.NextRun, "run the whole job"))
		}
	}
	return model.ExitOK
}

func (s sharded) succeeded() (n int) {
	for _, p := range s.parts {
		if p.exitCode() == model.ExitOK {
			n++
		}
	}
	return n
}

// unproved says why parts that have all succeeded do not show that the job has: one
// shows no test, or two may have run the same ones, and then others can have run
// nowhere. It is empty if they show it, and as long as one has not succeeded.
func (s sharded) unproved() (why string, next *api.Next) {
	if s.succeeded() < len(s.parts) {
		return "", nil
	}
	const old = "a node or the coordinator runs an older stormo: update it"
	name := func(p part) string { return model.OneLine(p.view.Job.Name, 100) }
	same := func(names ...string) (string, *api.Next) {
		return fmt.Sprintf("%s ran the same tests, so others may have run in no part: suite.run must pass on $%s", strings.Join(names, " and "), config.ShardVar),
			s.again(api.NextFix, "fix suite.run")
	}
	for i, p := range s.parts {
		t := p.view.Job.Outcome.Tests
		if t == nil || t.Executed <= 0 || t.Failed > 0 || t.Incomplete || len(t.Problems) > 0 {
			return fmt.Sprintf("%s does not show that its tests ran, so there is no result of %s: %s", name(p), s.name(), old), s.again(api.NextAsk, "")
		}
		// The parts whose reports have the same tests as this one. They can still have
		// run others, if the suite skips those of the other parts: then all that they
		// ran fits in the reports of one. A test that only one node skips makes the
		// sets differ, with the same tests in both.
		alike, ran, room := []string{name(p)}, t.Executed, t.Executed+t.Skipped
		for _, q := range s.parts[:i] {
			u := q.view.Job.Outcome.Tests
			both := tellsTests(t) && tellsTests(u)
			if both && t.All == u.All {
				alike, ran, room = append(alike, name(q)), ran+u.Executed, min(room, u.Executed+u.Skipped)
			}
			switch {
			case t.Set != "" && t.Set == u.Set:
				return same(name(q), name(p))
			// Not the executed ones alone, for the same reason.
			case !both && t.Executed+t.Skipped == u.Executed+u.Skipped && why == "":
				why = fmt.Sprintf("cannot tell whether %s and %s ran the same tests, and others in no part: %s", name(q), name(p), old)
				next = s.again(api.NextAsk, "")
			}
		}
		if ran > room {
			slices.Sort(alike)
			return same(alike...)
		}
	}
	return why, next
}

// tellsTests tells whether a node said which tests it ran and which it had: one
// before 0.3 does not. With none skipped they are the same.
func tellsTests(t *model.Tests) bool {
	return t.Set != "" && t.All != "" && (t.Skipped > 0 || t.All == t.Set)
}

// unprovedAmong is unproved for the first of the jobs that has something to say.
func unprovedAmong(parts []part) (why string, next *api.Next) {
	for _, s := range shardedAmong(parts) {
		if why, next = s.unproved(); why != "" {
			return why, next
		}
	}
	return "", nil
}

// line says how the parts went together, once all are over.
func (s sharded) line() string {
	if slices.ContainsFunc(s.parts, func(p part) bool { return !p.over() }) {
		return ""
	}
	if why, _ := s.unproved(); why != "" {
		return s.name() + ": no result: " + why + "\n"
	}
	parts := fmt.Sprintf("%d of %d parts", s.succeeded(), len(s.parts))
	if s.succeeded() < len(s.parts) {
		parts += " succeeded"
	}
	var sum api.TestCount
	for _, p := range s.parts {
		sum.Add(p.view.Job.Outcome.Tests)
	}
	return fmt.Sprintf("%s: %s, %s executed, %d failed, %d skipped\n", s.name(), parts, model.Count(sum.Executed, "test"), sum.Failed, sum.Skipped)
}

// countOf sums the tests of several jobs. It is nil if there are none, or if a
// suite does not tell its own: the sum would look like that of all.
func countOf(parts []part) *api.TestCount {
	var sum *api.TestCount
	for _, p := range parts {
		t := p.view.Job.Outcome.Tests
		switch {
		case t == nil && p.view.Job.Spec.Suite != nil:
			return nil
		case t == nil:
			continue
		case sum == nil:
			sum = &api.TestCount{}
		}
		sum.Add(t)
	}
	return sum
}

// movedTests takes back what a comparison of a part calls new: a new file can move
// a test to another part, so that it is missing from the same part of the earlier
// run and failed there all the same.
func movedTests(v *api.JobView) {
	if _, _, _, ok := partOf(v.Job); !ok {
		return
	}
	if c := v.Comparison; c != nil {
		c.New, c.Unclear = 0, c.Unclear+c.New
	}
	if t := v.Job.Outcome.Tests; t != nil {
		for i := range t.Failures {
			if t.Failures[i].Status == model.StatusNew {
				t.Failures[i].Status = ""
			}
		}
	}
}

// partsHere refuses an option of run that a job in parts cannot have.
func (a *App) partsHere(w work, option string) int {
	return a.failNext(model.ExitConfig, fmt.Errorf("%s takes one job, and %s runs as %d", option, w.name, *w.job.Shards),
		&api.Next{Kind: api.NextFix, Command: shellLine("stormo", "run", w.name)})
}
