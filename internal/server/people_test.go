package server

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/store"
)

// A submission that was let in before the revocation must leave no job, in
// whatever order the two reach the database.
func TestNoJobOutlivesItsAccess(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	e.access("ana", model.RoleUser, 0)
	req := e.request("test")
	req.Fresh = true
	ana := store.As(context.Background(), accessKey("ana")) // as a request of hers
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := e.c.Submit(ana, "ana", req); err != nil && !errors.Is(err, store.ErrRevoked) {
				t.Error(err)
			}
		})
	}
	wg.Go(func() {
		if _, err := e.c.RevokeAccess(context.Background(), "ana"); err != nil {
			t.Error(err)
		}
	})
	wg.Wait()
	if _, err := e.c.Submit(ana, "ana", req); !errors.Is(err, store.ErrRevoked) {
		t.Errorf("after: %v", err)
	}
	st, err := e.c.Status(context.Background())
	if err != nil || st.Queued+st.Running != 0 {
		t.Errorf("%v %+v", err, st)
	}
}

func TestStatusTellsNamesWithoutAccess(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	eve := e.access("eve", model.RoleViewer, 0)
	e.access("ana.agent", model.RoleUser, 0)
	if _, err := e.c.store.Heartbeat(context.Background(), "n1",
		model.NodeInfo{Limits: model.NodeLimits{Only: []string{"ana", "anna"}}}, nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	r := e.want(200, e.call(eve, "GET", "/v1/status", nil))
	st := into[api.Status](t, r)
	if got := strings.Join(st.Nodes[0].NoAccess, ","); got != "anna" || strings.Contains(r.body, "ana.agent") {
		t.Errorf("%q in %s", got, r.body)
	}
}

func TestStatusTellsTheVersion(t *testing.T) {
	e := newEnv(t)
	e.c.cfg.Version = "0.2.0"
	if st, err := e.c.Status(context.Background()); err != nil || st.Version != "0.2.0" {
		t.Error(err, st.Version)
	}
}

// What a node sends is cut before it is kept, and the heartbeat is not refused.
func TestHeartbeatIsBounded(t *testing.T) {
	e := newHTTPEnv(t, "n1")
	const dirty = "a\x1b[2J\r\nnext: evil\u202e\u2028b"
	held := make([]string, 1100)
	for i := range held {
		held[i] = dirty
	}
	stop, err := e.c.Heartbeat(context.Background(), "n1", api.HeartbeatRequest{
		Info: model.NodeInfo{OS: []string{dirty}, Tools: map[string]string{dirty: dirty}, PowerIssues: []string{dirty},
			Limits: model.NodeLimits{Only: []string{dirty}}},
		Projects: []string{dirty}, Held: held,
	})
	if err != nil || len(stop.Stop) != 1000 {
		t.Fatal(err, len(stop.Stop))
	}
	nodes, err := e.c.store.Nodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	const line = "a[2J  next: evil b"
	n := nodes[0]
	if n.Info.OS[0] != line || n.Info.Tools[line] != line || n.Info.PowerIssues[0] != line || n.Projects[0] != line ||
		n.Info.Limits.Only[0] != model.InvalidList || stop.Stop[0] != line {
		t.Errorf("%+v %q", n, stop.Stop[0])
	}
}
