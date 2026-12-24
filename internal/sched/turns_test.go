package sched

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

// queue makes jobs, the oldest first, of "submitter:folder".
func queue(from ...string) []model.Job {
	jobs := make([]model.Job, len(from))
	for i, f := range from {
		jobs[i].Submitter, jobs[i].Source, _ = strings.Cut(f, ":")
	}
	return jobs
}

func TestTurns(t *testing.T) {
	only := func(names ...string) model.Node {
		return model.Node{Info: model.NodeInfo{Limits: model.NodeLimits{Only: names}}}
	}
	for _, c := range []struct {
		name  string
		done  []string // served before on a common node, ! on one of ana, + on one of ana and bob
		queue []string // * is one that few computers can run
		want  []int
	}{
		{"nobody was served: the oldest", nil, []string{"ana:a", "bob:b", "ana:a"}, []int{0, 2, 1}},
		{"one person with one folder: the oldest", []string{"ana:a"}, []string{"ana:a", "ana:a", "ana:a"}, []int{0, 1, 2}},
		{"the person served least recently", []string{"bob:b", "ana:a"}, []string{"ana:a", "ana:a", "bob:b"}, []int{2, 0, 1}},
		{"a person has one turn for all accesses", []string{"bob:b", "ana.agent:a"}, []string{"ana:c", "bob:b"}, []int{1, 0}},
		{"then the folder served least recently", []string{"ana:b", "ana:a"}, []string{"ana:a", "ana:b", "ana:a", "ana:b"}, []int{1, 3, 0, 2}},
		{"the folder of one is not that of another", []string{"ana:b", "ana:a", "bob:b"}, []string{"ana:a", "ana:b"}, []int{1, 0}},
		{"never seen enters behind", []string{"ana:a", "bob:b"}, []string{"ana:new", "carl:c", "bob:b", "ana:a"}, []int{3, 0, 2, 1}},
		{"one's own computer costs no turn", []string{"ana:a", "bob:b", "!ana:a"}, []string{"bob:b", "ana:a"}, []int{1, 0}},
		{"not even the first one", []string{"!ana:a"}, []string{"ana:a", "bob:b"}, []int{0, 1}},
		{"but it moves the folders", []string{"ana:a", "ana:b", "!ana:a"}, []string{"ana:a", "ana:b"}, []int{1, 0}},
		{"one shared with somebody costs it", []string{"ana:a", "bob:b", "+ana:a"}, []string{"ana:a", "bob:b"}, []int{1, 0}},
		{"what few can run, before the folder", []string{"ana:b", "ana:a"}, []string{"ana:b", "ana:a", "*ana:a", "*ana:b"}, []int{3, 2, 0, 1}},
		{"but never before others", []string{"bob:b", "ana:a"}, []string{"*ana:a", "bob:b"}, []int{1, 0}},
	} {
		var turns Turns
		for _, d := range c.done {
			node := only()
			if own, ok := strings.CutPrefix(d, "!"); ok {
				d, node = own, only("ana.mac", "ana")
			} else if shared, ok := strings.CutPrefix(d, "+"); ok {
				d, node = shared, only("ana", "bob.pc")
			}
			turns.Served(queue(d)[0], node)
		}
		left, narrow := make([]int, len(c.queue)), make([]bool, len(c.queue))
		for i := range left {
			left[i] = i
			c.queue[i], narrow[i] = strings.CutPrefix(c.queue[i], "*")
		}
		if turns.Order(queue(c.queue...), narrow, left); !slices.Equal(left, c.want) {
			t.Errorf("%s: %v, want %v", c.name, left, c.want)
		}
	}
}

// Who enters behind stays there: those served meanwhile are behind them.
func TestTurnOfWhoIsNewComes(t *testing.T) {
	var turns Turns
	jobs := queue("ana:a", "ana:a", "ana:new", "carl:c")
	turns.Served(jobs[0], model.Node{})
	left := []int{1, 2, 3}
	turns.Order(jobs, make([]bool, 4), left)
	turns.Served(jobs[1], model.Node{})
	if turns.Order(jobs, make([]bool, 4), left); !slices.Equal(left, []int{3, 2, 1}) {
		t.Errorf("got %v", left)
	}
}

func TestNarrow(t *testing.T) {
	linux := func(n *model.Node) { n.Info.OS = []string{"linux"} }
	anas := limits(model.NodeLimits{Only: []string{"ana"}})
	j := job(config.Needs{OS: []string{"macos"}})
	j.Submitter = "ana"
	for _, c := range []struct {
		nodes []model.Node
		want  bool
	}{
		{[]model.Node{node("n1"), node("n2", linux)}, true},
		{[]model.Node{node("n1", offline), node("n2", heavy)}, false},
		{[]model.Node{node("n1"), node("n2", func(n *model.Node) { n.Drained = true })}, false},
		{[]model.Node{node("n1"), node("n2", anas), node("n3", anas)}, true},
		{[]model.Node{node("n2", anas)}, true},
		{[]model.Node{node("n1"), {ID: "never-seen"}}, false},
	} {
		if got := Narrow(j, c.nodes); got != c.want {
			t.Errorf("%+v: %v", c.nodes, got)
		}
	}
	// To ask for a node changes nothing: it is no way to go first, and with a single
	// common node no reason to go last.
	j.ForcedNode = "n1"
	if Narrow(j, []model.Node{node("n1"), node("n2")}) || !Narrow(j, []model.Node{node("n1")}) {
		t.Error("--node changes the place in the queue")
	}
}

func TestTurnsDoNotGrowForEver(t *testing.T) {
	var turns Turns
	for i := range 3 * maxTurns {
		turns.Served(queue(fmt.Sprintf("p%d:a", i))[0], model.Node{})
	}
	if len(turns.people) > maxTurns || len(turns.folders) > maxTurns {
		t.Errorf("%d people, %d folders", len(turns.people), len(turns.folders))
	}
}
