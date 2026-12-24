package server

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

func TestStatusTellsTheSpeed(t *testing.T) {
	e := newEnv(t, "n1", "n2")
	speeds := func() map[string]*model.NodeSpeed {
		t.Helper()
		st, err := e.c.Status(t.Context())
		e.must(err)
		got := map[string]*model.NodeSpeed{}
		for _, n := range st.Nodes {
			got[n.ID] = n.Speed
		}
		return got
	}
	if got := speeds(); !reflect.DeepEqual(got, map[string]*model.NodeSpeed{"n1": nil, "n2": nil}) {
		t.Fatalf("without history: %+v", got)
	}
	for node, took := range map[string]time.Duration{"n1": 10 * time.Second, "n2": 20 * time.Second} {
		for range 5 {
			e.beat(node)
			r := e.request("test")
			r.ForcedNode = node
			e.submit(r)
			lease := e.start(node)
			e.clk.add(took)
			e.must(e.c.Complete(t.Context(), node, lease, model.Outcome{Success: true}))
		}
	}
	want := map[string]*model.NodeSpeed{"n1": {Times: 1, Runs: 5}, "n2": {Times: 2, Than: "n1", Runs: 5}}
	if got := speeds(); !reflect.DeepEqual(got, want) {
		t.Errorf("n1 %+v, n2 %+v", got["n1"], got["n2"])
	}
	// What cannot be read leaves the speeds out, and the rest of the status in.
	db, err := sql.Open("sqlite", filepath.Join(e.dir, "stormo.db"))
	e.must(err)
	defer db.Close()
	_, err = db.Exec(`UPDATE jobs SET spec = '{"timeout": []}' WHERE id = 1`)
	e.must(err)
	if got := speeds(); !reflect.DeepEqual(got, map[string]*model.NodeSpeed{"n1": nil, "n2": nil}) {
		t.Errorf("with a job that cannot be read: %+v", got)
	}
}
