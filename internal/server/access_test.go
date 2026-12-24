package server

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

// access creates one as an admin and returns its token.
func (e *httpEnv) access(name string, role model.Role, validity time.Duration) string {
	e.t.Helper()
	r := e.want(200, e.call(apiToken, "POST", "/v1/tokens", api.TokenRequest{Name: name, Role: role, Seconds: int64(validity / time.Second)}))
	_, token, _ := strings.Cut(into[api.TokenResponse](e.t, r).Access, "#")
	if len(token) != 64 {
		e.t.Fatalf("no token in %s", r.body)
	}
	return token
}

func (e *httpEnv) audit() []model.Event {
	e.t.Helper()
	return into[api.AuditLog](e.t, e.want(200, e.call(apiToken, "GET", "/v1/audit", nil))).Events
}

func (e *httpEnv) tokenList() map[string]model.Access {
	e.t.Helper()
	all := map[string]model.Access{}
	for _, a := range into[api.TokenList](e.t, e.want(200, e.call(apiToken, "GET", "/v1/tokens", nil))).Tokens {
		all[a.Name] = a
	}
	return all
}

// Who may do what, in full. A new route has to be added here too.
func TestRoutesAndRoles(t *testing.T) {
	const want = `
anyone GET /healthz
anyone GET /readyz
viewer GET /metrics
anyone /
anyone POST /v1/agent/join
node   POST /v1/agent/poll
node   POST /v1/agent/heartbeat
node   POST /v1/agent/leases/{lease}/confirm
node   POST /v1/agent/leases/{lease}/log
node   PUT /v1/agent/leases/{lease}/artifacts/{path...}
node   POST /v1/agent/leases/{lease}/complete
node   GET /v1/agent/snapshots/{id}
node   POST /v1/agent/blobs
viewer GET /v1/jobs/{id}
viewer GET /v1/jobs/{id}/log
viewer GET /v1/jobs/{id}/artifacts
viewer GET /v1/jobs/{id}/artifacts/{path...}
viewer GET /v1/last-run
viewer GET /v1/status
user   POST /v1/snapshots
user   POST /v1/blobs
user   POST /v1/jobs
user   POST /v1/jobs/{id}/cancel
admin  POST /v1/nodes/enroll
admin  POST /v1/nodes/{id}/drain
admin  POST /v1/nodes/{id}/resume
admin  DELETE /v1/nodes/{id}
admin  POST /v1/tokens
admin  GET /v1/tokens
admin  DELETE /v1/tokens/{name}
admin  GET /v1/audit
`
	var got []string
	for _, r := range newRoutes(newEnv(t).c).list {
		got = append(got, fmt.Sprintf("%-6s %s", r.role, r.pattern))
	}
	expected := strings.Split(strings.TrimSpace(want), "\n")
	slices.Sort(got)
	slices.Sort(expected)
	if !slices.Equal(got, expected) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(expected, "\n"))
	}
}

func TestRouteWithoutARoleDoesNotStart(t *testing.T) {
	for _, role := range []model.Role{"", "root"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("a route with role %q was accepted", role)
				}
			}()
			(&routes{mux: http.NewServeMux()}).add(role, "GET /v1/new", http.NotFoundHandler())
		}()
	}
}

func TestRolesOpenOnlyTheirRoutes(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	tokens := map[model.Role]string{
		model.RoleViewer: e.access("eve", model.RoleViewer, 0), model.RoleUser: e.access("bob", model.RoleUser, 0),
		model.RoleAdmin: e.access("root", model.RoleAdmin, 0),
	}
	fill := strings.NewReplacer("{id}", "7", "{path...}", "a", "{name}", "nobody", "{lease}", "x")
	for _, r := range newRoutes(e.c).list {
		method, path, ok := strings.Cut(r.pattern, " ")
		if !ok || r.role == roleAnyone {
			continue
		}
		for role, token := range tokens {
			got := e.call(token, method, fill.Replace(path), "")
			switch {
			case r.role == roleNode:
				if got.status != 401 {
					t.Errorf("%s with role %s: %d %s", r.pattern, role, got.status, got.body)
				}
			case role.Allows(r.role):
				if got.status == 401 || got.status == 403 {
					t.Errorf("%s with role %s: %d %s", r.pattern, role, got.status, got.body)
				}
			default:
				if got.status != 403 || got.error(t).ExitCode != model.ExitConfig || !strings.Contains(got.error(t).Error, "needs the role "+string(r.role)) {
					t.Errorf("%s with role %s: %d %s", r.pattern, role, got.status, got.body)
				}
			}
		}
		if r.role != roleNode {
			if got := e.call(e.tokens["n1"], method, fill.Replace(path), ""); got.status != 401 {
				t.Errorf("%s with the token of a node: %d %s", r.pattern, got.status, got.body)
			}
		}
	}
}

func TestJobsArePerAccess(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	alice, bob, eve := e.access("alice", model.RoleUser, 0), e.access("bob", model.RoleUser, 0), e.access("eve", model.RoleViewer, 0)
	req := e.request("test")
	req.IdempotencyKey, req.Source = sha("the-same")[:32], sha("folder")[:32]
	submit := func(token string) api.SubmitResponse {
		t.Helper()
		return into[api.SubmitResponse](t, e.want(200, e.call(token, "POST", "/v1/jobs", req)))
	}
	first := submit(alice)
	if again := submit(alice); again.ID != first.ID || !again.Existed {
		t.Errorf("the same access did not share: %+v", again)
	}
	second := submit(bob)
	if second.Existed || second.ID == first.ID {
		t.Fatalf("bob got the job of alice: %+v", second)
	}
	for id, submitter := range map[string]string{first.ID: "alice", second.ID: "bob"} {
		for _, token := range []string{alice, bob, eve} { // reading is for all
			if v := into[api.JobView](t, e.want(200, e.call(token, "GET", "/v1/jobs/"+id, nil))); v.Job.Submitter != submitter {
				t.Errorf("job %s is of %q", id, v.Job.Submitter)
			}
		}
	}

	r := e.want(403, e.call(bob, "POST", "/v1/jobs/"+first.ID+"/cancel", nil))
	if m := r.error(t); m.ExitCode != model.ExitConfig || !strings.Contains(m.Error, "alice") || !strings.Contains(m.Error, "admin") {
		t.Errorf("%+v", m)
	}
	if s := e.job(first.ID).Job.State; s.Final() {
		t.Fatalf("cancelled by another: %s", s)
	}
	e.want(403, e.call(eve, "POST", "/v1/jobs/"+first.ID+"/cancel", nil))
	e.want(404, e.call(bob, "POST", "/v1/jobs/99/cancel", nil))

	// Each has its own last run, also from the same folder.
	lease := e.start("n1")
	owner, other, id := alice, bob, first.ID
	e.must(e.c.Complete(t.Context(), "n1", lease, model.Outcome{Success: true, Tests: &model.Tests{Executed: 1}}))
	if e.job(id).Job.State != model.JobSucceeded {
		t.Fatal("the oldest job did not run first")
	}
	last := "/v1/last-run?project=example&name=test&source=" + req.Source
	if j := into[model.Job](t, e.want(200, e.call(owner, "GET", last, nil))); j.ID != id {
		t.Errorf("last run %s", j.ID)
	}
	e.want(404, e.call(other, "GET", last, nil))

	e.want(204, e.call(bob, "POST", "/v1/jobs/"+second.ID+"/cancel", nil))
	third := submit(alice) // the key is still hers
	if third.ID != first.ID {
		t.Errorf("%+v", third)
	}
	req.IdempotencyKey = ""
	fourth := submit(bob)
	e.want(204, e.call(apiToken, "POST", "/v1/jobs/"+fourth.ID+"/cancel", nil)) // an admin may
}

func TestTokensOverHTTP(t *testing.T) {
	e := newHTTPEnv(t)
	r := e.want(200, e.call(apiToken, "POST", "/v1/tokens", api.TokenRequest{Name: "bob", Role: model.RoleUser, Seconds: 3600}))
	if a := into[api.TokenResponse](t, r).Access; !strings.HasPrefix(a, "stormo://"+publicHost+"/?fp=") {
		t.Errorf("access %s", a)
	}
	for _, bad := range []api.TokenRequest{{Name: "../x", Role: model.RoleUser}, {Name: "x\x1b[2J", Role: model.RoleUser}, {Name: strings.Repeat("a", 64), Role: model.RoleUser},
		{Name: "x"}, {Name: "x", Role: "root"}, {Name: "x", Role: roleNode}, {Name: "x", Role: model.RoleUser, Seconds: -1}, {Name: "x", Role: model.RoleUser, Seconds: 1 << 62}} {
		if r := e.want(400, e.call(apiToken, "POST", "/v1/tokens", bad)); r.error(t).ExitCode != model.ExitConfig {
			t.Errorf("%+v: %s", bad, r.body)
		}
	}
	for _, name := range []string{"bob", "local"} {
		if r := e.want(409, e.call(apiToken, "POST", "/v1/tokens", api.TokenRequest{Name: name, Role: model.RoleUser})); !strings.Contains(r.error(t).Error, "another name") {
			t.Errorf("%s", r.body)
		}
	}
	all := e.tokenList()
	if a := all["bob"]; len(all) != 2 || a.Role != model.RoleUser || a.State != model.AccessValid || !a.Expires.Equal(e.clk.now().Add(time.Hour)) {
		t.Errorf("%+v", all)
	}
	if r := e.want(409, e.call(apiToken, "DELETE", "/v1/tokens/local", nil)); r.error(t).ExitCode != model.ExitConfig ||
		!strings.Contains(r.error(t).Error, "stormo token create") {
		t.Errorf("%s", r.body)
	}
	e.want(404, e.call(apiToken, "DELETE", "/v1/tokens/nobody", nil))

	// An admin can revoke itself if there is another, and gets the answer.
	root := e.access("root", model.RoleAdmin, 0)
	e.want(200, e.call(apiToken, "DELETE", "/v1/tokens/local", nil))
	if r := e.want(401, e.call(apiToken, "GET", "/v1/status", nil)); !strings.Contains(r.error(t).Error, "revoked") {
		t.Errorf("%s", r.body)
	}
	e.want(200, e.call(root, "GET", "/v1/status", nil))
	// A restart does not bring it back, although its token is still in the file.
	e.must(e.c.Close())
	e.open()
	e.serve()
	if e.c.LocalValid() {
		t.Error("local is valid")
	}
	e.want(401, e.call(apiToken, "GET", "/v1/status", nil))
	e.want(200, e.call(root, "GET", "/v1/status", nil))
}

func TestStatusTellsTheOwnAccess(t *testing.T) {
	e := newHTTPEnv(t)
	bob := e.access("bob", model.RoleViewer, time.Hour)
	r := e.want(200, e.call(bob, "GET", "/v1/status", nil))
	a := into[api.Status](t, r).Access
	if a == nil || a.Name != "bob" || a.Role != model.RoleViewer || !a.Expires.Equal(e.clk.now().Add(time.Hour)) {
		t.Errorf("%s", r.body)
	}
	if strings.Contains(r.body, "local") {
		t.Errorf("tells about another access: %s", r.body)
	}
}

// ends are the ways an access ends while a request is open.
func ends(e *httpEnv, name string) map[string]func() {
	return map[string]func(){
		"revoked": func() { e.want(200, e.call(apiToken, "DELETE", "/v1/tokens/"+name, nil)) },
		"expired": func() {
			e.clk.add(time.Hour)
			e.must(e.c.Tick(e.t.Context()))
		},
	}
}

func (e *httpEnv) awaitVisits(n int) {
	e.t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		e.c.mu.Lock()
		open := len(e.c.visits)
		e.c.mu.Unlock()
		if open == n {
			return
		}
		if time.Now().After(end) {
			e.t.Fatalf("%d open requests, want %d", open, n)
		}
	}
}

func TestEndedAccessEndsItsOpenRequests(t *testing.T) {
	for _, how := range []string{"revoked", "expired"} {
		t.Run(how, func(t *testing.T) {
			e := newHTTPEnv(t, "n1")
			bob, eve := e.access("bob", model.RoleUser, time.Hour), e.access("eve", model.RoleViewer, 0)
			id, lease := e.started()
			// Bigger than what the connection holds, so that it stands still.
			dir := e.c.leaseDir(lease)
			e.must(os.MkdirAll(dir, 0o700))
			e.must(os.WriteFile(filepath.Join(dir, "log"), nil, 0o600))
			e.must(os.Truncate(filepath.Join(dir, "log"), 32<<20))

			get := func(token string) io.Reader {
				req, err := http.NewRequestWithContext(t.Context(), "GET", e.url+"/v1/jobs/"+id+"/log", nil)
				e.must(err)
				req.Header.Set(api.HeaderProtocol, "1")
				req.Header.Set("Authorization", "Bearer "+token)
				res, err := e.client.Do(req)
				e.must(err)
				t.Cleanup(func() { res.Body.Close() })
				return res.Body
			}
			log, others := get(bob), get(eve)
			e.awaitVisits(2)

			// An upload whose body does not go on, and a job whose body is held.
			type result struct {
				status int
				err    error
			}
			results := make(chan result, 2)
			for _, path := range []string{"/v1/blobs", "/v1/jobs"} {
				body, w := io.Pipe()
				t.Cleanup(func() { w.Close() })
				go func() {
					req, _ := http.NewRequestWithContext(t.Context(), "POST", e.url+path, body)
					req.Header.Set(api.HeaderProtocol, "1")
					req.Header.Set("Authorization", "Bearer "+bob)
					res, err := e.client.Do(req)
					if err != nil {
						results <- result{0, err}
						return
					}
					res.Body.Close()
					results <- result{res.StatusCode, nil}
				}()
				go func() { _, _ = w.Write([]byte("{")) }()
			}
			e.awaitVisits(4)
			ends(e, "bob")[how]()
			for range 2 {
				select {
				case r := <-results:
					if r.err == nil && r.status != 401 {
						t.Errorf("status %d", r.status)
					}
				case <-time.After(20 * time.Second):
					t.Fatal("an upload is still open")
				}
			}
			e.awaitVisits(1)
			if n, err := io.Copy(io.Discard, log); err == nil {
				t.Errorf("the log ended well after %d bytes", n)
			}
			if n, err := io.Copy(io.Discard, others); err != nil || n != 32<<20 {
				t.Errorf("the request of another access: %d bytes, %v", n, err)
			}
			if r := e.want(401, e.call(bob, "GET", "/v1/status", nil)); !strings.Contains(r.error(t).Error, how) {
				t.Errorf("%s", r.body)
			}
		})
	}
}

// Whatever a request was about to do when its access ended does not happen.
func TestAccessEndedWhileTheBodyIsHeld(t *testing.T) {
	for _, how := range []string{"revoked", "expired"} {
		t.Run(how, func(t *testing.T) {
			e := newHTTPEnv(t, "n1")
			bob := e.access("bob", model.RoleUser, time.Hour)
			req := e.request("test")
			end := ends(e, "bob")[how]
			body := fmt.Sprintf(`{"project":"example","name":"test","snapshot_id":%q,"spec":{"run":"true"}}`, req.SnapshotID)
			e.tokens["n1"] = bob // direct sends this one
			if r := e.direct(route{"POST", "/v1/jobs"}, &hookBody{end, strings.NewReader(body)}, len(body)); r.status != 401 {
				t.Errorf("%d %s", r.status, r.body)
			}
			if _, err := e.c.Job(t.Context(), "1"); err == nil {
				t.Error("the job was added")
			}
		})
	}
}

// Between the check of a token and the moment a request counts as open.
func TestRevokedBetweenTheCheckAndTheRequest(t *testing.T) {
	e := newHTTPEnv(t)
	e.access("bob", model.RoleUser, 0)
	since := e.c.registrations()
	a := e.tokenList()["bob"]
	_, err := e.c.RevokeAccess(t.Context(), "bob")
	e.must(err)
	if _, err := e.c.enter(a, since, func(error) {}); !errors.Is(err, errAccessRevoked) {
		t.Errorf("err = %v", err)
	}
}

func TestLastUseAndRefusalsAreWrittenOnceAMinute(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	bob := e.access("bob", model.RoleViewer, 0)
	used := func() time.Time { return e.tokenList()["bob"].LastUsed }
	refusals := func() (rows []model.Event) {
		for _, v := range e.audit() {
			if v.Action == "access.refused" {
				rows = append(rows, v)
			}
		}
		return rows
	}
	tick := func(d time.Duration) {
		e.clk.add(d)
		e.must(e.c.Tick(t.Context()))
	}
	first := e.clk.now()
	e.want(200, e.call(bob, "GET", "/v1/status", nil))
	for range 5 {
		e.want(403, e.call(bob, "POST", "/v1/jobs", nil))
	}
	if !used().IsZero() || len(refusals()) != 0 {
		t.Error("a request waited for a write")
	}
	tick(5 * time.Second)
	if !used().Equal(first) {
		t.Errorf("last use %v, want %v", used(), first)
	}
	if r := refusals(); len(r) != 1 || r[0].Count != 5 || r[0].Who != "access:bob" {
		t.Errorf("%+v", r)
	}
	// Not again within the minute, and then all together.
	for range 3 {
		e.want(200, e.call(bob, "GET", "/v1/status", nil))
		e.want(401, e.call("guess", "GET", "/v1/status", nil))
		e.want(403, e.call(bob, "POST", "/v1/jobs", nil))
		tick(5 * time.Second)
	}
	if !used().Equal(first) || len(refusals()) != 1 {
		t.Errorf("written within the minute: %v, %d", used(), len(refusals()))
	}
	tick(time.Minute)
	if r := refusals(); len(r) != 2 || r[1].Count != 6 || r[1].Who != "unknown" {
		t.Errorf("%+v", r)
	}
	if want := first.Add(15 * time.Second); !used().Equal(want) {
		t.Errorf("last use %v, want %v", used(), want)
	}
	// What is not written yet when the coordinator stops is not lost.
	e.want(401, e.call("guess", "GET", "/v1/status", nil))
	e.must(e.c.Close())
	e.open()
	e.serve()
	if r := refusals(); len(r) != 3 || r[2].Count != 1 {
		t.Errorf("%+v", r)
	}
}

func TestAuditOverHTTP(t *testing.T) {
	e := newHTTPEnv(t)
	bob := e.access("bob", model.RoleUser, 0)
	code := e.enroll("n1", false).Secret
	e.want(204, e.join(code, "node-token"))
	e.want(200, e.call("node-token", "POST", "/v1/agent/heartbeat", api.HeartbeatRequest{Info: healthy()}))
	id := into[api.SubmitResponse](t, e.want(200, e.call(bob, "POST", "/v1/jobs", e.request("test")))).ID
	lease := e.start("n1")
	e.want(204, e.call("node-token", "POST", "/v1/agent/leases/"+lease+"/complete", model.Outcome{Success: true}))
	e.want(204, e.call(apiToken, "POST", "/v1/nodes/n1/drain", nil))
	e.want(200, e.call(apiToken, "DELETE", "/v1/tokens/bob", nil))

	r := e.want(200, e.call(apiToken, "GET", "/v1/audit", nil))
	for _, secret := range []string{apiToken, bob, code, "node-token", lease, sha(bob), sha(code)} {
		if strings.Contains(r.body, secret) {
			t.Errorf("the audit log holds %q", secret)
		}
	}
	var got []string
	for _, v := range into[api.AuditLog](t, r).Events {
		got = append(got, v.Who+" "+v.Action+" "+v.Object+" "+v.Outcome)
	}
	want := []string{
		"coordinator access.created access:local ok",
		"access:local access.created access:bob ok",
		"access:local node.invited node:n1 ok",
		"node:n1 node.joined node:n1 ok",
		"access:bob job.submitted job:" + id + " ok",
		"node:n1 job.finished job:" + id + " succeeded",
		"access:local node.drained node:n1 ok",
		"access:local access.revoked access:bob ok",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	e.clk.add(time.Hour)
	if a := into[api.AuditLog](t, e.want(200, e.call(apiToken, "GET", "/v1/audit?seconds=60", nil))); a.Events == nil || len(a.Events) != 0 || a.More {
		t.Errorf("%+v", a)
	}
	for _, bad := range []string{"-1", "x", "9999999999999"} {
		e.want(400, e.call(apiToken, "GET", "/v1/audit?seconds="+bad, nil))
		e.want(400, e.call(apiToken, "GET", "/v1/audit?until="+bad, nil))
	}
	// Until a time, or some time ago.
	e.want(200, e.call(apiToken, "POST", "/v1/tokens", api.TokenRequest{Name: "late", Role: model.RoleUser}))
	now := e.clk.now()
	for until, n := range map[string]int{"": len(got) + 1, "60": len(got), "0": len(got) + 1, now.Format(time.RFC3339Nano): len(got) + 1,
		now.Add(-time.Nanosecond).Format(time.RFC3339Nano): len(got), "7200": 0} {
		if a := into[api.AuditLog](t, e.want(200, e.call(apiToken, "GET", "/v1/audit?until="+until, nil))); len(a.Events) != n {
			t.Errorf("until %q: %d rows, want %d", until, len(a.Events), n)
		}
	}
}

// With the coordinator running or not, from outside its process.
func TestRecover(t *testing.T) {
	e := newHTTPEnv(t)
	root := e.access("root", model.RoleAdmin, 0)
	e.want(200, e.call(root, "DELETE", "/v1/tokens/local", nil))
	rescue := func(name string) string {
		t.Helper()
		token, err := Recover(t.Context(), e.dir, name, model.RoleAdmin, time.Hour, e.clk.now)
		e.must(err)
		return token
	}
	first := rescue("rescue")
	e.want(200, e.call(first, "GET", "/v1/tokens", nil))
	e.must(e.c.Close())
	second := rescue("rescue-2")
	e.open()
	e.serve()
	e.want(200, e.call(second, "GET", "/v1/tokens", nil))
	if v := into[api.AuditLog](t, e.want(200, e.call(second, "GET", "/v1/audit", nil))).Events; v[len(v)-1].Who != "data-directory" {
		t.Errorf("%+v", v[len(v)-1])
	}
	if _, err := Recover(t.Context(), e.dir, "Not Valid", model.RoleAdmin, 0, e.clk.now); exitCode(err) != model.ExitConfig {
		t.Errorf("err = %v", err)
	}
	if _, err := Recover(t.Context(), t.TempDir(), "x", model.RoleAdmin, 0, e.clk.now); err == nil {
		t.Error("recovered an empty folder")
	}
}
