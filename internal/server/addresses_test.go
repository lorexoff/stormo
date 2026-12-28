package server

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/tlsid"
)

// The addresses, and the version, go to who showed a good token, client or node, and to nobody else.
func TestAddressesAreToldOnlyForAnAcceptedToken(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	e.c.cfg.Version = "v0.3.1"
	beat := func(token string) reply {
		return e.call(token, "POST", "/v1/agent/heartbeat", api.HeartbeatRequest{})
	}
	if got := e.want(200, e.call(apiToken, "GET", "/v1/status", nil)).header.Get(api.HeaderAddresses); got != "" {
		t.Errorf("nothing to tell, and told %q", got)
	}
	e.c.Tell([]string{"127.0.0.1:7711", "192.0.2.10:7711", "192.0.2.10:7711", "[fe80::1]:7711", "localhost:7711", "a b:1", "build.local:7711"})
	const want = "192.0.2.10:7711,build.local:7711"
	for name, r := range map[string]reply{"client": e.call(apiToken, "GET", "/v1/status", nil), "node": beat(e.tokens["n1"])} {
		if got := e.want(200, r).header.Get(api.HeaderAddresses); got != want {
			t.Errorf("%s: told %q", name, got)
		}
		if got := r.header.Get(api.HeaderVersion); got != "v0.3.1" {
			t.Errorf("%s: told the version %q", name, got)
		}
	}

	var made api.TokenResponse
	r := e.want(200, e.call(apiToken, "POST", "/v1/tokens", api.TokenRequest{Name: "eye", Role: model.RoleViewer}))
	e.must(json.Unmarshal([]byte(r.body), &made))
	eye, err := tlsid.ParseAccess(made.Access)
	e.must(err)
	for name, r := range map[string]reply{
		"a client with no good token": e.want(401, e.call("wrong", "GET", "/v1/status", nil)),
		"a node with no good token":   e.want(401, beat("wrong")),
		"a role that may not":         e.want(403, e.call(eye.Secret, "GET", "/v1/tokens", nil)),
		"a join":                      e.call("", "POST", "/v1/agent/join", api.JoinRequest{Code: "no", TokenHash: strings.Repeat("0", 64)}),
		"healthz":                     e.want(200, e.call("", "GET", "/healthz", nil)),
	} {
		if got := r.header.Get(api.HeaderAddresses) + r.header.Get(api.HeaderVersion); got != "" {
			t.Errorf("%s: told %q", name, got)
		}
	}
}

// The strings for new nodes hold the other addresses of --url too.
func TestEnrollGivesTheOtherAddresses(t *testing.T) {
	e := newEnv(t)
	e.c.Announce("a.example:7711", publicFingerprint, "b.example:7711", "c.example:7711")
	a, err := e.c.Enroll(t.Context(), "n1", false)
	e.must(err)
	if a.Host != "a.example:7711" || a.Also != "b.example:7711,c.example:7711" {
		t.Errorf("%+v", a)
	}
}
