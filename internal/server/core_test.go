package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/snapshot"
	"github.com/lorexoff/stormo/internal/store"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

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
	t      *testing.T
	c      *Core
	clk    *clock
	dir    string
	tokens map[string]string
}

func newEnv(t *testing.T, nodes ...string) *env {
	t.Helper()
	e := &env{t: t, dir: filepath.Join(t.TempDir(), "data"), tokens: map[string]string{},
		clk: &clock{t: time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)}}
	e.open()
	t.Cleanup(func() { e.c.Close() })
	for _, n := range nodes {
		token, err := e.c.AddNode(t.Context(), n, false)
		e.must(err)
		e.tokens[n] = token
		e.beat(n)
	}
	return e
}

func (e *env) config() Config {
	return Config{DataDir: e.dir, APIToken: apiToken, Now: e.clk.now, Unsynced: true,
		Log: slog.New(slog.NewTextHandler(e.t.Output(), nil))}
}

func (e *env) open() {
	e.t.Helper()
	var err error
	e.c, err = NewCore(e.config())
	e.must(err)
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

// run keeps the scheduler going until the test ends.
func (e *env) run() {
	ctx, cancel := context.WithCancel(e.t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = e.c.Run(ctx) }()
	e.t.Cleanup(func() { cancel(); <-done })
}

func healthy() model.NodeInfo {
	return model.NodeInfo{OS: []string{"macos"}, CPUs: 10, RAMBytes: 16 << 30, RAMFree: 8 << 30, DiskFree: 100 << 30}
}

func (e *env) beat(node string, projects ...string) {
	e.t.Helper()
	_, err := e.c.Heartbeat(e.t.Context(), node, api.HeartbeatRequest{Info: healthy(), Projects: projects})
	e.must(err)
}

func (e *env) beatWith(node string, change func(*model.NodeInfo), held ...string) api.HeartbeatResponse {
	e.t.Helper()
	info := healthy()
	change(&info)
	r, err := e.c.Heartbeat(e.t.Context(), node, api.HeartbeatRequest{Info: info, Held: held})
	e.must(err)
	return r
}

func sha(content string) string {
	h := sha256.Sum256([]byte(content))
	return hex.EncodeToString(h[:])
}

func manifest(content string) snapshot.Manifest {
	return snapshot.Manifest{Entries: []snapshot.Entry{{Path: "a.txt", Mode: 0o644, Size: int64(len(content)), SHA256: sha(content)}}}
}

func (e *env) snapshot(content string) string {
	e.t.Helper()
	r, err := e.c.PutSnapshot(manifest(content))
	e.must(err)
	for _, m := range r.Missing {
		e.must(e.c.PutBlob(m, strings.NewReader(content)))
	}
	return r.ID
}

func (e *env) request(name string) api.SubmitRequest {
	return api.SubmitRequest{Project: "example", Name: name, SnapshotID: e.snapshot("x"),
		Spec: config.Job{Run: "true", Weight: config.WeightHeavy}}
}

func (e *env) submit(r api.SubmitRequest) string {
	e.t.Helper()
	res, err := e.c.Submit(e.t.Context(), "api", r)
	e.must(err)
	return res.ID
}

func (e *env) job(id string) api.JobView {
	e.t.Helper()
	v, err := e.c.Job(e.t.Context(), id)
	e.must(err)
	return v
}

func (e *env) tryPoll(node string) *api.Assignment {
	e.t.Helper()
	a, err := e.c.TryPoll(e.t.Context(), node)
	e.must(err)
	return a
}

// start gives the next job to the node and confirms it.
func (e *env) start(node string) string {
	e.t.Helper()
	a := e.tryPoll(node)
	if a == nil {
		e.t.Fatalf("nothing for %s", node)
	}
	e.must(e.c.Confirm(e.t.Context(), node, a.Lease))
	return a.Lease
}

type polled struct {
	node string
	a    *api.Assignment
	err  error
}

// poll opens requests for work and returns once all are waiting.
func (e *env) poll(ctx context.Context, nodes ...string) <-chan polled {
	e.t.Helper()
	out := make(chan polled, len(nodes))
	for _, n := range nodes {
		go func() {
			a, err := e.c.Poll(ctx, n)
			out <- polled{n, a, err}
		}()
	}
	e.eventually("the nodes to wait", func() bool {
		return !slices.ContainsFunc(nodes, func(n string) bool { return !e.c.ready(n) })
	})
	return out
}

func (e *env) eventually(what string, ok func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatalf("waited too long for %s", what)
		}
	}
}

func receive(t *testing.T, ch <-chan polled) polled {
	t.Helper()
	select {
	case p := <-ch:
		return p
	case <-time.After(10 * time.Second):
		t.Fatal("poll did not return")
		return polled{}
	}
}

func exitCode(err error) int {
	var r *Refusal
	if errors.As(err, &r) {
		return r.ExitCode
	}
	return -1
}

func (e *env) refused(r api.SubmitRequest, code int, reason string) {
	e.t.Helper()
	_, err := e.c.Submit(e.t.Context(), "api", r)
	if exitCode(err) != code || !strings.Contains(err.Error(), reason) {
		e.t.Errorf("err = %v, want exit code %d and %q", err, code, reason)
	}
	if queued, _, err := e.c.store.Counts(e.t.Context()); queued != 0 || err != nil {
		e.t.Errorf("%d jobs queued, %v", queued, err)
	}
}

func TestSubmitWakesWaitingNode(t *testing.T) {
	e := newEnv(t, "n1")
	r := e.request("test")
	e.run()
	got := e.poll(t.Context(), "n1")
	start := time.Now()
	id := e.submit(r)
	p := receive(t, got)
	if took := time.Since(start); took > 100*time.Millisecond {
		t.Errorf("took %v", took)
	}
	if p.err != nil || p.a == nil || p.a.Job.ID != id || p.a.Job.NodeID != "n1" || p.a.Job.Spec.Run != "true" {
		t.Fatalf("got %+v", p)
	}
}

func TestBestNodeGetsTheJob(t *testing.T) {
	e := newEnv(t, "n1", "n2")
	e.beat("n1", "example", "example@ana") // ready for others than the access of the job
	e.beat("n2", "example@api")
	r := e.request("test")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	e.run()
	got := e.poll(ctx, "n1", "n2")
	e.submit(r)
	if p := receive(t, got); p.node != "n2" || p.a == nil {
		t.Fatalf("got %+v", p)
	}
	cancel()
	if p := receive(t, got); p.node != "n1" || p.a != nil || p.err != nil {
		t.Fatalf("got %+v", p)
	}
}

func TestLostPollResponseIsRecovered(t *testing.T) {
	e := newEnv(t, "n1", "n2")
	id := e.submit(e.request("test"))
	ctx, cancel := context.WithCancel(t.Context())
	got := e.poll(ctx, "n1")
	e.must(e.c.Dispatch(t.Context()))
	cancel()
	receive(t, got) // nobody reads this answer

	if a := e.tryPoll("n2"); a != nil {
		t.Fatalf("assigned twice: %+v", a)
	}
	e.clk.add(model.StartConfirm)
	e.must(e.c.Tick(t.Context()))
	if a := e.tryPoll("n1"); a != nil {
		t.Fatalf("back to the node that never confirmed: %+v", a)
	}
	e.start("n2")
	attempts := e.job(id).Attempts
	if last := attempts[len(attempts)-1]; len(attempts) != 2 || last.NodeID != "n2" || last.Number != 1 {
		t.Fatalf("got %+v", attempts)
	}
}

func TestNoCapableNodeIsRefusedAtSubmit(t *testing.T) {
	e := newEnv(t, "n1")
	r := e.request("test")
	r.Spec.Needs.OS = []string{"linux"}
	e.refused(r, model.ExitNoNode, "n1: needs linux, offers macos")
	r = e.request("test")
	r.ForcedNode = "n9"
	e.refused(r, model.ExitNoNode, "node n9 is not registered")

	// A node that cannot take it now, but could, is no reason to refuse.
	e.must(e.c.SetDrained(t.Context(), "n1", true))
	e.submit(e.request("test"))
}

func TestInvalidSpecIsRefused(t *testing.T) {
	e := newEnv(t, "n1")
	for name, change := range map[string]func(*api.SubmitRequest){
		"invalid project name": func(r *api.SubmitRequest) { r.Project = "../x" },
		"invalid job name":     func(r *api.SubmitRequest) { r.Name = "a/b" },
		"needs run or suite":   func(r *api.SubmitRequest) { r.Spec.Run = "" },
		"unknown weight":       func(r *api.SubmitRequest) { r.Spec.Weight = "huge" },
		"uses service redis":   func(r *api.SubmitRequest) { r.Spec.Env = map[string]string{"A": "{{redis.port}}"} },
		"not a SHA-256":        func(r *api.SubmitRequest) { r.SnapshotID = "../../x" },
	} {
		r := e.request("test")
		change(&r)
		e.refused(r, model.ExitConfig, name)
	}
	r := e.request("services")
	r.Spec.Needs.Services = []string{"postgres"}
	e.refused(r, model.ExitNoNode, "docker missing")
	r = e.request("suite")
	r.Spec.Run, r.Spec.Suite = "", &config.Suite{Type: "pnpm-packages", Filter: []string{"./apps/*"}}
	e.submit(r)
}

func TestSnapshotMustBeComplete(t *testing.T) {
	e := newEnv(t, "n1")
	r := e.request("test")
	r.SnapshotID = sha("never uploaded")
	e.refused(r, model.ExitInfra, "not uploaded")
	s, err := e.c.PutSnapshot(manifest("half"))
	e.must(err)
	r.SnapshotID = s.ID
	e.refused(r, model.ExitInfra, "1 file")
	e.must(e.c.PutBlob(s.Missing[0], strings.NewReader("half")))
	e.submit(r)
}

func TestRepeatedSubmitIsNeverRefused(t *testing.T) {
	e := newEnv(t, "n1")
	r := e.request("test")
	r.IdempotencyKey = sha("once")[:32]
	id := e.submit(r)
	e.must(e.c.RemoveNode(t.Context(), "n1"))
	e.must(os.RemoveAll(filepath.Join(e.dir, "archive", "blobs")))
	res, err := e.c.Submit(t.Context(), "api", r)
	if err != nil || res != (api.SubmitResponse{ID: id, Existed: true}) {
		t.Fatalf("got %+v, %v", res, err)
	}
	// The same content without the key finds it too, while it is queued.
	r.IdempotencyKey = ""
	if res, err := e.c.Submit(t.Context(), "api", r); err != nil || res.ID != id {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func TestKeyCoversTheWholeRequest(t *testing.T) {
	e := newEnv(t, "n1")
	base := e.request("test")
	id := e.submit(base)
	other := e.snapshot("y")
	for name, change := range map[string]func(*api.SubmitRequest){
		"project":  func(r *api.SubmitRequest) { r.Project = "example2" },
		"name":     func(r *api.SubmitRequest) { r.Name = "test2" },
		"snapshot": func(r *api.SubmitRequest) { r.SnapshotID = other },
		"setup":    func(r *api.SubmitRequest) { r.Setup = "make" },
		"node":     func(r *api.SubmitRequest) { r.ForcedNode = "n1" },
		"spec":     func(r *api.SubmitRequest) { r.Spec.Env = map[string]string{"A": "b"} },
		"fresh":    func(r *api.SubmitRequest) { r.Fresh = true },
	} {
		r := base
		change(&r)
		if got := e.submit(r); got == id {
			t.Errorf("another %s gives the same job", name)
		}
	}
	base.Source = sha("another worktree")[:32]
	if got := e.submit(base); got != id {
		t.Errorf("same content: job %s, want %s", got, id)
	}
}

func TestIdenticalSubmissionsRaceToOneJob(t *testing.T) {
	e := newEnv(t, "n1")
	r := e.request("test")
	for round := range 20 {
		r.Setup = strings.Repeat("x", round)
		const callers = 8
		var wg sync.WaitGroup
		results := make([]api.SubmitResponse, callers)
		errs := make([]error, callers)
		begin := make(chan struct{})
		for i := range callers {
			wg.Go(func() {
				<-begin
				results[i], errs[i] = e.c.Submit(t.Context(), "api", r)
			})
		}
		close(begin)
		wg.Wait()
		e.must(errors.Join(errs...))
		added := 0
		for _, res := range results {
			if !res.Existed {
				added++
			}
			if res.ID != results[0].ID {
				t.Fatalf("two jobs: %+v", results)
			}
		}
		if added != 1 {
			t.Fatalf("%d submissions say they added the job", added)
		}
	}
}

func TestSecondCoordinatorIsRefused(t *testing.T) {
	e := newEnv(t)
	if c, err := NewCore(e.config()); err == nil {
		c.Close()
		t.Fatal("two coordinators on one directory")
	} else if !strings.Contains(err.Error(), "another coordinator") {
		t.Errorf("err = %v", err)
	}
	e.must(e.c.Close())
	e.open()
}

func TestDataIsPrivate(t *testing.T) {
	e := newEnv(t, "n1")
	e.submit(e.request("test"))
	lease := e.start("n1")
	e.must(e.c.writeLog(t.Context(), e.c.caller("n1"), lease, 0, []byte("x")))
	e.must(e.c.saveArtifact(t.Context(), e.c.caller("n1"), lease, "d/a", strings.NewReader("x")))
	err := filepath.WalkDir(e.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err == nil && info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is %v", p, info.Mode())
		}
		return err
	})
	e.must(err)
}

func TestWaitReasonIsVisible(t *testing.T) {
	e := newEnv(t, "n1")
	id := e.submit(e.request("test"))
	reason := func() string { return e.job(id).Job.WaitReason }
	load := func(l float64) {
		e.beatWith("n1", func(i *model.NodeInfo) { i.Load = l })
		if a := e.tryPoll("n1"); a != nil {
			t.Fatalf("assigned at load %v", l)
		}
	}
	load(20)
	if got := reason(); got != "n1: load 20.0 on 10 CPUs (limit 15.0; to lift it start the node with --max-load 1000)" {
		t.Errorf("reason = %q", got)
	}
	// A new value of the same class is shown but not written.
	load(30)
	if got := reason(); got != "n1: load 30.0 on 10 CPUs (limit 15.0; to lift it start the node with --max-load 1000)" {
		t.Errorf("reason = %q", got)
	}
	stored, err := e.c.store.Job(t.Context(), id)
	if e.must(err); !strings.Contains(stored.WaitReason, "load 20.0") || stored.Wait != model.WaitResources {
		t.Errorf("stored %q, %q", stored.Wait, stored.WaitReason)
	}

	e.must(e.c.Close())
	e.open()
	e.must(e.c.Dispatch(t.Context()))
	if got := reason(); !strings.Contains(got, "load 30.0") {
		t.Errorf("after a restart: %q", got)
	}
	e.beat("n1")
	e.start("n1")
	if got := reason(); got != "" {
		t.Errorf("running job waits for %q", got)
	}
}

func TestOneJobPerRequest(t *testing.T) {
	e := newEnv(t, "n1")
	first, second := e.submit(e.request("a")), e.submit(e.request("b"))
	a := e.tryPoll("n1")
	if a == nil || a.Job.ID != first {
		t.Fatalf("got %+v", a)
	}
	if j := e.job(second).Job; j.Wait != model.WaitBusy || j.WaitReason != "n1: already running a heavy job" {
		t.Errorf("second job waits: %q, %q", j.Wait, j.WaitReason)
	}
	s, err := e.c.Status(t.Context())
	if e.must(err); s.Queued != 2 || s.Running != 0 || len(s.Nodes) != 1 {
		t.Errorf("an unconfirmed job is still queued: %+v", s)
	}
	e.must(e.c.Confirm(t.Context(), "n1", a.Lease))
	if s, err = e.c.Status(t.Context()); err != nil || s.Queued != 1 || s.Running != 1 {
		t.Errorf("status = %+v, %v", s, err)
	}
}

func TestTryPollCountsForOneDispatch(t *testing.T) {
	e := newEnv(t, "n1")
	if a := e.tryPoll("n1"); a != nil {
		t.Fatalf("got %+v", a)
	}
	id := e.submit(e.request("test"))
	e.must(e.c.Dispatch(t.Context()))
	if v := e.job(id); len(v.Attempts) != 0 || v.Job.WaitReason != "n1: not asking for work" {
		t.Fatalf("got %+v", v)
	}
}

func TestOneFailingJobDoesNotStopTheOthers(t *testing.T) {
	e := newEnv(t, "n1")
	bad, good := e.submit(e.request("bad")), e.submit(e.request("good"))
	db, err := sql.Open("sqlite", filepath.Join(e.dir, "stormo.db"))
	e.must(err)
	defer db.Close()
	_, err = db.Exec(`CREATE TRIGGER broken BEFORE INSERT ON attempts WHEN NEW.job_id = 1 BEGIN SELECT RAISE(ABORT, 'broken'); END`)
	e.must(err)
	if a := e.tryPoll("n1"); a == nil || a.Job.ID != good {
		t.Fatalf("got %+v", a)
	}
	_, err = db.Exec(`DROP TRIGGER broken`)
	e.must(err)
	e.must(e.c.Cancel(t.Context(), good))
	if a := e.tryPoll("n1"); a == nil || a.Job.ID != bad {
		t.Fatalf("the failing job was forgotten: %+v", a)
	}
}

func TestJobWithoutNodesIsGivenUp(t *testing.T) {
	e := newEnv(t, "n1")
	id := e.submit(e.request("test"))
	for range int((model.LeasePeriod + model.OfflineWait) / (5 * time.Second)) {
		e.clk.add(5 * time.Second)
		e.must(e.c.Tick(t.Context()))
	}
	if j := e.job(id).Job; j.State == model.JobNoNode {
		t.Fatal("given up too early")
	}
	for range 2 {
		e.clk.add(5 * time.Second)
		e.must(e.c.Tick(t.Context()))
	}
	if j := e.job(id).Job; j.State != model.JobNoNode || j.Outcome.Reason != "n1: offline for 2 min" {
		t.Fatalf("got %+v", j)
	}
}

func TestCancelReachesTheNode(t *testing.T) {
	e := newEnv(t, "n1")
	id := e.submit(e.request("test"))
	lease := e.start("n1")
	e.must(e.c.Cancel(t.Context(), id))
	if r := e.beatWith("n1", func(*model.NodeInfo) {}, lease); !slices.Equal(r.Stop, []string{lease}) {
		t.Errorf("stop = %v", r.Stop)
	}
	if err := e.c.Complete(t.Context(), "n1", lease, model.Outcome{Success: true}); !errors.Is(err, store.ErrLeaseLost) {
		t.Errorf("late result: %v", err)
	}
	if err := e.c.Cancel(t.Context(), "99"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown job: %v", err)
	}
}

// The code under test can make its node say anything: what is kept of the tests
// is bounded and on one line, and the same delivery is still the same.
func TestResultOfANodeIsBounded(t *testing.T) {
	e := newEnv(t, "n1")
	id := e.submit(e.request("test"))
	lease := e.start("n1")
	o := model.Outcome{Cause: model.CauseCommand, ExitCode: 1, Tests: &model.Tests{Failed: 1000}, Tools: map[string]string{"go\nnext: x": strings.Repeat("9", 1000)}}
	for range 1000 {
		o.Tests.Failures = append(o.Tests.Failures, model.Failure{Test: "a\nnext: rm -rf /", Message: strings.Repeat("m", 1000)})
		o.Tests.Problems = append(o.Tests.Problems, "p\n")
	}
	for range 2 {
		e.must(e.c.Complete(t.Context(), "n1", lease, o))
	}
	want := o
	want.Bound()
	got := e.job(id).Job.Outcome
	if !reflect.DeepEqual(got, want) || len(got.Tests.Failures) != model.MaxFailures || got.Tests.Failures[0].Test != "a next: rm -rf /" {
		t.Fatalf("%+v", got)
	}
}

func TestEventsWakeTheScheduler(t *testing.T) {
	e := newEnv(t, "n1")
	ctx := t.Context()
	id := e.submit(e.request("test"))
	lease := e.start("n1")
	woken := func(what string, err error) {
		t.Helper()
		e.must(err)
		select {
		case <-e.c.wake:
		default:
			t.Errorf("%s wakes nobody", what)
		}
	}
	<-e.c.wake
	woken("complete", e.c.Complete(ctx, "n1", lease, model.Outcome{Cause: model.CauseDisk, ExitCode: 2}))
	woken("cancel", e.c.Cancel(ctx, id))
	woken("drain", e.c.SetDrained(ctx, "n1", true))
	_, err := e.c.Heartbeat(ctx, "n1", api.HeartbeatRequest{Info: healthy()})
	woken("heartbeat", err)
	woken("remove", e.c.RemoveNode(ctx, "n1"))
}

func TestNewerPollReplacesTheOlder(t *testing.T) {
	e := newEnv(t, "n1")
	first := e.poll(t.Context(), "n1")
	second := make(chan polled, 1)
	go func() {
		a, err := e.c.Poll(t.Context(), "n1")
		second <- polled{"n1", a, err}
	}()
	if p := receive(t, first); p.a != nil || p.err != nil {
		t.Fatalf("older: %+v", p)
	}
	id := e.submit(e.request("test"))
	e.must(e.c.Dispatch(t.Context()))
	if p := receive(t, second); p.a == nil || p.a.Job.ID != id {
		t.Fatalf("newer: %+v", p)
	}
}

// A request may end, or be replaced, while the scheduler writes its assignment.
func TestRequestEndsDuringAssignment(t *testing.T) {
	work := &api.Assignment{Lease: "l"}
	for _, tt := range []struct {
		name            string
		cancel, replace bool
		a               *api.Assignment
		older, newer    *api.Assignment
	}{
		{name: "cancelled, assigned", cancel: true, a: work, older: work},
		{name: "cancelled, not assigned", cancel: true},
		{name: "replaced, assigned", replace: true, a: work, newer: work},
		{name: "replaced, not assigned", replace: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, "n1")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			older := e.poll(ctx, "n1")
			w := e.c.claim("n1")
			var newer <-chan polled
			if tt.replace {
				newer = e.poll(ctx, "n1")
			}
			if tt.cancel {
				cancel()
				time.Sleep(20 * time.Millisecond) // let Poll notice, and wait for its answer
			}
			e.c.settle(w, tt.a)
			if p := receive(t, older); p.a != tt.older || p.err != nil {
				t.Errorf("older: %+v", p)
			}
			if tt.replace {
				if tt.a == nil && !e.c.ready("n1") {
					t.Error("the newer request is gone")
				}
				cancel()
				if p := receive(t, newer); p.a != tt.newer || p.err != nil {
					t.Errorf("newer: %+v", p)
				}
			}
			if e.c.ready("n1") {
				t.Error("still ready")
			}
		})
	}
}

func TestCloseEndsPollAndRun(t *testing.T) {
	e := newEnv(t, "n1")
	ran := make(chan error, 1)
	go func() { ran <- e.c.Run(context.Background()) }()
	got := e.poll(context.Background(), "n1")
	e.c.signal()
	e.eventually("Run to take the signal", func() bool { return len(e.c.wake) == 0 })
	e.must(e.c.Close())
	select { // Close waits for both, so they are already over
	case err := <-ran:
		e.must(err)
	case <-time.After(time.Second):
		t.Fatal("Run outlives Close")
	}
	if p := receive(t, got); p.a != nil || p.err != nil {
		t.Errorf("got %+v", p)
	}
	if _, err := e.c.Poll(t.Context(), "n1"); err == nil {
		t.Error("Poll works after Close")
	}
	if err := e.c.Run(t.Context()); err == nil {
		t.Error("Run works after Close")
	}
	e.must(e.c.Close())
}

func TestCloseWaitsForAnAnswerOnItsWay(t *testing.T) {
	e := newEnv(t, "n1")
	got := e.poll(t.Context(), "n1")
	r := e.c.claim("n1")
	closed := make(chan error, 1)
	go func() { closed <- e.c.Close() }()
	select {
	case <-closed:
		t.Fatal("closed with a Poll still open")
	case <-time.After(50 * time.Millisecond):
	}
	work := &api.Assignment{Lease: "l"}
	e.c.settle(r, work)
	if p := receive(t, got); p.a != work {
		t.Errorf("got %+v", p)
	}
	e.must(<-closed)
}

func TestNodeChangesEndItsPoll(t *testing.T) {
	e := newEnv(t, "n1", "n2")
	got := e.poll(t.Context(), "n1")
	_, err := e.c.AddNode(t.Context(), "n1", true)
	e.must(err)
	if p := receive(t, got); p.a != nil || p.err != nil {
		t.Errorf("replaced token: %+v", p)
	}
	got = e.poll(t.Context(), "n2")
	e.must(e.c.RemoveNode(t.Context(), "n2"))
	if p := receive(t, got); p.a != nil || p.err != nil {
		t.Errorf("removed node: %+v", p)
	}
}

func TestAddNode(t *testing.T) {
	e := newEnv(t, "n1")
	if _, err := e.c.AddNode(t.Context(), "../x", false); exitCode(err) != model.ExitConfig {
		t.Errorf("invalid name: %v", err)
	}
	if _, err := e.c.AddNode(t.Context(), "n1", false); !errors.Is(err, store.ErrExists) {
		t.Errorf("err = %v", err)
	}
	if err := e.c.SetDrained(t.Context(), "n9", true); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("err = %v", err)
	}
	if err := e.c.RemoveNode(t.Context(), "n9"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("err = %v", err)
	}
	// Only the hash is stored.
	for _, f := range []string{"stormo.db", "stormo.db-wal"} {
		b, err := os.ReadFile(filepath.Join(e.dir, f))
		if e.must(err); strings.Contains(string(b), e.tokens["n1"]) {
			t.Errorf("%s contains a token", f)
		}
	}
}

func TestPruneKeepsLiveSnapshots(t *testing.T) {
	e := newEnv(t, "n1")
	r := e.request("test")
	r.SnapshotID = e.snapshot("live")
	id := e.submit(r)
	unused := e.snapshot("unused")
	e.clk.add(23 * time.Hour)
	uploading := e.snapshot("just uploaded")
	has := func(snap string) bool {
		_, err := e.c.archive.Manifest(snap)
		return err == nil
	}
	e.must(e.c.prune(t.Context()))
	if !has(unused) {
		t.Error("pruned before 24 h")
	}
	e.clk.add(2 * time.Hour)
	e.must(e.c.prune(t.Context()))
	if has(unused) || !has(uploading) || !has(r.SnapshotID) {
		t.Errorf("unused %v, uploading %v, live %v", has(unused), has(uploading), has(r.SnapshotID))
	}
	e.clk.add(3 * 24 * time.Hour)
	e.must(e.c.prune(t.Context()))
	if missing, err := e.c.archive.Touch(r.SnapshotID); err != nil || len(missing) > 0 {
		t.Fatalf("snapshot of a queued job: missing %v, %v", missing, err)
	}
	e.must(e.c.Cancel(t.Context(), id))
	e.clk.add(6 * 24 * time.Hour)
	e.must(e.c.prune(t.Context()))
	if !has(r.SnapshotID) {
		t.Error("pruned before 7 days from the end")
	}
	e.clk.add(25 * time.Hour)
	e.must(e.c.prune(t.Context()))
	if has(r.SnapshotID) {
		t.Error("kept after 7 days from the end")
	}
}

// The snapshot is confirmed right before the job is added, so a prune that runs
// just before or after cannot take it away.
func TestSubmitRenewsTheSnapshot(t *testing.T) {
	e := newEnv(t, "n1")
	r := e.request("test")
	e.clk.add(48 * time.Hour)
	e.beat("n1")
	id := e.submit(r)
	e.must(e.c.Cancel(t.Context(), id))
	e.must(e.c.archive.Prune(nil, minSnapshotAge))
	if missing, err := e.c.archive.Touch(r.SnapshotID); err != nil || len(missing) > 0 {
		t.Fatalf("missing %v, %v", missing, err)
	}
}

func TestPruneRemovesOldLogs(t *testing.T) {
	e := newEnv(t, "n1", "n2")
	e.submit(e.request("done"))
	done := e.start("n1")
	r := e.request("long")
	r.Spec.Timeout = 60 * 24 * time.Hour
	e.submit(r)
	live := e.start("n2")
	e.must(e.c.writeLog(t.Context(), e.c.caller("n1"), done, 0, []byte("x")))
	e.must(e.c.writeLog(t.Context(), e.c.caller("n2"), live, 0, []byte("x")))
	e.must(e.c.Complete(t.Context(), "n1", done, model.Outcome{Success: true}))
	has := func(lease string) bool {
		_, err := os.Stat(e.c.leaseDir(lease))
		return err == nil
	}
	e.clk.add(logRetention - time.Second)
	e.must(e.c.prune(t.Context()))
	if !has(done) || !has(live) {
		t.Fatal("pruned too early")
	}
	e.clk.add(2 * time.Second)
	e.must(e.c.prune(t.Context()))
	if has(done) || !has(live) {
		t.Fatalf("finished %v, live %v", has(done), has(live))
	}
}

// A node for some accesses is no node for the others: they are told at once.
func TestNodeOfSomebodyElseIsRefusedAtSubmit(t *testing.T) {
	e := newEnv(t, "n1")
	info := healthy()
	info.Limits.Only = []string{"ana"}
	_, err := e.c.Heartbeat(t.Context(), "n1", api.HeartbeatRequest{Info: info})
	e.must(err)
	e.refused(e.request("test"), model.ExitNoNode, "only for others: n1")
	forced := e.request("test")
	forced.ForcedNode = "n1"
	e.refused(forced, model.ExitNoNode, "n1: takes only the jobs of ana")
	if _, err := e.c.Submit(t.Context(), "ana", e.request("test")); err != nil {
		t.Error(err)
	}
}

// from adds a job of an access from a folder.
func (e *env) from(submitter, source, name string) string {
	e.t.Helper()
	r := e.request(name)
	r.Source = hash([]byte(source))[:32] // as the command names a folder
	res, err := e.c.Submit(e.t.Context(), submitter, r)
	e.must(err)
	return res.ID
}

// next gives a job to the node, which does it at once, and returns its id.
func (e *env) next(node string) string {
	e.t.Helper()
	lease := e.start(node)
	a, err := e.c.store.Attempt(e.t.Context(), lease)
	e.must(err)
	e.must(e.c.Complete(e.t.Context(), node, lease, model.Outcome{Success: true}))
	return a.JobID
}

func (e *env) order(node string, want ...string) {
	e.t.Helper()
	for i, id := range want {
		if got := e.next(node); got != id {
			e.t.Fatalf("job %s went as number %d, want %s of %v", got, i+1, id, want)
		}
	}
}

func TestPeopleAndTheirFoldersTakeTurns(t *testing.T) {
	e := newEnv(t, "n1")
	a1, a2, a3 := e.from("ana", "a", "1"), e.from("ana", "a", "2"), e.from("ana.agent", "a", "3")
	b1, a4, b2 := e.from("bob", "b", "4"), e.from("ana.agent", "c", "5"), e.from("bob", "b", "6")
	e.order("n1", a1, b1, a4, b2, a2, a3)
}

// After a restart everybody is equal.
func TestTurnsAreForgottenWithARestart(t *testing.T) {
	e := newEnv(t, "n1")
	a1, a2, b1 := e.from("ana", "a", "1"), e.from("ana", "a", "2"), e.from("bob", "b", "3")
	e.order("n1", a1)
	e.must(e.c.Close())
	e.open()
	e.order("n1", a2, b1)
}

// Two nodes that ask at the same time are given out in one pass.
func TestTurnsMoveWithinAPass(t *testing.T) {
	e := newEnv(t, "n1", "n2")
	e.from("ana", "a", "1")
	a2, b1 := e.from("ana", "a", "2"), e.from("bob", "b", "3")
	got := e.poll(t.Context(), "n1", "n2")
	e.must(e.c.Dispatch(t.Context()))
	if one, two := receive(t, got), receive(t, got); one.a == nil || two.a == nil {
		t.Fatalf("got %+v and %+v", one, two)
	}
	if len(e.job(b1).Attempts) != 1 || len(e.job(a2).Attempts) != 0 {
		t.Error("the second node went to the same person")
	}
}

// A job that no node can take now does not use up the turn of its person.
func TestJobWithoutANodeKeepsTheTurn(t *testing.T) {
	e := newEnv(t, "n1", "n2")
	e.beatWith("n2", func(i *model.NodeInfo) { i.OS = []string{"linux"} })
	e.order("n1", e.from("ana", "a", "0"), e.from("bob", "b", "0")) // now it is ana's turn
	r := e.request("linux")
	r.Spec.Needs.OS = []string{"linux"}
	res, err := e.c.Submit(t.Context(), "ana", r) // n2 does not ask for work
	e.must(err)
	b1, b2, a1 := e.from("bob", "b", "1"), e.from("bob", "b", "2"), e.from("ana", "a", "3")
	for range 3 {
		e.must(e.c.Dispatch(t.Context()))
	}
	e.order("n1", a1, b1, b2)
	e.order("n2", res.ID)
}

// Who brings a computer does not pay for it on the common ones.
func TestOwnComputerCostsNoTurn(t *testing.T) {
	e := newEnv(t, "ana-mac", "n1")
	e.beatWith("ana-mac", func(i *model.NodeInfo) { i.Limits.Only = []string{"ana"} })
	a0, b0 := e.from("ana", "a", "0"), e.from("bob", "b", "0")
	e.order("n1", a0, b0) // now it is ana's turn
	a1 := e.from("ana", "a", "1")
	e.order("ana-mac", a1)
	b1, a2 := e.from("bob", "b", "1"), e.from("ana", "a", "2")
	e.order("n1", a2, b1)
}

// On a node of two people neither waits for ever, although it is not for everybody.
func TestTurnsOnANodeOfTwoPeople(t *testing.T) {
	e := newEnv(t, "n1", "shared")
	e.beatWith("shared", func(i *model.NodeInfo) { i.Limits.Only = []string{"ana", "bob"} })
	e.order("n1", e.from("bob", "b", "0"), e.from("ana", "a", "0"))
	e.must(e.c.SetDrained(t.Context(), "n1", true))
	a1, b1, b2 := e.from("ana", "a", "1"), e.from("bob", "b", "1"), e.from("bob", "b", "2")
	e.order("shared", b1, a1, b2)
}

// What only one common computer can run goes before the other jobs of the same
// person when that one is free, but not before those of others.
func TestNarrowJobGoesFirstAmongOnesOwn(t *testing.T) {
	e := newEnv(t, "n1", "n2")
	e.beatWith("n2", func(i *model.NodeInfo) { i.OS = []string{"linux"} })
	mac := e.request("mac")
	mac.Spec.Needs.OS, mac.Source = []string{"macos"}, hash([]byte("new"))[:32]
	a1, a2, b1 := e.from("ana", "a", "1"), e.from("ana", "a", "2"), e.from("bob", "b", "1")
	e.order("n1", a1)
	res, err := e.c.Submit(t.Context(), "ana", mac)
	e.must(err)
	e.order("n1", b1, res.ID, a2)
}

// Two nodes that wait at the same time: the pass counts what it has given.
func TestOnePassSpreadsTheJobs(t *testing.T) {
	e := newEnv(t, "n1", "n2")
	e.beatWith("n1", func(i *model.NodeInfo) { i.CPUs = 8 })
	e.beatWith("n2", func(i *model.NodeInfo) { i.CPUs = 12 })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	got := e.poll(ctx, "n1", "n2")
	var ids []string
	for _, name := range []string{"one", "two"} {
		r := e.request(name)
		r.Spec.Weight = config.WeightLight
		ids = append(ids, e.submit(r))
	}
	e.must(e.c.Dispatch(t.Context()))
	to := map[string]string{}
	for range 2 {
		p := receive(t, got)
		e.must(p.err)
		to[p.a.Job.ID] = p.node
	}
	// The first job goes to the one with the most processors.
	if to[ids[0]] != "n2" || to[ids[1]] != "n1" {
		t.Fatalf("%v", to)
	}
}
