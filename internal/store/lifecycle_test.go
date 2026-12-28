package store

import (
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)} }

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type env struct {
	t    *testing.T
	s    *Store
	clk  *clock
	path string
	open func(path string, now Clock) (*Store, error)
}

var (
	closed  = func() chan struct{} { c := make(chan struct{}); close(c); return c }()
	success = model.Outcome{Success: true, Summary: "ok"}
	never   = config.Job{Run: "true", Retry: config.RetryNever}
)

func failure(c model.Cause) model.Outcome { return model.Outcome{Cause: c, ExitCode: 1} }

func newEnv(t *testing.T) *env {
	t.Helper()
	return newEnvOn(t, OpenUnsynced)
}

func newEnvOn(t *testing.T, open func(string, Clock) (*Store, error)) *env {
	t.Helper()
	e := &env{t: t, clk: newClock(), path: filepath.Join(t.TempDir(), "stormo.db"), open: open}
	var err error
	if e.s, err = e.open(e.path, e.clk.now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.Close() })
	for _, n := range []string{"n1", "n2", "n3"} {
		e.must(e.s.AddNode(t.Context(), n, "h-"+n, false))
	}
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) reopen() {
	e.t.Helper()
	e.must(e.s.Close())
	var err error
	e.s, err = e.open(e.path, e.clk.now)
	e.must(err)
}

func (e *env) enqueue(j NewJob) string {
	e.t.Helper()
	if j.Spec.Run == "" {
		j.Spec.Run = "true"
	}
	id, _, err := e.s.Enqueue(e.t.Context(), j)
	e.must(err)
	return id
}

func (e *env) assign(id, node string) string {
	e.t.Helper()
	a, err := e.s.Assign(e.t.Context(), id, node)
	e.must(err)
	return a.Lease
}

func (e *env) start(id, node string) string {
	e.t.Helper()
	lease := e.assign(id, node)
	e.must(e.s.Confirm(e.t.Context(), node, lease))
	return lease
}

func (e *env) beat(node string, held ...string) []string {
	e.t.Helper()
	stop, err := e.s.Heartbeat(e.t.Context(), node, model.NodeInfo{}, nil, held, "")
	e.must(err)
	return stop
}

func (e *env) complete(node, lease string, o model.Outcome) {
	e.t.Helper()
	e.must(e.s.Complete(e.t.Context(), node, lease, o))
}

func (e *env) sweep() {
	e.t.Helper()
	e.must(e.s.Sweep(e.t.Context()))
	e.checkInvariants()
}

// advance moves the clock like a running coordinator does, sweeping every 5 s.
func (e *env) advance(d time.Duration) {
	e.t.Helper()
	for ; d > 0; d -= 5 * time.Second {
		e.clk.add(min(d, 5*time.Second))
		e.sweep()
	}
}

// sleep moves the clock at once, like a suspended machine.
func (e *env) sleep(d time.Duration) { e.clk.add(d) }

func (e *env) job(id string) model.Job {
	e.t.Helper()
	j, err := e.s.Job(e.t.Context(), id)
	e.must(err)
	return j
}

func (e *env) attempt(lease string) model.Attempt {
	e.t.Helper()
	a, err := e.s.Attempt(e.t.Context(), lease)
	e.must(err)
	return a
}

func (e *env) wantJob(id string, want model.JobState) {
	e.t.Helper()
	if j := e.job(id); j.State != want {
		e.t.Fatalf("job %s is %s, want %s", id, j.State, want)
	}
	e.checkInvariants()
}

func (e *env) wantAttempt(lease string, state model.AttemptState, cause model.Cause) {
	e.t.Helper()
	if a := e.attempt(lease); a.State != state || a.Cause != cause {
		e.t.Fatalf("attempt is %s/%q, want %s/%q", a.State, a.Cause, state, cause)
	}
}

func (e *env) wantLost(err error) {
	e.t.Helper()
	if !errors.Is(err, ErrLeaseLost) {
		e.t.Fatalf("err = %v, want ErrLeaseLost", err)
	}
}

// checkInvariants verifies, for every job, that its state matches its attempts.
func (e *env) checkInvariants() {
	e.t.Helper()
	var n int
	e.must(e.s.db.QueryRow(`SELECT count(*) FROM jobs`).Scan(&n))
	for i := 1; i <= n; i++ {
		id := strconv.Itoa(i)
		j := e.job(id)
		attempts, err := e.s.Attempts(e.t.Context(), id)
		e.must(err)
		count := map[model.AttemptState]int{}
		started := 0
		for _, a := range attempts {
			count[a.State]++
			if a.Number > 0 {
				started++
			}
		}
		assigned, holding := count[model.AttemptAssigned], count[model.AttemptStarted]+count[model.AttemptSuspect]
		noRetry := j.Spec.Retry == config.RetryNever
		ok := assigned <= 1 && holding <= 1 && started <= model.MaxAttempts && (!noRetry || started <= 1)
		switch j.State {
		case model.JobRunning:
			ok = ok && holding == 1 && assigned == 0
		case model.JobQueued:
			ok = ok && count[model.AttemptStarted] == 0
		default:
			ok = ok && assigned+holding == 0 && !j.Finished.IsZero()
		}
		if !ok {
			e.t.Fatalf("job %s is %s with attempts %+v", id, j.State, attempts)
		}
	}
}

func TestSuspectAttemptResumes(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	lease := e.start(id, "n1")
	e.wantJob(id, "running")
	e.advance(time.Minute)
	e.wantJob(id, "queued")
	e.wantAttempt(lease, "suspect", "")
	e.must(e.s.SetWait(t.Context(), id, model.WaitOffline, "n1: offline"))

	if stop := e.beat("n1", lease); len(stop) != 0 {
		t.Fatalf("stop = %v", stop)
	}
	e.wantJob(id, "running")
	if j := e.job(id); j.Wait != model.WaitNone || j.WaitReason != "" {
		t.Errorf("running job still waits: %+v", j)
	}
	if a, _ := e.s.Attempts(t.Context(), id); len(a) != 1 {
		t.Fatalf("attempts = %v", a)
	}
	e.advance(40 * time.Second) // the lease was renewed
	e.wantJob(id, "running")
	e.complete("n1", lease, success)
	e.wantJob(id, "succeeded")
	if j := e.job(id); !reflect.DeepEqual(j.Outcome, success) || j.NodeID != "n1" || !j.Finished.Equal(e.clk.now()) {
		t.Errorf("job = %+v", j)
	}
}

func TestSuspectAttemptDelivers(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	lease := e.start(id, "n1")
	e.advance(time.Minute)
	if _, err := e.s.CheckLease(t.Context(), "n1", lease); err != nil {
		t.Errorf("suspect lease refused: %v", err)
	}
	e.complete("n1", lease, success)
	e.wantJob(id, "succeeded")
}

func TestSupersededAttemptIsStopped(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	old := e.start(id, "n1")
	e.advance(time.Minute)
	lease := e.start(id, "n2")

	if stop := e.beat("n1", old); !slices.Equal(stop, []string{old}) {
		t.Fatalf("stop = %v", stop)
	}
	e.wantLost(e.s.Complete(t.Context(), "n1", old, success))
	_, err := e.s.CheckLease(t.Context(), "n1", old)
	e.wantLost(err)
	e.wantAttempt(old, "superseded", "node_lost")
	e.wantJob(id, "running")
	if n := e.attempt(lease).Number; n != 2 {
		t.Errorf("number = %d", n)
	}
	e.complete("n2", lease, success)
	e.wantJob(id, "succeeded")
}

func TestReturningNodeBeatsUnconfirmedAssignment(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	old := e.start(id, "n1")
	e.advance(time.Minute)
	lease := e.assign(id, "n2")
	if j := e.job(id); j.NodeID != "n2" {
		t.Errorf("node = %s", j.NodeID)
	}
	if stop := e.beat("n1", old); len(stop) != 0 {
		t.Fatalf("stop = %v", stop)
	}
	e.wantLost(e.s.Confirm(t.Context(), "n2", lease))
	e.wantAttempt(lease, "superseded", "")
	e.wantJob(id, "running")
	if j := e.job(id); j.NodeID != "n1" {
		t.Errorf("node = %s", j.NodeID)
	}
}

func TestConcurrentConfirmHasOneWinner(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	wins, raced := map[string]int{}, map[string]int{}
	for i := range 200 {
		id := e.enqueue(NewJob{})
		old := e.start(id, "n1")
		for range 2 {
			e.clk.add(25 * time.Second)
			e.must(e.s.Sweep(ctx))
		}
		lease := e.assign(id, "n2")

		// Left alone, the confirm wins almost always. So one iteration in four
		// makes it wait for the heartbeat, one does the opposite, one starts it
		// up to 1 ms late and one just races.
		var forced string
		var late time.Duration
		beatDone, confirmDone := make(chan struct{}), make(chan struct{})
		beatAfter, confirmAfter := closed, closed
		switch i % 4 {
		case 0:
			forced, confirmAfter = "n1", beatDone
		case 1:
			forced, beatAfter = "n2", confirmDone
		case 2:
			late = time.Duration(i) * 5 * time.Microsecond
		}
		var wg sync.WaitGroup
		var stop []string
		var beatErr, confirmErr error
		wg.Go(func() {
			defer close(beatDone)
			<-beatAfter
			stop, beatErr = e.s.Heartbeat(ctx, "n1", model.NodeInfo{}, nil, []string{old}, "")
		})
		wg.Go(func() {
			defer close(confirmDone)
			<-confirmAfter
			time.Sleep(late)
			confirmErr = e.s.Confirm(ctx, "n2", lease)
		})
		wg.Wait()
		e.must(beatErr)

		winner, node := lease, "n2"
		if confirmErr != nil {
			e.wantLost(confirmErr)
			winner, node = old, "n1"
		}
		wins[node]++
		if forced == "" {
			raced[node]++
		} else if node != forced {
			t.Fatalf("%s came first but %s won", forced, node)
		}
		if (len(stop) == 0) != (node == "n1") {
			t.Fatalf("winner %s but stop = %v", node, stop)
		}
		attempts, err := e.s.Attempts(ctx, id)
		e.must(err)
		for _, a := range attempts {
			if want := a.Lease == winner; (a.State == model.AttemptStarted) != want {
				t.Fatalf("winner %s, attempts %+v", node, attempts)
			}
		}
		e.complete(node, winner, success)
	}
	t.Logf("heartbeat won %d, confirm %d; of these unforced %d and %d", wins["n1"], wins["n2"], raced["n1"], raced["n2"])
	if raced["n1"] == 0 || raced["n2"] == 0 {
		t.Errorf("only one side ever won a race: %v", raced)
	}
	e.checkInvariants()
}

func TestRemovedNodeReleasesJobs(t *testing.T) {
	e := newEnv(t)
	suspect, noRetrySuspect := e.enqueue(NewJob{}), e.enqueue(NewJob{Spec: never})
	old, noRetryOld := e.start(suspect, "n1"), e.start(noRetrySuspect, "n1")
	e.advance(model.LeasePeriod)
	started, noRetry := e.enqueue(NewJob{}), e.enqueue(NewJob{Spec: never})
	lease := e.start(started, "n1")
	e.start(noRetry, "n1")
	e.wantAttempt(old, "suspect", "")
	e.wantAttempt(noRetryOld, "suspect", "")
	e.wantAttempt(lease, "started", "")

	e.must(e.s.RemoveNode(t.Context(), "n1"))
	for _, l := range []string{old, noRetryOld, lease} {
		e.wantAttempt(l, "done", "node_lost")
	}
	e.wantJob(suspect, "queued")
	e.wantJob(started, "queued")
	e.wantJob(noRetrySuspect, "infra_failed")
	e.wantJob(noRetry, "infra_failed")
	e.start(started, "n2")
	e.start(suspect, "n2")
	e.wantJob(started, "running")
	e.wantJob(suspect, "running")
}

// An assignment nobody confirmed never ran, so losing its node costs nothing,
// not even to a job that must not be retried.
func TestRemovedNodeWithUnconfirmedAssignment(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{Spec: never})
	lease := e.assign(id, "n1")
	e.must(e.s.RemoveNode(t.Context(), "n1"))
	e.wantAttempt(lease, "superseded", "")
	e.wantJob(id, "queued")
	if n := e.attempt(e.start(id, "n2")).Number; n != 1 {
		t.Errorf("number = %d", n)
	}
}

// Closing a suspect attempt leaves a concurrent assignment alone.
func TestRemovedSuspectNodeKeepsOtherAssignment(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	old := e.start(id, "n1")
	e.advance(time.Minute)
	lease := e.assign(id, "n2")
	e.must(e.s.RemoveNode(t.Context(), "n1"))
	e.wantAttempt(old, "done", "node_lost")
	e.wantAttempt(lease, "assigned", "")
	e.must(e.s.Confirm(t.Context(), "n2", lease))
	e.wantJob(id, "running")
}

func TestAgentStoppedIsRequeuedNotCancelled(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	lease := e.start(id, "n1")
	e.complete("n1", lease, failure(model.CauseAgentStopped))
	e.wantJob(id, "queued")
	e.wantAttempt(lease, "done", "agent_stopped")
	if at := e.job(id).Failed["n1"]; !at.Equal(e.clk.now()) {
		t.Errorf("failed at %v", at)
	}
}

func TestEveryRequeueRecordsTheNode(t *testing.T) {
	e := newEnv(t)
	for _, c := range []model.Cause{model.CauseSetup, model.CauseDisk} {
		id := e.enqueue(NewJob{})
		e.complete("n1", e.start(id, "n1"), failure(c))
		e.wantJob(id, "queued")
		if _, ok := e.job(id).Failed["n1"]; !ok {
			t.Errorf("%s: node not recorded", c)
		}
	}
}

func TestTimeoutIsNotRepeated(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	lease := e.start(id, "n1")
	e.complete("n1", lease, failure(model.CauseTimeout))
	e.wantJob(id, "infra_failed")
	e.wantAttempt(lease, "done", "timeout")
}

func TestCrashBetweenExpiryAndRequeue(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	lease := e.start(id, "n1")
	for range 24 {
		e.clk.add(5 * time.Second)
		e.sweep()
		e.reopen()
		e.checkInvariants() // running always has a live attempt
	}
	e.wantJob(id, "queued")
	e.wantAttempt(lease, "suspect", "")
}

func TestUnconfirmedAssignmentDoesNotCount(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	for range 5 {
		lease := e.assign(id, "n1")
		e.advance(25 * time.Second)
		e.wantAttempt(lease, "assigned", "")
		e.advance(5 * time.Second)
		e.wantAttempt(lease, "superseded", "node_lost")
		e.wantJob(id, "queued")
		e.wantLost(e.s.Confirm(t.Context(), "n1", lease))
	}
	if n := e.attempt(e.start(id, "n1")).Number; n != 1 {
		t.Errorf("number = %d", n)
	}
}

// expireAssignments lets n assignments in a row go unconfirmed.
func (e *env) expireAssignments(id string, n int) {
	e.t.Helper()
	for i := range n {
		e.wantJob(id, "queued")
		lease := e.assign(id, []string{"n2", "n3"}[i%2])
		e.advance(model.StartConfirm)
		e.wantAttempt(lease, "superseded", "node_lost")
	}
}

func TestTenUnconfirmedAssignmentsCloseTheJob(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	e.expireAssignments(id, 9)
	e.wantJob(id, "queued")
	e.expireAssignments(id, 1)
	e.wantJob(id, "infra_failed")
	want := model.Outcome{Cause: model.CauseNodeLost, ExitCode: model.ExitInfra, Reason: "10 nodes in a row took this job but never confirmed"}
	if o := e.job(id).Outcome; !reflect.DeepEqual(o, want) {
		t.Errorf("outcome = %+v", o)
	}
}

func TestStartRestartsTheUnconfirmedCount(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	e.expireAssignments(id, 9)
	e.complete("n1", e.start(id, "n1"), failure(model.CauseDisk))
	e.expireAssignments(id, 9)
	e.wantJob(id, "queued")
	e.expireAssignments(id, 1)
	e.wantJob(id, "infra_failed")
}

func TestOnlyExpiredAssignmentsCount(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	old := e.start(id, "n1")
	e.advance(model.LeasePeriod)
	e.expireAssignments(id, 7)
	e.assign(id, "n2") // superseded by the returning node
	if stop := e.beat("n1", old); len(stop) != 0 {
		t.Fatalf("stop = %v", stop)
	}
	e.complete("n1", old, failure(model.CauseDisk))
	e.assign(id, "n1") // superseded by the removal
	e.must(e.s.RemoveNode(t.Context(), "n1"))
	e.expireAssignments(id, 2)
	e.wantJob(id, "queued") // 9 expired, 11 assigned
	e.expireAssignments(id, 1)
	e.wantJob(id, "infra_failed")
}

func TestUnconfirmedAssignmentsSpareALiveSuspect(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	old := e.start(id, "n1")
	e.advance(model.LeasePeriod)
	e.expireAssignments(id, 12)
	e.wantJob(id, "queued")
	e.wantAttempt(old, "suspect", "")
	e.complete("n1", old, success)
	e.wantJob(id, "succeeded")
}

// Once that suspect attempt is gone, the next unconfirmed assignment is enough.
func TestUnconfirmedAssignmentsCloseAfterTheSuspect(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	e.start(id, "n1")
	e.advance(model.LeasePeriod)
	e.expireAssignments(id, 10)
	e.must(e.s.RemoveNode(t.Context(), "n1"))
	e.wantJob(id, "queued")
	e.expireAssignments(id, 1)
	e.wantJob(id, "infra_failed")
}

// Another node is tried first when one asks for work and never confirms.
func TestExpiredAssignmentRecordsTheNode(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	e.assign(id, "n1")
	if f := e.job(id).Failed; len(f) != 0 {
		t.Fatalf("failed = %v", f)
	}
	e.advance(model.StartConfirm)
	if f := e.job(id).Failed; len(f) != 1 || !f["n1"].Equal(e.clk.now()) {
		t.Errorf("failed = %v", f)
	}
}

func TestCoordinatorSleepExtendsLeases(t *testing.T) {
	e := newEnv(t)
	id, pending := e.enqueue(NewJob{}), e.enqueue(NewJob{})
	lease, unconfirmed := e.start(id, "n1"), e.assign(pending, "n2")
	before := e.attempt(lease)
	deadline := before.Deadline
	e.sleep(5 * time.Hour)
	e.sweep()
	if got, want := e.attempt(lease).Expires, e.clk.now().Add(model.LeasePeriod); !got.Equal(want) {
		t.Errorf("expires %v, want %v", got, want)
	}
	e.wantJob(id, "running")
	e.wantAttempt(lease, "started", "")
	e.wantAttempt(unconfirmed, "assigned", "")
	if got := e.attempt(lease).Deadline; !got.Equal(deadline.Add(5 * time.Hour)) {
		t.Errorf("deadline moved by %v", got.Sub(deadline))
	}
	e.advance(model.LeasePeriod) // one whole period, then it expires as usual
	e.wantAttempt(lease, "suspect", "")
}

// However often the coordinator naps, a dead node is noticed one lease period
// after it last woke up.
func TestRepeatedNapsDoNotAccumulateLease(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	lease := e.start(id, "n1")
	for range 30 {
		e.sleep(15 * time.Minute)
		e.sweep()
		e.advance(20 * time.Second)
	}
	e.wantAttempt(lease, "started", "")
	e.advance(model.LeasePeriod - 20*time.Second)
	e.wantAttempt(lease, "suspect", "")
	e.wantJob(id, "queued")
}

func TestJumpThreshold(t *testing.T) {
	const limit = 2 * model.HeartbeatEvery
	for _, gap := range []time.Duration{limit, limit + 1, -limit, -limit - 1} {
		e := newEnv(t)
		lease := e.start(e.enqueue(NewJob{}), "n1")
		before := e.attempt(lease)
		e.sleep(gap)
		e.sweep()
		wantExpires, wantDeadline := before.Expires, before.Deadline
		if gap.Abs() > limit {
			wantExpires, wantDeadline = e.clk.now().Add(model.LeasePeriod), before.Deadline.Add(gap)
		}
		if a := e.attempt(lease); !a.Expires.Equal(wantExpires) || !a.Deadline.Equal(wantDeadline) {
			t.Errorf("gap %v: expires %v, want %v; deadline %v, want %v", gap, a.Expires, wantExpires, a.Deadline, wantDeadline)
		}
	}
}

// A clock corrected by a few milliseconds now and then keeps no dead node alive.
func TestSmallStepsBackDoNotRenew(t *testing.T) {
	e := newEnv(t)
	lease := e.start(e.enqueue(NewJob{}), "n1")
	for range 2 {
		e.advance(25 * time.Second)
		e.sleep(-5 * time.Millisecond)
		e.sweep()
	}
	e.wantAttempt(lease, "suspect", "")
}

// The sweep that notices a jump expires nothing, not even what was already due.
func TestSweepAfterJumpExpiresNothing(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{Spec: config.Job{Run: "true", Timeout: time.Minute}})
	lease := e.start(id, "n1")
	for d := time.Duration(0); d < time.Minute+model.DeliveryGrace; d += model.HeartbeatEvery {
		e.clk.add(model.HeartbeatEvery)
		e.beat("n1", lease)
	}
	e.sleep(5 * time.Hour)
	e.sweep()
	e.wantAttempt(lease, "started", "")
	e.advance(5 * time.Second)
	e.wantAttempt(lease, "done", "deadline")
}

// The same correction applies when the coordinator was not running at all.
func TestRestartAfterDowntimeExtendsLeases(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	lease := e.start(id, "n1")
	e.must(e.s.Close())
	e.sleep(time.Hour)
	var err error
	e.s, err = e.open(e.path, e.clk.now)
	e.must(err)
	e.sweep()
	e.wantAttempt(lease, "started", "")
	e.wantJob(id, "running")
}

func TestHeartbeatBeforeSweepAfterSleep(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	lease := e.start(id, "n1")
	deadline := e.attempt(lease).Deadline
	e.sleep(5 * time.Hour)
	if stop := e.beat("n1", lease); len(stop) != 0 {
		t.Fatalf("stop = %v", stop)
	}
	e.sweep()
	a := e.attempt(lease)
	if want := e.clk.now().Add(model.LeasePeriod); !a.Expires.Equal(want) {
		t.Errorf("expires %v, want %v", a.Expires, want)
	}
	if !a.Deadline.Equal(deadline.Add(5 * time.Hour)) {
		t.Errorf("deadline moved by %v", a.Deadline.Sub(deadline))
	}
	e.advance(40 * time.Second)
	e.wantAttempt(lease, "started", "")
	e.advance(5 * time.Second)
	e.wantAttempt(lease, "suspect", "")
}

func TestSleepMovesWaitSince(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	e.must(e.s.SetWait(t.Context(), id, model.WaitOffline, "n1: offline"))
	before := e.job(id).WaitSince
	e.sleep(5 * time.Hour)
	e.sweep()
	if got := e.job(id).WaitSince; !got.Equal(before.Add(5 * time.Hour)) {
		t.Errorf("wait since moved by %v", got.Sub(before))
	}
}

func TestSleepDoesNotConsumeTheReturnGrace(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{Spec: never})
	lease := e.start(id, "n1")
	e.advance(time.Minute)
	e.wantAttempt(lease, "suspect", "")
	e.sleep(5 * time.Hour)
	e.sweep()
	e.advance(9 * time.Minute)
	e.wantJob(id, "running")
	e.advance(time.Minute)
	e.wantJob(id, "infra_failed")
}

func TestClockGoingBackIsHarmless(t *testing.T) {
	e := newEnv(t)
	id, failed := e.enqueue(NewJob{}), e.enqueue(NewJob{})
	lease := e.start(id, "n1")
	e.complete("n2", e.start(failed, "n2"), failure(model.CauseDisk))
	deadline := e.attempt(lease).Deadline
	e.sleep(-time.Hour)
	e.sweep()
	if got := e.attempt(lease).Deadline; !got.Equal(deadline.Add(-time.Hour)) {
		t.Errorf("deadline moved by %v", got.Sub(deadline))
	}
	if at := e.job(failed).Failed["n2"]; at.After(e.clk.now()) {
		t.Errorf("failure in the future: %v", at)
	}
	if stop := e.beat("n1", lease); len(stop) != 0 {
		t.Fatalf("stop = %v", stop)
	}
	e.advance(40 * time.Second)
	e.wantAttempt(lease, "started", "")
	e.advance(5 * time.Second)
	e.wantAttempt(lease, "suspect", "")
	e.wantJob(id, "queued")
}

func TestDeadlineClosesRenewedAttempt(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{Spec: config.Job{Run: "true", Timeout: time.Minute}})
	lease := e.start(id, "n1")
	limit := time.Minute + model.DeliveryGrace
	for d := time.Duration(0); d < limit; d += 15 * time.Second {
		e.wantAttempt(lease, "started", "")
		if stop := e.beat("n1", lease); len(stop) != 0 {
			t.Fatalf("stop = %v after %v", stop, d)
		}
		e.advance(15 * time.Second)
	}
	e.wantAttempt(lease, "done", "deadline")
	e.wantJob(id, "queued")
	if stop := e.beat("n1", lease); !slices.Equal(stop, []string{lease}) {
		t.Errorf("stop = %v", stop)
	}
	e.wantLost(e.s.Complete(t.Context(), "n1", lease, success)) // too late: the job moved on
}

func TestDeadlineClosesSuspectAttempt(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{Spec: config.Job{Run: "true", Timeout: time.Minute}})
	lease := e.start(id, "n1")
	e.advance(15 * time.Minute)
	e.wantAttempt(lease, "suspect", "")
	e.must(e.s.GiveUp(t.Context(), e.job(id), "no node"))
	e.wantJob(id, "queued") // the node may still return
	e.advance(time.Minute)
	e.wantAttempt(lease, "done", "deadline")
	e.wantJob(id, "queued")
	e.must(e.s.GiveUp(t.Context(), e.job(id), "no node"))
	e.wantJob(id, "no_node")
	if r := e.job(id).Outcome.Reason; r != "no node" {
		t.Errorf("reason = %q", r)
	}
}

func TestDefaultTimeoutSetsDeadline(t *testing.T) {
	e := newEnv(t)
	a := e.attempt(e.start(e.enqueue(NewJob{}), "n1"))
	if got := a.Deadline.Sub(a.Started); got != model.DefaultTimeout+model.DeliveryGrace {
		t.Errorf("deadline after %v", got)
	}
}

func TestRetryNever(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{Spec: never})
	lease := e.start(id, "n1")
	notAssignable := func() {
		t.Helper()
		if _, err := e.s.Assign(t.Context(), id, "n2"); !errors.Is(err, ErrNotQueued) {
			t.Fatalf("assign: %v", err)
		}
	}
	e.advance(model.LeasePeriod)
	e.wantAttempt(lease, "suspect", "")
	e.wantJob(id, "running")
	notAssignable()
	e.advance(5 * time.Minute)
	if stop := e.beat("n1", lease); len(stop) != 0 {
		t.Fatalf("stop = %v", stop)
	}
	e.wantAttempt(lease, "started", "")

	e.advance(model.LeasePeriod)
	e.wantAttempt(lease, "suspect", "") // the grace period starts over
	e.advance(model.NeverRetryGrace - 5*time.Second)
	e.wantJob(id, "running")
	notAssignable()
	e.advance(5 * time.Second)
	e.wantAttempt(lease, "done", "node_lost")
	e.wantJob(id, "infra_failed")
}

// lastAttempt returns a job whose third and last attempt runs on n3.
func lastAttempt(e *env) (id, lease string) {
	id = e.enqueue(NewJob{})
	e.complete("n1", e.start(id, "n1"), failure(model.CauseDisk))
	e.start(id, "n2")
	e.advance(time.Minute) // lost, and superseded by the next attempt
	return id, e.start(id, "n3")
}

func TestLastAttemptIsNotReplaced(t *testing.T) {
	e := newEnv(t)
	id, lease := lastAttempt(e)
	if n := e.attempt(lease).Number; n != model.MaxAttempts {
		t.Fatalf("number = %d", n)
	}
	e.advance(model.LeasePeriod)
	e.wantAttempt(lease, "suspect", "")
	e.wantJob(id, "running")
	if _, err := e.s.Assign(t.Context(), id, "n1"); !errors.Is(err, ErrNotQueued) {
		t.Fatalf("assign: %v", err)
	}
	e.advance(model.NeverRetryGrace)
	e.wantAttempt(lease, "done", "node_lost")
	e.wantJob(id, "infra_failed")
}

func TestLastAttemptResumes(t *testing.T) {
	e := newEnv(t)
	id, lease := lastAttempt(e)
	e.advance(5 * time.Minute)
	e.wantAttempt(lease, "suspect", "")
	if stop := e.beat("n3", lease); len(stop) != 0 {
		t.Fatalf("stop = %v", stop)
	}
	e.wantAttempt(lease, "started", "")
	e.complete("n3", lease, success)
	e.wantJob(id, "succeeded")
}

// A final delivery from a suspect node wins over an assignment nobody confirmed.
func TestSuspectFinalDeliverySupersedesAssignment(t *testing.T) {
	for want, o := range map[model.JobState]model.Outcome{
		model.JobSucceeded: success,
		model.JobFailed:    failure(model.CauseCommand),
	} {
		e := newEnv(t)
		id := e.enqueue(NewJob{})
		old := e.start(id, "n1")
		e.advance(time.Minute)
		lease := e.assign(id, "n2")
		e.complete("n1", old, o)
		e.wantJob(id, want)
		e.wantAttempt(lease, "superseded", "")
		e.wantLost(e.s.Confirm(t.Context(), "n2", lease))
		if j := e.job(id); j.State != want || !reflect.DeepEqual(j.Outcome, o) || j.NodeID != "n1" {
			t.Errorf("job = %+v", j)
		}
	}
}

// A delivery that would only requeue the job leaves the assignment in place.
func TestSuspectRequeuedDeliveryKeepsAssignment(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	old := e.start(id, "n1")
	e.advance(time.Minute)
	lease := e.assign(id, "n2")
	e.complete("n1", old, failure(model.CauseDisk))
	e.wantJob(id, "queued")
	e.wantAttempt(old, "done", "disk")
	e.wantAttempt(lease, "assigned", "")
	e.must(e.s.Confirm(t.Context(), "n2", lease))
	e.wantJob(id, "running")
	if n := e.attempt(lease).Number; n != 2 {
		t.Errorf("number = %d", n)
	}
}

func TestSupersededAttemptCountsAsNodeLost(t *testing.T) {
	e := newEnv(t)
	id, lease := lastAttempt(e) // disk, then superseded
	e.complete("n3", lease, failure(model.CauseMemory))
	e.wantJob(id, "infra_failed")
}

func TestCompleteTwiceIsIdempotent(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	lease := e.start(id, "n1")
	e.complete("n1", lease, success)
	before := e.job(id)
	e.clk.add(time.Second)
	e.complete("n1", lease, success)
	if j := e.job(id); !j.Finished.Equal(before.Finished) || !reflect.DeepEqual(j.Outcome, before.Outcome) {
		t.Errorf("job changed: %+v", j)
	}
	e.wantLost(e.s.Complete(t.Context(), "n1", lease, failure(model.CauseCommand)))
	e.wantJob(id, "succeeded")

	// A repeated delivery must not touch the attempt that came after it.
	id = e.enqueue(NewJob{})
	lease = e.start(id, "n1")
	e.complete("n1", lease, failure(model.CauseDisk))
	e.start(id, "n2")
	e.complete("n1", lease, failure(model.CauseDisk))
	e.wantJob(id, "running")
}

func TestLeaseBelongsToItsNode(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	id := e.enqueue(NewJob{})
	lease := e.assign(id, "n1")
	e.wantLost(e.s.Confirm(ctx, "n2", lease))
	e.wantLost(e.s.Complete(ctx, "n1", lease, success)) // not confirmed yet
	_, err := e.s.CheckLease(ctx, "n1", lease)
	e.wantLost(err)
	e.must(e.s.Confirm(ctx, "n1", lease))
	started := e.attempt(lease)
	e.clk.add(time.Second)
	e.must(e.s.Confirm(ctx, "n1", lease)) // the first answer was lost
	if a := e.attempt(lease); a != started {
		t.Errorf("second confirm changed %+v to %+v", started, a)
	}
	e.wantLost(e.s.Complete(ctx, "n2", lease, success))
	_, err = e.s.CheckLease(ctx, "n2", lease)
	e.wantLost(err)
	if stop := e.beat("n2", lease, "unknown"); !slices.Equal(stop, []string{lease, "unknown"}) {
		t.Errorf("stop = %v", stop)
	}
	e.wantLost(e.s.Confirm(ctx, "n1", "unknown"))
	e.wantLost(e.s.Complete(ctx, "n1", "unknown", success))
	e.wantJob(id, "running")
}

func TestConfirmRepeatedWhileSuspect(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	lease := e.start(id, "n1")
	e.advance(time.Minute)
	e.must(e.s.Confirm(t.Context(), "n1", lease))
	e.wantAttempt(lease, "suspect", "")
	e.beat("n1", lease)
	e.wantJob(id, "running")
}

func TestAssignNeedsQueuedJob(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	id := e.enqueue(NewJob{})
	a, err := e.s.Assign(ctx, id, "n1")
	e.must(err)
	if len(a.Lease) != 32 || a.Number != 0 || a.State != model.AttemptAssigned ||
		!a.Expires.Equal(e.clk.now().Add(model.StartConfirm)) {
		t.Errorf("attempt = %+v", a)
	}
	if _, err := e.s.Assign(ctx, id, "n2"); !errors.Is(err, ErrNotQueued) {
		t.Errorf("second assignment: %v", err)
	}
	if q, _ := e.s.Queued(ctx); len(q) != 0 {
		t.Errorf("assigned job still offered: %v", q)
	}
	if _, err := e.s.Assign(ctx, "404", "n1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown job: %v", err)
	}
	other := e.enqueue(NewJob{})
	if _, err := e.s.Assign(ctx, other, "gone"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown node: %v", err)
	}
}

// The coordinator closes these jobs itself. Their exit code is the one the user gets.
func TestExitCodeOfJobsClosedHere(t *testing.T) {
	e := newEnv(t)
	check := func(id string, state model.JobState, code int) {
		t.Helper()
		e.wantJob(id, state)
		if o := e.job(id).Outcome; o.Success || o.ExitCode != code {
			t.Errorf("%s, %s: %+v, want exit code %d", state, o.Reason, o, code)
		}
	}
	cancelled, given := e.enqueue(NewJob{}), e.enqueue(NewJob{})
	e.must(e.s.Cancel(t.Context(), cancelled))
	check(cancelled, "cancelled", model.ExitJobFailed)
	e.must(e.s.GiveUp(t.Context(), e.job(given), "no node"))
	check(given, "no_node", model.ExitNoNode)

	removed := e.enqueue(NewJob{Spec: never})
	e.start(removed, "n1")
	e.must(e.s.RemoveNode(t.Context(), "n1"))
	check(removed, "infra_failed", model.ExitInfra)

	silent := e.enqueue(NewJob{Spec: never})
	e.start(silent, "n2")
	e.advance(model.LeasePeriod + model.NeverRetryGrace)
	check(silent, "infra_failed", model.ExitInfra)

	late := e.enqueue(NewJob{Spec: config.Job{Run: "true", Retry: "never", Timeout: time.Second}})
	lease := e.start(late, "n3")
	for range 31 {
		e.advance(30 * time.Second)
		e.beat("n3", lease)
	}
	check(late, "infra_failed", model.ExitInfra)
	if o := e.job(late).Outcome; o.Cause != model.CauseDeadline {
		t.Errorf("got %+v", o)
	}
}

func TestCancelQueued(t *testing.T) {
	e := newEnv(t)
	id, assigned := e.enqueue(NewJob{}), e.enqueue(NewJob{})
	lease := e.assign(assigned, "n1")
	for _, id := range []string{id, assigned} {
		e.must(e.s.Cancel(t.Context(), id))
		e.wantJob(id, "cancelled")
	}
	e.wantLost(e.s.Confirm(t.Context(), "n1", lease))
	if err := e.s.Cancel(t.Context(), "404"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown job: %v", err)
	}
}

func TestCancelRunningStopsAtNextHeartbeat(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	lease := e.start(id, "n1")
	e.must(e.s.Cancel(t.Context(), id))
	e.wantJob(id, "cancelled")
	if stop := e.beat("n1", lease); !slices.Equal(stop, []string{lease}) {
		t.Errorf("stop = %v", stop)
	}
	e.wantLost(e.s.Complete(t.Context(), "n1", lease, success))
	e.wantJob(id, "cancelled")
}

func TestCancelFinishedDoesNothing(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	e.complete("n1", e.start(id, "n1"), success)
	e.must(e.s.Cancel(t.Context(), id))
	e.must(e.s.GiveUp(t.Context(), e.job(id), "late"))
	e.must(e.s.SetWait(t.Context(), id, model.WaitBusy, "late"))
	e.wantJob(id, "succeeded")
	if j := e.job(id); !reflect.DeepEqual(j.Outcome, success) || j.WaitReason != "" {
		t.Errorf("job = %+v", j)
	}
}

func TestSetWaitKeepsItsClock(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	id := e.enqueue(NewJob{})
	created := e.clk.now()
	e.clk.add(10 * time.Second)
	e.must(e.s.SetWait(ctx, id, model.WaitResources, "n1: load 20"))
	since := e.clk.now()
	e.clk.add(10 * time.Second)
	e.must(e.s.SetWait(ctx, id, model.WaitResources, "n1: load 21"))
	j := e.job(id)
	if !j.Created.Equal(created) || !j.WaitSince.Equal(since) || j.WaitReason != "n1: load 21" {
		t.Errorf("job = %+v", j)
	}
	e.must(e.s.SetWait(ctx, id, model.WaitBusy, "n1: busy"))
	if j := e.job(id); !j.WaitSince.Equal(e.clk.now()) || j.Wait != model.WaitBusy {
		t.Errorf("job = %+v", j)
	}
	if err := e.s.SetWait(ctx, "404", model.WaitBusy, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown job: %v", err)
	}
	e.complete("n1", e.start(id, "n1"), failure(model.CauseDisk))
	if j := e.job(id); j.Wait != model.WaitNone || !j.WaitSince.Equal(e.clk.now()) {
		t.Errorf("wait survived a run: %+v", j)
	}
}

func TestGiveUp(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	lease := e.assign(id, "n1")
	e.must(e.s.GiveUp(t.Context(), e.job(id), "no node"))
	e.wantJob(id, "queued")
	e.must(e.s.Confirm(t.Context(), "n1", lease))
	e.must(e.s.GiveUp(t.Context(), e.job(id), "no node"))
	e.wantJob(id, "running")
	if err := e.s.GiveUp(t.Context(), model.Job{ID: "404"}, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown job: %v", err)
	}
}

func TestIdempotencyKey(t *testing.T) {
	e := newEnv(t)
	enqueue := func(submitter string) (string, bool) {
		t.Helper()
		id, existed, err := e.s.Enqueue(t.Context(), NewJob{IdempotencyKey: "k", Submitter: submitter, Fresh: true})
		e.must(err)
		return id, existed
	}
	id, existed := enqueue("a")
	if existed {
		t.Fatal("first submission existed")
	}
	if again, existed := enqueue("a"); again != id || !existed {
		t.Errorf("repeat = %s, %v", again, existed)
	}
	if other, existed := enqueue("b"); other == id || existed {
		t.Error("key shared between submitters")
	}
	e.complete("n1", e.start(id, "n1"), success)
	e.clk.add(24*time.Hour - time.Second)
	if again, existed := enqueue("a"); again != id || !existed {
		t.Errorf("after the end = %s, %v", again, existed)
	}
	e.clk.add(time.Second)
	if later, existed := enqueue("a"); later == id || existed {
		t.Error("key still valid after 24 h")
	}
}

func TestSameContentSameSubmitterShares(t *testing.T) {
	e := newEnv(t)
	enqueue := func(j NewJob) (string, bool) {
		t.Helper()
		id, existed, err := e.s.Enqueue(t.Context(), j)
		e.must(err)
		return id, existed
	}
	id, _ := enqueue(NewJob{Key: "k", Submitter: "a"})
	if got, existed := enqueue(NewJob{Key: "k", Submitter: "a"}); got != id || !existed {
		t.Errorf("same submitter = %s, %v", got, existed)
	}
	if got, existed := enqueue(NewJob{Key: "k", Submitter: "b"}); got == id || existed {
		t.Error("shared with another submitter")
	}
	if got, existed := enqueue(NewJob{Key: "k", Submitter: "a", Fresh: true}); got == id || existed {
		t.Error("fresh job shared")
	}
	if a, _ := enqueue(NewJob{Submitter: "a"}); a == id {
		t.Error("empty key shared")
	} else if b, existed := enqueue(NewJob{Submitter: "a"}); b == a || existed {
		t.Error("empty keys shared")
	}
	e.must(e.s.Cancel(t.Context(), id))
	if got, _ := enqueue(NewJob{Key: "k", Submitter: "a"}); got == id {
		t.Error("shared a finished job")
	}
}

func TestEnqueueKeepsEveryField(t *testing.T) {
	e := newEnv(t)
	in := NewJob{Project: "example", Name: "test", SnapshotID: "s1", Key: "k", Submitter: "a", Source: "/src",
		Setup: "make deps", ForcedNode: "n2", Fresh: true, Spec: config.Job{Run: "go test", Timeout: time.Minute}}
	first := e.enqueue(in)
	j := e.job(first)
	if j.Project != in.Project || j.Name != in.Name || j.SnapshotID != in.SnapshotID || j.Key != in.Key ||
		j.Submitter != in.Submitter || j.Source != in.Source || j.Setup != in.Setup || j.ForcedNode != in.ForcedNode ||
		!j.Fresh || j.Spec.Run != in.Spec.Run || j.Spec.Timeout != in.Spec.Timeout || !j.WaitSince.Equal(e.clk.now()) {
		t.Errorf("job = %+v", j)
	}
	second := e.enqueue(NewJob{})
	q, err := e.s.Queued(t.Context())
	e.must(err)
	if len(q) != 2 || q[0].ID != first || q[1].ID != second {
		t.Errorf("queue = %v", q)
	}
	if _, err := e.s.Job(t.Context(), "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown job: %v", err)
	}
	if _, err := e.s.Attempt(t.Context(), "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown attempt: %v", err)
	}
}

func TestJobIDsAreCanonical(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	if id := e.enqueue(NewJob{}); id != "1" {
		t.Fatalf("id = %q", id)
	}
	for _, id := range []string{"01", " 1", "1 ", "+1", "1.0", "1e0", "-1", "0", "", "x", "2", "99999999999999999999"} {
		_, jobErr := e.s.Job(ctx, id)
		_, attemptsErr := e.s.Attempts(ctx, id)
		_, assignErr := e.s.Assign(ctx, id, "n1")
		for call, err := range map[string]error{
			"Job": jobErr, "Attempts": attemptsErr, "Assign": assignErr,
			"SetWait": e.s.SetWait(ctx, id, model.WaitBusy, "x"),
			"GiveUp":  e.s.GiveUp(ctx, model.Job{ID: id}, "x"),
			"Cancel":  e.s.Cancel(ctx, id),
		} {
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("%s(%q): %v", call, id, err)
			}
		}
	}
	e.wantJob("1", "queued")
	if a, err := e.s.Attempts(ctx, "1"); err != nil || len(a) != 0 {
		t.Errorf("attempts = %v, %v", a, err)
	}
}

func TestLiveSnapshots(t *testing.T) {
	e := newEnv(t)
	e.complete("n1", e.start(e.enqueue(NewJob{SnapshotID: "old"}), "n1"), success)
	e.clk.add(time.Hour)
	since := e.clk.now()
	e.complete("n1", e.start(e.enqueue(NewJob{SnapshotID: "recent"}), "n1"), success)
	e.enqueue(NewJob{SnapshotID: "queued"})
	e.start(e.enqueue(NewJob{SnapshotID: "running"}), "n1")
	got, err := e.s.LiveSnapshots(t.Context(), since)
	e.must(err)
	if len(got) != 3 || !got["recent"] || !got["queued"] || !got["running"] {
		t.Errorf("live = %v", got)
	}
}

// SQLite itself refuses a second live attempt of the same kind.
func TestSchemaRefusesTwoLiveAttempts(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	e.start(id, "n1")
	for _, state := range []string{"started", "suspect"} {
		if _, err := e.s.db.Exec(`INSERT INTO attempts (lease, job_id, node_id, number, state, assigned, started, expires)
			VALUES ('x', ?, 'n2', 2, ?, 1, 1, 1)`, id, state); err == nil {
			t.Errorf("second %s attempt accepted", state)
		}
	}
	id = e.enqueue(NewJob{})
	e.assign(id, "n1")
	if _, err := e.s.db.Exec(`INSERT INTO attempts (lease, job_id, node_id, state, assigned, expires)
		VALUES ('x', ?, 'n2', 'assigned', 1, 1)`, id); err == nil {
		t.Error("second assigned attempt accepted")
	}
}

func TestExistingNeverInserts(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	j := NewJob{Project: "example", Name: "test", Submitter: "api", Key: "k", IdempotencyKey: "i", Spec: config.Job{Run: "true"}}
	check := func(when string, j NewJob, want string) {
		t.Helper()
		id, err := e.s.Existing(ctx, j)
		if id != want || errors.Is(err, ErrNotFound) != (want == "") || (want != "" && err != nil) {
			t.Errorf("%s: %q, %v; want %q", when, id, err, want)
		}
	}
	check("before the submission", j, "")
	if queued, running, err := e.s.Counts(ctx); err != nil || queued+running != 0 {
		t.Fatalf("Existing added a job: %d, %d, %v", queued, running, err)
	}
	id := e.enqueue(j)
	content, fresh, repeat := j, j, j
	content.IdempotencyKey = ""
	fresh.IdempotencyKey, fresh.Fresh = "", true
	repeat.Key = "other"
	check("same content, queued", content, id)
	lease := e.start(id, "n1")
	check("same content, running", content, id)
	check("fresh", fresh, "")
	e.complete("n1", lease, success)
	check("same content, finished", content, "")
	check("same idempotency key, finished", repeat, id)
	other := repeat
	other.Submitter = "someone"
	check("another submitter", other, "")
}

func TestCountsFollowJobStates(t *testing.T) {
	e := newEnv(t)
	check := func(when string, queued, running int) {
		t.Helper()
		if q, r, err := e.s.Counts(t.Context()); q != queued || r != running || err != nil {
			t.Errorf("%s: %d queued, %d running, %v; want %d, %d", when, q, r, err, queued, running)
		}
	}
	id := e.enqueue(NewJob{})
	check("queued", 1, 0)
	lease := e.assign(id, "n1")
	check("unconfirmed assignment", 1, 0)
	e.must(e.s.Confirm(t.Context(), "n1", lease))
	check("started", 0, 1)
	kept := e.enqueue(NewJob{Spec: config.Job{Run: "true", Retry: config.RetryNever}})
	e.start(kept, "n2")
	check("both started", 0, 2)
	e.advance(model.LeasePeriod)
	// Both attempts are suspect; only the job that may run again is queued.
	if a, b := e.job(id).State, e.job(kept).State; a != model.JobQueued || b != model.JobRunning {
		t.Fatalf("states %s, %s", a, b)
	}
	check("both suspect", 1, 1)
	e.must(e.s.Cancel(t.Context(), id))
	check("one cancelled", 0, 1)
}

func TestGiveUpOnlyAsDecided(t *testing.T) {
	for name, change := range map[string]func(*env, string){
		"the clock jumps now": func(e *env, _ string) { e.sleep(time.Hour) },
		"the jump was corrected by another write": func(e *env, _ string) {
			e.sleep(time.Hour)
			e.beat("n2")
		},
		"the clock goes back": func(e *env, _ string) { e.sleep(-time.Hour) },
		"another class":       func(e *env, id string) { e.must(e.s.SetWait(e.t.Context(), id, model.WaitBusy, "x")) },
		"it ran meanwhile": func(e *env, id string) {
			e.clk.add(time.Second)
			e.complete("n1", e.start(id, "n1"), failure(model.CauseDisk))
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			id := e.enqueue(NewJob{})
			e.must(e.s.SetWait(t.Context(), id, model.WaitOffline, "offline"))
			decided := e.job(id)
			change(e, id)
			e.must(e.s.GiveUp(t.Context(), decided, "no node"))
			e.wantJob(id, "queued")
			e.must(e.s.GiveUp(t.Context(), e.job(id), "no node"))
			e.wantJob(id, "no_node")
		})
	}
}

// An outcome recorded before it said anything about tests is still readable,
// and its delivery can still be repeated.
func TestOutcomeOfAnEarlierVersion(t *testing.T) {
	e := newEnv(t)
	id := e.enqueue(NewJob{})
	lease := e.start(id, "n1")
	old := model.Outcome{Cause: model.CauseCommand, ExitCode: 1, Stage: "verify", Summary: "2 tests executed, 1 failed, 0 skipped"}
	e.complete("n1", lease, old)
	const recorded = `{"success":false,"cause":"command","exit_code":1,"stage":"verify","summary":"2 tests executed, 1 failed, 0 skipped"}`
	for _, table := range []string{"jobs", "attempts"} {
		_, err := e.s.db.Exec("UPDATE "+table+" SET outcome = ?", recorded)
		e.must(err)
	}
	e.reopen()
	if j := e.job(id); !reflect.DeepEqual(j.Outcome, old) || j.State != model.JobFailed {
		t.Errorf("%+v", j)
	}
	e.complete("n1", lease, old)
}
