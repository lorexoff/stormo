package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
)

// only makes a node report a list and a version.
func (w *world) only(node, version string, names ...string) {
	w.t.Helper()
	token := w.enroll(node)
	info := nodeInfo(context.Background())
	info.Version, info.Limits.Only = version, names
	if s := w.node(token, "/v1/agent/heartbeat", api.HeartbeatRequest{Info: info}, nil); s != 200 {
		w.t.Fatalf("heartbeat: %d", s)
	}
}

func TestCancelMore(t *testing.T) {
	w := newWorld(t)
	w.idle("n1")
	ana, agent := w.as("ana", "user"), w.as("ana.agent", "user")
	w.want(model.ExitRunning, "run", "lint", "--detach")
	agent.want(model.ExitRunning, "run", "lint", "--detach", "--fresh")
	ana.want(model.ExitRunning, "run", "lint", "--detach", "--fresh")
	agent.want(model.ExitConfig, "cancel", "3")
	contains(t, agent.errs.String(), "submitted by access ana")
	ana.want(model.ExitConfig, "cancel", "1", "99", "nope", "2", "3")
	contains(t, ana.errs.String(), "submitted by access local", "99", "nope")
	if got := ana.out.String(); got != "job 2: cancel requested\njob 3: cancel requested\n" {
		t.Errorf("%q", got)
	}
}

func TestRevokeSaysWhatWentWithIt(t *testing.T) {
	w := newWorld(t)
	w.idle("n0")
	ana := w.as("ana", "user")
	w.as("ana.agent", "user")
	w.only("n1", "", "ana")
	ana.want(model.ExitRunning, "run", "lint", "--detach")
	w.want(model.ExitOK, "token", "revoke", "ana")
	if got := w.out.String(); got != "access ana: revoked\njob 1: cancelled\n" {
		t.Errorf("%q", got)
	}
	// ana covers ana.agent: the node is still of use.
	if got := w.errs.String(); got != "stormo: ana still has ana.agent\n" {
		t.Errorf("%q", got)
	}
	w.want(model.ExitOK, "token", "revoke", "ana.agent")
	contains(t, w.errs.String(), "stormo node remove n1")
}

// The person is still there: their computer is not to be taken away.
func TestRevokeOfOneAccessOfAPersonKeepsTheirNode(t *testing.T) {
	w := newWorld(t)
	w.as("ana", "user")
	w.as("ana.mac", "user")
	w.only("ana-pc", "", "ana.mac")
	w.want(model.ExitOK, "token", "revoke", "ana.mac")
	contains(t, w.errs.String(), "ana still has ana\n", "node ana-pc", "on that computer: stormo agent only NAMES\n")
	if strings.Contains(w.errs.String(), "remove") {
		t.Errorf("%s", w.errs)
	}
}

func TestRevokeByAnEarlierCoordinatorEndsNoJobs(t *testing.T) {
	w := newWorld(t)
	w.as("ana", "user")
	w.setIntercept(func(rw http.ResponseWriter, _ *http.Request, _ http.Handler) {
		rw.Header().Set(api.HeaderProtocol, "1")
		_, _ = rw.Write([]byte(`{"invitations":0}`)) // as 0.1.0 does
	})
	w.want(model.ExitOK, "token", "revoke", "ana")
	if got := w.errs.String(); got != "stormo: the coordinator is of an earlier version: the unfinished jobs of ana go on\n" {
		t.Errorf("%q", got)
	}
	w.setIntercept(nil)
	w.want(model.ExitOK, "token", "revoke", "ana") // none to end
	if got := w.errs.String(); got != "" {
		t.Errorf("%q", got)
	}
}

func TestUsedNameProposesTheNext(t *testing.T) {
	w := newWorld(t)
	w.as("ana", "user")
	w.want(model.ExitConfig, "token", "create", "ana", "--role", "user")
	contains(t, w.errs.String(), "another name", "such as ana.2 ", `"--only ana" covers it`)
	w.as("ana.2", "user")
	for _, name := range []string{"ana", "ana.2"} {
		w.want(model.ExitConfig, "token", "create", name, "--role", "user")
		contains(t, w.errs.String(), "such as ana.3 ")
	}
}

func TestStatusSaysWhose(t *testing.T) {
	w := newWorld(t)
	w.idle("n0")
	ana := w.as("ana", "user")
	w.want(model.ExitRunning, "run", "lint", "--detach")
	w.want(model.ExitOK, "status")
	alone := w.out.String()
	contains(t, alone, "job 1: lint of example, queued")
	if strings.Contains(alone, "by ") || strings.Contains(alone, "only for") || strings.Contains(alone, "runs ") {
		t.Error(alone)
	}

	ana.want(model.ExitRunning, "run", "lint", "--detach", "--fresh")
	w.want(model.ExitOK, "status")
	contains(t, w.out.String(), "job 2: lint of example, by ana, queued", "job 1: lint of example, by local, queued")

	w.only("n1", "", "ana", "anna")
	w.only("n2", "", "bob")
	w.want(model.ExitOK, "status")
	contains(t, w.out.String(), "\n  only for ana\n  only for anna (no valid access has this name)\n")
	// The local access takes the jobs of one node of the three, ana of two.
	w.want(model.ExitOK, "status", "--brief")
	contains(t, w.out.String(), "Stormo: 1 node ready, 0 running, 2 queued\n")
	ana.want(model.ExitOK, "status", "--brief")
	contains(t, ana.out.String(), "Stormo: 2 nodes ready")

	// An earlier coordinator: all nodes count.
	w.setIntercept(func(rw http.ResponseWriter, r *http.Request, _ http.Handler) {
		st, err := w.core.Status(r.Context())
		if err != nil {
			t.Error(err)
		}
		rw.Header().Set(api.HeaderProtocol, "1")
		for i := range st.Nodes {
			st.Nodes[i].Info.Limits.Only, st.Nodes[i].NoAccess = nil, nil
		}
		st.Access = &api.OwnAccess{Name: "local"}
		_ = json.NewEncoder(rw).Encode(st)
	})
	w.want(model.ExitOK, "status", "--brief")
	contains(t, w.out.String(), "Stormo: 3 nodes ready")
}

func TestStatusTellsOtherVersions(t *testing.T) {
	w := newWorld(t)
	st := api.Status{Version: "0.2.0", Nodes: []model.Node{}}
	for id, version := range map[string]string{"same": "0.2.0", "old": "0.1.0", "older": "", "unseen": ""} {
		n := model.Node{ID: id, Online: true, Info: model.NodeInfo{Version: version}}
		if id != "unseen" {
			n.LastSeen = w.app.began.AddDate(2026, 0, 0)
		}
		st.Nodes = append(st.Nodes, n)
	}
	w.setIntercept(func(rw http.ResponseWriter, _ *http.Request, _ http.Handler) {
		rw.Header().Set(api.HeaderProtocol, "1")
		_ = json.NewEncoder(rw).Encode(st)
	})
	w.want(model.ExitOK, "status")
	got := w.out.String()
	contains(t, got, "\n  runs 0.1.0, the coordinator 0.2.0\n", "\n  runs an earlier version, the coordinator 0.2.0\n")
	if n := strings.Count(got, "  runs "); n != 2 {
		t.Error(got)
	}
}
