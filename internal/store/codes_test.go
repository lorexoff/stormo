package store

import (
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"testing"
	"time"
)

func (e *env) code(hash, node string, replace bool) {
	e.t.Helper()
	e.must(e.s.AddCode(e.t.Context(), hash, node, replace, 15*time.Minute))
}

func (e *env) use(code, token string) (string, bool, error) {
	return e.s.UseCode(e.t.Context(), code, token)
}

func (e *env) refused(code, token string) {
	e.t.Helper()
	if _, _, err := e.use(code, token); !errors.Is(err, ErrNotFound) {
		e.t.Errorf("code %s for %s: %v", code, token, err)
	}
}

func (e *env) used(code, token, node string, changed bool) {
	e.t.Helper()
	if n, c, err := e.use(code, token); err != nil || n != node || c != changed {
		e.t.Errorf("code %s for %s: %q %v %v", code, token, n, c, err)
	}
	if n, err := e.s.NodeByToken(e.t.Context(), token); err != nil || n.ID != node {
		e.t.Errorf("token %s: %v %v", token, n.ID, err)
	}
}

func TestCodeRegistersANodeOnce(t *testing.T) {
	e := newEnv(t)
	e.code("c", "n9", false)
	if nodes, err := e.s.Nodes(t.Context()); err != nil || len(nodes) != 3 {
		t.Fatalf("a code alone registers nothing: %v %v", nodes, err)
	}
	e.refused("other", "t")
	e.reopen()
	e.used("c", "t", "n9", true)
	e.used("c", "t", "n9", false) // the answer was lost
	e.refused("c", "t2")
	e.clk.add(15 * time.Minute)
	e.refused("c", "t")
	if _, err := e.s.NodeByToken(t.Context(), "t"); err != nil {
		t.Errorf("the node went with its code: %v", err)
	}
}

func TestCodeExpires(t *testing.T) {
	e := newEnv(t)
	e.code("c", "n9", false)
	e.clk.add(15*time.Minute - time.Second)
	e.code("other", "n8", false) // cleans up what has expired, and only that
	e.clk.add(time.Second)
	e.refused("c", "t")
	e.used("other", "t", "n8", true)
}

func TestCodeForAnExistingNode(t *testing.T) {
	e := newEnv(t)
	if err := e.s.AddCode(t.Context(), "c", "n1", false, time.Minute); !errors.Is(err, ErrExists) {
		t.Errorf("without replace: %v", err)
	}
	e.refused("c", "t")
	e.must(e.s.SetDrained(t.Context(), "n1", true))
	e.code("c", "n1", true)
	if _, err := e.s.NodeByToken(t.Context(), "h-n1"); err != nil {
		t.Errorf("the old token must work until the code is used: %v", err)
	}
	e.used("c", "t", "n1", true)
	if _, err := e.s.NodeByToken(t.Context(), "h-n1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the old token still works: %v", err)
	}
	if !e.node("n1").Drained {
		t.Error("the node lost more than its token")
	}
	// Registered in another way since the code was made.
	e.code("d", "n9", false)
	e.must(e.s.AddNode(t.Context(), "n9", "h-n9", false))
	if _, _, err := e.use("d", "t2"); !errors.Is(err, ErrExists) {
		t.Errorf("taken name: %v", err)
	}
}

func TestOnlyTheLastCodeOfANodeWorks(t *testing.T) {
	e := newEnv(t)
	e.code("lost", "n9", false)
	e.code("c", "n9", false)
	e.refused("lost", "t")
	e.used("c", "t", "n9", true)
	// Another code changes nothing for a node still waiting for its answer, until
	// that code is used.
	e.code("d", "n9", true)
	e.used("c", "t", "n9", false)
	e.used("d", "t2", "n9", true)
	e.refused("c", "t")
	// A removed node does not come back by itself.
	e.code("open", "n9", true)
	e.must(e.s.RemoveNode(t.Context(), "n9"))
	e.refused("d", "t2")
	e.refused("open", "t3")
}

func TestFirstVersionKeepsItsNodes(t *testing.T) {
	path, clk := filepath.Join(t.TempDir(), "stormo.db"), newClock()
	old, err := open(path, clk.now, migrations[:1], synced)
	if err != nil {
		t.Fatal(err)
	}
	// As that version wrote it: the code of today has more to write.
	_, err = old.db.Exec(`INSERT INTO nodes (id, token_hash) VALUES ('n1', 'h1')`)
	if err := errors.Join(err, old.Close()); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n, err := s.NodeByToken(t.Context(), "h1"); err != nil || n.ID != "n1" {
		t.Errorf("node %v, %v", n, err)
	}
	if err := s.AddCode(t.Context(), "c", "n2", false, time.Minute); err != nil {
		t.Error(err)
	}
}

// Anybody can send codes: only a right one may cost a write.
func TestRefusedCodeWritesNothing(t *testing.T) {
	e := newEnv(t)
	e.code("late", "n7", false)
	e.clk.add(14 * time.Minute)
	e.code("used", "n8", false)
	e.used("used", "t", "n8", true)
	e.clk.add(time.Minute)
	// While somebody else writes, a write would wait and fail.
	other, err := sql.Open("sqlite", "file:"+url.PathEscape(e.path)+"?_txlock=immediate")
	e.must(err)
	defer other.Close()
	tx, err := other.BeginTx(t.Context(), nil)
	e.must(err)
	defer func() { _ = tx.Rollback() }()
	for _, code := range []string{"wrong", "late", "used"} {
		e.refused(code, "t2")
	}
	if _, _, err := e.use("used", "t"); err != nil {
		t.Errorf("a repeated join has nothing to write: %v", err)
	}
}
