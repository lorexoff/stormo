package sched

import (
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

func runs(node, job string, n int, secs float64) []Run {
	return slices.Repeat([]Run{{Node: node, Job: job, Took: time.Duration(secs * float64(time.Second))}}, n)
}

func TestSpeeds(t *testing.T) {
	a := runs("a", "web/test", 5, 10)
	for _, c := range []struct {
		name string
		runs []Run
		want map[string]Speed
	}{
		{"twice as long", slices.Concat(a, runs("b", "web/test", 5, 20)),
			map[string]Speed{"a": {Times: 1, Runs: 5}, "b": {Times: 2, Than: "a", Runs: 5}}},
		{"a job of one computer counts for nobody", slices.Concat(a, runs("b", "web/test", 5, 20), runs("a", "web/lint", 7, 500)),
			map[string]Speed{"a": {Times: 1, Runs: 5}, "b": {Times: 2, Than: "a", Runs: 5}}},
		{"four runs are not enough, and one trusted computer compares nothing", slices.Concat(a, runs("b", "web/test", 4, 20)),
			map[string]Speed{"a": {Runs: 5}, "b": {Runs: 4}}},
		{"only trusted computers choose the fastest", slices.Concat(a, runs("b", "web/test", 5, 20), runs("c", "web/test", 1, 1)),
			map[string]Speed{"a": {Times: 1, Runs: 5}, "b": {Times: 2, Than: "a", Runs: 5}, "c": {Runs: 1}}},
		{"one slow run among five", slices.Concat(runs("a", "web/test", 5, 10), runs("b", "web/test", 5, 20), runs("b", "web/test", 1, 500)),
			map[string]Speed{"a": {Times: 1, Runs: 5}, "b": {Times: 2, Than: "a", Runs: 6}}},
		{"two ratios of equal weight", slices.Concat(a, runs("b", "web/test", 5, 15), runs("a", "web/e2e", 5, 100), runs("b", "web/e2e", 5, 250)),
			// Logarithms: the two in the middle give the geometric mean of 1.5 and 2.5.
			map[string]Speed{"a": {Times: 1, Runs: 10}, "b": {Times: 1.9, Than: "a", Runs: 10}}},
		// c ran no job of a: nothing to say about it, although b ran jobs of both.
		{"one vote for each computer on a job", slices.Concat(runs("a", "web/test", 9, 10), runs("b", "web/test", 5, 20),
			runs("b", "web/e2e", 5, 40), runs("c", "web/e2e", 5, 40)),
			map[string]Speed{"a": {Times: 1, Runs: 9}, "b": {Times: 2, Than: "a", Runs: 5}}},
		// Who ran a job most does not decide its usual time, and so not who is the fastest.
		{"one vote decides the fastest", slices.Concat(runs("a", "web/test", 20, 10), runs("c", "web/test", 5, 20),
			runs("b", "web/e2e", 5, 25), runs("c", "web/e2e", 5, 40)),
			map[string]Speed{"a": {Times: 1, Runs: 20}, "c": {Times: 2, Than: "a", Runs: 5}}},
		{"no job in common with the fastest", slices.Concat(a, runs("b", "web/test", 5, 10),
			runs("c", "api/test", 5, 10), runs("d", "api/test", 5, 40)),
			map[string]Speed{"c": {Times: 1, Runs: 5}, "d": {Times: 4, Than: "c", Runs: 5}}},
		{"two groups with no job in common", slices.Concat(a, runs("b", "web/test", 5, 20),
			runs("c", "api/test", 5, 300), runs("d", "api/test", 5, 300)),
			map[string]Speed{"a": {Times: 1, Runs: 5}, "b": {Times: 2, Than: "a", Runs: 5}}},
		{"compared with the fastest on the jobs of both", slices.Concat(a, runs("b", "web/test", 5, 20),
			runs("b", "web/e2e", 5, 40), runs("c", "web/e2e", 5, 40)),
			map[string]Speed{"a": {Times: 1, Runs: 5}, "b": {Times: 2, Than: "a", Runs: 5}}},
		{"no other has a number, so none is the fastest", slices.Concat(a, runs("b", "web/test", 4, 20),
			runs("b", "web/e2e", 5, 40), runs("c", "web/e2e", 5, 40)),
			map[string]Speed{"a": {Runs: 5}, "b": {Runs: 4}}},
		{"one computer", a, map[string]Speed{}},
		{"nothing", nil, map[string]Speed{}},
	} {
		for range 20 {
			in := slices.Clone(c.runs)
			rand.Shuffle(len(in), func(i, j int) { in[i], in[j] = in[j], in[i] })
			if got := Speeds(in); !maps.Equal(got, c.want) {
				t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
				break
			}
		}
	}
}
