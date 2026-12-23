package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

func TestWaitLimit(t *testing.T) {
	w := newWorld(t)
	w.idle("n1")
	for _, args := range [][]string{{"run", "lint"}, {"run", "lint", "--follow"}, {"wait", "1"}, {"attach", "1"}} {
		w.app.WaitLimit = ""
		args = append(args, "--wait-limit", "100ms")
		start := time.Now()
		w.want(model.ExitRunning, args...)
		if d := time.Since(start); d < 100*time.Millisecond || d > 5*time.Second {
			t.Errorf("%v: after %v", args, d)
		}
		if got := lines(w.out.String()); len(got) != 2 || !strings.HasPrefix(got[0], "job 1: ") || got[1] != "next: stormo wait 1" {
			t.Errorf("%v: %q", args, got)
		}
		w.want(model.ExitRunning, append(args, "--json")...)
		if v := view(t, w.out.String()); v.Job.ID != "1" || *v.Next != (api.Next{Kind: "wait", Command: "stormo wait 1"}) {
			t.Errorf("%v: %+v", args, v)
		}
		// The variable of the environment, without the flag.
		w.app.WaitLimit = "50ms"
		w.want(model.ExitRunning, args[:len(args)-2]...)
	}
	for _, bad := range []string{"soon", "-1s"} {
		w.app.WaitLimit = bad
		w.want(model.ExitConfig, "wait", "1")
		contains(t, w.errs.String(), "STORMO_WAIT_LIMIT", "9m")
		w.app.WaitLimit = ""
		w.want(model.ExitConfig, "wait", "1", "--wait-limit", bad)
		contains(t, w.errs.String(), "wait-limit", "9m")
	}
	if defaultWaitLimit != 9*time.Minute {
		t.Errorf("%v", defaultWaitLimit)
	}

	// 0 takes the limit away, also that of the environment.
	w.app.WaitLimit = "50ms"
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	w.out.Reset()
	w.errs.Reset()
	start := time.Now()
	if code := w.app.Run(ctx, []string{"wait", "1", "--wait-limit", "0"}); code != model.ExitRunning || time.Since(start) < 500*time.Millisecond {
		t.Errorf("exit %d after %v", code, time.Since(start))
	}
	contains(t, w.errs.String(), "stopped waiting")
}

// The job ends while the limit passes: the true result wins.
func TestResultWinsOverTheWaitLimit(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.want(model.ExitRunning, "run", "slow", "--detach")
	looks := 0
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
		if r.Method == "GET" && r.URL.Path == "/v1/jobs/1" {
			w.mu.Lock()
			looks++
			first := looks == 1
			w.mu.Unlock()
			if first {
				// This look finds the job running. It ends before the limit has
				// passed, but nobody looks in between.
				real.ServeHTTP(rw, r)
				write(t, w.release, "", 0o600)
				eventually(t, "the end", func() bool {
					v, err := w.core.Job(context.Background(), "1")
					return err == nil && v.Job.State.Final()
				})
				return
			}
		}
		real.ServeHTTP(rw, r)
	})
	w.app.poll, w.app.soon = time.Hour, time.Hour // it wakes up for the limit
	w.want(model.ExitOK, "wait", "1", "--wait-limit", "2s")
	contains(t, w.out.String(), "job 1: succeeded")
	// A limit that has passed before the first look does not hide it either.
	w.want(model.ExitOK, "wait", "1", "--wait-limit", "1ns")
}

// The coordinator refuses a look at a job that is there: the job is not lost, and
// another run would be a second one.
func TestRefusalWhileWaitingKeepsTheJob(t *testing.T) {
	w := newWorld(t)
	w.idle("n1")
	refuse := func(status, code int) {
		w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
			if r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/jobs/") {
				rw.Header().Set(api.HeaderProtocol, strconv.Itoa(api.Protocol))
				rw.WriteHeader(status)
				_ = json.NewEncoder(rw).Encode(api.Error{Error: "refused", ExitCode: code})
				return
			}
			real.ServeHTTP(rw, r)
		})
	}
	refuse(http.StatusUnauthorized, model.ExitConfig)
	for id, args := range map[string][]string{"1": {"run", "lint", "--fresh"}, "9": {"wait", "9"}} {
		if id == "1" {
			w.want(model.ExitConfig, args...)
			contains(t, w.errs.String(), "refused", "\nnext: ask an administrator, then: stormo wait 1\n")
			continue
		}
		w.want(model.ExitConfig, append(args, "--json")...)
		var e api.Error
		if err := json.Unmarshal([]byte(w.out.String()), &e); err != nil || *e.Next != (api.Next{Kind: "ask", Command: "stormo wait 9"}) {
			t.Errorf("%s", w.out)
		}
	}
}

// The result starts on a line of its own, whatever the log ends with.
func TestResultAfterALogWithoutALineBreak(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	write(t, filepath.Join(w.app.Cwd, "stormo.yaml"), "project: example\njobs:\n  here: { run: printf end, weight: light, needs: { location: local } }\n  there: { run: printf end, weight: light }\n", 0o600)
	for _, args := range [][]string{{"run", "there", "--follow"}, {"attach", "1"}, {"run", "here", "--follow"}} {
		w.want(model.ExitOK, args...)
		if got := w.out.String(); !strings.Contains(got, "\nend\njob ") || strings.Contains(got, "\n\n") {
			t.Errorf("%v: %q", args, got)
		}
	}
	w.want(model.ExitOK, "attach", "1", "--json") // the log is on stderr
	contains(t, w.errs.String(), "\nend\nstormo: details: ")
	view(t, w.out.String())
}

func TestUnknownJobIsAMistake(t *testing.T) {
	w := newWorld(t)
	for _, command := range []string{"wait", "attach", "results", "cancel"} {
		w.want(model.ExitConfig, command, "99")
		contains(t, w.errs.String(), "99", "\nnext: fix it with: stormo status\n")
	}
}

func TestDetach(t *testing.T) {
	w := newWorld(t)
	w.idle("n1")
	w.want(model.ExitRunning, "run", "lint", "--detach")
	if got := lines(w.out.String()); len(got) != 2 || !strings.HasPrefix(got[0], "job 1: ") || got[1] != "next: stormo wait 1" {
		t.Errorf("%q", got)
	}
	w.want(model.ExitRunning, "run", "lint", "--detach", "--json")
	if v := view(t, w.out.String()); v.Job.ID != "1" || v.Job.State != model.JobQueued || v.Next.Command != "stormo wait 1" {
		t.Errorf("%+v", v)
	}
	w.want(model.ExitConfig, "run", "lint", "--detach", "--follow")

	// Only the coordinator can go on without this process.
	w.want(model.ExitConfig, "run", "sign", "--detach")
	contains(t, w.errs.String(), "--detach")
	w.configure("https://127.0.0.1:1", "")
	w.want(model.ExitInfra, "run", "lint", "--detach")
	contains(t, w.errs.String(), "does not answer", "--detach")
	if _, err := os.Stat(filepath.Join(w.app.Home, "runs")); err == nil {
		t.Error("it ran here")
	}
}

// Here the job ends with the command: the limit does not apply, and that is
// said before the job starts.
func TestLocalRunSaysThatTheWaitLimitDoesNotApply(t *testing.T) {
	l := newLocal(t)
	l.want(model.ExitOK, "run", "sign", "--wait-limit", "1ns")
	contains(t, l.errs.String(), "the wait limit does not apply")
	contains(t, l.out.String(), "succeeded: sign, ", " on this machine\n")
	if said, ran := strings.Index(l.errs.String(), "does not apply"), strings.Index(l.errs.String(), "job local-"); said > ran {
		t.Errorf("said too late:\n%s", l.errs)
	}
	l.want(model.ExitOK, "run", "sign", "--wait-limit", "0")
	if strings.Contains(l.errs.String(), "limit") {
		t.Error(l.errs)
	}
}

// A job that another process of this machine runs is waited for like the others:
// an answer at once, with next: stormo wait, would make an agent turn in a loop.
func TestWaitForALocalRunOfAnotherProcess(t *testing.T) {
	l := newLocal(t)
	l.configure("https://127.0.0.1:1", "")
	a := *l.app
	out := &syncBuffer{}
	a.Stdout, a.Stderr = out, out
	code := make(chan int, 1)
	go func() { code <- a.Run(t.Context(), []string{"run", "slow"}) }()
	started := regexp.MustCompile(`job (local-\d+): slow running`)
	eventually(t, "running", func() bool {
		m := started.FindStringSubmatch(out.String())
		return m != nil && strings.Contains(read(t, l.runs(m[1], "log")), "started")
	})
	id := started.FindStringSubmatch(out.String())[1]

	for _, command := range []string{"wait", "attach"} {
		start := time.Now()
		l.want(model.ExitRunning, command, id, "--wait-limit", "300ms")
		if d := time.Since(start); d < 300*time.Millisecond {
			t.Errorf("%s: after %v", command, d)
		}
		contains(t, l.out.String(), "job "+id+": running on this machine\nnext: stormo wait "+id+"\n")
	}
	// A result does not wait.
	l.app.WaitLimit = "1h"
	l.want(model.ExitRunning, "results", id)

	waited := make(chan int, 1)
	b := *l.app
	log := &syncBuffer{}
	b.Stdout, b.Stderr = log, log
	go func() { waited <- b.Run(t.Context(), []string{"attach", id}) }()
	eventually(t, "the log", func() bool { return strings.Contains(log.String(), "started") })
	write(t, l.release, "", 0o600)
	if c := <-waited; c != model.ExitOK {
		t.Errorf("exit %d\n%s", c, log)
	}
	contains(t, log.String(), "job "+id+": succeeded: slow", "next: none")
	if c := <-code; c != model.ExitOK {
		t.Errorf("exit %d\n%s", c, out)
	}
	// The limit has passed, but the job is over.
	l.want(model.ExitOK, "wait", id, "--wait-limit", "1ns")
}

// The process of the run is gone: waiting again would never help.
func TestWaitForAKilledLocalRun(t *testing.T) {
	l := newLocal(t)
	write(t, l.runs("local-1", "log"), "half", 0o600)
	write(t, l.runs("local-1", "job.json"), `{"job":{"id":"local-1","name":"test","state":"running"},"attempts":[]}`, 0o600)
	for _, command := range []string{"wait", "attach", "results"} {
		l.want(model.ExitInfra, command, "local-1")
		contains(t, l.errs.String(), "killed", "\nnext: try again: stormo run test\n")
	}
	// It died before it could write even what it was.
	write(t, l.runs("local-2", "log"), "", 0o600)
	l.want(model.ExitInfra, "wait", "local-2")
	contains(t, l.errs.String(), "killed", "\nnext: try again\n")
}

// Often at first, so that a short job does not take a second more; then seldom,
// so that a long one costs what it did.
func TestLooksAtAJobGrowRare(t *testing.T) {
	a := &App{soon: 50 * time.Millisecond, poll: time.Second}
	now := time.Now()
	for life, want := range map[time.Duration]time.Duration{
		0: 0, 2 * time.Second: 200 * time.Millisecond, time.Hour: 6 * time.Minute,
	} {
		if got := lookAgain(now, now.Add(-life)); got < want || got > want+time.Second/10 {
			t.Errorf("job of %v: %v, want %v", life, got, want)
		}
		if got := lookAgain(now.Add(-life), time.Time{}); got < want || got > want+time.Second/10 {
			t.Errorf("waited for %v without an answer: %v, want %v", life, got, want)
		}
	}
	// The coordinator's clock is ahead: what was seen here counts.
	if got := lookAgain(now.Add(-2*time.Second), now.Add(time.Hour)); got < 200*time.Millisecond || got > 300*time.Millisecond {
		t.Errorf("clock ahead: %v", got)
	}
	for d, want := range map[time.Duration]time.Duration{0: a.soon, 200 * time.Millisecond: 200 * time.Millisecond, time.Minute: a.poll} {
		start := time.Now()
		if !a.pause(t.Context(), d) || time.Since(start) < want || time.Since(start) > want+want/2+100*time.Millisecond {
			t.Errorf("pause of %v took %v, want %v", d, time.Since(start), want)
		}
	}
}

// One look at the tree is over before the copy starts, the other starts when it
// is over and does not hold the upload.
func TestTreeIsLookedAtAroundTheCopy(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.commit()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "log")
	// The second look goes on until the coordinator has the list of files.
	sent := filepath.Join(t.TempDir(), "sent")
	write(t, filepath.Join(bin, "git"), `#!/bin/sh
case " $* " in *" status "*) what=status ;; *" ls-files "*) what=copy ;; *) exec '`+real+`' "$@" ;; esac
echo "$what starts" >> '`+log+`'
if [ $what = status ] && grep -q copy '`+log+`'; then
  n=0; while [ ! -e '`+sent+`' ] && [ $n -lt 100 ]; do sleep 0.1; n=$((n+1)); done
  [ -e '`+sent+`' ] || echo "the upload waits" >> '`+log+`'
fi
'`+real+`' "$@"; code=$?
echo "$what ends" >> '`+log+`'
exit $code
`, 0o700)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
		if r.URL.Path == "/v1/snapshots" {
			write(t, sent, "", 0o600)
		}
		real.ServeHTTP(rw, r)
	})
	w.want(model.ExitOK, "run", "lint", "--json")
	if j := view(t, w.out.String()).Job; j.Dirty || len(j.Commit) != 40 {
		t.Errorf("dirty %v, commit %q", j.Dirty, j.Commit)
	}
	want := []string{"status starts", "status ends", "copy starts", "copy ends", "status starts", "status ends"}
	if got := lines(read(t, log)); !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}

// git status says nothing of these files, but the copy has what is on the disk:
// the run is not one of the commit.
func TestChangesHiddenFromGitMakeTheRunDirty(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.commit()
	dirty := func() bool {
		t.Helper()
		w.want(model.ExitOK, "run", "lint", "--json", "--fresh")
		return view(t, w.out.String()).Job.Dirty
	}
	if dirty() {
		t.Fatal("dirty before any change")
	}
	for _, flag := range []string{"assume-unchanged", "skip-worktree"} {
		git(t, w.app.Cwd, "update-index", "--"+flag, "a.txt")
		write(t, filepath.Join(w.app.Cwd, "a.txt"), "changed by hand "+flag, 0o644)
		if !dirty() {
			t.Errorf("%s: recorded as the clean commit", flag)
		}
		if strings.Contains(w.errs.String(), "not in the copy") {
			t.Errorf("%s: the file is in the copy: %s", flag, w.errs)
		}
		git(t, w.app.Cwd, "update-index", "--no-"+flag, "a.txt")
		git(t, w.app.Cwd, "checkout", "a.txt")
	}
	if dirty() {
		t.Error("dirty with nothing hidden any more")
	}
}

func TestSparseCheckoutIsTold(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	write(t, filepath.Join(w.app.Cwd, "sub", "c.txt"), "z", 0o644)
	w.commit()
	git(t, w.app.Cwd, "sparse-checkout", "set", "--no-cone", "/*", "!/sub/")
	const notice = "2 files left out of the checkout are not in the copy"
	w.want(model.ExitOK, "validate")
	if n := strings.Count(w.errs.String(), notice); n != 1 {
		t.Errorf("validate told %d times: %s", n, w.errs)
	}
	w.want(model.ExitOK, "run", "lint", "--json")
	if n := strings.Count(w.errs.String(), notice); n != 1 {
		t.Errorf("run told %d times: %s", n, w.errs)
	}
	if !view(t, w.out.String()).Job.Dirty {
		t.Error("recorded as the clean commit")
	}
	// Left out of the copy anyway.
	config := filepath.Join(w.app.Cwd, "stormo.yaml")
	write(t, config, read(t, config)+"snapshot: { exclude: [sub] }\n", 0o644)
	w.want(model.ExitOK, "validate")
	if strings.Contains(w.errs.String(), "not in the copy") {
		t.Errorf("told of excluded files: %s", w.errs)
	}
}

// The coordinator's clock is behind by an hour: a job just submitted from here is
// still a young one.
func TestLooksOftenWithAnotherClock(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
		if r.Method != "GET" || !strings.HasPrefix(r.URL.Path, "/v1/jobs/") {
			real.ServeHTTP(rw, r)
			return
		}
		rec := httptest.NewRecorder()
		real.ServeHTTP(rec, r)
		body := rec.Body.Bytes()
		var v api.JobView
		if rec.Code == http.StatusOK && json.Unmarshal(body, &v) == nil && v.Job.ID != "" {
			v.Job.Created = v.Job.Created.Add(-time.Hour)
			body, _ = json.Marshal(v)
		}
		rw.Header().Set(api.HeaderProtocol, rec.Header().Get(api.HeaderProtocol))
		rw.WriteHeader(rec.Code)
		_, _ = rw.Write(body)
	})
	w.app.poll = time.Hour
	start := time.Now()
	w.want(model.ExitOK, "run", "lint", "--wait-limit", "20s")
	if d, n := time.Since(start), w.count("GET /v1/jobs/1"); d > 15*time.Second || n < 2 {
		t.Errorf("%d looks in %v", n, d)
	}
	// An old job somebody else waits for is asked about seldom.
	if got := lookAgain(time.Now(), time.Now().Add(-time.Hour)); got < 5*time.Minute {
		t.Errorf("old job: %v", got)
	}
}

// The coordinator was restored from a copy, or its data started anew,
// while a client waits. The number it waits for is unknown, or is now that of the
// job of somebody else: neither is the result, and to wait for it again could give
// one that is not.
func TestAnotherJobUnderTheSameNumber(t *testing.T) {
	created := time.Now()
	for name, after := range map[string]func(http.ResponseWriter){
		"another": func(rw http.ResponseWriter) {
			_ = json.NewEncoder(rw).Encode(api.JobView{Job: model.Job{ID: "2", Name: "quick", State: model.JobSucceeded, Created: created.Add(time.Minute)}})
		},
		"none": func(rw http.ResponseWriter) {
			rw.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(rw).Encode(api.Error{Error: "job \"2\": not found", ExitCode: model.ExitConfig})
		},
	} {
		for _, args := range [][]string{{"wait", "2"}, {"attach", "2"}} {
			t.Run(name+" "+args[0], func(t *testing.T) {
				l := newLocal(t)
				looks := 0
				srv := fake(t, func(rw http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/v1/jobs/2" {
						return // an empty log
					}
					if looks++; looks > 2 {
						after(rw)
						return
					}
					_ = json.NewEncoder(rw).Encode(api.JobView{Job: model.Job{ID: "2", Name: "slow", State: model.JobRunning, Created: created}})
				})
				l.configure(srv.URL, "")
				l.want(model.ExitConfig, append(args, "--json")...)
				var e api.Error
				if err := json.Unmarshal([]byte(l.out.String()), &e); err != nil || *e.Next != (api.Next{Kind: api.NextAsk, Command: "stormo status"}) {
					t.Errorf("%v: %s", err, l.out)
				}
				contains(t, e.Error, "job 2", "restored", "started anew")
				if strings.Contains(l.out.String()+l.errs.String(), "stormo wait") {
					t.Errorf("sends back to the number: %s%s", l.out, l.errs)
				}
			})
		}
	}
}

// Why a job waits is said when the waiting of that kind begins, not at every
// change of a number.
func TestReasonForWaitingIsSaidOnce(t *testing.T) {
	for _, tty := range []bool{true, false} {
		w := newWorld(t)
		w.idle("n1")
		w.want(model.ExitRunning, "run", "lint", "--detach")
		looks := 0
		w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
			if r.Method != "GET" || r.URL.Path != "/v1/jobs/1" {
				real.ServeHTTP(rw, r)
				return
			}
			rec := httptest.NewRecorder()
			real.ServeHTTP(rec, r)
			var v api.JobView
			if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
				t.Error(err)
			}
			w.mu.Lock()
			looks++
			v.Job.State, v.Job.Wait = model.JobQueued, model.WaitResources
			v.Job.WaitReason = "n1: load " + strconv.Itoa(looks) + ".1 on 8 CPUs"
			if looks > 3 {
				v.Job.Wait, v.Job.WaitReason = model.WaitOffline, "n1: offline"
			}
			w.mu.Unlock()
			rw.Header().Set(api.HeaderProtocol, strconv.Itoa(api.Protocol))
			_ = json.NewEncoder(rw).Encode(v)
		})
		w.app.tty, w.app.quiet = tty, time.Nanosecond
		w.app.poll, w.app.soon = 10*time.Millisecond, 10*time.Millisecond
		w.want(model.ExitRunning, "wait", "1", "--wait-limit", "300ms")
		errs := w.errs.String()
		contains(t, errs, "job 1: waiting, resources: n1: load 1.1 on 8 CPUs\n", "job 1: waiting, offline: n1: offline\n")
		if strings.Count(errs, "on 8 CPUs") != 1 || strings.Count(errs, "n1: offline") != 1 {
			t.Errorf("tty %v: %s", tty, errs)
		}
		if n := strings.Count(errs, "waiting, resources"); tty && n != 1 || !tty && n != 3 {
			t.Errorf("tty %v: %d lines: %s", tty, n, errs)
		}
		// The result says why, as it is when the waiting stops.
		contains(t, w.out.String(), "job 1: waiting, offline: n1: offline\n")
	}
}

func TestStatusSaysWhyAJobWaits(t *testing.T) {
	w := newWorld(t)
	w.idle("n1")
	w.want(model.ExitRunning, "run", "lint", "--detach")
	eventually(t, "the reason", func() bool {
		w.want(model.ExitOK, "status")
		return regexp.MustCompile(`job 1: lint of example, queued, waiting, \w+: n1: `).MatchString(w.out.String())
	})
}
