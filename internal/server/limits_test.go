package server

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/store"
)

func (e *httpEnv) dial() *tls.Conn {
	e.t.Helper()
	conn, err := tls.Dial("tcp", strings.TrimPrefix(e.url, "https://"), e.client.Transport.(*http.Transport).TLSClientConfig)
	e.must(err)
	e.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// stalled opens a connection of its own and sends a request whose body, of length
// bytes, stops after sent. The answer, or the cut, comes on the channel: 0.
func (e *httpEnv) stalled(token, method, path string, length int, sent string) (<-chan int, *tls.Conn) {
	e.t.Helper()
	conn := e.dial()
	_, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: x\r\n%s: 1\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n%s",
		method, path, api.HeaderProtocol, token, length, sent)
	e.must(err)
	answer := make(chan int, 1)
	go func() {
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			answer <- 0
			return
		}
		_ = res.Body.Close()
		answer <- res.StatusCode
	}()
	return answer, conn
}

// openRequests are those that count for the limit.
func (e *httpEnv) openRequests() (n int) {
	e.c.mu.Lock()
	defer e.c.mu.Unlock()
	for _, open := range e.c.requests {
		n += open
	}
	return n
}

func (e *httpEnv) awaitOpen(n int) {
	e.t.Helper()
	e.eventually(fmt.Sprintf("%d open requests", n), func() bool { return e.openRequests() == n })
}

func heap() int64 {
	runtime.GC()
	runtime.GC() // what the pools held
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

func TestStalledBodiesDoNotKeepMemory(t *testing.T) {
	const conns, size = 40, 1 << 20
	e := newHTTPEnv(t, "n1")
	e.c.bodyWait = 1500 * time.Millisecond
	eve := e.access("eve", model.RoleViewer, 0)
	before := heap()
	body := strings.Repeat("x", size-1)
	var answers []<-chan int
	for i := range conns {
		token, method, path := eve, "GET", "/v1/status"
		if i%2 == 1 {
			token, method, path = e.tokens["n1"], "POST", "/v1/agent/heartbeat"
		}
		answer, _ := e.stalled(token, method, path, size, body)
		answers = append(answers, answer)
	}
	for _, answer := range answers {
		select {
		case status := <-answer:
			if status != 0 && status != 400 {
				t.Errorf("status %d", status)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("a body that does not come is still waited for: the heap grew by %d MiB", (heap()-before)>>20)
		}
	}
	e.awaitOpen(0)
	if grown := heap() - before; grown > conns*size/4 {
		t.Errorf("the heap grew by %d MiB", grown>>20)
	}
}

// A stream may take as long as it likes, but not stand still. A manifest is held
// in memory: it has to be over.
func TestStreamsMayNotStandStill(t *testing.T) {
	e := newHTTPEnv(t)
	e.c.bodyWait, e.c.strangerWait = time.Second, time.Second // on a busy machine less is not enough for TLS
	soon := func(what string, answer <-chan int, want int) {
		t.Helper()
		select {
		case status := <-answer:
			if status != want {
				t.Errorf("%s: status %d, want %d", what, status, want)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("%s is held", what)
		}
	}
	content := contentStream(t, []string{strings.Repeat("slow", 1000)}, nil)
	drip := func(path, body string) <-chan int {
		answer, conn := e.stalled(apiToken, "POST", path, len(body), "")
		go func() {
			for i := range 10 { // 2.3 s, over every limit but never still
				time.Sleep(230 * time.Millisecond)
				_, _ = io.WriteString(conn, body[len(body)*i/10:len(body)*(i+1)/10])
			}
		}()
		return answer
	}
	// All at once, so that the test takes no longer than the slowest.
	still, _ := e.stalled(apiToken, "POST", "/v1/blobs", len(content), content[:10])
	refused, _ := e.stalled(apiToken, "POST", "/v1/blobs", 1000, "not a stream at all")
	stream, list := drip("/v1/blobs", content), drip("/v1/snapshots", `{"entries":`+strings.Repeat(" ", 100)+`[]}`)
	soon("a stream that stands still", still, 400)
	soon("a stream refused at its first byte, with the rest still to come", refused, 400)
	soon("a slow stream", stream, 204)
	soon("a slow manifest", list, 400)
	e.awaitOpen(0)
}

// However a request ends, its place is free again.
func TestOpenRequestsAreCounted(t *testing.T) {
	e := newHTTPEnv(t, "n1", "n2")
	e.c.maxOpen, e.c.bodyWait = 2, 20*time.Second
	ana, bob := e.access("ana", model.RoleUser, 0), e.access("bob", model.RoleUser, 0)
	n1, n2 := e.tokens["n1"], e.tokens["n2"]
	for _, who := range []struct{ token, other, method, path, name string }{
		{ana, bob, "GET", "/v1/status", "2 of access ana are open"},
		{n1, n2, "POST", "/v1/agent/heartbeat", "2 of n1 are open"},
	} {
		_, gone := e.stalled(who.token, who.method, who.path, 3, "{")
		answer, late := e.stalled(who.token, who.method, who.path, 3, "{")
		e.awaitOpen(2)
		r := e.want(429, e.call(who.token, who.method, who.path, "{}"))
		if m := r.error(t); m.ExitCode != model.ExitInfra || !strings.Contains(m.Error, "try again") || !strings.Contains(m.Error, who.name) {
			t.Errorf("%+v", m)
		}
		e.want(200, e.call(who.other, who.method, who.path, "{}"))
		if e.openRequests() != 2 {
			t.Errorf("%d open after one was refused", e.openRequests())
		}
		_ = gone.Close() // the client went away
		e.awaitOpen(1)
		e.want(200, e.call(who.token, who.method, who.path, "{}"))
		_, err := io.WriteString(late, "} ") // it ends well
		e.must(err)
		if status := <-answer; status != 200 {
			t.Errorf("status %d", status)
		}
		e.awaitOpen(0)
	}

	// A download that is broken off is a panic for the server.
	func() {
		defer func() { _ = recover() }()
		h := &handler{e.c}
		r, err := http.NewRequestWithContext(t.Context(), "GET", "/", http.NoBody)
		e.must(err)
		_ = h.visit(discard{}, r, model.Access{Name: "ana"}, e.c.registrations(), maxJSON,
			func(http.ResponseWriter, *http.Request, model.Access) error { panic(http.ErrAbortHandler) })
	}()
	e.awaitOpen(0)

	// And one that ends with its access.
	answer, _ := e.stalled(ana, "GET", "/v1/status", 3, "{")
	e.awaitOpen(1)
	e.want(200, e.call(apiToken, "DELETE", "/v1/tokens/ana", nil))
	if status := <-answer; status != 0 && status != 401 {
		t.Errorf("status %d", status)
	}
	e.awaitOpen(0)
}

type discard struct{}

func (discard) Header() http.Header         { return http.Header{} }
func (discard) Write(b []byte) (int, error) { return len(b), nil }
func (discard) WriteHeader(int)             {}

// Who stalls the manifests of an access holds up that access alone, and only until
// they end, however they do.
func TestManifestsWaitForAPlace(t *testing.T) {
	e := newHTTPEnv(t)
	ana, bob := e.access("ana", model.RoleUser, 0), e.access("bob", model.RoleUser, 0)
	const path = "/v1/snapshots"
	small, err := json.Marshal(manifest("x"))
	e.must(err)
	// send posts whole manifests at once, whose statuses come on the channel.
	send := func(token string, n int) <-chan int {
		answers := make(chan int, n)
		for range n {
			answer, _ := e.stalled(token, "POST", path, len(small), string(small))
			go func() { answers <- <-answer }()
		}
		return answers
	}
	all := func(answers <-chan int, n, want int) {
		t.Helper()
		for i := range n {
			select {
			case status := <-answers:
				if status != want {
					t.Fatalf("status %d, want %d", status, want)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%d of %d are still waiting", n-i, n)
			}
		}
	}
	taken := func(n int) {
		t.Helper()
		e.eventually(fmt.Sprintf("%d places taken", n), func() bool {
			e.c.mu.Lock()
			defer e.c.mu.Unlock()
			return len(e.c.manifests[accessKey("ana")]) == n
		})
	}
	all(send(ana, 30), 30, 200)
	taken(0)

	var stalled []<-chan int
	var conns []*tls.Conn
	for range maxManifests {
		answer, conn := e.stalled(ana, "POST", path, 3, "{")
		stalled, conns = append(stalled, answer), append(conns, conn)
	}
	taken(maxManifests)
	waiting := send(ana, 30)
	e.awaitOpen(maxManifests + 30)
	all(send(bob, 30), 30, 200)
	select {
	case status := <-waiting:
		t.Fatalf("one did not wait: status %d", status)
	case <-time.After(100 * time.Millisecond):
	}
	_ = conns[0].Close() // the client went away: one place is enough for all
	all(waiting, 30, 200)
	_, err = io.WriteString(conns[1], "x}") // refused
	e.must(err)
	all(stalled[1], 1, 400)
	taken(maxManifests - 2)

	// Its access can end while it waits.
	for range 2 {
		e.stalled(ana, "POST", path, 3, "{")
	}
	taken(maxManifests)
	waiting = send(ana, 1)
	e.awaitOpen(maxManifests + 1)
	e.want(200, e.call(apiToken, "DELETE", "/v1/tokens/ana", nil))
	all(waiting, 1, 401)
	taken(0)
	e.awaitOpen(0)
}

// storeHuge writes a manifest near the largest size where the archive keeps them:
// making one the usual way would take the memory that the test measures.
func (e *env) storeHuge(entries int) (id string, size int) {
	e.t.Helper()
	sum := sha256.New()
	file := filepath.Join(e.dir, "archive", "manifests", "new")
	f, err := os.Create(file)
	e.must(err)
	w := bufio.NewWriter(io.MultiWriter(f, sum))
	content := sha("x")
	long := strings.Repeat("d/", 500) // fewer entries: the race detector is slow
	for i := range entries {
		before := ","
		if i == 0 {
			before = `{"entries":[`
		}
		n, _ := fmt.Fprintf(w, `%s{"path":"%sf%06d","mode":420,"size":1,"sha256":"%s"}`, before, long, i, content)
		size += n
	}
	_, _ = w.WriteString("]}")
	e.must(errors.Join(w.Flush(), f.Close()))
	id = hex.EncodeToString(sum.Sum(nil))
	e.must(os.Rename(file, filepath.Join(filepath.Dir(file), id+".json")))
	return id, size
}

// Whatever loads a stored manifest: submissions, and what nodes ask for.
func TestManifestsAtOnceStaySmallInMemory(t *testing.T) {
	const bound = 256 << 20 // whole, they would take more than 2 GiB
	e := newHTTPEnv(t, "n1")
	r := e.request("test")
	var size int
	entries, submissions, others := 55_000, 30, 5
	if info, ok := debug.ReadBuildInfo(); ok && slices.Contains(info.Settings, debug.BuildSetting{Key: "-race", Value: "true"}) {
		entries, submissions, others = 5_000, 4, 1 // it looks for races, not at the memory, and would take minutes
	}
	r.SnapshotID, size = e.storeHuge(entries)
	if entries == 55_000 && (size < 55<<20 || size > maxManifest) {
		t.Fatalf("%d MiB", size>>20)
	}
	e.submit(r)
	e.start("n1")
	r.Fresh = true
	get := func(method, path string, body string, want int, whole int64) error {
		req, err := http.NewRequestWithContext(t.Context(), method, e.url+path, strings.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set(api.HeaderProtocol, "1")
		req.Header.Set("Authorization", "Bearer "+e.tokens["n1"])
		res, err := e.client.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		n, err := io.Copy(io.Discard, res.Body)
		if err == nil && (res.StatusCode != want || n < whole) {
			err = fmt.Errorf("%s: status %d, %d bytes", path, res.StatusCode, n)
		}
		return err
	}

	before := heap()
	done := make(chan error, submissions+2*others)
	for range submissions {
		go func() { _, err := e.c.Submit(t.Context(), "api", r); done <- err }()
	}
	for range others {
		go func() { done <- get("GET", "/v1/agent/snapshots/"+r.SnapshotID, "", 200, int64(size)) }()
		// Not in it, which only the whole of it can tell.
		go func() {
			done <- get("POST", "/v1/agent/blobs", fmt.Sprintf(`{"snapshot":%q,"sha256":[%q]}`, r.SnapshotID, sha("no")), 404, 0)
		}()
	}
	var most int64
	for left := cap(done); left > 0; {
		select {
		case err := <-done:
			left--
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Millisecond):
		}
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		most = max(most, int64(m.HeapAlloc)-before)
	}
	t.Logf("%d at once of %d MiB each: %d MiB at most", cap(done), size>>20, most>>20)
	if most > bound {
		t.Errorf("the heap grew by %d MiB", most>>20)
	}
}

func TestAWaitForAPlaceEnds(t *testing.T) {
	e := newEnv(t)
	e.c.bodyWait = 10 * time.Millisecond
	for range maxManifests {
		_, err := e.c.hold(t.Context(), accessKey("ana"), maxManifests)
		e.must(err)
	}
	if _, err := e.c.hold(t.Context(), accessKey("ana"), maxManifests); !errors.Is(err, errBusy) {
		t.Errorf("err = %v", err)
	}
}

func TestJobsHaveASize(t *testing.T) {
	if whole := maxJob * store.MaxUnfinished; whole > 64<<20 {
		t.Errorf("the queue of one access can take %d MiB at each pass", whole>>20)
	}
	e := newEnv(t, "n1")
	long := strings.Repeat("x", maxJob)
	for name, change := range map[string]func(*api.SubmitRequest){
		"setup":    func(r *api.SubmitRequest) { r.Setup = long },
		"run":      func(r *api.SubmitRequest) { r.Spec.Run = long },
		"env":      func(r *api.SubmitRequest) { r.Spec.Env = map[string]string{"A": long} },
		"together": func(r *api.SubmitRequest) { r.Setup, r.Spec.Setup = long[:maxJob/2], long[:maxJob/2] },
	} {
		r := e.request(name)
		change(&r)
		e.refused(r, model.ExitConfig, "too large")
	}
	for _, id := range []string{"x", strings.Repeat("A", 32), strings.Repeat("a", 33), strings.Repeat("a", 31) + "\n", long} {
		r := e.request("test")
		r.Source = id
		e.refused(r, model.ExitConfig, "invalid source")
		r = e.request("test")
		r.IdempotencyKey = id
		e.refused(r, model.ExitConfig, "invalid idempotency key")
	}
	r := e.request("test")
	r.Setup = long[:maxJob-1024]
	e.submit(r)
}

// The longest list that --failed can send, in the form that takes most room, goes
// with the largest job.
func TestTheLongestListOfFailedTestsFits(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	r := e.request("test")
	r.Setup = strings.Repeat("x", maxJob-1024)
	r.Spec.Run, r.Spec.Suite = "", &config.Suite{Type: config.SuitePnpm, Filter: []string{"./a"}}
	name := strings.Repeat("<", 64<<10/model.MaxFailures/2) // six bytes each in JSON
	for i := range model.MaxFailures {
		r.Only = append(r.Only, model.Failure{Package: name, Test: name, Key: model.TestKey(fmt.Sprint(i)), Cut: "package,test,file", Suite: true})
	}
	b, err := json.Marshal(r)
	e.must(err)
	if len(b) < maxJob+(384<<10) || len(b) > maxJSON {
		t.Errorf("%d KiB", len(b)>>10)
	}
	e.want(200, e.call(apiToken, "POST", "/v1/jobs", r))
}

func TestTooManyJobsSaysWhatToDo(t *testing.T) {
	e := newEnv(t, "n1")
	r := e.request("test")
	r.IdempotencyKey = sha("first")[:32]
	first := e.submit(r)
	// One by one takes seconds with the race detector.
	db, err := sql.Open("sqlite", filepath.Join(e.dir, "stormo.db"))
	e.must(err)
	defer db.Close()
	_, err = db.Exec(`WITH RECURSIVE n (i) AS (SELECT 2 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO jobs (project, name, snapshot_id, key, idempotency_key, submitter, source, setup, forced_node, fresh, spec, wait_since, created)
		SELECT project, 'x', snapshot_id, i, '', submitter, source, setup, forced_node, 1, spec, wait_since, created FROM jobs, n`, store.MaxUnfinished)
	e.must(err)
	if again := e.submit(r); again != first {
		t.Errorf("repeated: job %s", again)
	}
	r.IdempotencyKey, r.Fresh = "", true
	_, err = e.c.Submit(t.Context(), "api", r)
	if exitCode(err) != model.ExitInfra || !strings.Contains(err.Error(), "stormo cancel") {
		t.Errorf("%v", err)
	}
	if _, err := e.c.Submit(t.Context(), "bob", r); err != nil {
		t.Errorf("another access: %v", err)
	}
}

// The database can know of a revocation before the open requests do.
func TestRevokedInTheDatabaseFirst(t *testing.T) {
	e := newHTTPEnv(t)
	bad := e.access("bad", model.RoleAdmin, 0)
	h := &handler{e.c}
	serve := h.answer(h.allow(model.RoleAdmin, maxJSON, func(w http.ResponseWriter, r *http.Request, who model.Access) error {
		_, err := e.c.store.RevokeAccess(context.Background(), "bad")
		e.must(err)
		return h.postToken(w, r, who)
	}))
	req := httptest.NewRequestWithContext(t.Context(), "POST", "/v1/tokens", strings.NewReader(`{"name":"bad.2","role":"admin"}`))
	req.Header.Set("Authorization", "Bearer "+bad)
	w := httptest.NewRecorder()
	serve.ServeHTTP(w, req)
	if w.Code != 401 || !strings.Contains(w.Body.String(), errAccessRevoked.Error()) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if _, there := e.tokenList()["bad.2"]; there {
		t.Error("the access was added")
	}
}

// A place can come from a request that ends because the access was revoked: whoever
// waits for it then has the same access, and must not go on with it.
func TestPlaceOfARevokedAccessIsNotTaken(t *testing.T) {
	e := newEnv(t)
	ctx, revoke := context.WithCancel(t.Context())
	first, err := e.c.hold(ctx, "k", 1)
	e.must(err)
	got := make(chan error, 1)
	go func() {
		leave, err := e.c.hold(ctx, "k", 1)
		if err == nil {
			leave()
		}
		got <- err
	}()
	// As RevokeAccess does: it ends one request after the other, with the lock.
	e.c.mu.Lock()
	places := e.c.manifests["k"]
	first()
	for deadline := time.Now().Add(5 * time.Second); len(places) == 0 && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond) // until the second one has the place
	}
	time.Sleep(20 * time.Millisecond)
	revoke()
	e.c.mu.Unlock()
	if err := <-got; !errors.Is(err, context.Canceled) {
		t.Errorf("went on: %v", err)
	}
	if len(places) != 0 {
		t.Error("the place was not given back")
	}
}
