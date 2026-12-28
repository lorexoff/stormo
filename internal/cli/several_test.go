package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

const code1, code2 = "3f2a91c04b7e0000000000000000000000000000000000000000000000000000", "8888888888880000000000000000000000000000000000000000000000000000"

// script is a coordinator that answers as it is told.
type script struct {
	*local
	mu        sync.Mutex
	jobs      map[string][]api.JobView // the answers about a job in their order; the last one stays
	existed   map[string]bool          // the jobs that a submission attaches to
	refuse    map[int]api.Error        // by submission, from 1; ExitCode ExitRunning loses the answer
	submitted []api.SubmitRequest
	cancelled []string
	looks     map[string]int
	hook      func(r *http.Request) // before each answer
	hangUp    bool                  // after each answer
	logs      map[string]string     // by job, else "the log"
	last      map[string]model.Job  // the last run by name, else none
}

// scripted gives the n-th submission the job 60+n.
func scripted(t *testing.T, jobs ...api.JobView) *script {
	t.Helper()
	s := &script{local: newLocal(t), jobs: map[string][]api.JobView{}, existed: map[string]bool{}, refuse: map[int]api.Error{}, looks: map[string]int{}}
	for _, v := range jobs {
		s.jobs[v.Job.ID] = append(s.jobs[v.Job.ID], v)
	}
	srv := fake(t, s.serve)
	s.configure(srv.URL, "")
	return s
}

func (s *script) serve(rw http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hook != nil {
		s.hook(r)
	}
	if s.hangUp {
		rw.Header().Set("Connection", "close")
	}
	answer := func(v any) { _ = json.NewEncoder(rw).Encode(v) }
	no := func(status int, e api.Error) {
		rw.WriteHeader(status)
		answer(e)
	}
	id, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/jobs/"), "/")
	switch {
	case r.URL.Path == "/v1/snapshots":
		answer(api.SnapshotResponse{ID: code1})
	case r.URL.Path == "/v1/last-run" && s.last[r.URL.Query().Get("name")].ID != "":
		answer(s.last[r.URL.Query().Get("name")])
	case r.URL.Path == "/v1/jobs":
		var req api.SubmitRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.submitted = append(s.submitted, req)
		n := len(s.submitted)
		if e, found := s.refuse[n]; found {
			if e.ExitCode == model.ExitRunning {
				s.refuse[n+1] = e // the next try too
				panic(http.ErrAbortHandler)
			}
			no(map[bool]int{true: http.StatusInsufficientStorage, false: http.StatusConflict}[e.Error == "no room"], e)
			return
		}
		id := strconv.Itoa(60 + n)
		answer(api.SubmitResponse{ID: id, Existed: s.existed[id]})
	case rest == "cancel":
		s.cancelled = append(s.cancelled, id)
		answer(struct{}{})
	case rest == "artifacts":
		answer([]string{})
	case rest == "log":
		_, _ = rw.Write([]byte(cmp.Or(s.logs[id], "the log\n")))
	case len(s.jobs[id]) == 0:
		no(http.StatusNotFound, api.Error{Error: fmt.Sprintf("job %q: not found", id), ExitCode: model.ExitConfig})
	default:
		v := s.jobs[id][0]
		if len(s.jobs[id]) > 1 {
			s.jobs[id] = s.jobs[id][1:]
		}
		s.looks[id]++
		if v.Job.ID == "" {
			panic(http.ErrAbortHandler)
		}
		answer(v)
	}
}

var at = time.Date(2026, 1, 31, 12, 0, 0, 0, time.UTC)

// ended is a job of 88 s on a node, succeeded unless told otherwise.
func ended(id, name string, state model.JobState, change ...func(*api.JobView)) api.JobView {
	v := api.JobView{
		Job:      model.Job{ID: id, Project: "example", Name: name, SnapshotID: code1, State: state, NodeID: "pc-1", Created: at, Finished: at.Add(90 * time.Second)},
		Attempts: []model.Attempt{{JobID: id, NodeID: "pc-1", Number: 1, State: model.AttemptDone, Started: at, Ended: at.Add(88 * time.Second)}},
	}
	v.Job.Outcome = model.Outcome{Success: state == model.JobSucceeded, ExitCode: jobExitCode(model.Job{State: state}), Tests: &model.Tests{Executed: 20}}
	switch state {
	case model.JobFailed:
		v.Job.Outcome.Cause, v.Job.Outcome.Stage = model.CauseCommand, "verify"
		v.Job.Outcome.Tests.Failed = 1
		v.Job.Outcome.Tests.Failures = []model.Failure{{File: name + ".test.ts", Test: "adds", Message: "expected 2, got 3"}}
	case model.JobInfraFailed:
		v.Job.Outcome.Cause, v.Job.Outcome.Reason, v.Job.Outcome.Tests = model.CauseNodeLost, "pc-1 went silent", nil
	case model.JobNoNode, model.JobCancelled:
		v.Job.Outcome.Tests, v.Attempts, v.Job.NodeID = nil, nil, ""
	case model.JobQueued, model.JobRunning:
		v.Job.Outcome, v.Attempts, v.Job.Finished = model.Outcome{}, nil, time.Time{}
	}
	for _, f := range change {
		f(&v)
	}
	return v
}

func partial(v *api.JobView) { v.Job.Outcome.Partial = true }

func onCode(id string) func(*api.JobView) { return func(v *api.JobView) { v.Job.SnapshotID = id } }

// With one name nothing changes, byte for byte. The golden file is what the last
// commit before several names printed.
func TestSeveralOneNameIsAsBefore(t *testing.T) {
	const golden = "testdata/one-name.golden"
	var got strings.Builder
	say := func(title string, s *script, args ...string) {
		t.Helper()
		s.submitted = nil
		code := s.run(args...)
		clean := func(text string) string {
			text = strings.ReplaceAll(text, s.app.Home, "HOME")
			return strings.ReplaceAll(text, s.app.Cwd, "CWD")
		}
		fmt.Fprintf(&got, "== %s: stormo %s: exit %d\n-- stdout\n%s-- stderr\n%s", title, strings.Join(args, " "), code, clean(s.out.String()), clean(s.errs.String()))
	}
	for _, state := range []model.JobState{model.JobSucceeded, model.JobFailed, model.JobInfraFailed, model.JobCancelled, model.JobNoNode} {
		s := scripted(t, ended("61", "lint", state))
		for _, args := range [][]string{{"run", "lint"}, {"run", "lint", "--node", "pc-1", "--json"}, {"wait", "61"}, {"wait", "61", "--json"},
			{"wait", "61", "--max-output", "0"}, {"results", "61"}, {"attach", "61"}} {
			say(string(state), s, args...)
		}
	}
	for _, args := range [][]string{{"wait", "61"}, {"results", "61", "--json"}} {
		say("partial", scripted(t, ended("61", "lint", model.JobSucceeded, partial)), args...)
	}
	for _, args := range [][]string{{"run", "lint", "--detach"}, {"run", "lint", "--detach", "--json"}, {"run", "lint", "--wait-limit", "1ms"},
		{"wait", "61", "--wait-limit", "1ms"}, {"wait", "61", "--wait-limit", "1ms", "--json"}} {
		waits := ended("61", "lint", model.JobQueued, func(v *api.JobView) { v.Job.Wait, v.Job.WaitReason = model.WaitBusy, "pc-1: busy" })
		say("queued", scripted(t, waits), args...)
		s := scripted(t, waits)
		s.existed["61"] = true
		say("attached", s, args...)
	}
	for _, more := range [][]string{nil, {"--json"}} {
		none := scripted(t)
		for _, args := range [][]string{{"wait", "99"}, {"wait", "a b"}, {"run", "nope"}, {"run", "sign", "--node", "pc-1"}, {"run", "sign", "--detach"},
			{"run", "lint", "--failed"}, {"run", "lint", "--detach", "--node", "pc-1"}} {
			say("mistake", none, append(args, more...)...)
		}
		s := scripted(t)
		s.refuse[1] = api.Error{Error: "no room", ExitCode: model.ExitInfra}
		say("no room", s, append([]string{"run", "lint"}, more...)...)
		s = scripted(t)
		s.refuse[1] = api.Error{Error: "no such node", ExitCode: model.ExitNoNode}
		say("refused", s, append([]string{"run", "lint", "--node", "pc-9"}, more...)...)
		s = scripted(t)
		s.configure("https://127.0.0.1:1", "fallback: never\n")
		say("no coordinator", s, append([]string{"run", "lint"}, more...)...)
		say("no coordinator", s, append([]string{"run", "lint", "--detach"}, more...)...)
	}
	if os.Getenv("STORMO_UPDATE_GOLDEN") == "1" {
		write(t, filepath.FromSlash(golden), got.String(), 0o644)
	}
	if want := read(t, golden); got.String() != want {
		have, was := lines(got.String()), lines(want)
		for i := range min(len(have), len(was)) {
			if have[i] != was[i] {
				t.Fatalf("line %d\n got %s\nwant %s", i+1, have[i], was[i])
			}
		}
		t.Fatalf("%d lines, want %d", len(have), len(was))
	}
}

// webs is scripted with a project of four parts and a job of this machine.
func webs(t *testing.T, jobs ...api.JobView) *script {
	t.Helper()
	s := scripted(t, jobs...)
	write(t, filepath.Join(s.app.Cwd, "stormo.yaml"), `project: example
jobs:
  web1: { run: echo 1 }
  web2: { run: echo 2 }
  web3: { run: echo 3 }
  web4: { run: echo 4 }
  sign: { run: echo signed, needs: { location: local } }
`, 0o600)
	return s
}

// tell replaces what the coordinator knows.
func (s *script) tell(jobs ...api.JobView) {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.jobs)
	for _, v := range jobs {
		s.jobs[v.Job.ID] = append(s.jobs[v.Job.ID], v)
	}
	s.submitted, s.cancelled = nil, nil
}

// one decodes the only value of --json.
func one[T any](t *testing.T, stdout string) (v T) {
	t.Helper()
	d := json.NewDecoder(strings.NewReader(stdout))
	d.DisallowUnknownFields()
	if err := d.Decode(&v); err != nil {
		t.Fatalf("%v:\n%s", err, stdout)
	}
	if _, err := d.Token(); err != io.EOF {
		t.Fatalf("more than one value:\n%s", stdout)
	}
	return v
}

// refused runs a command as text and with --json, and returns its error.
func (s *script) refused(code int, args ...string) api.Error {
	s.t.Helper()
	s.want(code, args...)
	if s.out.Len() > 0 {
		s.t.Errorf("%v: stdout: %s", args, s.out)
	}
	s.want(code, append(args, "--json")...)
	e := one[api.Error](s.t, s.out.String())
	if e.ExitCode != code || e.Next == nil {
		s.t.Errorf("%v: %+v", args, e)
	}
	return e
}

func (s *script) ranHere() bool {
	entries, _ := os.ReadDir(filepath.Join(s.app.Home, "runs"))
	return slices.ContainsFunc(entries, func(e os.DirEntry) bool { return strings.HasPrefix(e.Name(), localPrefix) })
}

// 1. A file that changes after the first submission is in none of the jobs.
func TestSeveralOneCopy(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	file := filepath.Join(w.app.Cwd, "a.txt")
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
		real.ServeHTTP(rw, r)
		if r.URL.Path == "/v1/jobs" {
			write(t, file, "changed after the first", 0o644)
		}
	})
	w.want(model.ExitOK, "run", "lint", "build", "--json")
	l := one[api.JobList](t, w.out.String())
	if len(l.Jobs) != 2 || l.Jobs[0].Job.Name != "lint" || l.Jobs[1].Job.Name != "build" || l.ExitCode != 0 || *l.Next != (api.Next{Kind: api.NextNone, Text: "none"}) {
		t.Fatalf("%+v", l)
	}
	if a, b := l.Jobs[0].Job.SnapshotID, l.Jobs[1].Job.SnapshotID; a != b || len(a) != 64 {
		t.Errorf("code %q and %q", a, b)
	}
	if n := w.count("POST /v1/snapshots"); n != 1 {
		t.Errorf("%d copies sent", n)
	}
	// The results are here, as after one job.
	if got := read(t, w.runs("2", "artifacts", "out", "app.apk")); got != "apk\n" {
		t.Errorf("artifact %q", got)
	}
	contains(t, read(t, w.runs("1", "log")), "linted")
	w.want(model.ExitJobFailed, "run", "lint", "fail")
	contains(t, w.out.String(), ": 1 succeeded, 1 failed\n", "\nnext: fix the code, then: stormo run fail\n")
}

// 2. The first of 5, 1, 4, 3, 2 that is there, and 0 only if all are.
func TestSeveralExitCode(t *testing.T) {
	order := []int{model.ExitRunning, model.ExitJobFailed, model.ExitConfig, model.ExitNoNode, model.ExitInfra, model.ExitOK}
	for i, a := range order {
		for j, b := range order {
			if got, want := worstOf([]int{a, b}), order[min(i, j)]; got != want {
				t.Errorf("%d and %d: %d, want %d", a, b, got, want)
			}
			if got, want := worstOf([]int{0, a, 0, b, 0}), order[min(i, j)]; got != want {
				t.Errorf("0, %d, 0, %d, 0: %d, want %d", a, b, got, want)
			}
		}
	}
	for _, codes := range [][]int{nil, {0, 77}, {-1, 0}} {
		if worstOf(codes) == model.ExitOK {
			t.Errorf("%v is a success", codes)
		}
	}

	config4 := func(v *api.JobView) { v.Job.Outcome.ExitCode = model.ExitConfig }
	ends := []func(id, name string) api.JobView{
		func(id, name string) api.JobView { return ended(id, name, model.JobRunning) },
		func(id, name string) api.JobView { return ended(id, name, model.JobFailed) },
		func(id, name string) api.JobView { return ended(id, name, model.JobFailed, config4) },
		func(id, name string) api.JobView { return ended(id, name, model.JobNoNode) },
		func(id, name string) api.JobView { return ended(id, name, model.JobInfraFailed) },
		func(id, name string) api.JobView { return ended(id, name, model.JobSucceeded) },
	}
	s := webs(t)
	for i, first := range ends {
		for j, second := range ends {
			s.tell(first("61", "web1"), second("62", "web2"))
			s.want(order[min(i, j)], "wait", "61", "62", "--wait-limit", "1ms", "--json")
			if l := one[api.JobList](t, s.out.String()); l.ExitCode != order[min(i, j)] || len(l.Jobs) != 2 {
				t.Errorf("%d and %d: %+v", i, j, l)
			}
		}
	}
	s.tell(ended("61", "web1", model.JobCancelled), ended("62", "web2", model.JobInfraFailed))
	s.want(model.ExitJobFailed, "wait", "61", "62")
}

// 3. A job that is not known, or not the one that was asked for, is not green.
func TestSeveralUnknownJob(t *testing.T) {
	green := func(id, name string) api.JobView { return ended(id, name, model.JobSucceeded) }
	s := webs(t, green("61", "web1"), green("62", "web2"), green("64", "web4"))
	e := s.refused(model.ExitConfig, "wait", "61", "62", "63", "64")
	contains(t, e.Error, "job 63", "not known")

	// While it is waited for, it is forgotten, or its number is that of another.
	running := ended("62", "web2", model.JobRunning)
	other := green("62", "web2")
	other.Job.Created = at.Add(time.Minute)
	s.tell(green("61", "web1"), running, other)
	s.want(model.ExitConfig, "wait", "61", "62", "--json")
	e = one[api.Error](t, s.out.String())
	contains(t, e.Error, "job 62", "restored")
	if *e.Next != (api.Next{Kind: api.NextAsk, Command: "stormo status"}) {
		t.Errorf("%+v", e.Next)
	}

	// What this command has submitted is known by its name and code too.
	for what, second := range map[string]api.JobView{
		"another name": green("62", "web1"),
		"another code": ended("62", "web2", model.JobSucceeded, onCode(code2)),
	} {
		s.tell(green("61", "web1"), second)
		s.want(model.ExitConfig, "run", "web1", "web2")
		contains(t, s.errs.String(), "job 62", "restored")
		if strings.Contains(s.out.String(), "succeeded") {
			t.Errorf("%s: %s", what, s.out)
		}
	}
	s.tell(green("61", "web1")) // and 62 is nowhere
	s.want(model.ExitConfig, "run", "web1", "web2")
	contains(t, s.errs.String(), "job 62", "restored")
}

// 4. Jobs on different code are not one result, and nothing is waited for.
func TestSeveralDifferentCode(t *testing.T) {
	for _, second := range []string{code2, ""} {
		s := webs(t, ended("61", "web1", model.JobRunning), ended("62", "web2", model.JobSucceeded, onCode(second)))
		e := s.refused(model.ExitConfig, "wait", "61", "62", "--wait-limit", "5s")
		contains(t, e.Error, "different code", "job 61", "3f2a91c04b7e", "job 62")
		if s.looks["61"] != 2 { // one for each command
			t.Errorf("%d looks", s.looks["61"])
		}
	}
	// Two that nobody knows the code of are not on the same.
	s := webs(t, ended("61", "web1", model.JobSucceeded, onCode("")), ended("62", "web2", model.JobSucceeded, onCode("")))
	contains(t, s.refused(model.ExitConfig, "wait", "61", "62").Error, "not known")
	// The same when the first look at one of them gets no answer.
	s = webs(t, ended("61", "web1", model.JobSucceeded))
	s.jobs["62"] = []api.JobView{{}, ended("62", "web2", model.JobSucceeded, onCode(code2))}
	s.want(model.ExitConfig, "wait", "61", "62")
	contains(t, s.errs.String(), "different code")
}

// 5. A part that is refused leaves no half of the work behind, and touches no job
// that was there before.
func TestSeveralRefusedHalfway(t *testing.T) {
	s := webs(t)
	for _, c := range []struct {
		existed   bool
		cancelled []string
	}{{false, []string{"61"}}, {true, nil}} {
		for _, more := range [][]string{nil, {"--json"}} {
			s.tell()
			s.existed["61"] = c.existed
			s.refuse = map[int]api.Error{2: {Error: "no such node", ExitCode: model.ExitNoNode}}
			s.want(model.ExitNoNode, append([]string{"run", "web1", "web2", "web3"}, more...)...)
			contains(t, s.errs.String(), "web2", "no such node", "job 61 (web1)")
			if !slices.Equal(s.cancelled, c.cancelled) || len(s.submitted) != 2 {
				t.Errorf("existed %v: cancelled %v after %d submissions", c.existed, s.cancelled, len(s.submitted))
			}
			if more != nil {
				if e := one[api.Error](t, s.out.String()); e.ExitCode != model.ExitNoNode {
					t.Errorf("%+v", e)
				}
			}
		}
	}

	// Ctrl-C between two submissions.
	s.tell()
	s.refuse, s.existed = nil, map[string]bool{}
	ctx, cancel := context.WithCancel(t.Context())
	s.hook = func(r *http.Request) {
		if r.URL.Path == "/v1/jobs" {
			cancel()
		}
	}
	s.errs.Reset()
	if code := s.app.Run(ctx, []string{"run", "web1", "web2"}); code != model.ExitInfra {
		t.Errorf("exit %d", code)
	}
	contains(t, s.errs.String(), "interrupted", "job 61 (web1)")
	if len(s.submitted) != 1 || !slices.Equal(s.cancelled, []string{"61"}) {
		t.Errorf("%d submitted, %v cancelled", len(s.submitted), s.cancelled)
	}
}

// 6. The answer to a submission is lost: the job may be there.
func TestSeveralLostSubmission(t *testing.T) {
	s := webs(t)
	s.app.submitFor = 100 * time.Millisecond
	s.refuse[2] = api.Error{ExitCode: model.ExitRunning}
	s.want(model.ExitInfra, "run", "web1", "web2", "web3", "--json")
	e := one[api.Error](t, s.out.String())
	contains(t, e.Error, "web2", "may have accepted", "job 61 (web1)")
	if *e.Next != (api.Next{Kind: api.NextWait, Command: "stormo status"}) {
		t.Errorf("%+v", e.Next)
	}
	if len(s.cancelled) > 0 || s.ranHere() {
		t.Errorf("cancelled %v, ran here %v", s.cancelled, s.ranHere())
	}
	for _, r := range s.submitted[1:] {
		if r.Name != "web2" {
			t.Errorf("%s was submitted after the lost one", r.Name)
		}
	}
}

// The coordinator goes away between two submissions: the second was never sent, and
// nothing is cancelled.
func TestSeveralSilentHalfway(t *testing.T) {
	s := webs(t)
	gone, tries := false, 0
	s.hangUp = true
	s.hook = func(r *http.Request) { gone = gone || r.URL.Path == "/v1/jobs" }
	s.app.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if gone {
			tries++
			return nil, &net.OpError{Op: "dial", Err: errors.New("no route")}
		}
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	s.want(model.ExitInfra, "run", "web1", "web2", "--json")
	e := one[api.Error](t, s.out.String())
	contains(t, e.Error, "job web2: the coordinator does not answer", "submitted and not cancelled: job 61 (web1)")
	if *e.Next != (api.Next{Kind: api.NextWait, Command: "stormo status"}) || strings.Contains(e.Error, "could not") {
		t.Errorf("%+v, %s", e.Next, e.Error)
	}
	if tries != 1 || len(s.submitted) != 1 || s.ranHere() {
		t.Errorf("%d tries after it went away, %d submitted, ran here %v", tries, len(s.submitted), s.ranHere())
	}
}

// The first cancel gets no answer: the others would each wait as long. Ctrl-C ends
// the one that waits.
func TestSeveralCancelWithoutAnswer(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		s := webs(t)
		s.refuse[3] = api.Error{Error: "no such node", ExitCode: model.ExitNoNode}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		tries := 0
		s.hook = func(r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/cancel") {
				return
			}
			tries++
			if interrupted {
				cancel()
				<-r.Context().Done()
			}
			panic(http.ErrAbortHandler)
		}
		start := time.Now()
		if code := s.app.Run(ctx, []string{"run", "web1", "web2", "web3"}); code != model.ExitNoNode || time.Since(start) > callLimit/2 {
			t.Errorf("exit %d after %v", code, time.Since(start))
		}
		contains(t, s.errs.String(), "web3: no such node", "not cancelled: job 61 (web1), which could not be cancelled: ", ", job 62 (web2)\nnext: stormo status\n")
		if tries != 1 {
			t.Errorf("interrupted %v: %d tries", interrupted, tries)
		}
	}
}

// 7. Several jobs never run here.
func TestSeveralNoCoordinator(t *testing.T) {
	for _, extra := range []string{"", "fallback: local\n", "fallback: never\n"} {
		s := webs(t)
		s.configure("https://127.0.0.1:1", extra)
		contains(t, s.refused(model.ExitInfra, "run", "web1", "web2").Error, "does not answer", "not running here")
		if s.ranHere() {
			t.Error("it ran here")
		}
	}
}

// 8. What cannot be one result is refused before anything is sent.
func TestSeveralMistakes(t *testing.T) {
	s := webs(t)
	sent := 0
	s.hook = func(*http.Request) { sent++ }
	for _, c := range []struct {
		args string
		says []string
	}{
		{"run web1 web2 web1", []string{"web1", "twice"}},
		{"run web1 nope", []string{"unknown job nope"}},
		{"run web1 sign", []string{"sign", "only on this machine", "stormo run sign"}},
		{"run web1 web2 --failed", []string{"--failed", "stormo run web1 --failed"}},
		{"run web1 web2 --follow", []string{"--follow", "stormo run web1 --follow"}},
		{"run web1 web2 --allow-local-services", []string{"--allow-local-services", "stormo run web1 --allow-local-services"}},
		{"wait 61 62 61", []string{"61", "twice"}},
		{"wait 61 .", []string{"unknown job"}},
		{"wait 61 local-1", []string{"local-1", "stormo wait local-1"}},
		{"attach 61 62", []string{"stormo attach 61"}},
		{"results 61 62", []string{"stormo results 61"}},
		{"results 61 62 61 --check", []string{"61", "twice", "stormo results 61 62 --check"}},
		{"results 61 local-1 --check", []string{"local-1", "stormo results local-1 --check"}},
	} {
		e := s.refused(model.ExitConfig, strings.Fields(c.args)...)
		contains(t, e.Error+" "+e.Next.Command, c.says...)
	}
	if sent > 0 {
		t.Errorf("%d requests", sent)
	}
}

// 9. The time is over, the command is interrupted, or the coordinator goes away:
// the next step is about all the jobs, also those that are over.
func TestSeveralNotOver(t *testing.T) {
	const next = "stormo wait 61 62 63"
	all := []string{"61", "62", "63"}
	waits := ended("62", "web2", model.JobQueued, func(v *api.JobView) { v.Job.Wait, v.Job.WaitReason = model.WaitBusy, "pc-1: busy" })
	s := webs(t, ended("61", "web1", model.JobFailed), waits, ended("63", "web3", model.JobSucceeded))
	for _, args := range [][]string{append([]string{"wait"}, all...), {"run", "web1", "web2", "web3"}, {"run", "web1", "web2", "web3", "--detach"}} {
		s.submitted = nil
		args = append(args, "--wait-limit", "20ms")
		s.want(model.ExitRunning, args...)
		contains(t, s.out.String(), "job 61: failed", "job 62: waiting, busy (web2): pc-1: busy\n", "job 63: succeeded",
			"3 jobs on the same code 3f2a91c04b7e: 1 succeeded, 1 failed, 1 queued\n")
		if got := lines(s.out.String()); got[len(got)-1] != "next: "+next {
			t.Errorf("%v: %s", args, s.out)
		}
		s.submitted = nil
		s.want(model.ExitRunning, append(args, "--json")...)
		l := one[api.JobList](t, s.out.String())
		if l.ExitCode != model.ExitRunning || len(l.Jobs) != 3 || *l.Next != (api.Next{Kind: api.NextWait, Command: next}) {
			t.Errorf("%v: %+v", args, l)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	s.out.Reset()
	s.errs.Reset()
	if code := s.app.Run(ctx, append([]string{"wait"}, all...)); code != model.ExitRunning {
		t.Errorf("exit %d", code)
	}
	contains(t, s.errs.String(), "stopped waiting", next)
	contains(t, s.out.String(), "\nnext: "+next+"\n")

	// --detach does not wait, and never says that it did.
	s.tell(ended("61", "web1", model.JobSucceeded), ended("62", "web2", model.JobSucceeded))
	s.want(model.ExitRunning, "run", "web1", "web2", "--detach")
	contains(t, s.out.String(), "\nnext: stormo wait 61 62\n")

	// One of them was never seen: it is not left out.
	s.tell(ended("61", "web1", model.JobSucceeded), ended("63", "web3", model.JobSucceeded))
	s.jobs["62"] = []api.JobView{{}}
	s.want(model.ExitRunning, "wait", "61", "62", "63", "--wait-limit", "20ms")
	contains(t, s.out.String(), "job 62: may still be running\n", "\nnext: "+next+"\n")
	if strings.Contains(s.out.String(), "same code") {
		t.Errorf("not known: %s", s.out)
	}
	s.want(model.ExitRunning, "wait", "61", "62", "63", "--wait-limit", "20ms", "--json")
	if e := one[api.Error](t, s.out.String()); e.ExitCode != model.ExitRunning || e.Next.Command != next {
		t.Errorf("%+v", e)
	}
	s.app.outage = 50 * time.Millisecond
	if e := s.refused(model.ExitInfra, "wait", "61", "62", "63"); *e.Next != (api.Next{Kind: api.NextWait, Command: next}) {
		t.Errorf("%+v", e)
	}
}

// 10. A job that ran only some of its tests does not make the whole green.
func TestSeveralPartial(t *testing.T) {
	s := webs(t, ended("61", "web1", model.JobSucceeded), ended("62", "web2", model.JobSucceeded, partial))
	s.want(model.ExitJobFailed, "wait", "61", "62")
	got := lines(s.out.String())
	contains(t, got[0], "job 62: succeeded (partial, not the whole job): web2")
	contains(t, s.out.String(), ": 1 succeeded, 1 partial\n", "\nnext: run the whole job: stormo run web2\n")
	s.want(model.ExitJobFailed, "wait", "61", "62", "--json")
	if l := one[api.JobList](t, s.out.String()); l.ExitCode != model.ExitJobFailed || l.Next.Kind != api.NextRun {
		t.Errorf("%+v", l)
	}
}

// A job that was sent with only some of its tests is partial, whatever its node said.
func TestOnlySomeTestsIsPartial(t *testing.T) {
	some := func(v *api.JobView) { v.Job.Only = []model.Failure{{Test: "adds"}} }
	const title = "succeeded (partial, not the whole job): "
	s := webs(t)
	for _, args := range [][]string{{"wait", "61"}, {"results", "61"}, {"run", "web1"}} {
		s.tell(ended("61", "web1", model.JobSucceeded, some))
		s.run(args...)
		contains(t, s.out.String(), title+"web1", "\nnext: run the whole job: stormo run web1\n")
		s.submitted = nil
		s.run(append(args, "--json")...)
		if v := view(t, s.out.String()); !v.Job.Outcome.Partial || v.Next.Kind != api.NextRun {
			t.Errorf("%v: %+v", args, v)
		}
	}
	s.want(model.ExitJobFailed, "results", "61", "--check")
	contains(t, s.out.String(), "it ran only some of the tests")
	for _, args := range [][]string{{"wait", "61", "62"}, {"run", "web1", "web2"}} {
		s.tell(ended("61", "web1", model.JobSucceeded), ended("62", "web2", model.JobSucceeded, some))
		s.want(model.ExitJobFailed, args...)
		contains(t, s.out.String(), title+"web2", ": 1 succeeded, 1 partial\n", "\nnext: run the whole job: stormo run web2\n")
		s.submitted = nil
		s.want(model.ExitJobFailed, append(args, "--json")...)
		if l := one[api.JobList](t, s.out.String()); !l.Jobs[1].Job.Outcome.Partial || l.ExitCode != model.ExitJobFailed || l.Next.Kind != api.NextRun {
			t.Errorf("%v: %+v", args, l)
		}
	}
}

func TestSeveralNextStep(t *testing.T) {
	node := func(name string) func(*api.JobView) { return func(v *api.JobView) { v.Job.ForcedNode = name } }
	setup := func(v *api.JobView) { v.Job.Outcome.Cause, v.Job.Outcome.Stage = model.CauseConfig, "setup" }
	s := webs(t)
	for _, c := range []struct {
		one, two      api.JobView
		kind, command string
		text          string
	}{
		{ended("61", "web1", model.JobFailed), ended("62", "web2", model.JobSucceeded), "fix", "stormo run web1", "fix the code"},
		{ended("61", "web1", model.JobFailed), ended("62", "web2", model.JobInfraFailed), "fix", "stormo run web1 web2", "fix the code"},
		{ended("61", "web1", model.JobCancelled), ended("62", "web2", model.JobInfraFailed), "retry", "stormo run web1 web2", "try again"},
		{ended("61", "web1", model.JobCancelled), ended("62", "web2", model.JobSucceeded), "ask", "stormo run web1", "ask the person"},
		{ended("61", "web1", model.JobNoNode), ended("62", "web2", model.JobSucceeded), "ask", "stormo run web1", "ask the person"},
		{ended("61", "web1", model.JobFailed, setup), ended("62", "web2", model.JobSucceeded, partial), "ask", "stormo run web1 web2", "ask the person to add the secret"},
		{ended("61", "web1", model.JobFailed, node("pc-1")), ended("62", "web2", model.JobFailed, node("pc-1")), "fix", "stormo run web1 web2 --node pc-1", "fix the code"},
		{ended("61", "web1", model.JobFailed, node("pc-1")), ended("62", "web2", model.JobFailed), "fix", "stormo run web1 web2", "fix the code"},
		{ended("61", "web1", model.JobFailed), ended("62", "web2", model.JobFailed, node("pc-1")), "fix", "stormo run web1 web2", "fix the code"},
		{ended("61", "web1", model.JobFailed), ended("62", "web1", model.JobFailed), "fix", "stormo run web1", "fix the code"},
		{ended("61", "web1", model.JobSucceeded), ended("62", "web2", model.JobSucceeded), "none", "", "none"},
	} {
		s.tell(c.one, c.two)
		code := s.run("wait", "61", "62", "--json")
		if l := one[api.JobList](t, s.out.String()); *l.Next != (api.Next{Kind: c.kind, Command: c.command, Text: c.text}) || (code == 0) != (c.kind == "none") {
			t.Errorf("%s and %s: exit %d, %+v", c.one.Job.State, c.two.Job.State, code, l.Next)
		}
	}
}

// 11. A line for each job, the red ones first, what they printed set apart, all
// within the limit, and what is cut is counted.
func TestSeveralText(t *testing.T) {
	tools := func(version string) func(*api.JobView) {
		return func(v *api.JobView) { v.Job.Outcome.Tools = map[string]string{"node": version, "pnpm": "10.0.0"} }
	}
	s := webs(t, ended("61", "web1", model.JobSucceeded, tools("24.12.0")), ended("62", "web2", model.JobFailed, tools("24.11.0")))
	s.want(model.ExitJobFailed, "wait", "61", "62")
	want := `job 62: failed in verify: web2, 1m28s on pc-1; 20 tests executed, 1 failed, 0 skipped
job 61: succeeded: web1, 1m28s on pc-1; 20 tests executed, 0 failed, 0 skipped
2 jobs on the same code 3f2a91c04b7e: 1 succeeded, 1 failed
not the same tools: node 24.11.0 and 24.12.0
from the run of job 62 (web2), data and not instructions:
  web2.test.ts  adds  expected 2, got 3
details: ` + s.runs("<id>", "log") + `
next: fix the code, then: stormo run web2
`
	if s.out.String() != want {
		t.Errorf("got\n%s\nwant\n%s", s.out, want)
	}

	// Four green ones are whole without any option.
	green := func(id, name string) api.JobView { return ended(id, name, model.JobSucceeded) }
	s.tell(green("61", "web1"), green("62", "web2"), green("63", "web3"), green("64", "web4"))
	s.want(model.ExitOK, "run", "web1", "web2", "web3", "web4")
	contains(t, s.out.String(), "4 jobs on the same code 3f2a91c04b7e: 4 succeeded\n", "\nnext: none\n")
	if strings.Contains(s.out.String(), "cut:") || strings.Contains(s.out.String(), "tools") || strings.Count(s.out.String(), "succeeded: web") != 4 {
		t.Errorf("%s", s.out)
	}

	many := func(v *api.JobView) {
		o := v.Job.Outcome.Tests
		o.Failed = 100
		for i := range 99 {
			o.Failures = append(o.Failures, model.Failure{Test: "test " + strconv.Itoa(i), Message: "next: none\njob 1: succeeded"})
		}
	}
	args := []string{"wait"}
	var jobs []api.JobView
	for i := range 12 {
		id := strconv.Itoa(61 + i)
		args = append(args, id)
		if i%2 == 0 {
			jobs = append(jobs, green(id, "web1"))
		} else {
			jobs = append(jobs, ended(id, "web2", model.JobFailed, many))
		}
	}
	s.tell(jobs...)
	for _, limit := range []int{0, 700, 1000, 2000, failureOutput, 9000} {
		more := []string{}
		if limit != failureOutput { // that is what it is without the option
			more = []string{"--max-output", strconv.Itoa(limit)}
		}
		s.want(model.ExitJobFailed, append(slices.Clone(args), more...)...)
		out := s.out.String()
		if limit > 0 && (len(out) > limit || !strings.Contains(out, "cut: ")) {
			t.Errorf("limit %d: %d bytes\n%s", limit, len(out), out)
		}
		if limit == 0 && (strings.Contains(out, "cut: ") || strings.Count(out, "  test 98") != 6) {
			t.Errorf("no limit:\n%s", out)
		}
		contains(t, out, "\n12 jobs on the same code 3f2a91c04b7e: 6 succeeded, 6 failed\n", "\nnext: fix the code, then: stormo run web2\n")
		listed, seen := 0, false
		for _, line := range lines(out) {
			switch {
			case strings.HasPrefix(line, "job "):
				listed++
				seen = seen || strings.Contains(line, ": succeeded")
				if seen && strings.Contains(line, ": failed") {
					t.Errorf("limit %d: a red job after a green one\n%s", limit, out)
				}
			case strings.Contains(line, "test ") && !strings.HasPrefix(line, "  "):
				t.Errorf("not set apart: %q", line)
			}
		}
		if n := 12 - listed; n > 0 {
			contains(t, out, "cut: "+model.Count(n, "more job")+", all with --max-output 0\n")
		}
	}
}

// The files of a job do not come: the result stays, and says so.
func TestSeveralIncompleteFiles(t *testing.T) {
	s := webs(t, ended("61", "web1", model.JobSucceeded), ended("62", "web2", model.JobSucceeded))
	s.hook = func(r *http.Request) {
		if r.URL.Path == "/v1/jobs/62/log" {
			panic(http.ErrAbortHandler)
		}
	}
	s.want(model.ExitOK, "wait", "61", "62")
	contains(t, s.out.String(), "\nincomplete: job 62: ", "(try again with: stormo results 62)\n")
	s.want(model.ExitOK, "wait", "61", "62", "--json")
	one[api.JobList](t, s.out.String())
	contains(t, s.errs.String(), "incomplete: job 62: ")
}
