package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

// as is another person, on a machine connected with an access of its own.
func (w *world) as(name, role string, more ...string) *local {
	w.t.Helper()
	w.want(model.ExitOK, append([]string{"token", "create", name, "--role", role}, more...)...)
	l := newLocal(w.t)
	l.app.Stdin = strings.NewReader(w.out.String())
	l.want(model.ExitOK, "connect", "-")
	return l
}

func decode[T any](l *local, args ...string) T {
	l.t.Helper()
	l.want(model.ExitOK, args...)
	var v T
	if err := json.Unmarshal([]byte(l.out.String()), &v); err != nil {
		l.t.Fatalf("%v: %s", err, l.out)
	}
	return v
}

func TestTokenCommands(t *testing.T) {
	w := newWorld(t)
	file := filepath.Join(t.TempDir(), "sub", "bob.access")
	w.want(model.ExitOK, "token", "create", "bob", "--role", "user", "--expires", "90d", "--out", file)
	private(t, file)
	access := parse(t, read(t, file))
	if access.Node != "" || access.Host != w.access().Host || strings.Contains(w.out.String()+w.errs.String(), access.Secret) {
		t.Errorf("access %+v\n%s%s", access, w.out, w.errs)
	}
	bob := newLocal(t)
	bob.app.Stdin = strings.NewReader(read(t, file))
	bob.want(model.ExitOK, "connect", "-")
	bob.want(model.ExitOK, "status")

	list := decode[api.TokenList](w.local, "token", "list", "--json").Tokens
	if len(list) != 2 || list[0].Name != "bob" || list[0].Role != model.RoleUser || time.Until(list[0].Expires).Round(time.Hour) != 90*24*time.Hour {
		t.Errorf("%+v", list)
	}
	w.want(model.ExitOK, "token", "list")
	contains(t, w.out.String(), "bob", "user", "local", "admin", "never", time.Now().AddDate(0, 0, 90).Format("2006-01-02"))

	// The role that is missing is named, and nothing runs here instead.
	eve := w.as("eve", "viewer")
	eve.want(model.ExitConfig, "run", "lint")
	contains(t, eve.errs.String(), "needs the role user", "eve")
	if strings.Contains(eve.out.String()+eve.errs.String(), "linted") {
		t.Errorf("it ran on this machine: %s%s", eve.out, eve.errs)
	}
	for _, args := range [][]string{{"token", "list"}, {"token", "create", "x", "--role", "admin"}, {"token", "revoke", "eve"}, {"audit"},
		{"node", "drain", "n1"}, {"node", "enroll", "n1"}} {
		bob.want(model.ExitConfig, args...)
		contains(t, bob.errs.String(), "needs the role admin")
	}

	w.want(model.ExitOK, "token", "revoke", "bob")
	bob.want(model.ExitConfig, "status")
	contains(t, bob.errs.String(), "revoked")
	w.want(model.ExitOK, "token", "list")
	contains(t, w.out.String(), "revoked")
	w.want(model.ExitConfig, "token", "create", "bob", "--role", "user")
	contains(t, w.errs.String(), "another name")
	w.want(model.ExitConfig, "token", "revoke", "local")
	contains(t, w.errs.String(), "no other admin")

	before := w.count("")
	for _, args := range [][]string{{"token"}, {"token", "create"}, {"token", "create", "x"}, {"token", "create", "x", "--role", "root"},
		{"token", "create", "x", "--role", "user", "--expires", "0"}, {"token", "create", "x", "--role", "user", "--expires", "-3d"},
		{"token", "create", "x", "--role", "user", "--expires", "99999999d"}, {"token", "create", "x", "--role", "user", "--expires", "soon"},
		{"token", "create", "x", "--role", "user", "--out", t.TempDir()}, {"audit", "--since", "x"}, {"token", "drop", "x"}} {
		w.want(model.ExitConfig, args...)
	}
	if n := w.count(""); n != before {
		t.Errorf("%d requests for a wrong usage", n-before)
	}
	w.want(model.ExitOK, "token", "create", "--help")
	contains(t, w.out.String(), "--data", "running or not", "no admin access works")
	w.want(model.ExitOK, "token", "--help")
	contains(t, w.out.String(), "create|list|revoke")
}

// A role that is not enough, or an access that is over, is for a person to solve;
// a wrong option is not.
func TestNextStepOfARefusedAccess(t *testing.T) {
	w := newWorld(t)
	eve := w.as("eve", "viewer")
	next := func(kind string, args ...string) {
		t.Helper()
		eve.want(model.ExitConfig, append(args, "--json")...)
		var e api.Error
		if err := json.Unmarshal([]byte(eve.out.String()), &e); err != nil || e.Next == nil || e.Next.Kind != kind {
			t.Errorf("%v: %v %s", args, err, eve.out)
		}
	}
	for _, args := range [][]string{{"run", "lint"}, {"audit"}, {"token", "list"}} {
		next(api.NextAsk, args...)
	}
	next(api.NextFix, "audit", "--since", "soon")
	next(api.NextFix, "token", "create", "x", "--role", "root")
	w.want(model.ExitOK, "token", "revoke", "eve")
	for _, args := range [][]string{{"status"}, {"audit"}, {"token", "list"}} {
		next(api.NextAsk, args...)
	}
}

// Who reads "ask the person" can be that person. Where a role or an access is the
// reason, the one to ask is an administrator.
func TestRefusedAccessNamesAnAdministrator(t *testing.T) {
	w := newWorld(t)
	eve := w.as("eve", "viewer")
	eve.want(model.ExitConfig, "run", "lint")
	contains(t, eve.errs.String(), "\nnext: ask an administrator, then: stormo run lint\n")
	w.want(model.ExitOK, "token", "revoke", "eve")
	eve.want(model.ExitConfig, "status")
	contains(t, eve.errs.String(), "\nnext: ask an administrator, then: stormo status\n")
	none := newLocal(t)
	none.want(model.ExitConfig, "status")
	contains(t, none.errs.String(), "\nnext: ask an administrator, then: stormo status\n")
}

func TestRevokingAnAdminTakesTheInvitationsBack(t *testing.T) {
	w := newWorld(t)
	bad := w.as("bad", "admin")
	bad.want(model.ExitOK, "node", "enroll", "n1", "--common")
	bad.want(model.ExitOK, "node", "enroll", "n2", "--common")
	w.want(model.ExitOK, "token", "revoke", "bad")
	contains(t, w.errs.String(), "2 invitations")
	w.as("bob", "user")
	w.want(model.ExitOK, "token", "revoke", "bob")
	if w.errs.String() != "" {
		t.Errorf("%s", w.errs)
	}
}

func TestRevokingTheLastLastingAdminSaysSo(t *testing.T) {
	w := newWorld(t)
	tmp := w.as("tmp", "admin", "--expires", "2d")
	tmp.want(model.ExitOK, "token", "revoke", "local")
	contains(t, tmp.errs.String(), "tmp", time.Now().AddDate(0, 0, 2).Format("2006-01-02"), "stormo token create <name> --role admin")
}

func TestCancelTheJobOfAnother(t *testing.T) {
	w := newWorld(t)
	w.idle("n1")
	alice, bob := w.as("alice", "user"), w.as("bob", "user")
	alice.want(model.ExitRunning, "run", "lint", "--detach")
	bob.want(model.ExitConfig, "cancel", "1")
	contains(t, bob.errs.String(), "submitted by access alice")
	bob.app.Cwd = alice.app.Cwd // the same code, from the same folder
	bob.want(model.ExitRunning, "run", "lint", "--detach")
	bob.want(model.ExitOK, "cancel", "2")
	w.want(model.ExitOK, "cancel", "1")
}

func TestAuditCommand(t *testing.T) {
	w := newWorld(t)
	w.want(model.ExitOK, "token", "create", "bob", "--role", "user")
	log := decode[api.AuditLog](w.local, "audit", "--since", "1h", "--json")
	if n := len(log.Events); n != 2 || log.Events[1].Who != "access:local" || log.Events[1].Object != "access:bob" {
		t.Errorf("%+v", log)
	}
	w.want(model.ExitOK, "audit")
	got := lines(w.out.String())
	if len(got) != 2 {
		t.Fatalf("%q", got)
	}
	contains(t, got[1], time.Now().Format("2006-01-02"), "access:local", "access.created", "access:bob", "ok", "role user")

	w.want(model.ExitOK, "audit", "--until", "1h")
	if w.out.String() != "" {
		t.Errorf("nothing happened before the last hour: %s", w.out)
	}
	w.want(model.ExitOK, "audit", "--until", time.Now().Add(time.Minute).Format(time.RFC3339))
	if got := lines(w.out.String()); len(got) != 2 {
		t.Errorf("%q", got)
	}
	w.want(model.ExitConfig, "audit", "--until", "yesterday")

	// Whatever the coordinator says, a row is one line and moves no cursor.
	oldest := time.Date(2026, 12, 1, 8, 0, 0, 5, time.UTC)
	w.setIntercept(func(rw http.ResponseWriter, _ *http.Request, _ http.Handler) {
		rw.Header().Set(api.HeaderProtocol, "1")
		_ = json.NewEncoder(rw).Encode(api.AuditLog{More: true, Events: []model.Event{{Time: oldest, Who: "a\nb", Object: "\x1b[2Jx", Outcome: "refused", Count: 7}}})
	})
	w.want(model.ExitOK, "audit", "--since", "30d")
	if out := w.out.String(); len(lines(out)) != 1 || strings.Contains(out, "\x1b") {
		t.Errorf("%q", out)
	}
	contains(t, w.out.String(), "7 times")
	contains(t, w.errs.String(), "older", "stormo audit --since 30d --until 2026-12-01T08:00:00.000000005Z\n")
	if e := decode[api.AuditLog](w.local, "audit", "--json").Events[0]; e.Who != "a b" || e.Object != "[2Jx" {
		t.Errorf("%+v", e)
	}
	contains(t, w.errs.String(), "stormo audit --since 1d --until 2026-12-01T08:00:00.000000005Z --json\n")
}

// With the server running or not, who can write in its data directory gets back in.
func TestTokenFromTheDataDirectory(t *testing.T) {
	s := newLocal(t)
	data := filepath.Join(s.app.Home, "server")
	s.want(model.ExitConfig, "token", "create", "rescue", "--role", "admin", "--data", data)
	contains(t, s.errs.String(), data, "stormo server")

	stop := s.started("server", "--listen", "127.0.0.1:0")
	first := s.listening(data)
	client := func(access string) *local {
		c := newLocal(t)
		c.app.Stdin = strings.NewReader(access)
		c.want(model.ExitOK, "connect", "-")
		return c
	}
	admin := client(first.String())
	admin.want(model.ExitOK, "token", "create", "root", "--role", "admin")
	root := client(admin.out.String())
	root.want(model.ExitOK, "token", "revoke", "local")

	// Another process, as it would be.
	rescue := func(name string) string {
		t.Helper()
		cmd := s.command("token", "create", name, "--role", "admin", "--data", data)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		if a := parse(t, string(out)); a.Host != first.Host || a.Fingerprint != first.Fingerprint {
			t.Errorf("access %+v", a)
		}
		return string(out)
	}
	c := client(rescue("rescue"))
	c.want(model.ExitOK, "token", "revoke", "root")
	if code := stop(); code != model.ExitOK {
		t.Fatalf("exit %d", code)
	}

	off := rescue("rescue-off")
	stop = s.started("server", "--listen", first.Host)
	defer stop()
	s.listening(data)
	contains(t, s.errs.String(), "access local is revoked", "--data")
	client(off).want(model.ExitOK, "audit")
	d := newLocal(t)
	d.app.Stdin = strings.NewReader(read(t, filepath.Join(data, "access")))
	d.want(model.ExitConfig, "connect", "-")
	if entries, err := os.ReadDir(data); err != nil {
		t.Error(err)
	} else {
		for _, e := range entries {
			if info, err := e.Info(); err == nil && info.Mode().Perm()&0o077 != 0 {
				t.Errorf("%s has mode %v", e.Name(), info.Mode())
			}
		}
	}
}

// A token that a person chose is easy to guess, and too short to be hidden in what
// jobs print: the server does not start with it.
func TestServerRefusesAWeakToken(t *testing.T) {
	s := newLocal(t)
	data := filepath.Join(s.app.Home, "server")
	file := filepath.Join(data, "api-token")
	strong := newToken()
	for _, weak := range []string{"hunter2", strong[:39], strong + "!", strong[:32] + "." + strong[32:]} {
		write(t, file, weak+"\n", 0o600)
		s.want(model.ExitConfig, "server", "--listen", "127.0.0.1:0")
		contains(t, s.errs.String(), file, "delete it", "stormo connect --replace -")
		if strings.Contains(s.errs.String(), weak) {
			t.Errorf("the token is shown: %s", s.errs)
		}
	}
	if _, err := os.Stat(filepath.Join(data, "stormo.db")); err == nil {
		t.Error("the weak token reached the database")
	}
	write(t, file, strong+"\n", 0o600)
	stop := s.started("server", "--listen", "127.0.0.1:0")
	if got := s.listening(data).Secret; got != strong {
		t.Errorf("a token made by Stormo was replaced by %q", got)
	}
	stop()
	// The way out that the message tells.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	defer s.started("server", "--listen", "127.0.0.1:0")()
	c := newLocal(t)
	c.app.Stdin = strings.NewReader(s.listening(data).String())
	c.want(model.ExitOK, "connect", "-")
}

func TestDoctorTellsRoleAndExpiry(t *testing.T) {
	w := newWorld(t)
	got := w.doctor(model.ExitOK)
	status(t, got, "client.role", "ok", "local", "admin")
	status(t, got, "client.expiry", "ok", "does not expire")
	eve := w.as("eve", "viewer", "--expires", "30d")
	got = eve.doctor(model.ExitOK)
	status(t, got, "client.role", "ok", "eve", "viewer", "cannot run jobs")
	status(t, got, "client.expiry", "ok", time.Now().AddDate(0, 0, 30).Format("2006-01-02"))
	bob := w.as("bob", "user", "--expires", "6d")
	got = bob.doctor(model.ExitOK)
	status(t, got, "client.role", "ok", "bob", "user")
	status(t, got, "client.expiry", "warn", "stormo token create <name> --role user", "stormo connect --replace -")

	w.want(model.ExitOK, "token", "revoke", "bob")
	got = bob.doctor(model.ExitConfig)
	status(t, got, "client.access", "fail")
	for _, id := range []string{"client.role", "client.expiry"} {
		if c, there := got[id]; there {
			t.Errorf("%s of a refused access: %q", id, c)
		}
	}
	// An older coordinator does not tell.
	w.setIntercept(func(rw http.ResponseWriter, _ *http.Request, _ http.Handler) {
		rw.Header().Set(api.HeaderProtocol, "1")
		_, _ = rw.Write([]byte(`{"nodes":[],"queued":0,"running":0}`))
	})
	got = w.doctor(model.ExitOK)
	if c, there := got["client.role"]; there {
		t.Errorf("made up: %q", c)
	}
}
