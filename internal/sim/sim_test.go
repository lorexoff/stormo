// Package sim runs the real coordinator with simulated nodes through random
// faults and checks that no job is lost, hangs, counts two results or changes
// after it has ended.
package sim

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

const (
	defaultRuns = 300
	raceRuns    = 8 // with -race, which makes a seed 20 times slower and finds nothing in calls made one by one
	stepsPerRun = 200
	parts       = 8
	shownSteps  = 40

	// A step takes milliseconds. One that takes this long never ends.
	stuckAfter = 30 * time.Second
)

// An event does something and returns true, or returns false if it cannot
// happen now.
type event struct {
	name   string
	weight int
	fault  bool // each run has its own mix of these
	do     func(*world) bool
}

var events = []event{
	{"submit", 7, false, (*world).submitNew},
	{"advance", 22, false, func(w *world) bool {
		d := time.Duration(1+w.rng.IntN(50)) * time.Second
		w.note("%v pass", d)
		w.pass(d)
		return true
	}},
	{"heartbeat", 6, false, onNode(anyNode, func(w *world, n *node) { w.beat(n, n.held(), w.fate(n)) })},
	{"poll", 24, false, func(w *world) bool {
		return (slices.ContainsFunc(w.jobs, waiting) || w.chance(0.1)) &&
			onNode((*node).free, func(w *world, n *node) { w.poll(n, w.fate(n)) })(w)
	}},
	{"confirm", 24, false, onNode(func(n *node) bool { return len(n.offers) > 0 }, func(w *world, n *node) {
		w.confirm(pick(w, n.offers), w.fate(n))
	})},
	{"finish with success", 8, false, onNode((*node).busy, func(w *world, n *node) {
		l := pick(w, n.ending())
		w.finish(n, l, w.success(l.job, "ok"))
	})},
	{"finish with failure", 8, false, onNode((*node).busy, func(w *world, n *node) {
		l := pick(w, n.ending())
		w.finish(n, l, w.failure(l.job))
	})},
	{"deliver again after no answer", 8, false, onNode(func(n *node) bool { return len(n.results) > 0 }, func(w *world, n *node) {
		w.deliver(pick(w, n.results), w.fate(n))
	})},
	{"submit twice", 2, true, func(w *world) bool {
		if len(w.jobs) == 0 {
			return false
		}
		j := pick(w, w.jobs)
		if j.ended && j.req.IdempotencyKey == "" || w.now.Sub(j.view.Job.Created) >= 23*time.Hour {
			return false
		}
		w.submit(j.who, j.req)
		return true
	}},
	{"duplicate result", 3, true, func(w *world) bool {
		return w.stray(func(l *lease) bool { return l.accepted }, w.deliver)
	}},
	{"late result", 4, true, func(w *world) bool {
		// Sent before the node was restarted, cut off or told to stop.
		return w.stray(func(l *lease) bool { return l.ran && !l.accepted && !slices.Contains(l.node.work, l) },
			func(l *lease, f fate) {
				if l.outcome == nil {
					o := w.failure(l.job)
					if w.chance(0.5) {
						o = w.success(l.job, "late")
					}
					l.outcome = &o
				}
				w.deliver(l, f)
			})
	}},
	{"late confirmation", 3, true, func(w *world) bool {
		return w.stray(func(l *lease) bool { return !l.node.silent }, w.confirm)
	}},
	{"late heartbeat", 2, true, onNode(func(n *node) bool { return len(n.sent) > 0 }, func(w *world, n *node) {
		w.beat(n, n.sent, answerLost)
	})},
	{"message about a lease of another node", 3, false, func(w *world) bool {
		var live, all []*lease
		for _, j := range w.jobs {
			for _, a := range j.view.Attempts {
				l := w.leases[a.Lease]
				if all = append(all, l); l.state != model.AttemptDone && l.state != model.AttemptSuperseded {
					live = append(live, l)
				}
			}
		}
		if len(live) > 0 && w.chance(0.8) {
			all = live
		}
		if len(all) == 0 {
			return false
		}
		l := pick(w, all)
		return onNode(func(n *node) bool { return n.registered && n != l.node }, func(w *world, n *node) { w.intrude(n, l) })(w)
	}},
	// Without the next two a suspect attempt hardly ever meets an assignment.
	{"poll while an attempt is suspect", 80, false, func(w *world) bool {
		for _, j := range w.jobs {
			if w.has(j, model.AttemptSuspect) && waiting(j) {
				for _, n := range w.nodes {
					if n.free() && w.canTake(n, j) {
						w.poll(n, arrives)
						return true
					}
				}
			}
		}
		return false
	}},
	{"partition", 3, true, onBusy(func(n *node) bool { return !n.cut }, func(w *world, n *node) {
		n.cut = true
		w.note("%s cut off", n.id)
	})},
	{"partition ends", 5, false, onNode(func(n *node) bool { return n.cut }, func(w *world, n *node) {
		n.cut = false
		w.note("%s back", n.id)
		if len(n.results) > 0 && w.chance(0.5) { // before its next heartbeat
			w.deliver(pick(w, n.results), w.fate(n))
		}
	})},
	{"suspect back while another is assigned", 120, false, func(w *world) bool {
		for _, j := range w.jobs {
			if !w.has(j, model.AttemptSuspect) || !w.has(j, model.AttemptAssigned) {
				continue
			}
			for _, a := range j.view.Attempts {
				l := w.leases[a.Lease]
				if a.State != model.AttemptSuspect || !l.ran || !slices.Contains(l.node.held(), l.id) {
					continue
				}
				l.node.cut = false
				w.note("%s back", l.node.id)
				if w.chance(0.5) {
					w.beat(l.node, l.node.held(), w.fate(l.node))
					return true
				}
				if l.outcome == nil {
					o := w.failure(l.job)
					if w.chance(0.3) {
						o = w.success(l.job, "ok")
					}
					l.outcome = &o
					l.node.work = without(l.node.work, l)
					l.node.results = append(l.node.results, l)
				}
				w.deliver(l, w.fate(l.node))
				return true
			}
		}
		return false
	}},
	{"agent restart", 4, true, onBusy(anyNode, (*world).restartAgent)},
	{"remove node", 1, true, onNode(isRegistered, (*world).remove)},
	{"register node", 2, false, onNode(func(n *node) bool { return !n.registered }, func(w *world, n *node) {
		w.enroll(n)
		w.restartAgent(n) // it takes the new token
	})},
	{"drain", 1, true, onNode(func(n *node) bool { return n.registered && !n.drained }, func(w *world, n *node) { w.drain(n, true) })},
	{"resume", 2, false, onNode(func(n *node) bool { return n.registered && n.drained }, func(w *world, n *node) { w.drain(n, false) })},
	{"resources change", 2, true, onNode(anyNode, func(w *world, n *node) {
		n.info.DiskFree = pick(w, []uint64{100 << 30, 1 << 30})
		_, docker := n.info.Tools["docker"]
		n.info.DockerRunning = docker && w.chance(0.5)
		w.note("%s has %d GiB free, docker %v", n.id, n.info.DiskFree>>30, n.info.DockerRunning)
	})},
	{"cancel", 2, true, func(w *world) bool {
		if len(w.jobs) == 0 {
			return false
		}
		w.cancel(pick(w, w.jobs))
		return true
	}},
	{"coordinator restart", 2, true, func(w *world) bool {
		down := time.Duration(w.rng.IntN(90)) * time.Second
		w.note("coordinator restarts, %v down", down)
		w.restart(down)
		return true
	}},
	{"coordinator sleep", 1, true, func(w *world) bool {
		d := time.Hour + time.Duration(w.rng.Int64N(int64(5*time.Hour)))
		w.note("coordinator sleeps %v", d)
		w.jump(d)
		return true
	}},
	{"clock back", 1, true, func(w *world) bool {
		w.note("clock back 1h")
		w.jump(-time.Hour)
		return true
	}},
}

func waiting(j *job) bool       { return j.view.Job.State == model.JobQueued }
func anyNode(*node) bool        { return true }
func isRegistered(n *node) bool { return n.registered }
func (n *node) busy() bool      { return len(n.ending()) > 0 }

// ending is the work of a node that ends some day.
func (n *node) ending() []*lease {
	return slices.DeleteFunc(slices.Clone(n.work), func(l *lease) bool { return l.stuck })
}
func (n *node) free() bool { return len(n.offers)+len(n.work) < slots }

// onNode does something on one of the nodes for which it makes sense.
func onNode(can func(*node) bool, do func(*world, *node)) func(*world) bool {
	return func(w *world) bool {
		var fit []*node
		for _, n := range w.nodes {
			if can(n) {
				fit = append(fit, n)
			}
		}
		if len(fit) == 0 {
			return false
		}
		do(w, pick(w, fit))
		return true
	}
}

// onBusy is onNode with a preference for nodes that have something to lose.
func onBusy(can func(*node) bool, do func(*world, *node)) func(*world) bool {
	busy := onNode(func(n *node) bool { return can(n) && len(n.held()) > 0 }, do)
	anyone := onNode(can, do)
	return func(w *world) bool { return w.chance(0.85) && busy(w) || anyone(w) }
}

// stray has an old message about a lease arrive now. Nobody waits for the
// answer any more.
func (w *world) stray(can func(*lease) bool, send func(*lease, fate)) bool {
	var fit []*lease
	for _, j := range w.jobs {
		for _, a := range j.view.Attempts {
			if l := w.leases[a.Lease]; can(l) {
				fit = append(fit, l)
			}
		}
	}
	if len(fit) == 0 {
		return false
	}
	send(pick(w, fit), answerLost)
	return true
}

func (w *world) submitNew() bool {
	name := fmt.Sprintf("job%d", w.step)
	r := api.SubmitRequest{Project: "example", Name: name, SnapshotID: w.snapshot, Source: pick(w, []string{strings.Repeat("a", 32), strings.Repeat("b", 32)}),
		Spec: config.Job{Run: "true", Weight: pick(w, []string{config.WeightHeavy, config.WeightHeavy, config.WeightLight}),
			Timeout: pick(w, []time.Duration{time.Minute, time.Minute, 5 * time.Minute, 30 * time.Minute, 0})}}
	if w.chance(0.7) {
		r.IdempotencyKey = fmt.Sprintf("%032x", w.step)
	}
	if w.chance(0.3) {
		r.Spec.Retry = config.RetryNever
	}
	if w.chance(0.15) {
		r.Spec.Needs.Services = []string{"db"}
	}
	if w.chance(0.3) {
		r.Spec.Needs.OS = []string{pick(w, []string{"macos", "macos", "linux"})}
	}
	if w.chance(0.1) {
		r.ForcedNode = pick(w, w.nodes).id
	}
	if w.chance(0.3) {
		r.Spec.Run, r.Spec.Suite = "", &config.Suite{Type: config.SuiteJUnit, Run: "true", Reports: []string{"r.xml"}}
	}
	w.submit(pick(w, []string{"ana", "ana.agent", "bob"}), r)
	return true
}

// failure makes up a failure of a job. Half the time it is the last one again,
// as when the project is at fault.
func (w *world) failure(j *job) model.Outcome {
	if n := len(j.causes); n > 0 && w.chance(0.5) {
		return model.Outcome{ExitCode: 1, Reason: "simulated", Cause: cmp.Or(j.causes[n-1], model.CauseCommand)}
	}
	return model.Outcome{ExitCode: 1, Reason: "simulated", Cause: pick(w, []model.Cause{model.CauseCommand, model.CauseArtifacts,
		model.CauseConfig, model.CauseSetup, model.CauseSetup, model.CauseTimeout, model.CauseTimeout, model.CauseMemory, model.CauseDisk,
		model.CauseSync, model.CauseServices, model.CauseTool, model.CauseAgentStopped, model.CauseCoordinator})}
}

// success makes up what a node says when its work went well. Some say it though
// their own numbers do not: failed tests, no tests, or an exit code.
func (w *world) success(j *job, summary string) model.Outcome {
	o := model.Outcome{Success: true, Summary: summary}
	lies := w.chance(0.3)
	switch {
	case j.req.Spec.Suite == nil:
		if lies && w.chance(0.3) {
			o.ExitCode = 1
		}
	case !lies:
		o.Tests = &model.Tests{Executed: 3, Skipped: 1}
	default:
		o.Tests = pick(w, []*model.Tests{nil, {}, {Executed: 9, Failed: 5}})
	}
	return o
}

// finish ends one piece of work and usually sends the result at once.
func (w *world) finish(n *node, l *lease, o model.Outcome) {
	n.work = without(n.work, l)
	n.results = append(n.results, l)
	if l.outcome == nil {
		l.outcome = &o
	}
	w.note("%s finished %s: %s", n.id, l.name, result(*l.outcome))
	if w.settling || w.chance(0.8) {
		w.deliver(l, w.fate(n))
	}
}

// restartAgent loses what the node was running, or reports it as stopped if
// there was time. Finished results are on its disk.
func (w *world) restartAgent(n *node) {
	orderly := w.chance(0.3)
	w.note("%s agent restarts, orderly %v", n.id, orderly)
	if orderly {
		for _, l := range n.work {
			l.outcome = &model.Outcome{ExitCode: -1, Cause: model.CauseAgentStopped, Reason: "the agent was stopped"}
			n.results = append(n.results, l)
		}
	}
	n.offers, n.work = nil, nil
}

// settle ends the faults and lets the nodes work until every job has ended.
// Some stay silent, drained or short of resources: jobs must end anyway.
func (w *world) settle() {
	w.settling, w.loss, w.diligent = true, 0, 1
	for _, n := range w.nodes {
		if w.chance(0.2) {
			w.restartAgent(n) // the last fault
		}
		n.cut = false
		n.silent = n.silent && w.chance(0.5)
		if w.chance(0.7) {
			n.info.DiskFree = 100 << 30
			_, n.info.DockerRunning = n.info.Tools["docker"]
		}
		if n.drained && w.chance(0.5) {
			w.drain(n, false)
		}
	}
	w.note("faults are over")
	unfinished := func(j *job) bool { return !j.ended }
	for end := w.awake + 24*time.Hour; slices.ContainsFunc(w.jobs, unfinished); {
		w.next()
		if w.awake >= end {
			i := slices.IndexFunc(w.jobs, unfinished)
			w.fail("job %s is still %s 24 h after the last fault", w.jobs[i].id, w.jobs[i].view.Job.State)
		}
		w.pass(heartbeatEvery)
		for _, n := range w.nodes {
			for _, l := range slices.Clone(n.results) {
				w.deliver(l, w.fate(n))
			}
			for _, l := range slices.Clone(n.work) {
				if !l.stuck && w.awake >= l.until {
					n.work = without(n.work, l)
					n.results = append(n.results, l)
					if l.outcome == nil {
						o := w.success(l.job, "ok")
						l.outcome = &o
					}
					w.deliver(l, w.fate(n))
				}
			}
			for _, l := range slices.Clone(n.offers) {
				w.confirm(l, w.fate(n))
			}
			for n.free() && slices.ContainsFunc(w.jobs, waiting) {
				l := w.poll(n, w.fate(n))
				if l == nil || n.silent {
					break
				}
				w.confirm(l, w.fate(n))
			}
		}
	}
	w.lookBack(true)
}

// play runs the whole simulation.
func (w *world) play(steps int) {
	w.first = []int{0}
	w.start()
	weights, total := make([]int, len(events)), 0
	for i, e := range events {
		weights[i] = 4 * e.weight
		if e.fault {
			weights[i] = e.weight * pick(w, []int{0, 1, 3, 8})
		}
		total += weights[i]
	}
	for range steps {
		w.next()
		w.pass(time.Duration(w.rng.IntN(100)) * time.Millisecond)
		for done := false; !done; {
			i, r := 0, w.rng.IntN(total)
			for ; r >= weights[i]; i++ {
				r -= weights[i]
			}
			if done = events[i].do(w); done {
				w.count("event: " + events[i].name)
			}
		}
		if w.chance(w.prompt) {
			w.dispatch()
		}
		w.lookBack(w.step%10 == 0)
	}
	w.settle()
}

// run plays one seed and returns what went wrong, if anything. After a hang the
// world is still in use by the call that hangs: only last may be called.
func run(seed uint64, dir string) (w *world, broken string, hung bool) {
	w = newWorld(seed, dir)
	done := make(chan string, 1)
	go func() { done <- w.try() }()
	for before := -1; ; {
		select {
		case broken := <-done:
			return w, broken, false
		case <-time.After(stuckAfter):
		}
		step, _ := w.last(1)
		if step == before {
			stacks := make([]byte, 1<<20)
			return w, fmt.Sprintf("no progress for %v\n%s", stuckAfter, stacks[:runtime.Stack(stacks, true)]), true
		}
		before = step
	}
}

// try plays the world and turns a violation or a panic into its description.
func (w *world) try() (broken string) {
	defer func() {
		if v := recover(); v != nil {
			if what, ok := v.(violation); ok {
				broken = string(what)
			} else {
				broken = fmt.Sprintf("panic: %v\n%s", v, debug.Stack())
				w.note("panic: %v", v) // Close may hang after it
			}
		}
		if w.core != nil {
			_ = w.core.Close()
		}
	}()
	w.play(stepsPerRun)
	return ""
}

// env reads a number that is at least least.
func env(t *testing.T, name string, usual, least uint64) uint64 {
	s := os.Getenv(name)
	if s == "" {
		return usual
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || n < least {
		t.Fatalf("%s must be a number from %d on, not %q", name, least, s)
	}
	return n
}

// report is what a part tells the test that started it. The part writes it
// before every seed, so that it is there even if the process dies.
type report struct {
	Playing uint64
	Played  int
	Total   map[string]int
	Broken  []string
}

func (r report) write(file string) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return os.WriteFile(file, b, 0o600)
}

func reproduce(seed uint64) string {
	return fmt.Sprintf("Reproduce: STORMO_SIM_SEED=%d go test -v -run TestSimulation ./internal/sim", seed)
}

// playPart plays every eighth seed from first+part on. It stops at a seed that
// hangs, because that one keeps its process busy.
func playPart(first, runs, part uint64, root, file string) error {
	r := report{Total: map[string]int{}}
	for seed := first + part; seed < first+runs; seed += parts {
		r.Playing = seed
		if err := r.write(file); err != nil {
			return err
		}
		dir := filepath.Join(root, strconv.FormatUint(seed, 10))
		w, broken, hung := run(seed, dir)
		if broken != "" {
			step, trace := w.last(shownSteps)
			r.Broken = append(r.Broken, fmt.Sprintf("seed %d, step %d: %s\nThe last %d steps:\n%s\n%s",
				seed, step, broken, shownSteps, trace, reproduce(seed)))
		}
		if hung {
			break
		}
		for what, n := range w.stats {
			r.Total[what] += n
		}
		r.Played++
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	return r.write(file)
}

// startPart plays a part in a process of its own: the SQLite driver has one
// lock for all memory it allocates, so in one process the parts would wait for
// each other most of the time.
func startPart(t *testing.T, part int) (r report) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	limit := time.Duration(0)
	if end, ok := t.Deadline(); ok {
		limit = time.Until(end) * 9 / 10 // so that there is time to report it
	}
	file := filepath.Join(t.TempDir(), "report")
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestSimulation$", "-test.timeout="+limit.String())
	cmd.Env = append(os.Environ(), "GOMAXPROCS=2", fmt.Sprintf("STORMO_SIM_PART=%d", part), "STORMO_SIM_REPORT="+file)
	out, died := cmd.CombinedOutput()
	b, err := os.ReadFile(file)
	if err == nil {
		err = json.Unmarshal(b, &r)
	}
	if died != nil {
		t.Errorf("seed %d: the process died: %v\n%s\n%s", r.Playing, died, out, reproduce(r.Playing))
	}
	if err != nil {
		t.Error(err)
	}
	return r
}

// withRace reports whether this test was built with -race.
func withRace() bool {
	info, ok := debug.ReadBuildInfo()
	return ok && slices.Contains(info.Settings, debug.BuildSetting{Key: "-race", Value: "true"})
}

// TestSimulation runs seeds 1 to 300, or 8 with -race, in 8 parallel parts. STORMO_SIM_RUNS sets
// how many, STORMO_SIM_FIRST where to begin, and STORMO_SIM_SEED runs one seed
// and prints all of its steps.
func TestSimulation(t *testing.T) {
	usual := uint64(defaultRuns)
	if withRace() {
		usual = raceRuns
	}
	first, runs := env(t, "STORMO_SIM_FIRST", 1, 1), env(t, "STORMO_SIM_RUNS", usual, 1)
	if seed := env(t, "STORMO_SIM_SEED", 0, 1); seed != 0 {
		w, broken, _ := run(seed, filepath.Join(t.TempDir(), "data"))
		step, trace := w.last(math.MaxInt)
		t.Logf("seed %d:\n%s", seed, trace)
		if broken != "" {
			t.Errorf("seed %d, step %d: %s", seed, step, broken)
		}
		return
	}
	if file := os.Getenv("STORMO_SIM_REPORT"); file != "" { // started by startPart
		if err := playPart(first, runs, env(t, "STORMO_SIM_PART", 0, 0), t.TempDir(), file); err != nil {
			t.Fatal(err)
		}
		return
	}
	var mu sync.Mutex
	played, total := 0, map[string]int{}
	for part := range parts {
		t.Run(fmt.Sprintf("part%d", part+1), func(t *testing.T) {
			t.Parallel()
			r := startPart(t, part)
			for _, broken := range r.Broken {
				t.Error(broken)
			}
			mu.Lock()
			defer mu.Unlock()
			played += r.Played
			for what, n := range r.Total {
				total[what] += n
			}
		})
	}
	t.Cleanup(func() {
		var list strings.Builder
		for _, what := range slices.Sorted(maps.Keys(total)) {
			fmt.Fprintf(&list, "\n%7d  %s", total[what], what)
		}
		t.Logf("%d seeds:%s", played, list.String())
		if uint64(played) != runs {
			t.Errorf("played %d seeds of %d", played, runs)
		}
		if runs < defaultRuns {
			return
		}
		// What never happens is not tested.
		for _, what := range expected() {
			if total[what] < 10 {
				t.Errorf("%q happened only %d times", what, total[what])
			}
		}
	})
}

// expected lists what a full run must have gone through.
func expected() []string {
	all := []string{
		"job succeeded", "job failed", "job infra_failed", "job cancelled", "job no_node",
		"attempt assigned to started", "attempt assigned to superseded", "attempt started to suspect", "attempt suspect to started",
		"attempt started to superseded", "attempt suspect to superseded", "attempt started to done", "attempt suspect to done",
		"closed: deadline", "closed: node removed", "closed: suspect for 10 min", "closed: ten unconfirmed",
		"no node: none compatible", "no node: offline", "no node: resources",
		"result accepted from started", "result accepted from suspect", "result repeated", "result refused",
		"start 1", "start 2", "start 3", "result from suspect with another assigned", "suspect back with another assigned",
		"confirmation refused", "work stopped", "unproved success", "unproved success repeated", "unproved success after a restart", "submission repeated", "submission refused",
		"assignment on a node of one person", "assignment on a node of two people", "narrow job before others", "turn of another person before an older job", "turn of another folder before an older job",
	}
	for _, e := range events {
		all = append(all, "event: "+e.name)
	}
	return all
}

// TestSameSeedSameRun keeps failures reproducible.
func TestSameSeedSameRun(t *testing.T) {
	for seed := range uint64(2) {
		a, _, _ := run(seed+1, filepath.Join(t.TempDir(), "data"))
		b, _, _ := run(seed+1, filepath.Join(t.TempDir(), "data"))
		if !slices.Equal(a.trace, b.trace) {
			t.Errorf("seed %d gave two different runs", seed+1)
		}
	}
}
