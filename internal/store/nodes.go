package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

// Heavy and light count what a node runs or is about to. Suspect attempts are
// left out: a node that is back and still runs one resumes it at its first
// heartbeat, and one that does not must not look busy with it.
const selectNodes = `SELECT id, info, projects, last_seen, drained,
	(SELECT count(*) FROM attempts a JOIN jobs j ON j.id = a.job_id WHERE a.node_id = nodes.id
		AND a.state IN ('assigned', 'started') AND json_extract(j.spec, '$.weight') IS NOT 'light'),
	(SELECT count(*) FROM attempts a JOIN jobs j ON j.id = a.job_id WHERE a.node_id = nodes.id
		AND a.state IN ('assigned', 'started') AND json_extract(j.spec, '$.weight') IS 'light')
	FROM nodes `

func (s *Store) nodes(ctx context.Context, where string, args ...any) ([]model.Node, error) {
	now := s.now()
	return collect(ctx, s.db, func(r *sql.Rows) (model.Node, error) {
		var n model.Node
		var info, projects string
		var seen int64
		if err := r.Scan(&n.ID, &info, &projects, &seen, &n.Drained, &n.Heavy, &n.Light); err != nil {
			return n, err
		}
		n.LastSeen = unstamp(seen)
		// Absolute, so that a clock set back does not keep a silent node online.
		n.Online = seen != 0 && now.Sub(n.LastSeen).Abs() <= model.LeasePeriod
		if err := errors.Join(json.Unmarshal([]byte(info), &n.Info), json.Unmarshal([]byte(projects), &n.Projects)); err != nil {
			return n, fmt.Errorf("node %s: %w", n.ID, err)
		}
		return n, nil
	}, selectNodes+where, args...)
}

// Nodes lists the registered nodes by id.
func (s *Store) Nodes(ctx context.Context) ([]model.Node, error) { return s.nodes(ctx, `ORDER BY id`) }

// NodeByToken finds the node a token hash belongs to, or ErrNotFound.
func (s *Store) NodeByToken(ctx context.Context, hash string) (model.Node, error) {
	return one(s.nodes(ctx, `WHERE token_hash = ?`, hash))
}

// AddNode registers a node, or returns ErrExists. With replace an existing node
// gets the new token and counts as never seen: what it reported was said by
// another machine. It keeps being drained or not.
//
// Only tests call it: a node joins with a code, see AddCode and UseCode.
func (s *Store) AddNode(ctx context.Context, id, tokenHash string, replace bool) error {
	return s.write(ctx, func(t *txn) error { return t.addNode(id, tokenHash, replace) })
}

func (t *txn) addNode(id, tokenHash string, replace bool) error {
	err := t.hasNode(id)
	if errors.Is(err, ErrNotFound) {
		if err := t.exec(`INSERT INTO nodes (id, token_hash) VALUES (?, ?)`, id, tokenHash); err != nil {
			return err
		}
		return t.audit("node.joined", "node:"+id, "ok", "")
	}
	if err != nil {
		return err
	}
	if !replace {
		return ErrExists
	}
	if err := t.exec(`UPDATE nodes SET token_hash = ?, info = '{}', projects = '[]', last_seen = 0 WHERE id = ?`, tokenHash, id); err != nil {
		return err
	}
	return t.audit("node.replaced", "node:"+id, "ok", "")
}

// AddCode stores the hash of a code that registers a node once, as AddNode does.
// It takes the place of an earlier code of that node that nobody has used.
func (s *Store) AddCode(ctx context.Context, hash, node string, replace bool, validity time.Duration) error {
	return s.write(ctx, func(t *txn) error {
		if err := t.hasNode(node); err == nil && !replace {
			return ErrExists
		} else if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err := t.exec(`DELETE FROM join_codes WHERE expires <= ? OR node_id = ? AND token_hash = ''`, stamp(t.now), node); err != nil {
			return err
		}
		if err := t.exec(`INSERT INTO join_codes (hash, node_id, replaces, expires) VALUES (?, ?, ?, ?)`,
			hash, node, replace, stamp(t.now.Add(validity))); err != nil {
			return err
		}
		detail := ""
		if replace {
			detail = "replace"
		}
		return t.audit("node.invited", "node:"+node, "ok", detail)
	})
}

// UseCode registers the node of a code with the hash of its token. A code that
// is wrong, expired or used is ErrNotFound. The same token may come again while
// the code is valid, in case the answer was lost: then nothing has changed.
func (s *Store) UseCode(ctx context.Context, hash, tokenHash string) (node string, changed bool, err error) {
	// Anybody can send codes: only a right one is worth a write.
	c, err := findCode(ctx, s.db, hash, tokenHash, s.now())
	if err != nil || c.done {
		return c.node, false, err
	}
	err = s.write(ctx, func(t *txn) error {
		c, err := findCode(ctx, t, hash, tokenHash, t.now) // another join may have been faster
		if err != nil || c.done {
			return err
		}
		t.who = "node:" + c.node
		if err := t.addNode(c.node, tokenHash, c.replaces); err != nil {
			return err
		}
		changed = true
		return t.exec(`UPDATE join_codes SET token_hash = ? WHERE hash = ?`, tokenHash, hash)
	})
	return c.node, changed, err
}

type joinCode struct {
	node     string
	replaces bool
	done     bool // used for this token, which is still the node's
}

// findCode returns a code that a token can use or has used, or ErrNotFound.
func findCode(ctx context.Context, q querier, hash, tokenHash string, now time.Time) (joinCode, error) {
	return one(collect(ctx, q, func(r *sql.Rows) (c joinCode, err error) {
		err = r.Scan(&c.node, &c.replaces, &c.done)
		return c, err
	}, `SELECT node_id, replaces, token_hash != '' FROM join_codes c WHERE hash = ?1 AND expires > ?2 AND (token_hash = ''
		OR token_hash = ?3 AND EXISTS (SELECT 1 FROM nodes n WHERE n.id = c.node_id AND n.token_hash = ?3))`,
		hash, stamp(now), tokenHash))
}

func (t *txn) hasNode(id string) error {
	_, err := one(collect(t.ctx, t, scanString, `SELECT id FROM nodes WHERE id = ?`, id))
	return err
}

// SetDrained stops or resumes giving new jobs to a node. It lasts until changed.
func (s *Store) SetDrained(ctx context.Context, id string, drained bool) error {
	if !drained {
		_, err := s.Resume(ctx, id)
		return err
	}
	return s.write(ctx, func(t *txn) error {
		err := t.execOne(`UPDATE nodes SET drained = 1 WHERE id = ? AND drained = 0`, id)
		if errors.Is(err, ErrNotFound) {
			return t.hasNode(id) // if it is there, it was so already
		}
		if err != nil {
			return err
		}
		return t.audit("node.drained", "node:"+id, "ok", "")
	})
}

// Resumed is what Resume found: whether the node was drained, and whose jobs it
// takes, if it has said that yet.
type Resumed struct {
	Drained, Seen bool
	Only          []string
}

// Resume gives new jobs to a drained node again. It says whose jobs these are, as
// the row does: the list may have grown while the node was drained.
func (s *Store) Resume(ctx context.Context, id string) (r Resumed, err error) {
	err = s.write(ctx, func(t *txn) error {
		stored, err := one(collect(ctx, t, scanString, `SELECT iif(last_seen = 0, '', info) FROM nodes WHERE id = ?`, id))
		if err != nil {
			return err
		}
		detail := ""
		if stored != "" {
			var info model.NodeInfo
			if err := json.Unmarshal([]byte(stored), &info); err != nil {
				return fmt.Errorf("node %s: %w", id, err)
			}
			r.Seen, r.Only = true, info.Limits.Only
			detail = "for " + whose(r.Only)
		}
		err = t.execOne(`UPDATE nodes SET drained = 0 WHERE id = ? AND drained = 1`, id)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		r.Drained = true
		return t.audit("node.resumed", "node:"+id, "ok", detail)
	})
	return r, err
}
