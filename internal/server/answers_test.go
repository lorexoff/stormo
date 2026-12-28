package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

// bigLog gives the job of started a log that no connection holds by itself.
func (e *httpEnv) bigLog(size int64) (id string) {
	e.t.Helper()
	id, lease := e.started()
	dir := e.c.leaseDir(lease)
	e.must(os.MkdirAll(dir, 0o700))
	e.must(os.WriteFile(filepath.Join(dir, "log"), nil, 0o600))
	e.must(os.Truncate(filepath.Join(dir, "log"), size))
	return id
}

// unread sends whole requests on a connection and reads no answer.
func (e *httpEnv) unread(token, method, path, body string, times int) {
	e.t.Helper()
	conn := e.dial()
	e.must(conn.NetConn().(*net.TCPConn).SetReadBuffer(connHolds))
	request := fmt.Sprintf("%s %s HTTP/1.1\r\nHost: x\r\n%s: 1\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s",
		method, path, api.HeaderProtocol, token, len(body), body)
	go func() { _, _ = io.WriteString(conn, strings.Repeat(request, times)) }()
}

// connHolds is some segments of the local network: with less, every one of them waits
// for a timer of the system.
const connHolds = 64 << 10

// narrow starts a test server whose connections hold little: an answer does not
// disappear in them.
func narrow(s *httptest.Server) *httptest.Server {
	s.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		_ = c.(*tls.Conn).NetConn().(*net.TCPConn).SetWriteBuffer(connHolds)
		return ctx
	}
	s.StartTLS()
	return s
}

func TestAnswersThatNobodyReadsEnd(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	e.c.bodyWait = 300 * time.Millisecond
	eve := e.access("eve", model.RoleViewer, 0)
	over := make(chan time.Duration, 2)
	h := Handler(e.c)
	s := narrow(httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		defer func() { over <- time.Since(start) }() // a file ends with a panic
		h.ServeHTTP(w, r)
	})))
	t.Cleanup(s.Close)
	e.url, e.client = s.URL, s.Client()
	id := e.bigLog(8 << 20)
	files := filepath.Join(e.c.leaseDir(e.job(id).Attempts[0].Lease), "artifacts")
	e.must(os.MkdirAll(files, 0o700))
	for i := range 4000 { // 900 KiB of names
		e.must(os.WriteFile(filepath.Join(files, fmt.Sprintf("%04d%s", i, strings.Repeat("x", 220))), nil, 0o600))
	}
	for _, path := range []string{"/log", "/artifacts"} { // a file, and an answer in memory
		e.unread(eve, "GET", "/v1/jobs/"+id+path, "", 1)
	}
	for range 2 {
		select {
		case d := <-over:
			if d < 2*e.c.bodyWait {
				t.Errorf("over after %s: the connection held the answer", d)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("an answer that nobody reads is kept")
		}
	}
	e.awaitOpen(0)
}

// Also the answers of refusals, small as they are: many fill the connection.
func TestRefusalsThatNobodyReadsEnd(t *testing.T) {
	e := newHTTPEnv(t)
	e.c.bodyWait = 200 * time.Millisecond
	for what, token := range map[string]string{"stranger": "wrong", "known": e.access("eve", model.RoleViewer, 0)} {
		conn := e.dial()
		ended := make(chan error, 1)
		go func() {
			request := fmt.Sprintf("DELETE /v1/tokens/x HTTP/1.1\r\nHost: x\r\n%s: 1\r\nAuthorization: Bearer %s\r\n\r\n", api.HeaderProtocol, token)
			for {
				if _, err := io.WriteString(conn, request); err != nil {
					ended <- err
					return
				}
			}
		}()
		select {
		case <-ended:
		case <-time.After(30 * time.Second):
			t.Fatalf("%s: the connection is held", what)
		}
	}
}

// Only standing still ends an answer: not being slow, and not having nothing to
// say yet.
func TestSlowAnswersGoOn(t *testing.T) {
	const size = 22 << 20
	for _, h2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("http2=%v", h2), func(t *testing.T) {
			t.Parallel()
			e := newHTTPEnv(t, "n1")
			e.c.bodyWait, e.c.pollWait = 500*time.Millisecond, 2*time.Second
			s := httptest.NewUnstartedServer(Handler(e.c))
			s.EnableHTTP2 = h2
			s.StartTLS()
			t.Cleanup(s.Close)
			e.url, e.client = s.URL, s.Client()
			id := e.bigLog(size)
			ask := func(token, method, path string) (*http.Response, error) {
				req, err := http.NewRequestWithContext(t.Context(), method, e.url+path, nil)
				if err != nil {
					return nil, err
				}
				req.Header.Set(api.HeaderProtocol, "1")
				req.Header.Set("Authorization", "Bearer "+token)
				return e.client.Do(req)
			}
			res, err := ask(apiToken, "GET", "/v1/jobs/"+id+"/log")
			e.must(err)
			defer res.Body.Close()
			polled := make(chan error, 1)
			go func() {
				res, err := ask(e.tokens["n1"], "POST", "/v1/agent/poll")
				if err == nil {
					_ = res.Body.Close()
					if res.StatusCode != 204 {
						err = errors.New(res.Status)
					}
				}
				polled <- err
			}()
			start := time.Now()
			n := int64(0)
			for err == nil {
				var more int64
				more, err = io.CopyN(io.Discard, res.Body, 1<<20)
				n += more
				time.Sleep(100 * time.Millisecond)
			}
			if !errors.Is(err, io.EOF) || n != size {
				t.Errorf("%d bytes after %s, %v", n, time.Since(start), err)
			}
			if d := time.Since(start); d < 4*e.c.bodyWait {
				t.Fatalf("not slow: %s", d)
			}
			if err := <-polled; err != nil {
				t.Errorf("the poll: %v", err)
			}
		})
	}
}

// watched looks at something when the answer is written.
type watched struct {
	*httptest.ResponseRecorder
	look func()
}

func (w watched) Write(p []byte) (int, error) { w.look(); return w.ResponseRecorder.Write(p) }

func TestPlacesAreFreeBeforeTheAnswer(t *testing.T) {
	e := newEnv(t)
	small, err := json.Marshal(manifest("x"))
	e.must(err)
	for _, large := range []int64{defaultLargeManifest, 10} {
		e.c.largeManifest = large
		looked := false
		w := watched{httptest.NewRecorder(), func() {
			looked = true
			for key, places := range e.c.manifests {
				if len(places) != 0 {
					t.Errorf("large over %d: %s is held during the answer", large, key)
				}
			}
		}}
		r := httptest.NewRequestWithContext(t.Context(), "POST", "/v1/snapshots", bytes.NewReader(small))
		r.Header.Set(api.HeaderProtocol, "1")
		r.Header.Set("Authorization", "Bearer "+apiToken)
		Handler(e.c).ServeHTTP(w, r)
		if w.Code != 200 || !looked {
			t.Errorf("%d %s", w.Code, w.Body)
		}
	}
}

func TestClientsLeaveRoomOnTheDisk(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	id, lease := e.started()
	var free atomic.Uint64
	var broken atomic.Bool
	free.Store(minFree - 1)
	e.c.diskFree = func(dir string) (uint64, error) {
		if dir != e.dir {
			t.Errorf("looks at %s", dir)
		}
		if broken.Load() {
			return 0, errors.New("not known")
		}
		return free.Load(), nil
	}
	const content = "a new file"
	code, err := json.Marshal(manifest(content))
	e.must(err)
	upload := map[string]string{"/v1/snapshots": string(code), "/v1/blobs": contentStream(t, []string{content}, nil)}
	for path, body := range upload {
		r := e.want(507, e.call(apiToken, "POST", path, body))
		if m := r.error(t); m.ExitCode != model.ExitInfra || !strings.Contains(m.Error, "disk of the coordinator") || !strings.Contains(m.Error, "2.0 GiB free") {
			t.Errorf("%s: %+v", path, m)
		}
	}
	if _, err := e.c.archive.Blob(sha(content)); err == nil {
		t.Error("the content was stored")
	}
	// The results of a job are taken.
	of := "/v1/agent/leases/" + lease
	e.want(204, e.call(e.tokens["n1"], "POST", of+"/log?offset=0", "x"))
	e.want(204, e.call(e.tokens["n1"], "PUT", of+"/artifacts/a", "x"))
	e.want(204, e.call(e.tokens["n1"], "POST", of+"/complete", model.Outcome{Success: true}))
	if s := e.job(id).Job.State; s != model.JobSucceeded {
		t.Errorf("the job is %s", s)
	}

	broken.Store(true)
	e.want(200, e.call(apiToken, "POST", "/v1/snapshots", upload["/v1/snapshots"]))
	e.want(204, e.call(apiToken, "POST", "/v1/blobs", upload["/v1/blobs"]))
	broken.Store(false)

	// It fills while a content arrives.
	looks := 0
	e.c.diskFree = func(string) (uint64, error) {
		if looks++; looks > 3 {
			return minFree - 1, nil
		}
		return minFree, nil
	}
	long := strings.Repeat("long", 2<<20)
	if err := e.c.PutBlob(sha(long), strings.NewReader(long)); !errors.Is(err, errNoRoom) {
		t.Errorf("err = %v", err)
	}
	if left, err := os.ReadDir(filepath.Join(e.dir, "archive", "tmp")); err != nil || len(left) != 0 {
		t.Errorf("left %v, %v", left, err)
	}
}

// Large manifests wait for each other, for their access and for all. Small ones
// never do, and a large one that does not arrive holds up nobody.
func TestLargeManifestsWait(t *testing.T) {
	e := newHTTPEnv(t)
	e.c.largeManifest = 1000
	ana, bob := e.access("ana", model.RoleUser, 0), e.access("bob", model.RoleUser, 0)
	small, err := json.Marshal(manifest("x"))
	e.must(err)
	large := string(small) + strings.Repeat(" ", 2000)
	send := func(token, body string, chunked bool) <-chan int {
		answer := make(chan int, 1)
		go func() {
			var r io.Reader = strings.NewReader(body)
			if chunked { // then no header says how long it is
				r = io.MultiReader(r)
			}
			req, _ := http.NewRequestWithContext(t.Context(), "POST", e.url+"/v1/snapshots", r)
			req.Header.Set(api.HeaderProtocol, "1")
			req.Header.Set("Authorization", "Bearer "+token)
			res, err := e.client.Do(req)
			if err != nil {
				answer <- 0
				return
			}
			_ = res.Body.Close()
			answer <- res.StatusCode
		}()
		return answer
	}
	soon := func(what string, answer <-chan int) {
		t.Helper()
		select {
		case status := <-answer:
			if status != 200 {
				t.Errorf("%s: %d", what, status)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s waits", what)
		}
	}
	waits := func(what string, answers ...<-chan int) {
		t.Helper()
		time.Sleep(200 * time.Millisecond)
		for _, answer := range answers {
			select {
			case status := <-answer:
				t.Errorf("%s did not wait: %d", what, status)
			default:
			}
		}
	}
	taken := func(key string) (n int) {
		e.c.mu.Lock()
		defer e.c.mu.Unlock()
		return len(e.c.manifests[key])
	}

	// More of them than all the places, and none arrives.
	for range 2 * maxManifests {
		e.stalled(ana, "POST", "/v1/snapshots", 5000, large)
	}
	e.awaitOpen(2 * maxManifests)
	e.eventually("their places", func() bool { return taken("access:ana")+taken("large:ana")+taken("large") == 0 })
	soon("a small one", send(ana, string(small), false))
	soon("a large one", send(ana, large, true))

	own, err := e.c.hold(t.Context(), "large:ana", 1)
	e.must(err)
	first, second := send(ana, large, false), send(ana, large, true)
	waits("a second one of ana", first, second)
	soon("one of bob", send(bob, large, false))
	for range 2 * maxManifests {
		soon("a small one of ana", send(ana, string(small), false))
	}
	own()
	soon("the first", first)
	soon("the second", second)

	var leave []func()
	for range maxLarge {
		l, err := e.c.hold(t.Context(), "large", maxLarge)
		e.must(err)
		leave = append(leave, l)
	}
	third := send(bob, large, false)
	waits("a third one of all", third)
	soon("a small one of bob", send(bob, string(small), false))
	leave[0]()
	soon("the third", third)
	leave[1]()
	if n := taken("access:ana") + taken("large:ana") + taken("large:bob") + taken("large"); n != 0 {
		t.Errorf("%d places taken", n)
	}
	if left, _ := filepath.Glob(filepath.Join(e.dir, "manifest-*")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// An answer in one piece, as sendJSON writes it: slow is fine, and the end of an
// access, which can come between two pieces, is not put off.
func TestALongWriteMovesOn(t *testing.T) {
	const size = 22 << 20
	for _, cut := range []bool{false, true} {
		t.Run(fmt.Sprintf("cut=%v", cut), func(t *testing.T) {
			t.Parallel()
			written := make(chan int, 1)
			s := httptest.NewTLSServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				w := &timedWriter{ResponseWriter: rw, wait: time.Second}
				if cut {
					time.AfterFunc(500*time.Millisecond, func() { _ = w.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)) })
				}
				n, _ := w.Write(make([]byte, size))
				written <- n
			}))
			defer s.Close()
			err := readSlowly(t, s, 1<<20, 100*time.Millisecond) // 2.2 s
			if n := <-written; (n == size) == cut || errors.Is(err, io.EOF) == cut {
				t.Errorf("%d bytes, then %v", n, err)
			}
		})
	}
}

// readSlowly reads an answer to its end, which is io.EOF if it is whole.
func readSlowly(t *testing.T, s *httptest.Server, piece int64, pause time.Duration) error {
	t.Helper()
	res, err := s.Client().Get(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	for err == nil {
		_, err = io.CopyN(io.Discard, res.Body, piece)
		time.Sleep(pause)
	}
	return err
}

type firstWrite struct {
	http.ResponseWriter
	at time.Time
}

func (f *firstWrite) Unwrap() http.ResponseWriter { return f.ResponseWriter }

func (f *firstWrite) Write(p []byte) (int, error) {
	if f.at.IsZero() {
		f.at = time.Now()
	}
	return f.ResponseWriter.Write(p)
}

// An answer that is held in memory ends also for who reads it, but too slowly. A
// file does not: TestSlowAnswersGoOn.
func TestAnswersInMemoryHaveAnEnd(t *testing.T) {
	written := make(chan time.Duration, 1)
	s := narrow(httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		first := &firstWrite{ResponseWriter: rw} // to make the JSON can take seconds
		_ = sendJSON(&timedWriter{ResponseWriter: first, wait: 200 * time.Millisecond}, strings.Repeat("x", 16<<20))
		written <- time.Since(first.at)
	})))
	defer s.Close()
	err := readSlowly(t, s, 64<<10, 20*time.Millisecond) // 5 s, and never still
	if d := <-written; d < 1500*time.Millisecond || d > 4*time.Second || errors.Is(err, io.EOF) {
		t.Errorf("ended after %s with %v, want 2 s and a cut", d, err)
	}
}

// Whoever ends an answer first wins, and the limit of each piece stays.
func TestTheSoonestEndOfAnAnswerWins(t *testing.T) {
	var last time.Time
	w := &timedWriter{ResponseWriter: deadlines{httptest.NewRecorder(), &last}, wait: time.Minute}
	now := time.Now()
	in := func(d time.Duration) bool { return last.Sub(now.Add(d)).Abs() < 10*time.Second }
	_ = w.SetWriteDeadline(now.Add(10 * time.Minute))
	if w.limit(); !in(time.Minute) {
		t.Errorf("a piece has until %s", last.Sub(now))
	}
	if w.lift(); !in(10 * time.Minute) {
		t.Errorf("between two pieces: %s", last.Sub(now))
	}
	_ = w.SetWriteDeadline(now)
	_ = w.SetWriteDeadline(now.Add(10 * time.Minute))
	if w.limit(); !in(0) {
		t.Errorf("put off until %s", last.Sub(now))
	}
}

type deadlines struct {
	http.ResponseWriter
	last *time.Time
}

func (d deadlines) SetWriteDeadline(t time.Time) error { *d.last = t; return nil }

func TestJobsAndArtifactsLeaveRoomOnTheDisk(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	old := e.request("test")
	old.IdempotencyKey = sha("old")[:32]
	id := into[api.SubmitResponse](t, e.want(200, e.call(apiToken, "POST", "/v1/jobs", old))).ID
	lease := e.start("n1")
	var free atomic.Uint64
	e.c.diskFree = func(string) (uint64, error) { return free.Load(), nil }
	of := "/v1/agent/leases/" + lease
	n1 := e.tokens["n1"]

	free.Store(minFree - 1)
	fresh := e.request("other")
	r := e.want(507, e.call(apiToken, "POST", "/v1/jobs", fresh))
	if m := r.error(t); m.ExitCode != model.ExitInfra || !strings.Contains(m.Error, "disk of the coordinator") {
		t.Errorf("%+v", m)
	}
	if again := into[api.SubmitResponse](t, e.want(200, e.call(apiToken, "POST", "/v1/jobs", old))); !again.Existed || again.ID != id {
		t.Errorf("repeated: %+v", again)
	}
	e.want(204, e.call(n1, "PUT", of+"/artifacts/a", "x")) // the reserve is for these

	free.Store(minFreeResults - 1)
	r = e.want(507, e.call(n1, "PUT", of+"/artifacts/b", "x"))
	if m := r.error(t); m.ExitCode != model.ExitInfra || !strings.Contains(m.Error, "disk of the coordinator") {
		t.Errorf("%+v", m)
	}
	e.want(204, e.call(n1, "POST", of+"/log?offset=0", "x"))
	free.Store(minFreeLogs - 1)
	r = e.want(507, e.call(n1, "POST", of+"/log?offset=1", "y"))
	if m := r.error(t); m.ExitCode != model.ExitInfra || !strings.Contains(m.Error, "0.2 GiB free, and this needs 0.25") {
		t.Errorf("%+v", m)
	}
	if b, err := os.ReadFile(filepath.Join(e.c.leaseDir(lease), "log")); err != nil || string(b) != "x" {
		t.Errorf("log %q, %v", b, err)
	}

	// It fills while one arrives.
	looks := 0
	e.c.diskFree = func(string) (uint64, error) {
		if looks++; looks > 2 {
			return minFreeResults - 1, nil
		}
		return minFreeResults, nil
	}
	e.want(507, e.call(n1, "PUT", of+"/artifacts/c", strings.Repeat("long", 1<<20)))
	if left, _ := os.ReadDir(filepath.Join(e.c.leaseDir(lease), "tmp")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
	if got := e.list(id); len(got) != 1 || got[0] != "a" {
		t.Errorf("stored %q", got)
	}
	e.c.diskFree = func(string) (uint64, error) { return 0, nil }
	e.want(204, e.call(n1, "POST", of+"/complete", model.Outcome{Success: true}))
	if s := e.job(id).Job.State; s != model.JobSucceeded {
		t.Errorf("the job is %s", s)
	}
}
