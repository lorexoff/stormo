package cli

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/live"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/store"
)

// The program that is installed does the update to every later release, and 0.3.0
// cannot be corrected any more. What it wrote and expects is here byte by byte, apart
// from the types of the program: if a test of this file fails, change the program and
// not the text. See "What an older program expects" in docs/decisions/release.md.
const (
	serverOf030 = `{"version":"v0.3.0","pid":4242,"started":"2026-12-28T16:12:05.123456+01:00","ready":true}`
	agentOf030  = `{"version":"v0.3.0","pid":4243,"started":"2026-12-28T16:12:05.123456+01:00","jobs":2,` +
		`"held":"ABCDEFGHIJKLMNOPQRSTUVWXYZ","heartbeat":"2026-12-28T16:13:05.5+01:00","coordinator":"v0.3.1"}`
	justStartedOf030 = `{"version":"v0.3.0","pid":4243,"started":"2026-12-28T16:12:05.123456+01:00","jobs":0}`
)

// sameFor030 checks that a program of 0.3.0 reads in got what it reads in want. More
// fields do not disturb it.
func sameFor030(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w map[string]any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("%v: %s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	for name, value := range w {
		if !reflect.DeepEqual(g[name], value) {
			t.Errorf("%s is %v, v0.3.0 expects %v", name, g[name], value)
		}
	}
	// What is missing means something there: no hold, no heartbeat, no version.
	for _, name := range []string{"held", "heartbeat", "coordinator"} {
		if _, there := w[name]; !there && g[name] != nil {
			t.Errorf("%s is %v, v0.3.0 expects none", name, g[name])
		}
	}
}

func TestStatesAreThoseOf030(t *testing.T) {
	home := t.TempDir()
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	started := at("2026-12-28T16:12:05.123456+01:00")
	server := live.Server{Process: live.Process{Version: "v0.3.0", PID: 4242, Started: started}, Ready: true}
	agent := live.Agent{Process: live.Process{Version: "v0.3.0", PID: 4243, Started: started}, Jobs: 2,
		Held: "ABCDEFGHIJKLMNOPQRSTUVWXYZ", Heartbeat: at("2026-12-28T16:13:05.5+01:00"), Coordinator: "v0.3.1"}
	justStarted := live.Agent{Process: agent.Process}

	// What is written now is read by 0.3.0.
	if err := live.WriteServer(home, server); err != nil {
		t.Fatal(err)
	}
	sameFor030(t, []byte(readFile(t, filepath.Join(home, "run", "server.json"))), serverOf030)
	for want, s := range map[string]live.Agent{agentOf030: agent, justStartedOf030: justStarted} {
		if err := live.WriteAgent(home, s); err != nil {
			t.Fatal(err)
		}
		sameFor030(t, []byte(readFile(t, filepath.Join(home, "run", "agent.json"))), want)
	}

	// What 0.3.0 wrote is read now.
	write(t, filepath.Join(home, "run", "server.json"), serverOf030, 0o600)
	if s, err := live.ReadServer(home); err != nil || !s.Started.Equal(started) || !s.Ready || s.Version != "v0.3.0" || s.PID != 4242 {
		t.Errorf("%+v, %v", s, err)
	}
	for text, want := range map[string]live.Agent{agentOf030: agent, justStartedOf030: justStarted} {
		write(t, filepath.Join(home, "run", "agent.json"), text, 0o600)
		s, err := live.ReadAgent(home)
		if err != nil || !s.Started.Equal(want.Started) || !s.Heartbeat.Equal(want.Heartbeat) {
			t.Errorf("%+v, %v", s, err)
		}
		s.Started, s.Heartbeat = want.Started, want.Heartbeat
		if s != want {
			t.Errorf("%+v, want %+v", s, want)
		}
	}
}

// 0.3.0 holds an agent with a lock on this file, and its ID inside.
func TestHoldIsThatOf030(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "agent", "hold")
	write(t, path, "ABCDEFGHIJKLMNOPQRSTUVWXYZ", 0o600)
	if _, held := live.Held(home); held {
		t.Error("held without a lock")
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if id, held := live.Held(home); !held || id != "ABCDEFGHIJKLMNOPQRSTUVWXYZ" {
		t.Errorf("held %v by %q", held, id)
	}
}

// 0.3.0 asks the new program for this, and wants its own two values in it.
func TestVersionIsThatOf030(t *testing.T) {
	l := newLocal(t)
	l.app.Version = "v0.3.1"
	l.want(model.ExitOK, "version", "--json")
	sameFor030(t, []byte(l.out.String()), `{"version":"v0.3.1","platform":"`+runtime.GOOS+"/"+runtime.GOARCH+`"}`)
}

// The file of a service stays through an update: the new program is started with
// the options that 0.3.0 wrote in it.
func TestServiceOptionsOf030AreAccepted(t *testing.T) {
	l := newLocal(t)
	server, s := l.app.serverFlags("server")
	if err := server.Parse([]string{"--data=/srv/stormo", "--keep-files=36h", "--keep-history=90d", "--keep-snapshots=7d",
		"--listen=:7711", "--tls-cert=/srv/c.pem", "--tls-key=/srv/k.pem", "--url=a.example.com:7711,b.example.com:7711"}); err != nil {
		t.Errorf("server: %v", err)
	} else if err := s.check(); err != nil {
		t.Errorf("server: %v", err)
	}
	agent, a := l.app.agentFlags("agent")
	if err := agent.Parse([]string{"--keep-folders=45d", "--max-jobs=2", "--max-load=0.7", "--min-free-disk=20",
		"--min-free-memory=25", "--path-extra=/opt/bin:/opt/sbin", "--power=require"}); err != nil {
		t.Errorf("agent: %v", err)
	} else if err := a.check(); err != nil {
		t.Errorf("agent: %v", err)
	}
}

// 0.3.0 goes back to the database with this name, beside stormo.db.
func TestCopyOfTheDatabaseIsWhere030LooksForIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stormo.db")
	s, err := store.Open(path, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+path)
	if err == nil {
		_, err = db.Exec(`PRAGMA user_version = 3`)
	}
	if err := errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	// It has the tables of a later version already, so the migration fails, after the copy.
	_, _ = store.Open(path, time.Now)
	if v, err := store.Schema(path + ".v3.bak"); err != nil || v != 3 {
		t.Errorf("stormo.db.v3.bak: version %d, %v", v, err)
	}
}

func TestHeadersAreThoseOf030(t *testing.T) {
	if api.HeaderVersion != "Stormo-Version" || api.HeaderProtocol != "Stormo-Protocol" {
		t.Errorf("%s, %s", api.HeaderVersion, api.HeaderProtocol)
	}
}
