package sim

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/server"
	"github.com/lorexoff/stormo/internal/snapshot"
	"github.com/lorexoff/stormo/internal/store"
)

const (
	tickEvery = 5 * time.Second
	slots     = 3 // jobs a node takes at once
)

// The rules of the coordinator, written a second time. They are not taken from
// internal/model or internal/sched, so that a changed constant there shows.
const (
	heartbeatEvery  = 15 * time.Second
	leasePeriod     = 45 * time.Second
	startConfirm    = 30 * time.Second
	maxStarts       = 3
	maxUnconfirmed  = 10 // assignments in a row
	defaultTimeout  = time.Hour
	deliveryGrace   = 15 * time.Minute
	neverRetryGrace = 10 * time.Minute
	offlineWait     = 2 * time.Minute
	resourceWait    = 30 * time.Minute
	failedNodeDelay = 30 * time.Second
	minDisk         = 10 << 30
	maxHeavy        = 1 // jobs on a node
	maxLight        = 2
)

// world is a coordinator, its nodes and a record of what they told each other.
// The checks compare the coordinator's answers with that record, never with a
// second implementation of its rules.
//
// There are two clocks. now is the coordinator's, which jumps; awake is the
// time that really passed while it was running.
type world struct {
	rng  *rand.Rand
	dir  string
	core *server.Core
	log  bytes.Buffer // errors the coordinator logged

	now   time.Time
	awake time.Duration
	tick  time.Duration // when the next Tick is due, in awake time
	jumps int           // times the coordinator was away or its clock was set

	jumped time.Duration // awake time of the last of these
	away   time.Duration // time it slept or was down, beyond what counts as awake
	skew   time.Duration // sum of the long ones since the last Tick

	snapshot string
	nodes    []*node
	jobs     []*job
	leases   map[string]*lease
	polling  *node          // the node asking for work in the current call
	order    []string       // people, and their folders, as they came in or were served since the coordinator started
	passed   map[string]int // person -> times in a row that a node took the job of another instead

	loss     float64 // calls of which the request or the answer is lost
	diligent float64 // heartbeats sent when they are due
	prompt   float64 // events followed at once by a Dispatch
	settling bool    // no more faults

	calls    int // that may have changed a job
	restarts int // of the coordinator
	written  int // jumps when the coordinator last wrote, and so noticed them
	stats    map[string]int

	mu    sync.Mutex // guards what follows: run reads it when a call hangs
	step  int
	trace []string
	first []int // index in trace where each step begins
}

// mark is a moment, for limits that count awake time only.
type mark struct {
	at    time.Duration
	jumps int
	away  time.Duration
}

type node struct {
	id         string
	registered bool
	enrolled   int // times it was registered; leases of an earlier one are void
	drained    bool
	cut        bool // no call gets through
	silent     bool // asks for work and never confirms

	info     model.NodeInfo
	reported model.NodeInfo // as of the last heartbeat accepted since it was registered
	beaten   *mark          // that heartbeat
	tried    time.Duration  // last heartbeat sent, accepted or not

	offers  []*lease // received, not confirmed as far as the node knows
	work    []*lease // running
	results []*lease // finished, not delivered as far as the node knows
	sent    []string // held leases of the last heartbeat
}

type job struct {
	id     string
	who    string // the access that sent it
	req    api.SubmitRequest
	view   api.JobView
	seen   int // world.calls when it was read
	ended  bool
	expect int // attempts started: confirmations the coordinator accepted

	cancelled   bool
	last        *lease        // whose result was accepted last
	unconfirmed int           // assignments in a row that expired
	waitFrom    time.Duration // last time it was seen running or assigned
	available   time.Duration // last pass with a compatible node reachable
	busy        time.Duration // last pass with such a node at work
	causes      []model.Cause // of the results accepted
	failed      map[*node]mark
}

type lease struct {
	id       string
	name     string // short and the same in every run of a seed
	job      *job
	node     *node
	enrolled int
	state    model.AttemptState

	since     mark // assigned
	restarts  int  // of the coordinator before it was assigned
	confirmed *mark
	number    int
	renewed   mark
	suspect   mark

	ran      bool          // the node got the confirmation
	until    time.Duration // when its work ends, unless stuck
	stuck    bool
	outcome  *model.Outcome // one per lease: a node does not change its mind
	accepted bool
}

// recorded is what the coordinator has to keep of the result of the lease: a
// success that its own numbers do not show is a fault of the node.
func (l *lease) recorded() model.Outcome {
	o := *l.outcome
	t := o.Tests
	if o.Success && (o.ExitCode != 0 || l.job.req.Spec.Suite != nil && (t == nil || t.Executed == 0 || t.Failed > 0)) {
		o.Success, o.Cause, o.ExitCode, o.Stage = false, model.CauseTool, 2, "verify"
		o.Reason = "node " + l.node.id + " reported a success that its tests do not show"
		if l.outcome.ExitCode != 0 {
			o.Reason = "node " + l.node.id + " reported a success with exit code " + strconv.Itoa(l.outcome.ExitCode)
		}
	}
	return o
}

type violation string

func (w *world) fail(format string, args ...any) { panic(violation(fmt.Sprintf(format, args...))) }

func (w *world) note(format string, args ...any) {
	line := fmt.Sprintf("%4d %9s  ", w.step, w.awake.Round(time.Millisecond)) + fmt.Sprintf(format, args...)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.trace = append(w.trace, line)
}

// next begins a step.
func (w *world) next() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.step++
	w.first = append(w.first, len(w.trace))
}

// last returns the current step and what happened in the last ones, at least one.
func (w *world) last(steps int) (step int, trace string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	from := 0
	if len(w.first) > steps {
		from = w.first[len(w.first)-steps]
	}
	return w.step, strings.Join(w.trace[from:], "\n")
}

// wrote records that the coordinator committed a write.
func (w *world) wrote() { w.written = w.jumps }

func (w *world) count(what string) { w.stats[what]++ }

func (w *world) chance(p float64) bool { return w.rng.Float64() < p }

func pick[T any](w *world, all []T) T { return all[w.rng.IntN(len(all))] }

func (w *world) mark() mark { return mark{w.awake, w.jumps, w.away} }

// past reports whether something that lasts for limit must be over. A jump hides
// the time since the last write before it, which includes a short stop of the
// coordinator.
func (w *world) past(from mark, limit time.Duration) bool {
	hidden := time.Duration(w.jumps-from.jumps) * (2*heartbeatEvery + tickEvery)
	return w.awake > from.at+limit+hidden
}

// late is past for what a sweep has to end, which may take two of them.
func (w *world) late(from mark, limit time.Duration) bool { return w.past(from, limit+2*tickEvery) }

// lateLease is late for leases and assignments: a jump gives them a new lease
// period from then.
func (w *world) lateLease(from mark, limit time.Duration) bool {
	return w.late(from, limit) && (w.jumps == from.jumps || w.awake > w.jumped+leasePeriod+2*tickEvery)
}

func newWorld(seed uint64, dir string) *world {
	w := &world{
		rng: rand.New(rand.NewPCG(seed, 0)), dir: dir, now: time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC),
		leases: map[string]*lease{}, stats: map[string]int{}, passed: map[string]int{},
	}
	w.loss = pick(w, []float64{0, 0.05, 0.2})
	w.diligent = pick(w, []float64{1, 1, 0.9, 0.5})
	w.prompt = pick(w, []float64{1, 1, 0.5})
	return w
}

// start opens the coordinator and registers most of the nodes.
func (w *world) start() {
	w.open()
	sum := sha256.Sum256([]byte("x"))
	sha := hex.EncodeToString(sum[:])
	r, err := w.core.PutSnapshot(snapshot.Manifest{Entries: []snapshot.Entry{{Path: "a.txt", Mode: 0o644, Size: 1, SHA256: sha}}})
	w.must(err)
	w.must(w.core.PutBlob(sha, strings.NewReader("x")))
	w.snapshot = r.ID

	silent := pick(w, []float64{0.05, 0.05, 0.05, 0.7})
	for i := range 1 + w.rng.IntN(4) {
		n := &node{id: fmt.Sprintf("n%d", i+1), silent: w.chance(silent)}
		n.info = model.NodeInfo{OS: []string{pick(w, []string{"macos", "macos", "linux"})}, Arch: "arm64", CPUs: 8,
			RAMBytes: 16 << 30, RAMFree: 8 << 30, DiskFree: 100 << 30, Tools: map[string]string{}}
		if w.chance(0.7) {
			n.info.Tools["docker"], n.info.DockerRunning = "29.1.0", true
		}
		n.info.Limits.Only = pick(w, [][]string{nil, nil, nil, nil, nil, nil, {"ana"}, {"bob"}, {"ana.agent"}, {"ana", "bob"}, {"ana", "bob"}})
		w.nodes = append(w.nodes, n)
		w.note("%s is %v, docker %v, silent %v, only for %v", n.id, n.info.OS, n.info.DockerRunning, n.silent, n.info.Limits.Only)
		if w.chance(0.9) {
			w.enroll(n)
			w.beat(n, n.held(), arrives)
		}
	}
}

func (w *world) must(err error) {
	if err != nil {
		w.fail("unexpected error: %v", err)
	}
}

func (w *world) open() {
	var err error
	w.core, err = server.NewCore(server.Config{DataDir: w.dir, Unsynced: true, Now: func() time.Time { return w.now },
		Log: slog.New(slog.NewTextHandler(&w.log, &slog.HandlerOptions{Level: slog.LevelWarn}))})
	w.must(err)
}

// Time.

// pass lets the coordinator run for d, with its Tick every 5 s. Nodes send the
// heartbeats that come due.
func (w *world) pass(d time.Duration) {
	for end := w.awake + d; ; {
		if w.tick > end {
			w.now, w.awake = w.now.Add(end-w.awake), end
			return
		}
		w.now, w.awake = w.now.Add(w.tick-w.awake), w.tick
		w.tick += tickEvery
		w.skew = 0
		w.schedule(func() error { return w.core.Tick(context.Background()) })
		w.wrote()
		for _, n := range w.nodes {
			if w.awake-n.tried >= heartbeatEvery {
				n.tried = w.awake
				if w.chance(w.diligent) {
					w.beat(n, n.held(), w.fate(n))
				}
			}
		}
	}
}

// jump moves the coordinator's clock without it running. By design it takes a
// gap of up to two heartbeats between two writes for time awake, and so does
// this record. A long sleep right after the clock was set back can leave such a
// gap too.
func (w *world) jump(d time.Duration) {
	const short = 2 * heartbeatEvery
	w.now = w.now.Add(d)
	seen := d
	if d < 0 || d > short {
		w.skew += d
		seen = w.skew
	}
	if d > 0 {
		w.away += d
	}
	if seen > 0 && seen <= short {
		w.awake += seen
		w.away -= seen
		w.tick = max(w.tick, w.awake)
	}
	w.jumps++
	w.jumped = w.awake
	if w.chance(0.5) {
		w.tick = w.awake // else a node may well come first
	}
}

// restart stops the coordinator for a while. Nothing it had stored may change.
func (w *world) restart(down time.Duration) {
	var before []api.JobView
	for _, j := range w.jobs {
		before = append(before, w.view(j))
	}
	w.must(w.core.Close())
	w.order, w.passed = nil, map[string]int{} // kept in memory
	w.jump(down)
	w.open()
	w.restarts++
	for i, j := range w.jobs {
		was, v := before[i], w.view(j)
		v.Job.WaitReason, was.Job.WaitReason = "", "" // kept in memory
		if !reflect.DeepEqual(was, v) {
			w.fail("job %s changed with a restart:\n%+v\n%+v", j.id, was, v)
		}
	}
}

// Calls. Each one looks at the coordinator before returning.

// fate is what the network does with a call.
type fate string

const (
	arrives     fate = "ok"
	requestLost fate = "request lost"
	answerLost  fate = "answer lost"
)

func (w *world) fate(n *node) fate {
	if n.cut {
		return requestLost
	}
	if !n.registered {
		// Its token is refused, unless that was checked just before.
		if w.settling || w.chance(0.8) {
			return requestLost
		}
		return answerLost
	}
	switch r := w.rng.Float64(); {
	case r < w.loss/2:
		return requestLost
	case r < w.loss:
		return answerLost
	}
	return arrives
}

func (w *world) enroll(n *node) {
	w.calls++
	_, err := w.core.AddNode(context.Background(), n.id, false)
	w.must(err)
	w.wrote()
	n.registered, n.drained, n.beaten, n.reported = true, false, nil, model.NodeInfo{}
	n.enrolled++
	w.note("%s registered", n.id)
}

func (w *world) remove(n *node) {
	w.calls++
	w.must(w.core.RemoveNode(context.Background(), n.id))
	w.wrote()
	n.registered, n.drained = false, false
	w.note("%s removed", n.id)
	w.look(false, w.jobs...)
}

func (w *world) drain(n *node, drained bool) {
	w.calls++
	w.must(w.core.SetDrained(context.Background(), n.id, drained))
	w.wrote()
	n.drained = drained
	w.note("%s drained: %v", n.id, drained)
}

func (w *world) submit(who string, r api.SubmitRequest) {
	i := slices.IndexFunc(w.jobs, func(j *job) bool {
		if j.who != who {
			return false
		}
		if r.IdempotencyKey != "" {
			return j.req.IdempotencyKey == r.IdempotencyKey && w.now.Sub(j.view.Job.Created) < 24*time.Hour
		}
		return j.req.Name == r.Name && !j.ended
	})
	possible := slices.ContainsFunc(w.nodes, func(n *node) bool { return compatible(who, r, n) })
	w.calls++
	res, err := w.core.Submit(context.Background(), who, r)
	w.note("submit %s by %s from %s (%s, retry %q, os %v, services %v, node %q, timeout %v): job %q, existed %v, %v", r.Name, who, r.Source, r.Spec.Weight,
		r.Spec.Retry, r.Spec.Needs.OS, r.Spec.Needs.Services, r.ForcedNode, r.Spec.Timeout, res.ID, res.Existed, err)
	var refusal *server.Refusal
	switch {
	case i >= 0:
		w.must(err)
		if res.ID != w.jobs[i].id || !res.Existed {
			w.fail("a repeated submission of job %s gave %+v", w.jobs[i].id, res)
		}
		w.count("submission repeated")
	case errors.As(err, &refusal) && refusal.ExitCode == model.ExitNoNode:
		if possible {
			w.fail("submission refused although a node could run it: %v", err)
		}
		w.count("submission refused")
	default:
		w.must(err)
		if !possible {
			w.fail("job %s accepted although no node can run it", res.ID)
		}
		if res.Existed || slices.ContainsFunc(w.jobs, func(j *job) bool { return j.id == res.ID }) {
			w.fail("a new submission gave the old job %s", res.ID)
		}
		w.wrote()
		j := &job{id: res.ID, who: who, req: r, waitFrom: w.awake, failed: map[*node]mark{}}
		w.jobs = append(w.jobs, j)
		w.look(false, j)
	}
}

func (w *world) cancel(j *job) {
	ended, unchanged := j.ended, w.watch(j)
	j.cancelled = j.cancelled || !ended
	w.calls++
	w.must(w.core.Cancel(context.Background(), j.id))
	if ended {
		unchanged(nil)
	}
	w.wrote()
	w.note("cancel job %s", j.id)
	w.look(false, j)
	if !j.ended {
		w.fail("job %s goes on after Cancel", j.id)
	}
}

func (w *world) dispatch() {
	w.schedule(func() error { return w.core.Dispatch(context.Background()) })
}

// schedule makes a call that includes a scheduling pass, checks every job and
// records which ones the pass must have found possible or waiting for a busy
// node. A node that became busy during the pass may have been seen as idle.
func (w *world) schedule(call func() error) {
	var before []*node
	for _, n := range w.nodes {
		if heavy, light := w.load(n); heavy+light > 0 {
			before = append(before, n)
		}
	}
	var open, offered []*job
	for _, j := range w.jobs {
		if !j.ended {
			open = append(open, j)
		}
		if w.has(j, model.AttemptAssigned) {
			offered = append(offered, j)
		}
	}
	w.calls++
	w.must(call())
	w.look(true, w.jobs...)
	for _, j := range open { // those that the pass saw, the oldest first
		if now := w.has(j, model.AttemptAssigned); waiting(j) && !now || now && !slices.Contains(offered, j) || j.view.Job.State == model.JobNoNode {
			for _, who := range []string{person(j.who), j.folder()} {
				if !slices.Contains(w.order, who) {
					w.order = append(w.order, who)
				}
			}
		}
	}
	for _, j := range w.jobs {
		if j.ended || !waiting(j) || w.has(j, model.AttemptAssigned) {
			continue
		}
		for _, n := range w.nodes {
			if !compatible(j.who, j.req, n) || !w.reachable(n) {
				continue
			}
			j.available = w.awake
			if heavy, light := w.load(n); heavy+light > 0 && slices.Contains(before, n) {
				j.busy = w.awake
			}
		}
	}
}

// load counts the live attempts on a node. Suspect ones do not count.
func (w *world) load(n *node) (heavy, light int) {
	for _, l := range w.leases { // the order does not matter
		switch {
		case l.node != n || l.state != model.AttemptAssigned && l.state != model.AttemptStarted:
		case l.job.req.Spec.Weight == config.WeightLight:
			light++
		default:
			heavy++
		}
	}
	return heavy, light
}

// poll asks for work, as the node does while it has a free slot.
func (w *world) poll(n *node, f fate) *lease {
	if f == requestLost {
		w.note("%s poll: %s", n.id, f)
		return nil
	}
	var could []*job
	var names []string
	for _, j := range w.jobs {
		if w.canTake(n, j) {
			could, names = append(could, j), append(names, j.id)
		}
	}
	known := len(w.leases)
	heavy, light := w.load(n)
	w.polling = n
	var a *api.Assignment
	w.schedule(func() (err error) {
		a, err = w.core.TryPoll(context.Background(), n.id)
		return err
	})
	w.polling = nil
	if a == nil {
		w.note("%s poll: nothing, %s", n.id, f)
		if len(w.leases) != known {
			w.fail("%s was assigned a job without being told", n.id)
		}
		if len(could) > 0 {
			w.fail("node %s got nothing although it can run job %v", n.id, names)
		}
		return nil
	}
	l := w.leases[a.Lease]
	if l == nil || len(w.leases) != known+1 || l.node != n || l.job.id != a.Job.ID || l.state != model.AttemptAssigned {
		w.fail("%s was given a lease that is not a new assignment of job %s to it", n.id, a.Job.ID)
	}
	w.note("%s poll: %s for job %s, %s", n.id, l.name, l.job.id, f)
	w.count("assignment")
	w.wrote()
	if why := w.unfit(n, l.job, heavy, light); why != "" {
		w.fail("job %s was assigned to %s, which %s", l.job.id, n.id, why)
	}
	if m, ok := l.job.failed[n]; ok && w.awake-m.at < failedNodeDelay {
		w.count("back on a failed node within 30 s awake, after a sleep or stop")
	}
	w.checkTurn(n, l.job, could)
	if f == arrives && !n.silent {
		n.offers = append(n.offers, l)
	}
	return l
}

func (w *world) confirm(l *lease, f fate) {
	n, was := l.node, l.state
	if f == requestLost {
		w.note("%s confirm %s: %s", n.id, l.name, f)
		return
	}
	unchanged := w.watch(l.job)
	w.calls++
	err := w.core.Confirm(context.Background(), n.id, l.id)
	w.note("%s confirm %s (job %s, %s): %v, %s", n.id, l.name, l.job.id, was, err, f)
	w.expect(err, live(was), "confirmation of "+l.name)
	if was == model.AttemptAssigned {
		m := w.mark()
		l.confirmed, l.renewed = &m, m
		l.job.expect++
		l.job.unconfirmed = 0
		l.number = l.job.expect
		w.count(fmt.Sprintf("start %d", l.number))
	} else {
		unchanged(err)
		if err != nil {
			w.count("confirmation refused")
		}
	}
	if err == nil {
		w.wrote()
	}
	w.look(false, l.job)
	if f != arrives {
		return
	}
	before := len(n.offers)
	n.offers = without(n.offers, l)
	if err == nil && len(n.offers) < before {
		l.ran, l.stuck = true, !w.settling && w.chance(0.05)
		l.until = w.awake + time.Duration(w.rng.Int64N(int64(min(20*time.Minute, l.job.deadline()-deliveryGrace))))
		n.work = append(n.work, l)
	}
}

// expect checks that a call about a lease succeeded or was refused for good.
func (w *world) expect(err error, ok bool, what string) {
	if err != nil && !errors.Is(err, store.ErrLeaseLost) {
		w.fail("%s: unexpected error: %v", what, err)
	}
	if ok != (err == nil) {
		w.fail("%s: got %v, should be accepted: %v", what, err, ok)
	}
}

// held is what an agent reports: leases confirmed and not yet delivered.
func (n *node) held() []string {
	held := []string{}
	for _, l := range slices.Concat(n.work, n.results) {
		held = append(held, l.id)
	}
	return held
}

func (w *world) beat(n *node, held []string, f fate) {
	n.sent = held
	if f == requestLost {
		w.note("%s heartbeat: %s", n.id, f)
		return
	}
	var names, stopped []string
	var keep []*lease
	var about []*job
	for _, id := range held {
		l := w.leases[id]
		names = append(names, l.name)
		if !slices.Contains(about, l.job) {
			about = append(about, l.job)
		}
		if l.state == model.AttemptStarted || l.state == model.AttemptSuspect {
			keep = append(keep, l)
			l.renewed = w.mark()
		}
	}
	w.calls++
	r, err := w.core.Heartbeat(context.Background(), n.id, api.HeartbeatRequest{Info: n.info, Held: held, Projects: []string{}})
	for _, id := range r.Stop {
		stopped = append(stopped, w.leases[id].name)
	}
	w.note("%s heartbeat holding %v: stop %v, %v, %s", n.id, names, stopped, err, f)
	if !n.registered {
		if !errors.Is(err, store.ErrNotFound) {
			w.fail("heartbeat of removed node %s: %v", n.id, err)
		}
		return
	}
	w.must(err)
	w.wrote()
	m := w.mark()
	n.beaten, n.reported = &m, n.info
	w.look(false, about...)
	for _, id := range held {
		l := w.leases[id]
		if kept := slices.Contains(keep, l); kept == slices.Contains(r.Stop, id) || kept != (l.state == model.AttemptStarted) {
			w.fail("%s holds %s, live before: %v; now it is %s, told to stop: %v", n.id, l.name, kept, l.state, !kept)
		}
	}
	if f != arrives {
		return
	}
	for _, id := range r.Stop {
		w.count("work stopped")
		n.work, n.results = without(n.work, w.leases[id]), without(n.results, w.leases[id])
	}
}

// deliver sends the result of a lease, which the node keeps until it is
// answered.
func (w *world) deliver(l *lease, f fate) {
	n, j, was := l.node, l.job, l.state
	if f == requestLost {
		w.note("%s deliver %s: %s", n.id, l.name, f)
		return
	}
	repeated, running := l.accepted, was == model.AttemptStarted || was == model.AttemptSuspect
	unchanged := w.watch(j)
	w.calls++
	err := w.core.Complete(context.Background(), n.id, l.id, *l.outcome)
	w.note("%s deliver %s (job %s, %s) %s: %v, %s", n.id, l.name, j.id, was, result(*l.outcome), err, f)
	w.expect(err, running || repeated, "result of "+l.name)
	switch {
	case running:
		l.accepted, j.last = true, l
		w.count("result accepted from " + string(was))
		if l.outcome.Success && !l.recorded().Success {
			w.count("unproved success")
			if w.restarts > l.restarts {
				w.count("unproved success after a restart")
			}
		}
		if was == model.AttemptSuspect && w.has(j, model.AttemptAssigned) {
			w.count("result from suspect with another assigned")
		}
	case repeated:
		unchanged(err)
		w.count("result repeated")
		if l.outcome.Success && !l.recorded().Success {
			w.count("unproved success repeated")
		}
	default:
		unchanged(err)
		w.count("result refused")
	}
	if err == nil {
		w.wrote()
	}
	w.look(false, j)
	if running {
		cause := l.recorded().Cause
		want, again := model.JobQueued, j.retries()
		switch cause {
		case model.CauseNone:
			want, again = model.JobSucceeded, true
		case model.CauseCommand, model.CauseArtifacts, model.CauseConfig:
			want, again = model.JobFailed, true
		case model.CauseTimeout:
			again = false // never by itself
		case model.CauseSetup:
			again = again && !slices.Contains(j.causes, cause) // once per cause
		}
		if !again {
			want = model.JobInfraFailed
			if cause == model.CauseSetup {
				want = model.JobFailed
			}
		}
		if j.causes = append(j.causes, cause); j.view.Job.State != want {
			w.fail("job %s is %s after results %q, want %s", j.id, j.view.Job.State, j.causes, want)
		}
	}
	if f == arrives {
		n.results = without(n.results, l)
	}
}

// watch reads a job before a call that must not change it. The function it
// returns reads the job again and compares everything. Only a write that
// notices a clock jump may move the times of an unfinished job; a refused call
// writes nothing.
func (w *world) watch(j *job) func(err error) {
	before, noticed := w.view(j), w.written == w.jumps
	return func(err error) {
		after := w.view(j)
		if err == nil && !noticed && !j.ended {
			before, after = timeless(before), timeless(after)
		}
		if !reflect.DeepEqual(before, after) {
			w.fail("a call without effect changed job %s:\n%+v\n%+v", j.id, before, after)
		}
	}
}

// timeless leaves out the times that any write moves after a clock jump.
func timeless(v api.JobView) api.JobView {
	v.Job.WaitSince, v.Job.Failed = time.Time{}, nil
	v.Attempts = slices.Clone(v.Attempts)
	for i := range v.Attempts {
		v.Attempts[i].Expires, v.Attempts[i].Deadline = time.Time{}, time.Time{}
	}
	return v
}

// intrude sends a message about a lease in the name of another node.
func (w *world) intrude(n *node, l *lease) {
	unchanged := w.watch(l.job)
	var err error
	w.calls++
	switch w.rng.IntN(3) {
	case 0:
		err = w.core.Confirm(context.Background(), n.id, l.id)
		w.note("%s confirm %s of %s (%s): %v", n.id, l.name, l.node.id, l.state, err)
	case 1:
		o := model.Outcome{Success: true, Summary: "not mine"}
		if l.outcome != nil {
			o = *l.outcome // even if it only repeats what its node said
		}
		err = w.core.Complete(context.Background(), n.id, l.id, o)
		w.note("%s deliver %s of %s (%s): %v", n.id, l.name, l.node.id, l.state, err)
	default:
		r, err := w.core.Heartbeat(context.Background(), n.id, api.HeartbeatRequest{Info: n.info, Held: []string{l.id}, Projects: []string{}})
		w.note("%s heartbeat holding %s of %s (%s): stop %d, %v", n.id, l.name, l.node.id, l.state, len(r.Stop), err)
		w.must(err)
		unchanged(nil)
		w.wrote()
		m := w.mark()
		n.beaten, n.reported = &m, n.info
		if !slices.Equal(r.Stop, []string{l.id}) {
			w.fail("%s may go on with %s, a lease of %s", n.id, l.name, l.node.id)
		}
		return
	}
	w.expect(err, false, fmt.Sprintf("%s using %s, a lease of %s", n.id, l.name, l.node.id))
	unchanged(err)
}

func result(o model.Outcome) string {
	if o.Success {
		return "success"
	}
	return "failure:" + string(o.Cause)
}

func without(all []*lease, l *lease) []*lease {
	return slices.DeleteFunc(slices.Clone(all), func(x *lease) bool { return x == l })
}

// Checks.

func live(s model.AttemptState) bool {
	return s == model.AttemptAssigned || s == model.AttemptStarted || s == model.AttemptSuspect
}

// compatible reports whether the node, as the coordinator knows it, could ever
// run the job. What a node offers before its first heartbeat is not known, so
// until then it could.
func compatible(who string, r api.SubmitRequest, n *node) bool {
	needs := r.Spec.Needs
	_, docker := n.reported.Tools["docker"]
	return n.registered && (r.ForcedNode == "" || r.ForcedNode == n.id) && (n.beaten == nil || !n.refuses(who) &&
		(len(needs.OS) == 0 || slices.Equal(needs.OS, n.reported.OS)) && (len(needs.Services) == 0 || docker))
}

// refuses reports whether the list of the node, as the coordinator knows it, has
// neither this access nor the one it belongs to.
func (n *node) refuses(who string) bool {
	only := n.reported.Limits.Only
	return len(only) > 0 && !slices.Contains(only, who) && !slices.Contains(only, person(who))
}

// person is who an access of the simulation belongs to.
func person(who string) string {
	return map[string]string{"ana": "ana", "ana.agent": "ana", "bob": "bob"}[who]
}

func (j *job) folder() string { return person(j.who) + j.req.Source }

// turn returns the place of a person or a folder in the record: who was served
// last is the last one.
func (w *world) turn(who string) int {
	for i, o := range slices.Backward(w.order) {
		if o == who {
			return i
		}
	}
	panic("no turn for " + who)
}

// narrow reports whether at most one node for everybody could ever run the job.
func (w *world) narrow(j *job) bool {
	common, needs := 0, j.req
	needs.ForcedNode = "" // to ask for a node changes nothing
	for _, n := range w.nodes {
		if len(n.reported.Limits.Only) == 0 && compatible(j.who, needs, n) {
			common++
		}
	}
	return common < 2
}

// checkTurn checks that the job of a new assignment was to go first, by the record
// of the earlier ones, among those that the node could take, and records it.
func (w *world) checkTurn(n *node, got *job, could []*job) {
	who := person(got.who)
	older := func(j *job) bool { return slices.Index(w.jobs, j) < slices.Index(w.jobs, got) }
	waited := false // the other person
	for _, j := range could {
		if j == got {
			continue
		}
		if person(j.who) != who {
			waited = true
			if w.turn(person(j.who)) < w.turn(who) {
				w.fail("%s got job %s of %s, but it was the turn of %s with job %s", n.id, got.id, got.who, j.who, j.id)
			}
			if older(j) {
				w.count("turn of another person before an older job")
			}
			continue
		}
		switch first, second := w.narrow(j), w.narrow(got); {
		case first && !second:
			w.fail("%s got job %s before job %s, which few nodes can run", n.id, got.id, j.id)
		case second && !first:
			w.count("narrow job before others")
		case w.turn(j.folder()) < w.turn(got.folder()):
			w.fail("%s got job %s from %s, but it was the turn of %s with job %s", n.id, got.id, got.req.Source, j.req.Source, j.id)
		case j.folder() == got.folder() && older(j):
			w.fail("%s got job %s before job %s, which is older", n.id, got.id, j.id)
		case older(j):
			w.count("turn of another folder before an older job")
		}
	}
	other := map[string]string{"ana": "bob", "bob": "ana"}[who]
	if only := n.reported.Limits.Only; len(only) == 0 || slices.Contains(only, other) {
		w.order = append(w.order, who)
		w.passed[who] = 0
		if waited {
			if w.passed[other]++; w.passed[other] > 1 {
				w.fail("%s was passed over %d times in a row, now for job %s", other, w.passed[other], got.id)
			}
		}
		if len(only) > 0 {
			w.count("assignment on a node of two people")
		}
	} else {
		w.count("assignment on a node of one person")
	}
	w.order = append(w.order, got.folder())
}

// online reports whether the coordinator must consider the node online. After a
// jump that is unclear until the next heartbeat.
func (w *world) online(n *node) bool {
	return n.registered && n.beaten != nil && n.beaten.jumps == w.jumps && w.awake-n.beaten.at <= leasePeriod
}

// reachable reports whether the node must also be considered open to work.
func (w *world) reachable(n *node) bool { return w.online(n) && !n.drained }

// unfit returns why the node must not get the job, or "". heavy and light are
// the jobs it had before.
func (w *world) unfit(n *node, j *job, heavy, light int) string {
	m, failed := j.failed[n]
	switch {
	case !n.registered || n.beaten == nil || w.past(*n.beaten, leasePeriod):
		return "is not online"
	case n.drained:
		return "is drained"
	case n.refuses(j.who):
		return fmt.Sprintf("takes only the jobs of %v, not of %s", n.reported.Limits.Only, j.who)
	case !compatible(j.who, j.req, n):
		return "cannot run it"
	case n.reported.DiskFree < minDisk:
		return "has a full disk"
	case len(j.req.Spec.Needs.Services) > 0 && !n.reported.DockerRunning:
		return "has docker stopped"
	case j.req.Spec.Weight == config.WeightLight && light >= maxLight, j.req.Spec.Weight != config.WeightLight && heavy >= maxHeavy:
		return fmt.Sprintf("already has %d heavy and %d light jobs", heavy, light)
	}
	// Not a waiting limit: time asleep or down has passed for the node too.
	if ago := w.awake + w.away - m.at - m.away; failed && ago < failedNodeDelay {
		return fmt.Sprintf("failed it %v ago", ago)
	}
	return ""
}

// canTake reports whether nothing stands between a node and a job.
func (w *world) canTake(n *node, j *job) bool {
	heavy, light := w.load(n)
	m, failed := j.failed[n]
	return waiting(j) && !w.has(j, model.AttemptAssigned) && w.reachable(n) && w.unfit(n, j, heavy, light) == "" &&
		(!failed || w.past(m, failedNodeDelay))
}

func (w *world) view(j *job) api.JobView {
	v, err := w.core.Job(context.Background(), j.id)
	w.must(err)
	return v
}

// look checks the unfinished jobs among those a call was about. The end of the
// step checks the others: reading a job is what a run spends its time on.
func (w *world) look(dispatched bool, about ...*job) {
	if w.log.Len() > 0 {
		w.fail("the coordinator logged: %s", w.log.String())
	}
	for _, j := range about {
		if j.ended {
			continue
		}
		if j.seen != w.calls {
			j.seen = w.calls
			w.check(j)
		}
		if !dispatched || j.view.Job.State != model.JobQueued || w.has(j, model.AttemptAssigned) {
			continue
		}
		for _, n := range w.nodes {
			if concerned := n.registered && (j.req.ForcedNode == "" || j.req.ForcedNode == n.id) && !n.refuses(j.who); concerned != strings.Contains(j.view.Job.WaitReason, n.id+": ") {
				w.fail("job %s waits for %q, which is wrong about %s", j.id, j.view.Job.WaitReason, n.id)
			}
		}
		if j.view.Job.WaitReason == "" {
			w.fail("job %s waits without a reason", j.id)
		}
		// Named only by a refusal, which has to wait while an attempt is live or the
		// clock has jumped.
		possible := slices.ContainsFunc(w.nodes, func(n *node) bool { return compatible(j.who, j.req, n) })
		others := j.req.ForcedNode == "" && slices.ContainsFunc(w.nodes, func(n *node) bool { return n.registered && n.refuses(j.who) })
		if named := strings.Contains(j.view.Job.WaitReason, "only for others: "); named != (others && !possible) {
			w.fail("job %s waits for %q, and names nodes for others: %v", j.id, j.view.Job.WaitReason, named)
		}
	}
}

// lookBack ends a step: it checks every unfinished job and the totals. With
// ended, also that finished jobs stay as they were; a change there does not
// undo itself, so that is not needed at every step.
func (w *world) lookBack(ended bool) {
	w.look(false, w.jobs...)
	queued, running, busy := 0, 0, 0
	for _, j := range w.jobs {
		if !j.ended || !ended {
			// Checked above, or later.
		} else if v := w.view(j); !reflect.DeepEqual(v, j.view) {
			w.fail("job %s changed after it had ended:\n%+v\n%+v", j.id, j.view, v)
		}
		switch j.view.Job.State {
		case model.JobQueued:
			queued++
		case model.JobRunning:
			running++
		}
		for _, a := range j.view.Attempts {
			if a.State == model.AttemptAssigned || a.State == model.AttemptStarted {
				busy++
			}
		}
	}
	s, err := w.core.Status(context.Background())
	w.must(err)
	for _, is := range s.Nodes {
		busy -= is.Heavy + is.Light
		n := w.nodes[slices.IndexFunc(w.nodes, func(n *node) bool { return n.id == is.ID })]
		if is.Online && (n.beaten == nil || w.past(*n.beaten, leasePeriod)) || !is.Online && w.online(n) {
			w.fail("%s is shown online: %v", n.id, is.Online)
		}
	}
	if s.Queued != queued || s.Running != running || busy != 0 {
		w.fail("status counts %d queued and %d running, the jobs say %d and %d; attempts on nodes differ by %d",
			s.Queued, s.Running, queued, running, busy)
	}
}

func (w *world) has(j *job, s model.AttemptState) bool {
	return slices.ContainsFunc(j.view.Attempts, func(a model.Attempt) bool { return a.State == s })
}

// retries reports whether the job may be started again.
func (j *job) retries() bool {
	return j.req.Spec.Retry != config.RetryNever && j.expect < maxStarts
}

func (w *world) check(j *job) {
	was := j.view
	j.view = w.view(j)
	if len(j.view.Attempts) < len(was.Attempts) {
		w.fail("job %s lost an attempt", j.id)
	}
	holding, assigned, started := 0, 0, 0
	for i, a := range j.view.Attempts {
		if i < len(was.Attempts) {
			if was.Attempts[i].Lease != a.Lease {
				w.fail("job %s: attempts changed order", j.id)
			}
			if !live(was.Attempts[i].State) && was.Attempts[i] != a {
				w.fail("job %s: %s changed after it had ended", j.id, w.leases[a.Lease].name)
			}
		}
		w.follow(j, a)
		switch a.State {
		case model.AttemptAssigned:
			assigned++
		case model.AttemptStarted, model.AttemptSuspect:
			holding++
		}
		if a.Number > 0 {
			started++
		}
	}
	state := j.view.Job.State
	if holding > 1 || assigned > 1 {
		w.fail("job %s has %d started or suspect attempts and %d assigned", j.id, holding, assigned)
	}
	if limit := j.req.Spec.Retry == config.RetryNever; started != j.expect || started > maxStarts || limit && started > 1 {
		w.fail("job %s shows %d started attempts, %d were confirmed (retry %q)", j.id, started, j.expect, j.req.Spec.Retry)
	}
	if runs := w.has(j, model.AttemptStarted) || w.has(j, model.AttemptSuspect) && !j.retries(); runs != (state == model.JobRunning) {
		w.fail("job %s is %s, an attempt holds it: %v", j.id, state, runs)
	}
	if state == model.JobRunning || assigned > 0 || len(was.Attempts) != len(j.view.Attempts) {
		j.waitFrom = w.awake
	}
	if state.Final() {
		if holding+assigned > 0 {
			w.fail("job %s is %s with a live attempt", j.id, state)
		}
		w.justify(j, was.Job)
		j.ended = true
		w.count("job " + string(state))
	}
}

// follow checks that an attempt changed state for a reason and in time.
func (w *world) follow(j *job, a model.Attempt) {
	l := w.leases[a.Lease]
	if l == nil {
		if w.polling == nil || w.polling.id != a.NodeID || a.State != model.AttemptAssigned {
			w.fail("job %s: new attempt %s on %s, which did not ask", j.id, a.State, a.NodeID)
		}
		l = &lease{id: a.Lease, name: fmt.Sprintf("L%d", len(w.leases)+1), job: j, node: w.polling,
			enrolled: w.polling.enrolled, state: a.State, since: w.mark(), restarts: w.restarts}
		w.leases[a.Lease] = l
	}
	was := l.state
	l.state = a.State
	if a.Number != l.number {
		w.fail("job %s: %s has number %d, it was start %d", j.id, l.name, a.Number, l.number)
	}
	if was == a.State {
		w.overdue(j, l)
		return
	}
	w.count(fmt.Sprintf("attempt %s to %s", was, a.State))
	gone := !l.node.registered || l.enrolled != l.node.enrolled
	ok := false
	switch why := fmt.Sprintf("%s-%s", was, a.State); why {
	case "assigned-started":
		ok = l.confirmed != nil
	case "assigned-superseded":
		if a.Cause == model.CauseNodeLost { // expired
			ok = l.confirmed == nil && w.awake-l.since.at >= startConfirm
			j.unconfirmed++
			if held := w.has(j, model.AttemptStarted) || w.has(j, model.AttemptSuspect); j.unconfirmed >= maxUnconfirmed && !held && !j.view.Job.State.Final() {
				w.fail("job %s goes on after %d assignments nobody confirmed", j.id, j.unconfirmed)
			}
			break
		}
		if w.has(j, model.AttemptStarted) {
			w.count("suspect back with another assigned")
		}
		ok = gone || w.has(j, model.AttemptStarted) || j.view.Job.State.Final()
	case "started-suspect":
		ok = w.awake-l.renewed.at >= leasePeriod
		l.suspect = w.mark()
	case "suspect-started":
		ok = l.renewed.at == w.awake
	case "started-superseded":
		ok = j.cancelled
	case "suspect-superseded":
		// Not by GiveUp, nor by the limit on unconfirmed assignments.
		ok = j.cancelled || w.has(j, model.AttemptStarted)
	case "started-done", "suspect-done":
		switch {
		case l.accepted:
			ok = a.Cause == l.recorded().Cause
		case a.Cause == model.CauseDeadline:
			ok = w.awake-l.confirmed.at >= j.deadline()
			w.count("closed: deadline")
		case a.Cause == model.CauseNodeLost && gone:
			ok = true
			w.count("closed: node removed")
		case a.Cause == model.CauseNodeLost:
			ok = was == model.AttemptSuspect && !j.retries() && w.awake-l.suspect.at >= neverRetryGrace
			w.count("closed: suspect for 10 min")
		}
	}
	// A failure there, of which the job got over: it ran or was offered, and now
	// the job waits again. Removing a node takes an offer back, which is none.
	switch {
	case a.State == model.AttemptSuspect, a.State == model.AttemptDone,
		a.State == model.AttemptSuperseded && was == model.AttemptAssigned && a.Cause == model.CauseNodeLost:
		if waiting(j) {
			j.failed[l.node] = w.mark()
		}
	}
	if !ok {
		w.fail("job %s: %s went from %s to %s (cause %q) for no reason, now %s", j.id, l.name, was, a.State, a.Cause, j.view.Job.State)
	}
}

func (j *job) deadline() time.Duration {
	timeout := j.req.Spec.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}
	return timeout + deliveryGrace
}

// overdue checks that nothing stays in a state longer than it may.
func (w *world) overdue(j *job, l *lease) {
	over := false
	switch l.state {
	case model.AttemptAssigned:
		over = w.lateLease(l.since, startConfirm)
	case model.AttemptStarted:
		over = w.lateLease(l.renewed, leasePeriod) || w.late(*l.confirmed, j.deadline())
	case model.AttemptSuspect:
		over = w.late(*l.confirmed, j.deadline()) || !j.retries() && w.late(l.suspect, neverRetryGrace)
	}
	if over {
		w.fail("job %s: %s is still %s", j.id, l.name, l.state)
	}
}

// justify checks that a job ended for a reason the record can show.
func (w *world) justify(j *job, was model.Job) {
	is := j.view.Job
	w.note("job %s is %s (%s, %q)", j.id, is.State, is.Outcome.Cause, is.Outcome.Reason)
	delivered := j.last != nil && reflect.DeepEqual(is.Outcome, j.last.recorded())
	repeated := 0 // attempts that ended with this cause
	for _, a := range j.view.Attempts {
		if a.Cause == is.Outcome.Cause && a.Number > 0 {
			repeated++
		}
	}
	ok := false
	switch cause := is.Outcome.Cause; is.State {
	case model.JobSucceeded:
		ok = delivered && is.Outcome.Success
	case model.JobFailed:
		ok = delivered && !is.Outcome.Success && !cause.Infra() && cause != model.CauseTimeout &&
			(cause != model.CauseSetup || !j.retries() || repeated > 1)
	case model.JobInfraFailed:
		switch {
		case j.unconfirmed >= maxUnconfirmed && cause == model.CauseNodeLost:
			ok = true
			w.count("closed: ten unconfirmed")
		case cause == model.CauseTimeout:
			ok = delivered && repeated == 1 // never repeated by itself
		case cause == model.CauseNodeLost || cause == model.CauseDeadline:
			ok = !j.retries()
		default:
			ok = delivered && cause.Infra() && !j.retries()
		}
	case model.JobCancelled:
		ok = j.cancelled
	case model.JobNoNode:
		possible, reachable := false, false
		for _, n := range w.nodes {
			possible = possible || compatible(j.who, j.req, n)
			reachable = reachable || compatible(j.who, j.req, n) && w.reachable(n)
		}
		waited := w.awake - j.waitFrom
		switch {
		case !possible:
			ok = true
			w.count("no node: none compatible")
		case waited >= resourceWait:
			// Waiting for a busy node has no limit.
			ok = !reachable || w.awake-j.busy >= resourceWait
			w.count("no node: resources")
		default:
			ok = !reachable && waited >= offlineWait && w.awake-j.available >= offlineWait
			w.count("no node: offline")
		}
	}
	if !ok {
		w.fail("job %s went from %s to %s for no reason: %+v", j.id, was.State, is.State, is.Outcome)
	}
}
