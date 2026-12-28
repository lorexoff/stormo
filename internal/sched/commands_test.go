package sched

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

func says(commands map[string]bool) func(*model.Node) {
	return func(n *model.Node) { n.Info.Commands = commands }
}

func needing(tools ...string) model.Job {
	needs := config.Needs{Tools: map[string]string{}}
	for _, tool := range tools {
		needs.Tools[tool] = "*"
	}
	return job(needs)
}

func TestCommands(t *testing.T) {
	yes, no, unasked := says(map[string]bool{"psql": true}), says(map[string]bool{"psql": false}), says(map[string]bool{})
	j := needing("psql", "node")
	check(t, choose(j, node("n1", no), node("n2", yes)), assign("n2"))
	check(t, choose(j, node("n1", no), node("n2", no)),
		reject("", "n1: psql is not in the PATH of its agent; n2: psql is not in the PATH of its agent"))
	// No node gets the job before it says yes, however free it is.
	check(t, choose(j, node("n1", unasked)), wait(model.WaitResources, "n1: psql not looked for yet"))
	check(t, choose(j, node("n1", no), node("n2", unasked)),
		wait(model.WaitResources, "n1: psql is not in the PATH of its agent; n2: psql not looked for yet"))
	// An older agent does not send the field.
	check(t, choose(j, node("n1")), reject("", "n1: cannot tell whether it has psql: update its agent to 0.3"))
	check(t, choose(j, node("n1"), node("n2", yes)), assign("n2"))
	// The last answer of a node that is offline counts; one that was not asked may have it.
	check(t, choose(j, node("n1", no, offline)), reject("", "n1: psql is not in the PATH of its agent"))
	check(t, choose(j, node("n1", unasked, offline)), wait(model.WaitOffline, "n1: offline for less than a minute"))
	j.Wait, j.WaitSince = model.WaitOffline, now.Add(-2*time.Minute)
	check(t, choose(j, node("n1", unasked, offline)), reject(model.WaitOffline, "n1: offline for less than a minute"))
	// A tool is never a command: one that is broken on a node stays missing there.
	check(t, choose(needing("ruby"), node("n1", says(map[string]bool{"ruby": true}))), reject("", "n1: ruby missing"))
}

// What no node can answer is refused once, not for each node.
func TestCommandsThatNoNodeCanAnswer(t *testing.T) {
	ready := node("n1", says(map[string]bool{"psql": true, "../x": true, "-x": true}))
	for name, want := range map[string]string{
		"../x": `needs.tools: "../x" is not the name of a command: write it without its folder and options, such as psql`,
		"-x":   `needs.tools: "-x" is not the name of a command: write it without its folder and options, such as psql`,
	} {
		check(t, choose(needing(name), ready, node("n2")), reject("", want))
	}
	for _, version := range []string{"16", ">=16"} {
		check(t, choose(job(config.Needs{Tools: map[string]string{"psql": version}}), ready, node("n2")),
			reject("", `Stormo knows no version of psql: write "*"`))
	}
	// A later agent may find the version of more tools than this program knows.
	later := node("n1", func(n *model.Node) { n.Info.Tools["zig"] = "0.13.0" })
	check(t, choose(job(config.Needs{Tools: map[string]string{"zig": ">=0.13"}}), later), assign("n1"))

	var many []string
	all := map[string]bool{}
	for i := range config.MaxCommands + 1 {
		many = append(many, fmt.Sprintf("c%d", i))
		all[many[i]] = true
	}
	check(t, choose(needing(append(many[1:], "node")...), node("n1", says(all))), assign("n1"))
	check(t, choose(needing(many...), node("n1", says(all))), reject("", "needs.tools asks for 65 commands, and 64 is the most"))
}

func TestUnanswered(t *testing.T) {
	j := needing("psql", "initdb", "node", "ruby", "../x", "-x")
	j.Submitter = "ana.agent"
	for name, c := range map[string]struct {
		change func(*model.Node)
		want   string
	}{
		"asked nothing":  {says(map[string]bool{}), "initdb psql"},
		"said one":       {says(map[string]bool{"initdb": false}), "psql"},
		"older agent":    {func(*model.Node) {}, ""},
		"for the person": {func(n *model.Node) { n.Info.Commands, n.Info.Limits.Only = map[string]bool{}, []string{"ana"} }, "initdb psql"},
		"for others":     {func(n *model.Node) { n.Info.Commands, n.Info.Limits.Only = map[string]bool{}, []string{"bob"} }, ""},
	} {
		n := node("n1", c.change)
		if got := strings.Join(Unanswered(j, n.ID, n.Info), " "); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	j.ForcedNode = "n2"
	if got := Unanswered(j, "n1", node("n1", says(map[string]bool{})).Info); !slices.Equal(got, nil) {
		t.Errorf("a node that the job is not for: %q", got)
	}
}
