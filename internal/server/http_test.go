package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/snapshot"
)

const apiToken = "api-secret"

type httpEnv struct {
	*env
	url    string
	client *http.Client
}

func newHTTPEnv(t *testing.T, nodes ...string) *httpEnv {
	t.Helper()
	e := newEnv(t, nodes...)
	e.c.pollWait = 20 * time.Millisecond
	h := &httpEnv{env: e}
	h.serve()
	return h
}

// serve serves the coordinator as it is now.
func (e *httpEnv) serve() {
	e.c.Announce(publicHost, publicFingerprint)
	s := httptest.NewTLSServer(Handler(e.c))
	e.t.Cleanup(s.Close)
	e.url, e.client = s.URL, s.Client()
}

type reply struct {
	status int
	header http.Header
	body   string
}

func (r reply) error(t *testing.T) api.Error {
	t.Helper()
	var e api.Error
	if err := json.Unmarshal([]byte(r.body), &e); err != nil || e.Error == "" {
		t.Fatalf("not an api.Error: %q", r.body)
	}
	return e
}

// send makes a request; change may alter it before it leaves.
func (e *httpEnv) send(token, method, path string, body io.Reader, change func(*http.Request)) reply {
	e.t.Helper()
	req, err := http.NewRequestWithContext(e.t.Context(), method, e.url+path, body)
	e.must(err)
	req.Header.Set(api.HeaderProtocol, "1")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if change != nil {
		change(req)
	}
	res, err := e.client.Do(req)
	e.must(err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	e.must(err)
	return reply{res.StatusCode, res.Header, string(b)}
}

func (e *httpEnv) call(token, method, path string, in any) reply {
	e.t.Helper()
	var body io.Reader
	switch v := in.(type) {
	case nil:
	case string:
		body = strings.NewReader(v)
	default:
		b, err := json.Marshal(v)
		e.must(err)
		body = bytes.NewReader(b)
	}
	return e.send(token, method, path, body, nil)
}

func (e *httpEnv) want(status int, r reply) reply {
	e.t.Helper()
	if r.status != status {
		e.t.Fatalf("status %d, want %d: %s", r.status, status, r.body)
	}
	return r
}

func into[T any](t *testing.T, r reply) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(r.body), &v); err != nil {
		t.Fatalf("%v: %s", err, r.body)
	}
	return v
}

// started submits a job and has n1 start it.
func (e *httpEnv) started() (id, lease string) {
	e.t.Helper()
	id = e.submit(e.request("test"))
	return id, e.start("n1")
}

func TestWholeJobOverHTTP(t *testing.T) {
	e := newHTTPEnv(t)
	e.run()
	const token = "node-token"
	e.want(204, e.join(e.enroll("n1", false).Secret, token))
	beat := func(held ...string) api.HeartbeatResponse {
		return into[api.HeartbeatResponse](t, e.want(200, e.call(token, "POST", "/v1/agent/heartbeat", api.HeartbeatRequest{Info: healthy(), Held: held})))
	}
	beat()
	e.want(204, e.call(token, "POST", "/v1/agent/poll", nil))

	snap := into[api.SnapshotResponse](t, e.want(200, e.call(apiToken, "POST", "/v1/snapshots", manifest("x"))))
	if !slices.Equal(snap.Missing, []string{sha("x")}) {
		t.Fatalf("missing %v", snap.Missing)
	}
	submit := api.SubmitRequest{Project: "example", Name: "test", SnapshotID: snap.ID, Spec: e.request("x").Spec}
	submit.SnapshotID = snap.ID
	e.want(204, e.call(apiToken, "POST", "/v1/blobs", contentStream(t, []string{"x"}, nil)))
	if again := into[api.SnapshotResponse](t, e.want(200, e.call(apiToken, "POST", "/v1/snapshots", manifest("x")))); again.Missing == nil || len(again.Missing) != 0 {
		t.Fatalf("complete snapshot: missing %v", again.Missing)
	}
	job := into[api.SubmitResponse](t, e.want(200, e.call(apiToken, "POST", "/v1/jobs", submit)))
	if again := into[api.SubmitResponse](t, e.want(200, e.call(apiToken, "POST", "/v1/jobs", submit))); again != (api.SubmitResponse{ID: job.ID, Existed: true}) {
		t.Fatalf("again: %+v", again)
	}

	e.c.pollWait = 10 * time.Second
	a := into[api.Assignment](t, e.want(200, e.call(token, "POST", "/v1/agent/poll", nil)))
	if a.Job.ID != job.ID || a.Job.SnapshotID != snap.ID {
		t.Fatalf("got %+v", a)
	}
	lease := "/v1/agent/leases/" + a.Lease
	e.want(204, e.call(token, "POST", lease+"/confirm", nil))
	if m := into[snapshot.Manifest](t, e.want(200, e.call(token, "GET", "/v1/agent/snapshots/"+snap.ID, nil))); len(m.Entries) != 1 {
		t.Fatalf("manifest %+v", m)
	}
	r := e.want(200, e.call(token, "POST", "/v1/agent/blobs", api.ContentsRequest{Snapshot: snap.ID, SHA256: snap.Missing}))
	if got, err := contentsOf(r.body); err != nil || !slices.Equal(got, []string{"x"}) {
		t.Fatalf("contents %q, %v", got, err)
	}
	if r := beat(a.Lease); len(r.Stop) != 0 {
		t.Fatalf("stop %v", r.Stop)
	}
	e.want(204, e.call(token, "POST", lease+"/log?offset=0", "hello"))
	outcome := model.Outcome{Success: true, Summary: "ok", Tools: map[string]string{"go": "1.26.1"},
		Tests: &model.Tests{Executed: 2, Failed: 1, Skipped: 1, Problems: []string{"p"},
			Failures: []model.Failure{{Package: "a", Test: "t", File: "a/b.ts", Line: 3, Message: "m"}}}}
	e.want(204, e.call(token, "POST", lease+"/complete", outcome))
	e.want(204, e.call(token, "POST", lease+"/complete", outcome))

	v := into[api.JobView](t, e.want(200, e.call(apiToken, "GET", "/v1/jobs/"+job.ID, nil)))
	if v.Job.State != model.JobSucceeded || !reflect.DeepEqual(v.Job.Outcome, outcome) || len(v.Attempts) != 1 {
		t.Fatalf("got %+v", v)
	}
	if s := into[api.Status](t, e.want(200, e.call(apiToken, "GET", "/v1/status", nil))); len(s.Nodes) != 1 || s.Queued+s.Running != 0 {
		t.Fatalf("status %+v", s)
	}
}

type route struct{ method, path string }

var (
	agentRoutes = []route{
		{"POST", "/v1/agent/poll"}, {"POST", "/v1/agent/heartbeat"},
		{"POST", "/v1/agent/leases/x/confirm"}, {"POST", "/v1/agent/leases/x/log"}, {"POST", "/v1/agent/leases/x/complete"},
		{"PUT", "/v1/agent/leases/x/artifacts/a"}, {"GET", "/v1/agent/snapshots/x"}, {"POST", "/v1/agent/blobs"},
	}
	apiRoutes = []route{
		{"POST", "/v1/snapshots"}, {"POST", "/v1/blobs"}, {"POST", "/v1/jobs"}, {"GET", "/v1/jobs/1"}, {"GET", "/v1/jobs/1/log"},
		{"GET", "/v1/jobs/1/artifacts"}, {"GET", "/v1/jobs/1/artifacts/a"}, {"POST", "/v1/jobs/1/cancel"}, {"GET", "/v1/status"},
		{"POST", "/v1/nodes/enroll"}, {"POST", "/v1/nodes/n1/drain"}, {"POST", "/v1/nodes/n1/resume"},
		{"DELETE", "/v1/nodes/n1"},
	}
)

func TestTokensOpenOnlyTheirRoutes(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	check := func(routes []route, wrong string) {
		for _, r := range routes {
			for _, token := range []string{"", "wrong", wrong} {
				if got := e.call(token, r.method, r.path, nil); got.status != 401 || got.error(t).ExitCode != model.ExitConfig {
					t.Errorf("%s %s with token %q: %d %s", r.method, r.path, token, got.status, got.body)
				}
			}
		}
	}
	check(agentRoutes, apiToken)
	check(apiRoutes, e.tokens["n1"])
	e.want(200, e.call(apiToken, "GET", "/v1/status", nil))

	e.want(204, e.call(apiToken, "DELETE", "/v1/nodes/n1", nil))
	e.want(401, e.call(e.tokens["n1"], "POST", "/v1/agent/poll", nil))
}

func TestEmptyAPITokenOpensNothing(t *testing.T) {
	e := newHTTPEnv(t)
	e.must(e.c.Close())
	cfg := e.config()
	cfg.DataDir, cfg.APIToken = t.TempDir(), ""
	var err error
	e.c, err = NewCore(cfg)
	e.must(err)
	e.serve()
	e.want(401, e.call("", "GET", "/v1/status", nil))
	e.want(401, e.send("", "GET", "/v1/status", nil, func(r *http.Request) { r.Header.Set("Authorization", "Bearer ") }))
}

func TestHealthNeedsNoToken(t *testing.T) {
	e := newHTTPEnv(t)
	e.want(200, e.send("", "GET", "/healthz", nil, func(r *http.Request) { r.Header.Del(api.HeaderProtocol) }))
}

func TestOtherProtocolIsRefused(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	for version, update := range map[string]string{
		"0": "update stormo on the machine that sent", "": "update stormo on the machine that sent",
		"x": "update stormo on the machine that sent", "2": "update stormo on the coordinator",
	} {
		for token, rs := range map[string][]route{apiToken: apiRoutes, e.tokens["n1"]: agentRoutes} {
			for _, r := range rs {
				got := e.send(token, r.method, r.path, nil, func(r *http.Request) { r.Header.Set(api.HeaderProtocol, version) })
				if got.status != 426 || !strings.Contains(got.error(t).Error, update) || got.header.Get(api.HeaderProtocol) != "1" {
					t.Errorf("%s %s with protocol %q: %d %s", r.method, r.path, version, got.status, got.body)
				}
			}
		}
	}
}

func TestLostLeaseIsAConflict(t *testing.T) {
	e := newHTTPEnv(t, "n1", "n2")
	id, lease := e.started()
	check := func(when, node, lease string) {
		t.Helper()
		for _, r := range []route{{"POST", "confirm"}, {"POST", "log?offset=0"}, {"PUT", "artifacts/a"}, {"POST", "complete"}} {
			got := e.call(e.tokens[node], r.method, "/v1/agent/leases/"+lease+"/"+r.path, "{}")
			if got.status != 409 || got.error(t).ExitCode != model.ExitInfra {
				t.Errorf("%s, %s: %d %s", when, r.path, got.status, got.body)
			}
		}
	}
	check("another node", "n2", lease)
	check("unknown lease", "n1", "nope")
	check("path as lease", "n1", "..%2F..%2Fx")
	e.must(e.c.Cancel(t.Context(), id))
	check("superseded", "n1", lease)
	entries, err := os.ReadDir(filepath.Join(e.dir, "leases"))
	if e.must(err); len(entries) != 0 {
		t.Errorf("refused writes left %v", entries)
	}
}

// zeros is an endless body.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestBodyLimits(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	_, lease := e.started()
	const jsonLimit, manifestLimit, artifactLimit = 1 << 20, 64 << 20, 2 << 30
	h := Handler(e.c)
	for _, tt := range []struct {
		token string
		route
		limit int64
	}{
		{apiToken, route{"POST", "/v1/snapshots"}, manifestLimit},
		{apiToken, route{"POST", "/v1/blobs"}, api.MaxStreamRequest},
		{apiToken, route{"POST", "/v1/jobs"}, jsonLimit},
		{apiToken, route{"POST", "/v1/jobs/1/cancel"}, jsonLimit},
		{apiToken, route{"POST", "/v1/nodes/enroll"}, jsonLimit},
		{apiToken, route{"POST", "/v1/nodes/n1/drain"}, jsonLimit},
		{e.tokens["n1"], route{"POST", "/v1/agent/poll"}, jsonLimit},
		{e.tokens["n1"], route{"POST", "/v1/agent/heartbeat"}, jsonLimit},
		{e.tokens["n1"], route{"POST", "/v1/agent/blobs"}, jsonLimit},
		{e.tokens["n1"], route{"POST", "/v1/agent/leases/" + lease + "/confirm"}, jsonLimit},
		{e.tokens["n1"], route{"POST", "/v1/agent/leases/" + lease + "/complete"}, jsonLimit},
		{e.tokens["n1"], route{"POST", "/v1/agent/leases/" + lease + "/log?offset=0"}, jsonLimit},
		{e.tokens["n1"], route{"PUT", "/v1/agent/leases/" + lease + "/artifacts/a"}, artifactLimit},
	} {
		// The declared size is enough to refuse; the body is never read.
		req := httptest.NewRequest(tt.method, tt.path, errReader{errors.New("body was read")})
		req.ContentLength = tt.limit + 1
		req.Header.Set("Authorization", "Bearer "+tt.token)
		req.Header.Set(api.HeaderProtocol, "1")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if r := (reply{w.Code, w.Header(), w.Body.String()}); r.status != 413 || r.error(t).ExitCode != model.ExitConfig {
			t.Errorf("%s %s, declared: %d %s", tt.method, tt.path, r.status, r.body)
		}
		if tt.limit >= artifactLimit {
			continue // too much to send in a test
		}
		// Without a declared size the count decides, over a real connection.
		if r := e.send(tt.token, tt.method, tt.path, io.LimitReader(zeros{}, tt.limit+1), nil); r.status != 413 {
			t.Errorf("%s %s, streamed: %d %s", tt.method, tt.path, r.status, r.body)
		}
	}
	// Exactly the limit is allowed.
	if r := e.send(e.tokens["n1"], "POST", "/v1/agent/leases/"+lease+"/log?offset=0", io.LimitReader(zeros{}, jsonLimit), nil); r.status != 204 {
		t.Errorf("full log block: %d %s", r.status, r.body)
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

func TestUnknownIDs(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	none := sha("none")
	for _, tt := range []struct{ token, method, path string }{
		{apiToken, "GET", "/v1/jobs/99"}, {apiToken, "GET", "/v1/jobs/99/log"}, {apiToken, "GET", "/v1/jobs/..%2Fx"},
		{apiToken, "GET", "/v1/jobs/99/artifacts"}, {apiToken, "GET", "/v1/jobs/99/artifacts/a"}, {apiToken, "POST", "/v1/jobs/99/cancel"},
		{apiToken, "POST", "/v1/nodes/n9/drain"}, {apiToken, "POST", "/v1/nodes/n9/resume"}, {apiToken, "DELETE", "/v1/nodes/n9"},
		{e.tokens["n1"], "GET", "/v1/agent/snapshots/" + none},
		{apiToken, "GET", "/v1/nothing"},
	} {
		if r := e.call(tt.token, tt.method, tt.path, nil); r.status != 404 || r.error(t).ExitCode != model.ExitConfig {
			t.Errorf("%s %s: %d %s", tt.method, tt.path, r.status, r.body)
		}
	}
}

func TestRefusalsOverHTTP(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	noNode, incomplete, invalid := e.request("a"), e.request("b"), e.request("c")
	noNode.Spec.Needs.OS = []string{"linux"}
	incomplete.SnapshotID = sha("none")
	invalid.Project = "../x"
	for _, tt := range []struct {
		method, path string
		in           any
		status, code int
	}{
		{"POST", "/v1/jobs", noNode, 422, model.ExitNoNode},
		{"POST", "/v1/jobs", incomplete, 409, model.ExitInfra},
		{"POST", "/v1/jobs", invalid, 400, model.ExitConfig},
		{"POST", "/v1/jobs", "{", 400, model.ExitConfig},
		{"POST", "/v1/snapshots", snapshot.Manifest{Entries: []snapshot.Entry{{Path: "../../x", SHA256: sha("x")}}}, 400, model.ExitConfig},
		{"POST", "/v1/blobs", contentStream(t, []string{"not x"}, map[string]string{"not x": sha("x")}), 400, model.ExitInfra},
		{"POST", "/v1/blobs", "not a stream", 400, model.ExitInfra},
		{"POST", "/v1/nodes/enroll", api.EnrollRequest{ID: "n1"}, 409, model.ExitConfig},
		{"POST", "/v1/nodes/enroll", api.EnrollRequest{}, 400, model.ExitConfig},
	} {
		if r := e.call(apiToken, tt.method, tt.path, tt.in); r.status != tt.status || r.error(t).ExitCode != tt.code {
			t.Errorf("%s %s: %d %s; want %d, exit code %d", tt.method, tt.path, r.status, r.body, tt.status, tt.code)
		}
	}
	e.want(204, e.join(e.enroll("n1", true).Secret, "new"))
	e.want(401, e.call(e.tokens["n1"], "POST", "/v1/agent/poll", nil))
}

func TestDrainAndResume(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	e.submit(e.request("test"))
	e.want(204, e.call(apiToken, "POST", "/v1/nodes/n1/drain", nil))
	if a := e.tryPoll("n1"); a != nil {
		t.Fatalf("drained node got %+v", a)
	}
	for _, drained := range []bool{true, false} { // the second time there is nothing to give back
		if r := into[api.ResumeResponse](t, e.want(200, e.call(apiToken, "POST", "/v1/nodes/n1/resume", nil))); r.Drained != drained || !r.Seen || r.Only != nil {
			t.Errorf("%+v, want drained %v", r, drained)
		}
	}
	if nodes := into[api.Status](t, e.want(200, e.call(apiToken, "GET", "/v1/status", nil))).Nodes; len(nodes) != 1 || nodes[0].Drained {
		t.Fatalf("got %+v", nodes)
	}
	e.start("n1")
}

func TestLogOffsets(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	id, lease := e.started()
	get := func(query string) reply {
		return e.want(200, e.call(apiToken, "GET", "/v1/jobs/"+id+"/log"+query, nil))
	}
	if r := get(""); r.body != "" || r.header.Get(api.HeaderLease) != lease {
		t.Errorf("before any output: %+v", r)
	}
	post := func(offset, text string) reply {
		return e.call(e.tokens["n1"], "POST", "/v1/agent/leases/"+lease+"/log?offset="+offset, text)
	}
	e.want(204, post("0", "hello "))
	e.want(204, post("0", "hello ")) // the first answer was lost
	e.want(204, post("6", "world"))
	for query, want := range map[string]string{"": "hello world", "?from=6": "world", "?from=11": "", "?from=99": ""} {
		if r := get(query); r.body != want || r.header.Get(api.HeaderLease) != lease {
			t.Errorf("log%s = %q, lease %q", query, r.body, r.header.Get(api.HeaderLease))
		}
	}
	for _, bad := range []string{"", "-1", "x"} {
		e.want(400, post(bad, "x"))
		if bad != "" {
			e.want(400, e.call(apiToken, "GET", "/v1/jobs/"+id+"/log?from="+bad, nil))
		}
	}
	e.want(413, post(fmt.Sprint(maxLogSize), "x"))
	e.want(413, post("9223372036854775807", "x"))
	e.want(204, post(fmt.Sprint(maxLogSize-1), "x"))
}

func TestNewAttemptHasItsOwnFiles(t *testing.T) {
	e := newHTTPEnv(t, "n1", "n2")
	id := e.submit(e.request("test"))
	job := "/v1/jobs/" + id
	if r := e.want(200, e.call(apiToken, "GET", job+"/log", nil)); r.body != "" || r.header.Get(api.HeaderLease) != "" {
		t.Errorf("queued job: %+v", r)
	}
	if r := e.want(200, e.call(apiToken, "GET", job+"/artifacts", nil)); strings.TrimSpace(r.body) != "[]" {
		t.Errorf("queued job: %+v", r)
	}
	old := e.start("n1")
	e.must(e.c.writeLog(t.Context(), e.c.caller("n1"), old, 0, []byte("first attempt")))
	e.must(e.c.saveArtifact(t.Context(), e.c.caller("n1"), old, "old.txt", strings.NewReader("x")))
	e.must(e.c.Complete(t.Context(), "n1", old, model.Outcome{Cause: model.CauseDisk, ExitCode: 2}))
	a := e.tryPoll("n2")
	if a == nil {
		t.Fatal("not assigned again")
	}
	// The first attempt stays visible until the second one starts.
	if r := e.want(200, e.call(apiToken, "GET", job+"/log", nil)); r.body != "first attempt" || r.header.Get(api.HeaderLease) != old {
		t.Errorf("while assigned: %+v", r)
	}
	e.must(e.c.Confirm(t.Context(), "n2", a.Lease))
	for _, path := range []string{job + "/log", job + "/artifacts"} {
		if r := e.want(200, e.call(apiToken, "GET", path, nil)); strings.Contains(r.body, "first") || strings.Contains(r.body, "old") ||
			r.header.Get(api.HeaderLease) != a.Lease {
			t.Errorf("%s of the second attempt: %+v", path, r)
		}
	}
}

func TestArtifactsKeepTheirNames(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	id, lease := e.started()
	names := []string{"100% done?.txt#1", "reports/a b/é+&=;.xml", ".tmp-x", "%2e%2e", "a:b\\c", "tmp/x"}
	escape := func(name string) string {
		parts := strings.Split(name, "/")
		for i, p := range parts {
			parts[i] = url.PathEscape(p)
		}
		return strings.Join(parts, "/")
	}
	for _, n := range names {
		e.want(204, e.call(e.tokens["n1"], "PUT", "/v1/agent/leases/"+lease+"/artifacts/"+escape(n), "content of "+n))
	}
	r := e.want(200, e.call(apiToken, "GET", "/v1/jobs/"+id+"/artifacts", nil))
	list := into[[]string](t, r)
	slices.Sort(names)
	if slices.Sort(list); !slices.Equal(list, names) || r.header.Get(api.HeaderLease) != lease {
		t.Errorf("listed %q", list)
	}
	for _, n := range names {
		r := e.want(200, e.call(apiToken, "GET", "/v1/jobs/"+id+"/artifacts/"+escape(n), nil))
		if r.body != "content of "+n || r.header.Get("Content-Type") != "application/octet-stream" {
			t.Errorf("%q: %+v", n, r)
		}
	}
	// A repeated upload replaces the first.
	e.want(204, e.call(e.tokens["n1"], "PUT", "/v1/agent/leases/"+lease+"/artifacts/.tmp-x", "again"))
	if r := e.call(apiToken, "GET", "/v1/jobs/"+id+"/artifacts/.tmp-x", nil); r.body != "again" {
		t.Errorf("got %q", r.body)
	}
	e.want(404, e.call(apiToken, "GET", "/v1/jobs/"+id+"/artifacts/reports", nil))
	e.want(404, e.call(apiToken, "GET", "/v1/jobs/"+id+"/artifacts/none", nil))
}

func TestArtifactPathsAreChecked(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	id, lease := e.started()
	e.must(e.c.saveArtifact(t.Context(), e.c.caller("n1"), lease, "dir/file", strings.NewReader("x")))
	for _, p := range []string{"", ".", "..", "../x", "a/../../x", "a/../b", "/etc/x", "a//b", "a/", "a\x00b", "a\xffb",
		strings.Repeat("a/", maxArtifactPath/2) + "f", strings.Repeat("n", 256), "dir", "dir/file/x"} {
		if err := e.c.saveArtifact(t.Context(), e.c.caller("n1"), lease, p, strings.NewReader("x")); exitCode(err) != model.ExitConfig {
			t.Errorf("%q: %v", p, err)
		}
	}
	e.want(400, e.call(e.tokens["n1"], "PUT", "/v1/agent/leases/"+lease+"/artifacts/..%2F..%2Fx", "x"))
	e.want(400, e.call(apiToken, "GET", "/v1/jobs/"+id+"/artifacts/..%2Flog", nil))
	if got := e.list(id); !slices.Equal(got, []string{"dir/file"}) {
		t.Errorf("stored %q", got)
	}
}

func (e *env) list(id string) []string {
	e.t.Helper()
	_, list, err := e.c.artifacts(e.t.Context(), id)
	e.must(err)
	return list
}

func TestArtifactQuota(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	e.c.artifactQuota = 10
	id, lease := e.started()
	put := func(name string, size int) reply {
		// Streamed, so that only the count can tell.
		return e.send(e.tokens["n1"], "PUT", "/v1/agent/leases/"+lease+"/artifacts/"+name, io.LimitReader(zeros{}, int64(size)), nil)
	}
	e.want(204, put("a", 8))
	e.want(413, put("b", 8))
	e.want(204, put("a", 9)) // sent again after a lost answer: it replaces itself
	e.want(204, put("c", 1))
	e.want(413, put("d", 1))
	if got := e.list(id); !slices.Equal(got, []string{"a", "c"}) {
		t.Errorf("stored %q", got)
	}
}

func TestArtifactQuotaHoldsUnderParallelUploads(t *testing.T) {
	e := newEnv(t, "n1")
	e.c.artifactQuota = 10
	id := e.submit(e.request("test"))
	lease := e.start("n1")
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() {
			// Slow, so that the uploads overlap.
			r := io.MultiReader(strings.NewReader("1234"), slow{}, strings.NewReader("5678"))
			errs[i] = e.c.saveArtifact(t.Context(), e.c.caller("n1"), lease, fmt.Sprintf("f%d", i), r)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil && !errors.Is(err, errTooLarge) {
			t.Error(err)
		}
	}
	if got := e.list(id); len(got) > 1 {
		t.Errorf("a quota for one holds %q", got)
	}
	// What failed uploads had reserved is free again.
	e.c.artifactQuota = 18
	if err := e.c.saveArtifact(t.Context(), e.c.caller("n1"), lease, "last", strings.NewReader("12345678")); err != nil {
		t.Error(err)
	}
	if len(e.c.uploads) != 0 {
		t.Errorf("%d upload records left", len(e.c.uploads))
	}
}

func TestCrashedUploadIsForgotten(t *testing.T) {
	e := newEnv(t, "n1")
	e.c.artifactQuota = 10
	e.submit(e.request("test"))
	lease := e.start("n1")
	left := filepath.Join(e.c.leaseDir(lease), "tmp", "left")
	e.must(os.MkdirAll(filepath.Dir(left), 0o700))
	e.must(os.WriteFile(left, make([]byte, 100), 0o600))
	e.must(e.c.saveArtifact(t.Context(), e.c.caller("n1"), lease, "a", strings.NewReader("1234567890")))
	if _, err := os.Stat(left); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("still there: %v", err)
	}
}

type slow struct{}

func (slow) Read([]byte) (int, error) { time.Sleep(20 * time.Millisecond); return 0, io.EOF }

func TestArtifactCount(t *testing.T) {
	e := newEnv(t, "n1")
	e.c.artifactFiles = 4 // two uploads, one directory and one file each
	id := e.submit(e.request("test"))
	lease := e.start("n1")
	for i, want := range []error{nil, nil, errTooLarge} {
		if err := e.c.saveArtifact(t.Context(), e.c.caller("n1"), lease, fmt.Sprintf("d%d/f", i), strings.NewReader("x")); !errors.Is(err, want) {
			t.Errorf("file %d: %v", i, err)
		}
	}
	e.must(e.c.saveArtifact(t.Context(), e.c.caller("n1"), lease, "d1/f", strings.NewReader("again")))
	if got := e.list(id); !slices.Equal(got, []string{"d0/f", "d1/f"}) {
		t.Errorf("stored %q", got)
	}
	if _, err := os.Stat(filepath.Join(e.c.leaseDir(lease), "artifacts", "d2")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused upload left a directory: %v", err)
	}
}

// A slow upload holds neither a lock nor the database.
func TestSlowUploadBlocksNothing(t *testing.T) {
	e := newEnv(t, "n1")
	id := e.submit(e.request("test"))
	lease := e.start("n1")
	r, w := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- e.c.saveArtifact(context.Background(), e.c.caller("n1"), lease, "slow", r) }()
	_, err := w.Write([]byte("half"))
	e.must(err)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	e.must(e.c.saveArtifact(ctx, e.c.caller("n1"), lease, "fast", strings.NewReader("x")))
	e.must(e.c.writeLog(ctx, e.c.caller("n1"), lease, 0, []byte("x")))
	_, err = e.c.Heartbeat(ctx, "n1", api.HeartbeatRequest{Info: healthy(), Held: []string{lease}})
	e.must(err)
	if got := e.list(id); !slices.Equal(got, []string{"fast"}) {
		t.Errorf("an unfinished upload is visible: %q", got)
	}
	// While it runs, a failed upload gives back what it had reserved.
	e.c.artifactQuota, e.c.artifactFiles = 10, 3
	for range 3 {
		lost := io.MultiReader(strings.NewReader("12345"), errReader{io.ErrUnexpectedEOF})
		if err := e.c.saveArtifact(ctx, e.c.caller("n1"), lease, "lost", lost); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("err = %v", err)
		}
	}
	w.CloseWithError(errors.New("connection lost"))
	if err := <-done; err == nil {
		t.Error("an interrupted upload was accepted")
	}
	if got := e.list(id); !slices.Equal(got, []string{"fast"}) {
		t.Errorf("an interrupted upload is visible: %q", got)
	}
	if left, _ := os.ReadDir(filepath.Join(e.c.leaseDir(lease), "tmp")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

func TestDiskFull(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	id, lease := e.started()
	e.c.writeAt = func(*os.File, []byte, int64) (int, error) {
		return 0, &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}
	}
	for _, r := range []route{{"POST", "log?offset=0"}, {"PUT", "artifacts/a"}} {
		got := e.call(e.tokens["n1"], r.method, "/v1/agent/leases/"+lease+"/"+r.path, "x")
		if got.status != 507 || got.error(t).ExitCode != model.ExitInfra {
			t.Errorf("%s: %d %s", r.path, got.status, got.body)
		}
	}
	e.c.writeAt = (*os.File).WriteAt
	e.want(204, e.call(e.tokens["n1"], "PUT", "/v1/agent/leases/"+lease+"/artifacts/b", "x"))
	if got := e.list(id); !slices.Equal(got, []string{"b"}) {
		t.Errorf("stored %q", got)
	}
}

// The error is the one SQLite really gives.
func TestFullDatabaseIsDiskFull(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "x.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, q := range []string{`CREATE TABLE t (b BLOB)`, `PRAGMA max_page_count = 4`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_, err = db.Exec(`INSERT INTO t VALUES (zeroblob(100000))`)
	if status, code := classify(fmt.Errorf("enqueue: %w", err)); status != 507 || code != model.ExitInfra {
		t.Errorf("%v: %d, exit code %d", err, status, code)
	}
	_, err = db.Exec(`INSERT INTO nothing VALUES (1)`)
	if status, _ := classify(err); status != 500 {
		t.Errorf("%v: %d", err, status)
	}
}

func TestDisconnectedPollIsNotReady(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	e.c.pollWait = time.Minute
	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, "POST", e.url+"/v1/agent/poll", strings.NewReader("{}"))
	e.must(err)
	req.Header.Set("Authorization", "Bearer "+e.tokens["n1"])
	req.Header.Set(api.HeaderProtocol, "1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		if res, err := e.client.Do(req); err == nil {
			res.Body.Close()
		}
	}()
	e.eventually("the request", func() bool { return e.c.ready("n1") })
	cancel()
	<-done
	e.eventually("the coordinator to notice", func() bool { return !e.c.ready("n1") })
}

func TestLogsCarryNoSecrets(t *testing.T) {
	var logged bytes.Buffer
	e := newHTTPEnv(t, "n1")
	e.c.log = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := e.request("test")
	r.Spec.Env = map[string]string{"KEY": "env-secret"}
	id := into[api.SubmitResponse](t, e.want(200, e.call(apiToken, "POST", "/v1/jobs", r))).ID
	lease := e.start("n1")
	e.want(204, e.call(e.tokens["n1"], "POST", "/v1/agent/leases/"+lease+"/complete", model.Outcome{Success: true}))
	e.c.writeAt = func(*os.File, []byte, int64) (int, error) { return 0, errors.New("broken disk") }
	e.submit(e.request("again"))
	second := e.start("n1")
	e.want(500, e.call(e.tokens["n1"], "POST", "/v1/agent/leases/"+second+"/log?offset=0", "x"))
	out := logged.String()
	if !strings.Contains(out, "job="+id) || !strings.Contains(out, "broken disk") {
		t.Errorf("nothing useful logged:\n%s", out)
	}
	for _, secret := range []string{"env-secret", apiToken, e.tokens["n1"]} {
		if strings.Contains(out, secret) {
			t.Errorf("%q logged:\n%s", secret, out)
		}
	}
}
