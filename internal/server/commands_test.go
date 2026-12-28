package server

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

func (e *env) needing(names ...string) api.SubmitRequest {
	r := e.request("test")
	r.Spec.Needs.Tools = map[string]string{}
	for _, name := range names {
		r.Spec.Needs.Tools[name] = "*"
	}
	return r
}

// has beats as a node that says these of its commands.
func (e *env) has(node string, commands map[string]bool, only ...string) []string {
	e.t.Helper()
	return e.beatWith(node, func(i *model.NodeInfo) { i.Commands, i.Limits.Only = commands, only }).Look
}

func TestCommandsAreAskedThenRefusedAtOnce(t *testing.T) {
	e := newEnv(t, "n1", "n2")
	none := map[string]bool{}
	if look := e.has("n1", none); look != nil {
		t.Fatalf("asked for %q without a job", look)
	}
	e.has("n2", none)
	id := e.submit(e.needing("psql", "initdb"))
	// No node gets it before saying yes, although both ask for work.
	for _, n := range []string{"n1", "n2"} {
		if a := e.tryPoll(n); a != nil {
			t.Fatalf("%s got the job before its answer", n)
		}
	}
	if j := e.job(id).Job; j.State != model.JobQueued || j.WaitReason != "n1: initdb not looked for yet; n2: initdb not looked for yet" {
		t.Fatalf("got %s, %q", j.State, j.WaitReason)
	}
	for _, n := range []string{"n1", "n2"} {
		if look := e.has(n, none); !slices.Equal(look, []string{"initdb", "psql"}) {
			t.Fatalf("%s is asked for %q", n, look)
		}
	}
	// The heartbeat that answers is not asked again.
	if look := e.has("n1", map[string]bool{"psql": false, "initdb": true}); look != nil {
		t.Fatalf("asked again for %q", look)
	}
	if a := e.tryPoll("n1"); a != nil {
		t.Fatal("n1 got the job without psql")
	}
	e.has("n2", map[string]bool{"psql": true, "initdb": true})
	if a := e.tryPoll("n2"); a == nil || a.Job.ID != id {
		t.Fatalf("n2 got %+v", a)
	}
	e.must(e.c.Cancel(t.Context(), id))

	// Known now: a job that no node can run is refused when it is sent.
	e.has("n2", map[string]bool{"psql": false, "initdb": true})
	e.refused(e.needing("psql"), model.ExitNoNode, "n1: psql is not in the PATH of its agent; n2: psql is not in the PATH of its agent")
	e.has("n1", map[string]bool{"psql": true}) // installed since
	e.submit(e.needing("psql"))
	if a := e.tryPoll("n1"); a == nil {
		t.Fatal("an installed command does not count")
	}
}

// Every node says no while the job waits: it is over then, not in half an hour.
func TestWaitingJobIsRefusedOnceAllSayNo(t *testing.T) {
	e := newEnv(t, "n1")
	e.has("n1", map[string]bool{})
	id := e.submit(e.needing("psql"))
	e.must(e.c.Tick(t.Context()))
	e.has("n1", map[string]bool{"psql": false})
	e.must(e.c.Tick(t.Context()))
	if j := e.job(id).Job; j.State != model.JobNoNode || j.Outcome.Reason != "n1: psql is not in the PATH of its agent" {
		t.Fatalf("got %s, %q", j.State, j.Outcome.Reason)
	}
}

// A 0.2.0 agent sends no commands, takes no notice of what it is asked and must not
// get a job that it may be unable to run.
func TestOlderAgentGetsNoJobWithCommands(t *testing.T) {
	e := newEnv(t, "old", "new")
	e.has("new", map[string]bool{})
	id := e.submit(e.needing("psql"))
	if a := e.tryPoll("old"); a != nil {
		t.Fatal("the older agent got the job")
	}
	if look := e.has("old", nil); look != nil {
		t.Errorf("asked for %q", look)
	}
	e.has("new", map[string]bool{"psql": false})
	e.must(e.c.Tick(t.Context()))
	if j := e.job(id).Job; j.State != model.JobNoNode ||
		j.Outcome.Reason != "new: psql is not in the PATH of its agent; old: cannot tell whether it has psql: update its agent to 0.3" {
		t.Fatalf("got %s, %q", j.State, j.Outcome.Reason)
	}
	e.submit(e.request("test")) // the other jobs run there as before
	if a := e.tryPoll("old"); a == nil {
		t.Error("the older agent gets no job at all")
	}
}

// Nobody learns what is on a computer that takes only the jobs of others, also when
// the list changed since the last pass.
func TestNodeForOthersIsNotAsked(t *testing.T) {
	e := newEnv(t, "n1", "n2")
	e.has("n1", map[string]bool{}, "bob")
	e.has("n2", map[string]bool{})
	e.submit(e.needing("psql")) // of the access "api"
	e.must(e.c.Tick(t.Context()))
	if look := e.has("n1", map[string]bool{}, "bob"); look != nil {
		t.Errorf("asked for %q", look)
	}
	if look := e.has("n2", map[string]bool{}, "bob"); look != nil {
		t.Errorf("asked for %q after the list changed", look)
	}
	if look := e.has("n1", map[string]bool{}, "api"); !slices.Equal(look, []string{"psql"}) {
		t.Errorf("a node for this access is asked for %q", look)
	}
}

func TestQuestionsAreBounded(t *testing.T) {
	e := newEnv(t, "n1")
	e.has("n1", map[string]bool{})
	for i := range 3 {
		var names []string
		for k := range 30 {
			names = append(names, fmt.Sprintf("c%d-%02d", i, k))
		}
		r := e.needing(names...)
		r.Name = fmt.Sprintf("test%d", i)
		e.submit(r)
	}
	e.must(e.c.Tick(t.Context()))
	look := e.has("n1", map[string]bool{})
	if len(look) != config.MaxCommands || look[0] != "c0-00" || look[63] != "c2-03" {
		t.Errorf("asked for %d: %q", len(look), look)
	}
}

func TestStatusLeavesOutCommands(t *testing.T) {
	e := newEnv(t, "n1")
	e.has("n1", map[string]bool{"psql": true})
	st, err := e.c.Status(t.Context())
	e.must(err)
	b, err := json.Marshal(st)
	e.must(err)
	if strings.Contains(string(b), "psql") || strings.Contains(string(b), "commands") {
		t.Errorf("status tells %s", b)
	}
}

// A node that never answers holds a job no longer than any other reason to wait.
func TestJobDoesNotWaitForAnAnswerForever(t *testing.T) {
	e := newEnv(t, "n1")
	e.has("n1", map[string]bool{})
	id := e.submit(e.needing("psql"))
	for range int(model.ResourceWait/(30*time.Second)) + 2 {
		e.clk.add(30 * time.Second)
		e.has("n1", map[string]bool{})
		e.must(e.c.Tick(t.Context()))
	}
	if j := e.job(id).Job; j.State != model.JobNoNode {
		t.Fatalf("got %s", j.State)
	}
}

// sendAs sends a job of a person that asks for n commands of its own.
func (e *env) sendAs(person, job string, n int) []string {
	e.t.Helper()
	var names []string
	for k := range n {
		names = append(names, fmt.Sprintf("%s-%s-%02d", person, job, k))
	}
	r := e.needing(names...)
	r.Name = job
	_, err := e.c.Submit(e.t.Context(), person, r)
	e.must(err)
	e.clk.add(time.Second)
	return names
}

// One person cannot keep the jobs of another from being asked about.
func TestQuestionsAreInTurnsByPerson(t *testing.T) {
	e := newEnv(t, "n1")
	e.has("n1", map[string]bool{})
	for i := range 5 {
		e.sendAs("mallory", fmt.Sprintf("j%d", i), 64)
	}
	e.sendAs("ana", "first", 1)
	e.sendAs("ana.agent", "second", 1) // the same person
	e.must(e.c.Tick(t.Context()))
	known := map[string]bool{}
	for _, name := range e.has("n1", known) {
		known[name] = false
	}
	// What is left of the oldest of each, then the second of each.
	look := e.has("n1", known)
	if len(look) == 0 || look[0] != "ana-first-00" && look[0] != "mallory-j0-00" {
		t.Fatalf("asked for %q", look)
	}
	for _, name := range look {
		known[name] = false
	}
	if _, ok := known["ana-first-00"]; !ok {
		t.Errorf("the first job of ana is not asked about: %q", look)
	}
}

// With more names than a node keeps, the first job of each person is still asked
// about, and again after the node has forgotten its answer.
func TestEveryPersonIsAskedAbout(t *testing.T) {
	e := newEnv(t, "n1")
	e.has("n1", map[string]bool{})
	first := map[string][]string{}
	people := []string{"ana", "bob", "carl", "dora", "eve"}
	for _, p := range people {
		first[p] = e.sendAs(p, "test", 64)
	}
	e.must(e.c.Tick(t.Context()))
	known, answered := map[string]bool{}, map[string]int{}
	for range 40 {
		look := e.has("n1", known)
		// What agent.looks does: above 200 it keeps only what was just asked.
		if len(known)+len(look) > 200 {
			known = map[string]bool{}
		}
		for _, name := range look {
			known[name] = false
		}
		for p, names := range first {
			if _, ok := known[names[0]]; ok && len(look) > 0 && look[0] == names[0] {
				answered[p]++
			}
		}
	}
	for _, p := range people {
		if answered[p] < 2 {
			t.Errorf("the job of %s was asked about %d times: %v", p, answered[p], answered)
		}
	}
}
