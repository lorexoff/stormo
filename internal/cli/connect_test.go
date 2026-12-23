package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/tlsid"
)

// listening waits for a started server and returns what it tells its clients.
func (l *local) listening(data string) tlsid.Access {
	l.t.Helper()
	eventually(l.t, "listening", func() bool { return strings.Contains(l.errs.String(), "listening on https://") })
	return parse(l.t, read(l.t, filepath.Join(data, "access")))
}

func parse(t *testing.T, s string) tlsid.Access {
	t.Helper()
	a, err := tlsid.ParseAccess(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (w *world) access() tlsid.Access {
	return tlsid.Access{Host: strings.TrimPrefix(w.url, "https://"), Fingerprint: fingerprint, Secret: "api-token"}
}

func private(t *testing.T, path string) {
	t.Helper()
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%s: %v %v", path, info, err)
	}
}

func TestServerWritesTheAccessString(t *testing.T) {
	l := newLocal(t)
	data := filepath.Join(l.app.Home, "server")
	file := filepath.Join(data, "access")
	start := func(args ...string) (first tlsid.Access) {
		stop := l.started(append([]string{"server"}, args...)...)
		first = l.listening(data)
		contains(t, l.errs.String(), file, "stormo connect")
		if strings.Contains(l.errs.String(), first.Secret) {
			t.Errorf("the token is printed: %s", l.errs)
		}
		private(t, file)
		if code := stop(); code != model.ExitOK {
			t.Errorf("exit %d", code)
		}
		return first
	}
	local := start("--listen", "127.0.0.1:0")
	if local.Secret != strings.TrimSpace(read(t, filepath.Join(data, "api-token"))) || local.Node != "" ||
		!strings.HasPrefix(local.Host, "127.0.0.1:") || strings.HasSuffix(local.Host, ":0") {
		t.Errorf("access %+v", local)
	}
	// The address can change later, the identity does not.
	public := start("--listen", "127.0.0.1:0", "--url", "build.example.com:7711")
	if want := (tlsid.Access{Host: "build.example.com:7711", Fingerprint: local.Fingerprint, Secret: local.Secret}); public != want {
		t.Errorf("access %+v, want %+v", public, want)
	}

	// A certificate of the user's: clients trust it as the system does.
	own := t.TempDir()
	cert, err := tlsid.LoadOrCreate(own)
	if err != nil {
		t.Fatal(err)
	}
	stop := l.started("server", "--listen", "127.0.0.1:0", "--url", "build.example.com:7711",
		"--tls-cert", filepath.Join(own, "cert.pem"), "--tls-key", filepath.Join(own, "key.pem"))
	if got := l.listening(data); got.Fingerprint != "" || strings.Contains(read(t, file), "fp=") {
		t.Errorf("access %+v", got)
	}
	verify, err := tlsid.ClientConfig(tlsid.Fingerprint(cert.Leaf))
	if err != nil {
		t.Fatal(err)
	}
	address := strings.TrimSpace(strings.SplitN(l.errs.String(), "listening on https://", 2)[1])
	conn, err := (&tls.Dialer{Config: verify}).DialContext(context.Background(), "tcp", address)
	if err != nil {
		t.Errorf("another certificate is shown: %v", err)
	} else {
		_ = conn.Close()
	}
	stop()
	l.want(model.ExitConfig, "server", "--tls-cert", filepath.Join(own, "none"), "--tls-key", filepath.Join(own, "key.pem"))
}

func TestConnect(t *testing.T) {
	w := newWorld(t)
	config := filepath.Join(w.app.Home, "config.yaml")
	good := w.access().String()
	if err := os.RemoveAll(w.app.Home); err != nil {
		t.Fatal(err)
	}

	w.want(model.ExitOK, "connect", good)
	private(t, config)
	w.want(model.ExitOK, "status")
	first := read(t, config)

	// What is there is replaced only when asked to; the choice about local runs stays.
	w.want(model.ExitConfig, "connect", good)
	contains(t, w.errs.String(), config, "--replace")
	w.want(model.ExitConfig, "connect") // nothing to connect to
	if read(t, config) != first {
		t.Error("the configuration has changed")
	}
	write(t, config, "coordinator: http://127.0.0.1:1\ntoken: old\nfallback: never\n", 0o600)
	w.app.Stdin = strings.NewReader(good + "\n")
	w.want(model.ExitOK, "connect", "--replace", "-")
	contains(t, read(t, config), "fallback: never", "token: api-token", "fingerprint: "+fingerprint)
	w.want(model.ExitOK, "status")

	write(t, config, "not: [yaml\n", 0o600)
	w.want(model.ExitOK, "connect", "--replace", good)
	contains(t, w.errs.String(), "fallback")
	if read(t, config) != first {
		t.Errorf("configuration %q", read(t, config))
	}
}

// Nothing is saved unless the coordinator has answered to its token.
func TestConnectSavesOnlyWhatWorks(t *testing.T) {
	w := newWorld(t)
	config := filepath.Join(w.app.Home, "config.yaml")
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	const secret = "s3cr3t"
	with := func(change func(*tlsid.Access)) string {
		a := w.access()
		a.Secret = secret
		change(&a)
		return a.String()
	}
	plain := fake(t, func(http.ResponseWriter, *http.Request) {})
	for name, c := range map[string]struct {
		code         int
		access, want string
		requests     int
	}{
		"other certificate": {model.ExitConfig, with(func(a *tlsid.Access) { a.Fingerprint = "sha256:" + strings.Repeat("00", 32) }), "another machine answers", 0},
		"wrong token":       {model.ExitConfig, with(func(*tlsid.Access) {}), "missing or wrong token", 1},
		"for a node":        {model.ExitConfig, with(func(a *tlsid.Access) { a.Node = "n1" }), "stormo agent --join", 0},
		"nobody there":      {model.ExitInfra, with(func(a *tlsid.Access) { a.Host = "127.0.0.1:1" }), "does not answer", 0},
		"not stormo":        {model.ExitConfig, "https://" + w.access().Host + "/#" + secret, "access string", 0},
		"cut off":           {model.ExitConfig, "stormo://" + w.access().Host + "/?fp=12#" + secret, "fingerprint", 0},
		"nothing useful":    {model.ExitInfra, with(func(a *tlsid.Access) { a.Host = strings.TrimPrefix(plain.URL, "https://") }), "does not answer", 0},
	} {
		t.Run(name, func(t *testing.T) {
			before := w.count("")
			w.app.Stdin = strings.NewReader(c.access)
			w.want(c.code, "connect", "-")
			contains(t, w.errs.String(), c.want)
			if n := w.count("") - before; n != c.requests {
				t.Errorf("%d requests, want %d", n, c.requests)
			}
			if out := w.out.String() + w.errs.String(); strings.Contains(out, secret) {
				t.Errorf("the secret is printed: %s", out)
			}
			if _, err := os.Stat(config); err == nil {
				t.Error("saved")
			}
		})
	}
}

// A string given in the wrong place is not repeated on a screen or in a log.
func TestMisplacedAccessStringIsNotRepeated(t *testing.T) {
	l := newLocal(t)
	const secret = "s3cr3t"
	access := "stormo://h:1/n1?fp=" + fingerprint[7:] + "#" + secret
	for _, args := range [][]string{
		{access}, {"connect", "--replace=" + access}, {"connect", access, access}, {"agent", access}, {"agent", "--max-jobs", access},
		{"node", access}, {"node", "enroll", "--" + access}, {"run", "--" + access, "--json"},
	} {
		l.want(model.ExitConfig, args...)
		if out := l.out.String() + l.errs.String(); strings.Contains(out, secret) {
			t.Errorf("%q: %s", args[0], out)
		}
	}
}

func agentToken(t *testing.T, l *local) string {
	t.Helper()
	cfg, err := loadAgentConfig(filepath.Join(l.app.Home, "agent", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Token
}

// newNode is another machine, and what lets it join.
func (w *world) newNode(name string, args ...string) (n *local, access tlsid.Access) {
	w.t.Helper()
	w.want(model.ExitOK, append([]string{"node", "enroll", name}, args...)...)
	return newLocal(w.t), parse(w.t, w.out.String())
}

func (w *world) registered(token string) bool {
	return w.node(token, "/v1/agent/heartbeat", api.HeartbeatRequest{Info: nodeInfo(context.Background())}, nil) == http.StatusOK
}

func TestJoinWaitsForTheCoordinatorAndRepeatsALostAnswer(t *testing.T) {
	w := newWorld(t)
	n, access := w.newNode("n1")
	var mu sync.Mutex
	var bodies, tokens []string
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
		if r.URL.Path != "/v1/agent/join" {
			real.ServeHTTP(rw, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b))
		mu.Lock()
		defer mu.Unlock()
		bodies, tokens = append(bodies, string(b)), append(tokens, r.Header.Get("Authorization"))
		switch len(bodies) {
		case 1:
			panic(http.ErrAbortHandler) // off
		case 2:
			rw.WriteHeader(http.StatusBadGateway) // something in between
		case 3:
			real.ServeHTTP(httptest.NewRecorder(), r) // joined, and nobody knows
			panic(http.ErrAbortHandler)
		case 4:
			rw.WriteHeader(http.StatusForbidden) // not from a coordinator: it refuses nothing
		default:
			real.ServeHTTP(rw, r)
		}
	})
	stop := n.started("agent", "--join", access.String())
	eventually(t, "joined", func() bool { return strings.Contains(n.errs.String(), "n1 has joined") })
	if code := stop(); code != model.ExitOK {
		t.Errorf("exit %d\n%s", code, n.errs)
	}
	token := agentToken(t, n)
	if !w.registered(token) {
		t.Error("joined with another token than the saved one")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 5 || bodies[2] != bodies[4] || strings.Join(tokens, "") != "" {
		t.Errorf("requests %q, tokens %q", bodies, tokens)
	}
	// The token stays on the node: only its hash is sent.
	if all := strings.Join(bodies, ""); strings.Contains(all, token) || !strings.Contains(all, sum(token)) {
		t.Errorf("sent %q", all)
	}
	for _, secret := range []string{token, access.Secret} {
		if strings.Contains(n.errs.String()+n.out.String(), secret) {
			t.Errorf("a secret is printed: %s", n.errs)
		}
	}
}

// Stopped between the exchange and its answer: the same command ends the job.
func TestInterruptedJoinGoesOn(t *testing.T) {
	w := newWorld(t)
	n, access := w.newNode("n1")
	w.setIntercept(func(_ http.ResponseWriter, r *http.Request, real http.Handler) {
		real.ServeHTTP(httptest.NewRecorder(), r)
		panic(http.ErrAbortHandler)
	})
	stop := n.started("agent", "--join", access.String())
	eventually(t, "a lost answer", func() bool { return strings.Contains(n.errs.String(), "trying again") })
	if code := stop(); code != model.ExitInfra {
		t.Errorf("exit %d", code)
	}
	n.want(model.ExitConfig, "agent") // it cannot know that it is registered
	contains(t, n.errs.String(), "--join")
	files, err := filepath.Glob(filepath.Join(n.app.Home, "agent", "*.yaml"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	private(t, files[0])

	// Whoever answers in its place must not make the node forget its token.
	w.setIntercept(nil)
	elsewhere := access
	elsewhere.Fingerprint = "sha256:" + strings.Repeat("00", 32)
	n.want(model.ExitConfig, "agent", "--join", elsewhere.String())
	contains(t, n.errs.String(), "another machine answers")
	stop = n.started("agent", "--join", access.String())
	eventually(t, "joined", func() bool { return strings.Contains(n.errs.String(), "n1 has joined") })
	stop()
	if !w.registered(agentToken(t, n)) {
		t.Error("another token than the registered one")
	}
}

// A refusal ends the agent, and leaves alone what this machine already is.
func TestRefusedJoinChangesNothing(t *testing.T) {
	w := newWorld(t)
	n, first := w.newNode("n1")
	stop := n.started("agent", "--join", first.String())
	eventually(t, "joined", func() bool { return strings.Contains(n.errs.String(), "n1 has joined") })
	stop()
	config := filepath.Join(n.app.Home, "agent", "config.yaml")
	before := read(t, config)

	other, second := w.newNode("n1", "--replace")
	if !w.registered(agentToken(t, n)) {
		t.Error("the node ended before the new code was used")
	}
	stop = other.started("agent", "--join", second.String())
	eventually(t, "joined", func() bool { return strings.Contains(other.errs.String(), "n1 has joined") })
	stop()
	if w.registered(agentToken(t, n)) || !w.registered(agentToken(t, other)) {
		t.Error("the wrong machine is n1")
	}

	client := w.access()
	unpinned := second
	unpinned.Fingerprint = "sha256:" + strings.Repeat("00", 32)
	requests := w.count("")
	for _, c := range []struct {
		access tlsid.Access
		want   string
	}{{client, "stormo connect"}, {unpinned, "another machine answers"}, {second, "already used"}} {
		n.app.Stdin = strings.NewReader(c.access.String())
		n.want(model.ExitConfig, "agent", "--join", "-")
		contains(t, n.errs.String(), c.want)
		if strings.Contains(n.errs.String(), c.access.Secret) {
			t.Errorf("the code is printed: %s", n.errs)
		}
	}
	if got := w.count("") - requests; got != 1 {
		t.Errorf("%d requests, want only the refused one", got)
	}
	files, err := filepath.Glob(filepath.Join(n.app.Home, "agent", "*.yaml"))
	if err != nil || len(files) != 1 || read(t, config) != before {
		t.Errorf("changed: %v %v", files, err)
	}
}
