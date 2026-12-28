package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/live"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/update"
)

func TestDoctorComparesVersions(t *testing.T) {
	for _, c := range []struct{ own, theirs, status, says string }{
		{"v0.3.1", "v0.3.1", "ok", "as the coordinator"},
		{"v0.3.1", "", "ok", "does not say"},
		{"(devel)", "v0.3.1", "ok", "not compared"},
		{"v0.3.1", "v0.3.2-0.20261228-abc+dirty", "ok", "not compared"},
		{"v0.3.9", "v0.3.10", "warn", " -> stormo update"},
		{"v0.3.10", "v0.3.9", "warn", "computer of the coordinator: stormo update"},
		{"v0.3.0", "v0.2.0", "warn", "coordinator, as docs/install.md says"},
		{"v0.2.0", "v0.3.0", "warn", "here, as docs/install.md says"},
	} {
		d := &diagnosis{}
		d.checkVersion("client.version", "this program is", c.own, c.theirs)
		f := d.Checks[0]
		if got := f.Detail + " -> " + f.Fix; f.Status != c.status || !strings.Contains(got, c.says) {
			t.Errorf("%s with %q: %s %q", c.own, c.theirs, f.Status, got)
		}
	}
}

func TestDoctorSaysTheVersionOfTheCoordinator(t *testing.T) {
	w := newWorld(t)
	fakeServices(t, w.local, "linux")
	w.app.Version = "v0.3.0"
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, real http.Handler) {
		rec := httptest.NewRecorder()
		real.ServeHTTP(rec, r)
		for k, v := range rec.Header() {
			rw.Header()[k] = v
		}
		if rec.Code != http.StatusUnauthorized {
			rw.Header().Set(api.HeaderVersion, "v0.3.1")
		}
		rw.WriteHeader(rec.Code)
		_, _ = rw.Write(rec.Body.Bytes())
	})
	write(t, filepath.Join(w.app.Home, "agent", "config.yaml"),
		"coordinator: "+w.url+"\nfingerprint: "+fingerprint+"\ntoken: "+w.enroll("n1")+"\n", 0o600)
	doctor := func() map[string][2]string {
		w.run("doctor", "--json") // the machine of the test decides the exit code
		var d diagnosis
		if err := json.Unmarshal([]byte(w.out.String()), &d); err != nil {
			t.Fatal(err)
		}
		got := map[string][2]string{}
		for _, c := range d.Checks {
			got[c.ID] = [2]string{c.Status, c.Detail + " -> " + c.Fix}
		}
		return got
	}
	got := doctor()
	status(t, got, "client.version", "warn", "this program is v0.3.0, the coordinator v0.3.1")
	status(t, got, "node.version", "warn", "this program is v0.3.0")
	if _, there := got["node.hold"]; there {
		t.Error("a hold that is not there")
	}

	// What runs is what counts for the node.
	if err := live.WriteAgent(w.app.Home, live.Agent{Process: live.Self("v0.3.1")}); err != nil {
		t.Fatal(err)
	}
	status(t, doctor(), "node.version", "ok", "the agent runs v0.3.1")

	h, err := live.TakeHold(w.app.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Free()
	status(t, doctor(), "node.hold", "warn", "no update", "lsof ")
	exe, _ := serviceExecutable()
	p, err := update.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	status(t, doctor(), "node.hold", "ok", "until it ends")
}

func TestStatusSaysWhereToUpdate(t *testing.T) {
	w := newWorld(t)
	st := api.Status{Version: "v0.3.1"}
	for _, v := range []string{"v0.3.0", "v0.3.2", "v0.2.0", "(devel)", "v0.3.1"} {
		st.Nodes = append(st.Nodes, model.Node{ID: v, Online: true, LastSeen: w.app.began.AddDate(2026, 0, 0),
			Info: model.NodeInfo{Version: v}})
	}
	w.setIntercept(func(rw http.ResponseWriter, _ *http.Request, _ http.Handler) {
		rw.Header().Set(api.HeaderProtocol, "1")
		_ = json.NewEncoder(rw).Encode(st)
	})
	w.want(model.ExitOK, "status")
	got := w.out.String()
	contains(t, got,
		"  runs v0.3.0, the coordinator v0.3.1: stormo update there\n",
		"  runs v0.3.2, the coordinator v0.3.1: stormo update on the computer of the coordinator\n",
		"  runs v0.2.0, the coordinator v0.3.1\n",
		"  runs (devel), the coordinator v0.3.1\n")
	if n := strings.Count(got, "  runs "); n != 4 {
		t.Error(got)
	}
}

func TestServiceStatusSaysWhatRuns(t *testing.T) {
	l, _, _ := newService(t, "linux")
	l.want(model.ExitOK, "service", "install", "agent")
	l.want(model.ExitOK, "service", "status")
	contains(t, l.out.String(), "  version: unknown")
	s := live.Agent{Process: live.Self("v0.3.1")}
	if err := live.WriteAgent(l.app.Home, s); err != nil {
		t.Fatal(err)
	}
	l.want(model.ExitOK, "service", "status")
	contains(t, l.out.String(), "  version: v0.3.1\n")
	s.PID = 1 << 30 // left by a process that is gone
	if err := live.WriteAgent(l.app.Home, s); err != nil {
		t.Fatal(err)
	}
	l.want(model.ExitOK, "service", "status")
	contains(t, l.out.String(), "  version: unknown")
	if _, err := os.Stat(filepath.Join(l.app.Home, "run", "server.json")); err == nil {
		t.Error("status wrote a state")
	}
}
