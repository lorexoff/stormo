package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/store"
	"github.com/lorexoff/stormo/internal/tlsid"
)

var publicFingerprint = "sha256:" + strings.Repeat("0f", 32)

const publicHost = "build.example.com:7711"

func (e *httpEnv) enroll(node string, replace bool) tlsid.Access {
	e.t.Helper()
	r := e.want(200, e.call(apiToken, "POST", "/v1/nodes/enroll", api.EnrollRequest{ID: node, Replace: replace}))
	a, err := tlsid.ParseAccess(into[api.EnrollResponse](e.t, r).Access)
	e.must(err)
	return a
}

// join sends a code without any token, as a new node does.
func (e *httpEnv) join(code, token string) reply {
	e.t.Helper()
	return e.call("", "POST", "/v1/agent/join", api.JoinRequest{Code: code, TokenHash: sha(token)})
}

func (e *httpEnv) works(token string) bool {
	e.t.Helper()
	return e.call(token, "POST", "/v1/agent/heartbeat", api.HeartbeatRequest{Info: healthy()}).status == 200
}

func TestJoin(t *testing.T) {
	e := newHTTPEnv(t)
	log := &bytes.Buffer{}
	e.c.log = slog.New(slog.NewTextHandler(log, nil))
	a := e.enroll("n1", false)
	if want := (tlsid.Access{Host: publicHost, Fingerprint: publicFingerprint, Node: "n1", Secret: a.Secret}); a != want || len(a.Secret) != 64 {
		t.Fatalf("access %+v", a)
	}
	if e.works(a.Secret) {
		t.Error("the code works as a token")
	}
	e.want(204, e.join(a.Secret, "token-1"))
	if !e.works("token-1") {
		t.Error("joined and refused")
	}
	e.want(204, e.join(a.Secret, "token-1")) // the answer was lost
	for name, code := range map[string]string{"used": a.Secret, "wrong": strings.Repeat("0", 64), "none": ""} {
		if r := e.want(403, e.join(code, "token-2")); r.error(t).ExitCode != model.ExitConfig {
			t.Errorf("%s: %s", name, r.body)
		}
	}
	if r := e.want(400, e.call("", "POST", "/v1/agent/join", api.JoinRequest{Code: a.Secret, TokenHash: "token-1"})); r.error(t).ExitCode != model.ExitConfig {
		t.Errorf("not a hash: %s", r.body)
	}
	e.want(413, e.call("", "POST", "/v1/agent/join", strings.Repeat(" ", 5<<10)))
	late := e.enroll("n2", false)
	e.clk.add(15 * time.Minute)
	e.want(403, e.join(late.Secret, "token-2"))

	// Neither codes nor tokens are kept or logged.
	for _, f := range []string{"stormo.db", "stormo.db-wal"} {
		b, err := os.ReadFile(filepath.Join(e.dir, f))
		if e.must(err); bytes.Contains(b, []byte(a.Secret)) || bytes.Contains(b, []byte(late.Secret)) {
			t.Errorf("%s contains a code", f)
		}
	}
	for _, s := range []string{a.Secret, late.Secret, "token-1", sha("token-1"), sha(a.Secret)} {
		if strings.Contains(log.String(), s) {
			t.Errorf("%q is in the log:\n%s", s, log)
		}
	}
}

// The replaced node works until the code is used. Then everything it has open
// ends, as with any change of its registration.
func TestJoinReplacesANode(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	if r := e.call(apiToken, "POST", "/v1/nodes/enroll", api.EnrollRequest{ID: "n1"}); r.status != 409 {
		t.Errorf("without replace: %d", r.status)
	}
	a := e.enroll("n1", true)
	if !e.works(e.tokens["n1"]) {
		t.Fatal("the old token ended with the code still unused")
	}
	old := e.c.caller("n1")
	e.c.pollWait = 10 * time.Second
	open := e.poll(t.Context(), "n1")
	e.want(204, e.join(a.Secret, "new"))
	if p := receive(t, open); p.a != nil || p.err != nil {
		t.Errorf("open request: %+v", p)
	}
	if err := e.c.check(old); !errors.Is(err, errRevoked) {
		t.Errorf("a request with the old token goes on: %v", err)
	}
	if e.works(e.tokens["n1"]) || !e.works("new") {
		t.Error("the wrong token works")
	}
	// The node is back: repeating the exchange does not touch what it does now.
	current := e.c.caller("n1")
	e.want(204, e.join(a.Secret, "new"))
	e.must(e.c.check(current))
}

func TestCodeSurvivesARestart(t *testing.T) {
	e := newHTTPEnv(t)
	a := e.enroll("n1", false)
	e.must(e.c.Close())
	e.open()
	e.serve()
	e.want(204, e.join(a.Secret, "token-1"))
	e.must(e.c.Close())
	e.open()
	e.serve()
	e.want(204, e.join(a.Secret, "token-1"))
	if !e.works("token-1") {
		t.Error("joined and refused")
	}
}

// Anybody who reaches the port can send wrong codes: that must neither keep a
// node out nor fill the log.
func TestWrongCodesBlockNobody(t *testing.T) {
	e := newHTTPEnv(t)
	log := &bytes.Buffer{}
	e.c.log = slog.New(slog.NewTextHandler(log, nil))
	a := e.enroll("n1", false)
	for i := range 1000 {
		if err := e.c.Join(t.Context(), fmt.Sprint("guess ", i), sha("x")); !errors.Is(err, errCode) {
			t.Fatal(err)
		}
	}
	e.want(204, e.join(a.Secret, "token-1"))
	refusals := func(want ...string) {
		t.Helper()
		got := regexp.MustCompile(`join refused.* refused=(\d+)`).FindAllStringSubmatch(log.String(), -1)
		if len(got) != len(want) {
			t.Fatalf("%d lines, want %d:\n%s", len(got), len(want), log)
		}
		for i := range want {
			if got[i][1] != want[i] {
				t.Errorf("line %d counts %s, want %s", i, got[i][1], want[i])
			}
		}
	}
	refusals("1")
	// The others are told a minute later, also if no more come.
	e.must(e.c.Tick(t.Context()))
	refusals("1")
	e.clk.add(time.Minute)
	e.must(e.c.Tick(t.Context()))
	e.must(e.c.Tick(t.Context()))
	refusals("1", "999")
}

func TestOneCodeHasOneWinner(t *testing.T) {
	e := newHTTPEnv(t)
	for i := range 50 {
		node := fmt.Sprint("n", i)
		a := e.enroll(node, false)
		var errs [2]error
		var wg sync.WaitGroup
		start := make(chan struct{})
		for j := range errs {
			wg.Go(func() {
				<-start
				errs[j] = e.c.Join(t.Context(), a.Secret, sha(fmt.Sprint(node, "-", j)))
			})
		}
		close(start)
		wg.Wait()
		won := 0
		if errs[0] != nil {
			won = 1
		}
		if errs[won] != nil || !errors.Is(errs[1-won], errCode) {
			t.Fatalf("%s: %v", node, errs)
		}
		if n, err := e.c.store.NodeByToken(t.Context(), sha(fmt.Sprint(node, "-", won))); err != nil || n.ID != node {
			t.Fatalf("the winner is not %s: %v, %v", node, n.ID, err)
		}
	}
}

func TestEnrollChecksTheName(t *testing.T) {
	e := newEnv(t, "n1")
	if _, err := e.c.Enroll(t.Context(), "../x", false); exitCode(err) != model.ExitConfig {
		t.Errorf("invalid name: %v", err)
	}
	if _, err := e.c.Enroll(t.Context(), "n1", false); !errors.Is(err, store.ErrExists) {
		t.Errorf("err = %v", err)
	}
}

// The first request for work of the new machine can come before its first
// heartbeat, and a heartbeat of the old one after the join.
func TestReplacedNodeGetsNoJobForTheOldMachine(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	if !e.works(e.tokens["n1"]) {
		t.Fatal("the node does not work")
	}
	old := e.c.caller("n1")
	old.tokenHash = sha(e.tokens["n1"])
	a := e.enroll("n1", true)
	e.want(204, e.join(a.Secret, "new"))
	// Its token was checked before the join.
	if _, err := e.c.heartbeat(t.Context(), old, api.HeartbeatRequest{Info: healthy()}); !errors.Is(err, errRevoked) {
		t.Errorf("old heartbeat: %v", err)
	}
	e.submit(e.request("test"))
	if got, err := e.c.TryPoll(t.Context(), "n1"); err != nil || got != nil {
		t.Fatalf("assigned before the node said what it is: %+v, %v", got, err)
	}
}

// A job chosen for the old machine is not handed to the new one, which asks
// while the assignment is being stored.
func TestAssignmentOfTheOldMachineIsNotPassedOn(t *testing.T) {
	e := newEnv(t, "n1")
	old, err := e.c.ask(t.Context(), e.c.caller("n1"))
	e.must(err)
	claimed := e.c.claim("n1")
	e.c.revoke("n1")
	newer, err := e.c.ask(t.Context(), e.c.caller("n1"))
	e.must(err)
	e.c.settle(claimed, &api.Assignment{Lease: "l"})
	if got := <-old.answer; got != nil {
		t.Errorf("old request: %+v", got)
	}
	if got := e.c.leave(newer); got != nil {
		t.Errorf("new request: %+v", got)
	}
}

// Whoever has no valid token cannot hold a connection by never sending the
// body; a valid token keeps its rules.
func TestStrangersCannotHoldConnections(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("http2=%v", h2), func(t *testing.T) {
			e := newEnv(t, "n1")
			e.c.strangerWait = 200 * time.Millisecond
			s := httptest.NewUnstartedServer(Handler(e.c))
			s.EnableHTTP2 = h2
			s.StartTLS()
			t.Cleanup(s.Close)
			send := func(method, path, token string, length int64, body io.Reader) (int, error) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, method, s.URL+path, body)
				e.must(err)
				req.ContentLength = length
				req.Header.Set(api.HeaderProtocol, "1")
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				res, err := s.Client().Do(req)
				if err != nil {
					if ctx.Err() != nil {
						return 0, ctx.Err()
					}
					return 0, nil // cut off, which is fine too
				}
				defer res.Body.Close()
				if h2 != (res.ProtoMajor == 2) {
					t.Errorf("protocol %s", res.Proto)
				}
				return res.StatusCode, nil
			}
			for _, path := range []string{"/x", "/v1/jobs", "/v1/agent/poll", "/healthz"} {
				never, write := io.Pipe()
				// Or a server that holds it would hold the test too.
				giveUp := time.AfterFunc(6*time.Second, func() { _ = write.CloseWithError(errors.New("given up")) })
				start := time.Now()
				if _, err := send("POST", path, "", 1000, never); err != nil {
					t.Errorf("%s is held: %v", path, err)
				}
				if d := time.Since(start); d > 4*time.Second {
					t.Errorf("%s was held for %s", path, d)
				}
				giveUp.Stop()
				_ = write.Close()
			}
			// A body that takes longer than the limit, with a token.
			for token, path := range map[string]string{apiToken: "/v1/blobs", e.tokens["n1"]: "/v1/agent/heartbeat"} {
				content := contentStream(t, []string{"late"}, nil)
				if path == "/v1/agent/heartbeat" {
					content = `{}`
				}
				slow, write := io.Pipe()
				go func() {
					time.Sleep(3 * e.c.strangerWait)
					_, _ = io.WriteString(write, content)
					_ = write.Close()
				}()
				status, err := send("POST", path, token, int64(len(content)), slow)
				if err != nil || status != 200 && status != 204 {
					t.Errorf("%s: slow body with a token: %d, %v", path, status, err)
				}
			}
		})
	}
}

// A scheduling pass holds the nodes as it read them: after a replacement it
// must not assign to the new machine with what the old one said.
func TestPassThatReadTheOldMachineAssignsNothing(t *testing.T) {
	e := newEnv(t, "n1")
	e.beat("n1")
	id := e.submit(e.request("test"))
	since := e.c.registrations()
	nodes, err := e.c.store.Nodes(t.Context())
	e.must(err)
	_, err = e.c.AddNode(t.Context(), "n1", true)
	e.must(err)
	first, err := e.c.ask(t.Context(), e.c.caller("n1"))
	e.must(err)
	e.must(e.c.place(t.Context(), e.job(id).Job, nodes, since))
	if got := e.c.leave(first); got != nil {
		t.Errorf("assigned: %+v", got)
	}
	if v := e.job(id); len(v.Attempts) != 0 {
		t.Errorf("attempts %+v", v.Attempts)
	}
}

func TestARevokedAdminBringsInNoNode(t *testing.T) {
	e := newHTTPEnv(t)
	bad := e.access("bad", model.RoleAdmin, 0)
	r := e.want(200, e.call(bad, "POST", "/v1/nodes/enroll", api.EnrollRequest{ID: "n1"}))
	a, err := tlsid.ParseAccess(into[api.EnrollResponse](t, r).Access)
	e.must(err)
	if r := e.call(apiToken, "DELETE", "/v1/tokens/bad", nil); r.status != 200 || into[api.RevokeResponse](t, r).Invitations != 1 {
		t.Errorf("%d %s", r.status, r.body)
	}
	e.want(403, e.join(a.Secret, "token"))
}
