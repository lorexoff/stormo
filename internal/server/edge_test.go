package server

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

func (e *env) save(lease, name string, r io.Reader) error {
	return e.c.saveArtifact(context.Background(), e.c.caller("n1"), lease, name, r)
}

// slowly starts an upload that lasts until finish, which sends the rest and
// returns the upload's error.
func (e *env) slowly(lease, name, content string) (finish func(rest string) error) {
	e.t.Helper()
	r, w := io.Pipe()
	result := make(chan error, 1)
	go func() {
		err := e.save(lease, name, r)
		r.CloseWithError(errors.New("the upload is over"))
		result <- err
	}()
	if content != "" {
		_, err := io.WriteString(w, content)
		e.must(err)
	}
	e.eventually("the upload to start", func() bool {
		e.c.mu.Lock()
		defer e.c.mu.Unlock()
		return len(e.c.uploads) > 0
	})
	return func(rest string) error {
		_, _ = io.WriteString(w, rest) // refused uploads stop reading
		w.Close()
		return <-result
	}
}

// hookBody calls f when the server starts to read the body.
type hookBody struct {
	f func()
	r io.Reader
}

func (b *hookBody) Read(p []byte) (int, error) {
	if b.f != nil {
		b.f()
		b.f = nil
	}
	return b.r.Read(p)
}

// direct sends a request of n1 without a network, for tests that need control
// over its body.
func (e *env) direct(r route, body io.Reader, size int) reply {
	req := httptest.NewRequest(r.method, r.path, body)
	req.ContentLength = int64(size)
	req.Header.Set("Authorization", "Bearer "+e.tokens["n1"])
	req.Header.Set(api.HeaderProtocol, "1")
	w := httptest.NewRecorder()
	Handler(e.c).ServeHTTP(w, req)
	return reply{w.Code, w.Header(), w.Body.String()}
}

func TestTokenChangedWhileTheBodyIsHeld(t *testing.T) {
	changes := map[string]func(*env){
		"replaced": func(e *env) {
			_, err := e.c.AddNode(e.t.Context(), "n1", true)
			e.must(err)
		},
		"removed": func(e *env) { e.must(e.c.RemoveNode(e.t.Context(), "n1")) },
	}
	for how, change := range changes {
		for _, tt := range []struct{ method, path, body string }{
			{"POST", "/v1/agent/poll", "x"},
			{"POST", "/v1/agent/heartbeat", `{"info":{"load":7}}`},
			{"POST", "/v1/agent/leases/LEASE/confirm", "x"},
			{"POST", "/v1/agent/leases/LEASE/log?offset=0", "x"},
			{"PUT", "/v1/agent/leases/LEASE/artifacts/a", "x"},
			{"POST", "/v1/agent/leases/LEASE/complete", `{"success":true}`},
			{"POST", "/v1/agent/blobs", `{"snapshot":"` + manifest("x").ID() + `","sha256":["` + sha("x") + `"]}`},
		} {
			t.Run(how+" "+tt.path, func(t *testing.T) {
				e := newEnv(t, "n1")
				e.c.pollWait = 20 * time.Millisecond
				id := e.submit(e.request("running"))
				lease := e.start("n1")
				light := e.request("waiting")
				light.Spec.Weight = config.WeightLight
				waiting := e.submit(light)
				e.run()
				path := strings.Replace(tt.path, "LEASE", lease, 1)
				got := e.direct(route{tt.method, path}, &hookBody{func() { change(e) }, strings.NewReader(tt.body)}, len(tt.body))
				if got.status != 401 {
					t.Errorf("%d %s", got.status, got.body)
				}
				if v := e.job(waiting); len(v.Attempts) != 0 {
					t.Errorf("the waiting job was given out: %+v", v.Attempts)
				}
				if v := e.job(id); v.Job.State == model.JobSucceeded {
					t.Error("the result was accepted")
				}
				if _, f, err := e.c.openLog(t.Context(), id, 0); f != nil || err != nil {
					t.Errorf("log written, %v", err)
				}
				if got := e.list(id); len(got) != 0 {
					t.Errorf("stored %v", got)
				}
				s, err := e.c.Status(t.Context())
				if e.must(err); len(s.Nodes) == 1 && s.Nodes[0].Info.Load == 7 {
					t.Error("the heartbeat was accepted")
				}
			})
		}
	}
}

// The other nodes do not notice.
func TestTokenChangeConcernsOneNode(t *testing.T) {
	e := newEnv(t, "n1", "n2")
	body := &hookBody{func() { e.must(e.c.RemoveNode(t.Context(), "n2")) }, strings.NewReader("{}")}
	if r := e.direct(route{"POST", "/v1/agent/heartbeat"}, body, 2); r.status != 200 {
		t.Errorf("%d %s", r.status, r.body)
	}
}

func TestTokenChangedDuringAssignment(t *testing.T) {
	for _, a := range []*api.Assignment{nil, {Lease: "l"}} {
		for _, remove := range []bool{false, true} {
			t.Run(fmt.Sprintf("assigned=%v removed=%v", a != nil, remove), func(t *testing.T) {
				e := newEnv(t, "n1")
				got := e.poll(t.Context(), "n1")
				r := e.c.claim("n1")
				var err error
				if remove {
					err = e.c.RemoveNode(t.Context(), "n1")
				} else {
					_, err = e.c.AddNode(t.Context(), "n1", true)
				}
				e.must(err)
				e.c.settle(r, a)
				if e.c.ready("n1") {
					t.Fatal("the old request is open again")
				}
				if p := receive(t, got); p.a != nil || p.err != nil {
					t.Errorf("got %+v", p)
				}
			})
		}
	}
}

func TestQuotaHoldsWhenTheReplacedFileShrinks(t *testing.T) {
	e := newEnv(t, "n1")
	e.c.artifactQuota = 10
	e.submit(e.request("test"))
	lease := e.start("n1")
	for range 3 {
		e.must(e.save(lease, "a", strings.NewReader("123456789")))
		finish := e.slowly(lease, "a", "1") // may use 19 bytes, until the first ones go
		e.must(e.save(lease, "a", strings.NewReader("")))
		if err := finish("23456789012345678"); !errors.Is(err, errTooLarge) {
			t.Errorf("18 bytes with a quota of 10: %v", err)
		}
		info, err := os.Stat(filepath.Join(e.c.leaseDir(lease), "artifacts", "a"))
		if e.must(err); info.Size() != 0 {
			t.Errorf("stored %d bytes", info.Size())
		}
	}
	finish := e.slowly(lease, "a", "1")
	e.must(e.save(lease, "a", strings.NewReader("")))
	e.must(finish("234567890")) // exactly the quota
}

func TestReplacedArtifactGivesItsSizeBack(t *testing.T) {
	e := newEnv(t, "n1")
	e.c.artifactQuota = 10
	e.submit(e.request("test"))
	lease := e.start("n1")
	finish := e.slowly(lease, "held", "") // so that nothing is counted again from the disk
	e.must(e.save(lease, "a", strings.NewReader("123456789")))
	e.must(e.save(lease, "a", strings.NewReader("1")))
	e.must(e.save(lease, "b", strings.NewReader("123456789")))
	e.must(finish(""))
}

func TestNamesTheDiskTakesForEqual(t *testing.T) {
	composed, decomposed := "\u00e9.txt", "e\u0301.txt"
	for _, tt := range []struct{ first, second, existing string }{
		{"A.txt", "a.txt", "A.txt"},
		{composed, decomposed, composed},
		{decomposed, composed, decomposed},
		{"D/x", "d/y", "D"},
		{"k/D/x", "k/d/x", "k/D"},
	} {
		t.Run(tt.second, func(t *testing.T) {
			e := newEnv(t, "n1")
			id := e.submit(e.request("test"))
			lease := e.start("n1")

			probe := t.TempDir()
			e.must(os.MkdirAll(filepath.Join(probe, filepath.Dir(tt.first)), 0o700))
			e.must(os.WriteFile(filepath.Join(probe, tt.first), nil, 0o600))
			_, err := os.Stat(filepath.Join(probe, filepath.Dir(tt.second)))
			if filepath.Dir(tt.second) == "." || filepath.Base(tt.first) == filepath.Base(tt.second) {
				_, err = os.Stat(filepath.Join(probe, tt.second))
			}
			equal := err == nil
			t.Logf("this disk takes them for equal: %v", equal)

			e.must(e.save(lease, tt.first, strings.NewReader("first")))
			err = e.save(lease, tt.second, strings.NewReader("second"))
			want := map[string]string{tt.first: "first"}
			if equal {
				if exitCode(err) != model.ExitConfig || !strings.Contains(err.Error(), fmt.Sprintf("%+q", tt.second)) ||
					!strings.Contains(err.Error(), fmt.Sprintf("%+q", tt.existing)) {
					t.Errorf("err = %v", err)
				}
			} else {
				e.must(err)
				want[tt.second] = "second"
			}
			if got := e.list(id); len(got) != len(want) {
				t.Errorf("listed %q", got)
			}
			for name, content := range want {
				if !slices.Contains(e.list(id), name) {
					t.Errorf("%q is not listed", name)
				}
				_, f, err := e.c.openArtifact(t.Context(), id, name)
				e.must(err)
				b, _ := io.ReadAll(f)
				if f.Close(); string(b) != content {
					t.Errorf("%q = %q", name, b)
				}
			}
			e.must(e.save(lease, tt.first, strings.NewReader("again")))
		})
	}
}

func TestParentFoldersCountAsEntries(t *testing.T) {
	e := newEnv(t, "n1")
	e.c.artifactFiles = 4
	id := e.submit(e.request("test"))
	lease := e.start("n1")
	finish := e.slowly(lease, "held", "")
	if err := e.save(lease, "p/q/r/s", strings.NewReader("x")); !errors.Is(err, errTooLarge) {
		t.Errorf("fifth entry: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.c.leaseDir(lease), "artifacts", "p")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused path left a folder: %v", err)
	}
	// Nothing of it was counted: exactly three more entries fit.
	e.must(e.save(lease, "d/x", strings.NewReader("x")))
	e.must(e.save(lease, "d/x", strings.NewReader("again")))
	e.must(e.save(lease, "y", strings.NewReader("x")))
	if err := e.save(lease, "z", strings.NewReader("x")); !errors.Is(err, errTooLarge) {
		t.Errorf("fifth entry: %v", err)
	}
	e.must(e.save(lease, "y", strings.NewReader("again")))
	e.must(finish(""))
	if got := e.list(id); !slices.Equal(got, []string{"d/x", "held", "y"}) {
		t.Errorf("stored %q", got)
	}
}

func TestGivingUpWritesNothingWhileAnAttemptIsLive(t *testing.T) {
	e := newEnv(t, "n1")
	id := e.submit(e.request("test"))
	e.start("n1")
	for range int((model.LeasePeriod + 2*model.OfflineWait) / (5 * time.Second)) {
		e.clk.add(5 * time.Second)
		e.must(e.c.Tick(t.Context()))
	}
	v := e.job(id)
	if v.Job.State != model.JobQueued || v.Attempts[0].State != model.AttemptSuspect {
		t.Fatalf("got %+v", v)
	}
	db, err := sql.Open("sqlite", filepath.Join(e.dir, "stormo.db"))
	e.must(err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	version := func() (n int) { // changes when another connection writes
		e.must(db.QueryRow(`PRAGMA data_version`).Scan(&n))
		return n
	}
	before := version()
	for range 10 {
		e.clk.add(time.Second) // or SQLite would skip writing the same time again
		e.must(e.c.Dispatch(t.Context()))
	}
	if version() != before {
		t.Error("the passes wrote to the database")
	}
	e.beat("n1")
	if version() == before {
		t.Error("this test does not see writes")
	}
}

func TestPollWakesTheScheduler(t *testing.T) {
	e := newEnv(t, "n1")
	id := e.submit(e.request("test"))
	e.run()
	e.eventually("the first pass", func() bool { return e.job(id).Job.WaitReason != "" })
	time.Sleep(50 * time.Millisecond) // the events before this are over
	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	a, err := e.c.Poll(ctx, "n1")
	if took := time.Since(start); err != nil || a == nil || took > time.Second {
		t.Fatalf("got %+v, %v after %v", a, err, took)
	}
}

func TestLightJobsCountWithinAPass(t *testing.T) {
	e := newEnv(t, "n1")
	var ids []string
	for _, name := range []string{"a", "b", "c"} {
		r := e.request(name)
		r.Spec.Weight = config.WeightLight
		ids = append(ids, e.submit(r))
	}
	e.start("n1")
	e.start("n1")
	if got := e.job(ids[2]).Job.WaitReason; got != "n1: already running 2 light jobs (limit 2)" {
		t.Errorf("the third waits because %q", got)
	}
}

func TestRunPrunes(t *testing.T) {
	e := newEnv(t, "n1")
	unused := e.snapshot("unused")
	e.running(minSnapshotAge + time.Second) // a jump would have it wait
	e.run()
	e.eventually("the unused snapshot to go", func() bool {
		_, err := e.c.archive.Manifest(unused)
		return err != nil
	})
}

func TestPruneRemovesUnknownLeases(t *testing.T) {
	e := newEnv(t)
	old, recent := strings.Repeat("0a", 16), strings.Repeat("0b", 16)
	for name, age := range map[string]time.Duration{old: logRetention + time.Hour, recent: logRetention - time.Hour} {
		dir := e.c.leaseDir(name)
		e.must(os.Mkdir(dir, 0o700))
		at := e.clk.now().Add(-age)
		e.must(os.Chtimes(dir, at, at))
	}
	e.must(e.c.prune(t.Context()))
	entries, err := os.ReadDir(filepath.Join(e.dir, "leases"))
	if e.must(err); len(entries) != 1 || entries[0].Name() != recent {
		t.Errorf("left %v", entries)
	}
}

func TestCutBodyIsTheClientsFault(t *testing.T) {
	e := newEnv(t, "n1")
	e.submit(e.request("test"))
	lease := e.start("n1")
	var logged bytes.Buffer
	e.c.log = slog.New(slog.NewTextHandler(&logged, nil))
	for _, r := range []route{
		{"POST", "/v1/agent/heartbeat"}, {"POST", "/v1/agent/leases/" + lease + "/log?offset=0"}, {"PUT", "/v1/agent/leases/" + lease + "/artifacts/a"},
	} {
		got := e.direct(r, io.MultiReader(strings.NewReader("{"), errReader{io.ErrUnexpectedEOF}), 10)
		if got.status != 400 || got.error(t).ExitCode != model.ExitInfra {
			t.Errorf("%s: %d %s", r.path, got.status, got.body)
		}
	}
	if logged.Len() > 0 {
		t.Errorf("logged:\n%s", logged.String())
	}
}

func TestListsAreNeverNull(t *testing.T) {
	e := newHTTPEnv(t)
	if r := e.want(200, e.call(apiToken, "GET", "/v1/status", nil)); !strings.Contains(r.body, `"nodes":[]`) {
		t.Errorf("status: %s", r.body)
	}
	token, err := e.c.AddNode(t.Context(), "n1", false)
	e.must(err)
	e.tokens["n1"] = token
	e.beat("n1")
	id := e.submit(e.request("test"))
	if r := e.want(200, e.call(apiToken, "GET", "/v1/jobs/"+id, nil)); !strings.Contains(r.body, `"attempts":[]`) {
		t.Errorf("job: %s", r.body)
	}
}

func TestTokenNeedsItsPrefix(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	for token, r := range map[string]route{apiToken: {"GET", "/v1/status"}, e.tokens["n1"]: {"POST", "/v1/agent/poll"}} {
		for _, header := range []string{token, "Basic " + token, "bearer" + token} {
			req := httptest.NewRequest(r.method, r.path, nil)
			req.Header.Set("Authorization", header)
			req.Header.Set(api.HeaderProtocol, "1")
			w := httptest.NewRecorder()
			if Handler(e.c).ServeHTTP(w, req); w.Code != 401 {
				t.Errorf("%s with %q...: %d", r.path, header[:6], w.Code)
			}
		}
	}
}

func TestOutdatedCallerIsRefused(t *testing.T) {
	e := newEnv(t, "n1")
	id := e.submit(e.request("test"))
	lease := e.start("n1")
	old := e.c.caller("n1")
	_, err := e.c.AddNode(t.Context(), "n1", true)
	e.must(err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := e.c.poll(ctx, old); !errors.Is(err, errRevoked) {
		t.Errorf("poll: %v", err)
	}
	if err := e.c.writeLog(ctx, old, lease, 0, []byte("x")); !errors.Is(err, errRevoked) {
		t.Errorf("log: %v", err)
	}
	if err := e.c.saveArtifact(ctx, old, lease, "a", strings.NewReader("x")); !errors.Is(err, errRevoked) {
		t.Errorf("artifact: %v", err)
	}
	if got := e.list(id); len(got) != 0 {
		t.Errorf("stored %q", got)
	}
	e.must(e.save(lease, "a", strings.NewReader("x"))) // the new token works on the same lease
}

// While the coordinator sleeps, no job is waiting. The jobs were read before
// the clock was corrected, by the first give-up or by any other write.
func TestSleepIsNotWaiting(t *testing.T) {
	for _, tt := range []struct {
		name string
		jobs int
		pass func(*env)
	}{
		{"one job", 1, func(e *env) { e.tryPoll("n2") }},
		{"two jobs in one pass", 2, func(e *env) { e.tryPoll("n2") }},
		{"heartbeat during the pass", 1, func(e *env) {
			jobs, err := e.c.store.Queued(e.t.Context())
			e.must(err)
			e.beat("n2")
			nodes, err := e.c.store.Nodes(e.t.Context())
			e.must(err)
			e.must(e.c.place(e.t.Context(), jobs[0], nodes, e.c.registrations()))
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, "n1", "n2")
			tick := func(d time.Duration) {
				for ; d > 0; d -= 5 * time.Second {
					e.clk.add(5 * time.Second)
					e.beat("n2")
					e.must(e.c.Tick(t.Context()))
				}
			}
			tick(model.LeasePeriod + 5*time.Second) // n1 is offline
			var ids []string
			for i := range tt.jobs {
				r := e.request(fmt.Sprintf("job%d", i))
				r.ForcedNode = "n1"
				ids = append(ids, e.submit(r))
			}
			e.must(e.c.Dispatch(t.Context()))
			all := func(when string, want model.JobState) {
				t.Helper()
				for _, id := range ids {
					if j := e.job(id).Job; j.State != want {
						t.Errorf("%s: job %s is %s, %q", when, id, j.State, j.Outcome.Reason)
					}
				}
			}
			tick(time.Minute)
			e.clk.add(time.Hour)
			tt.pass(e)
			all("woken up", model.JobQueued)
			e.must(e.c.Dispatch(t.Context()))
			all("next pass", model.JobQueued)
			tick(model.OfflineWait - time.Minute - 5*time.Second)
			all("5 s before the limit", model.JobQueued)
			tick(5 * time.Second)
			all("at the limit", model.JobNoNode)
		})
	}
}

// The rename fails because the uploaded file has vanished, after the folders
// were created. While another upload is open nothing is counted from the disk.
func TestFoldersOfAFailedUploadStayCounted(t *testing.T) {
	e := newEnv(t, "n1")
	e.c.artifactFiles = 6
	e.submit(e.request("test"))
	lease := e.start("n1")
	finish := e.slowly(lease, "held", "x")
	tmp := filepath.Join(e.c.leaseDir(lease), "tmp")
	held, err := os.ReadDir(tmp)
	if e.must(err); len(held) != 1 {
		t.Fatalf("uploads: %v", held)
	}
	failing := func(name string) error {
		return e.save(lease, name, &hookBody{func() {
			files, err := os.ReadDir(tmp)
			e.must(err)
			for _, f := range files {
				if f.Name() != held[0].Name() {
					e.must(os.Remove(filepath.Join(tmp, f.Name())))
				}
			}
		}, strings.NewReader("x")})
	}
	for _, name := range []string{"a/b/c", "d/e/f"} { // two folders each
		if err := failing(name); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(e.c.leaseDir(lease), "artifacts", filepath.Dir(name))); err != nil {
			t.Fatalf("this test needs the folder: %v", err)
		}
	}
	// One upload and four folders: one more entry fits.
	if err := failing("g/h/i"); !errors.Is(err, errTooLarge) {
		t.Errorf("past the limit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.c.leaseDir(lease), "artifacts", "g")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused path left a folder: %v", err)
	}
	e.must(e.save(lease, "last", strings.NewReader("x")))
	if err := e.save(lease, "more", strings.NewReader("x")); !errors.Is(err, errTooLarge) {
		t.Errorf("past the limit: %v", err)
	}
	e.must(finish(""))
}
