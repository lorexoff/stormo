package cli

import (
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/store"
)

// endedFor is a job that ended without success for cause, after n started attempts.
func endedFor(cause model.Cause, stage string, n int) api.JobView {
	v := api.JobView{Job: model.Job{ID: "12", Name: "test", State: model.FailedState(cause), Outcome: model.Outcome{Cause: cause, Stage: stage}}}
	for i := range n {
		v.Attempts = append(v.Attempts, model.Attempt{Number: i + 1})
	}
	v.Attempts = append(v.Attempts, model.Attempt{}) // one that never started does not count
	return v
}

// The words of next: for every state and cause.
func TestNextWords(t *testing.T) {
	const (
		nodes   = "ask the person to look at the nodes with stormo status"
		docker  = "fix the services file, or Docker on the node, as the reason says"
		hangs   = "find what hangs, or raise timeout in stormo.yaml "
		install = "ask for the program in needs.tools, or have it installed on the node"
	)
	covered := map[model.Cause]bool{"other": true} // no job has it
	for _, c := range []struct {
		cause      model.Cause
		stage      string
		n          int
		kind, text string
	}{
		{model.CauseCommand, "run", 1, "fix", "fix the code"},
		{model.CauseSetup, "setup", 2, "fix", "fix the setup"},
		{model.CauseArtifacts, "artifacts", 1, "fix", "fix artifacts in stormo.yaml, or what writes them"},
		{model.CauseConfig, "setup", 1, "ask", "ask the person to add the secret"},
		{model.CauseConfig, "sync", 1, "fix", "fix what the reason says"},
		{model.CauseConfig, "run", 1, "fix", "fix what the reason says"},
		{model.CauseTimeout, "run", 1, "fix", hangs + "(now 1h, the default), or split the job"},
		{model.CauseTimeout, "setup", 2, "fix", hangs + "(now 1h, the default), or split the setup"},
		{model.CauseMemory, "run", 3, "fix", "make the job take less memory, such as fewer workers at once"},
		{model.CauseDisk, "run", 3, "ask", "ask the person to look at the disk of the node"},
		{model.CauseTool, "run", 3, "fix", install},
		{model.CauseTool, "verify", 1, "ask", "ask the person to update the node"},
		{model.CauseServices, "services", 2, "retry", "try again"},
		{model.CauseServices, "services", 3, "fix", docker},
		{model.CauseSync, "sync", 0, "ask", nodes},
		{model.CauseSync, "sync", 1, "retry", "try again"},
		{model.CauseNodeLost, "", 2, "retry", "try again"},
		{model.CauseNodeLost, "", 3, "ask", nodes},
		{model.CauseDeadline, "", 0, "ask", nodes},
		{model.CauseDeadline, "", 1, "retry", "try again"},
		{model.CauseAgentStopped, "", 3, "retry", "try again"},
		{"new_cause", "", 1, "fix", "fix the code"},
		{model.CauseCoordinator, "artifacts", 3, "ask", "ask an administrator to free the disk of the coordinator"},
		{model.CauseNone, "", 1, "fix", "fix the code"},
	} {
		covered[c.cause] = true
		want := api.Next{Kind: c.kind, Command: "stormo run test", Text: c.text}
		if got := *nextOf(endedFor(c.cause, c.stage, c.n)); got != want {
			t.Errorf("%s in %s, %d: %+v", c.cause, c.stage, c.n, got)
		}
	}
	for _, cause := range store.Causes {
		if !covered[cause] {
			t.Errorf("no row for the cause %s", cause)
		}
	}
	// A cause that a later coordinator knows, on a job that the machines failed.
	v := endedFor("new_cause", "", 1)
	v.Job.State = model.JobInfraFailed
	if got := nextOf(v); got.Kind != "retry" || got.Text != "try again" {
		t.Errorf("%+v", got)
	}
	// With a hint the code may not be what is wrong.
	v = endedFor(model.CauseCommand, "run", 1)
	v.Hint = hintHeap
	if got := nextOf(v).Text; got != "fix the code, or what the hint says" {
		t.Error(got)
	}
	// The other states.
	for state, text := range map[model.JobState]string{
		model.JobNoNode: "ask the person", model.JobCancelled: "ask the person", model.JobSucceeded: "none", model.JobRunning: "",
	} {
		if got := nextOf(api.JobView{Job: model.Job{ID: "12", State: state}}); got.Text != text {
			t.Errorf("%s: %+v", state, got)
		}
	}
	for d, want := range map[time.Duration]string{45 * time.Minute: "45m", 90 * time.Minute: "1h30m", 2 * time.Hour: "2h", 90 * time.Second: "1m30s"} {
		v := endedFor(model.CauseTimeout, "run", 1)
		v.Job.Spec = config.Job{Timeout: d}
		if got := nextOf(v).Text; !strings.Contains(got, "(now "+want+")") {
			t.Errorf("%s: %s", d, got)
		}
	}
}

// Several jobs: the most urgent kind, and its words only if they are the same.
func TestNextWordsOfSeveral(t *testing.T) {
	named := func(name string, v api.JobView) part {
		v.Job.Name = name
		return part{view: v}
	}
	memory, tool, lost := endedFor(model.CauseMemory, "run", 1), endedFor(model.CauseTool, "run", 1), endedFor(model.CauseNodeLost, "", 1)
	for _, c := range []struct {
		a, b api.JobView
		line string
	}{
		{memory, memory, "next: make the job take less memory, such as fewer workers at once, then: stormo run a b"},
		{memory, tool, "next: fix what each job says, then: stormo run a b"},
		{lost, memory, "next: make the job take less memory, such as fewer workers at once, then: stormo run a b"},
		{lost, lost, "next: try again: stormo run a b"},
	} {
		if got := nextLine(nextOfAll([]part{named("a", c.a), named("b", c.b)})); got != c.line {
			t.Errorf("%q, want %q", got, c.line)
		}
	}
}
