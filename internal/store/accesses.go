package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

// Errors of accesses.
var (
	ErrLastAdmin = errors.New("no other admin access is valid")
	ErrNotOwner  = errors.New("the job belongs to another access")
	ErrRevoked   = errors.New("the access was revoked")
)

func (s *Store) accesses(ctx context.Context, where string, args ...any) ([]model.Access, error) {
	return findAccesses(ctx, s.db, s.now(), where, args...)
}

func findAccesses(ctx context.Context, q querier, now time.Time, where string, args ...any) ([]model.Access, error) {
	return collect(ctx, q, func(r *sql.Rows) (model.Access, error) {
		var a model.Access
		var created, expires, used, revoked int64
		err := r.Scan(&a.Name, &a.Role, &created, &expires, &used, &revoked)
		a.Created, a.Expires, a.LastUsed = unstamp(created), unstamp(expires), unstamp(used)
		switch {
		case revoked != 0:
			a.State = model.AccessRevoked
		case expires != 0 && stamp(now) >= expires:
			a.State = model.AccessExpired
		default:
			a.State = model.AccessValid
		}
		return a, err
	}, `SELECT name, role, created, expires, last_used, revoked FROM accesses `+where, args...)
}

// Accesses lists all of them by name, the revoked ones last.
func (s *Store) Accesses(ctx context.Context) ([]model.Access, error) {
	return s.accesses(ctx, `ORDER BY revoked != 0, name`)
}

// AccessByToken finds the access a token hash belongs to, or ErrNotFound. Look at
// its State: it can be over.
func (s *Store) AccessByToken(ctx context.Context, hash string) (model.Access, error) {
	return one(s.accesses(ctx, `WHERE token_hash = ?`, hash))
}

// AddAccess registers an access by the hash of its token, for ever without a
// validity. A name in use is ErrExists, also if its access is revoked: jobs and
// the audit log go by the name.
func (s *Store) AddAccess(ctx context.Context, name, tokenHash string, role model.Role, validity time.Duration) error {
	return s.write(ctx, func(t *txn) error { return t.addAccess(name, tokenHash, role, validity) })
}

func (t *txn) addAccess(name, tokenHash string, role model.Role, validity time.Duration) error {
	if old, err := findAccesses(t.ctx, t, t.now, `WHERE name = ?`, name); err != nil || len(old) > 0 {
		return errors.Join(err, ErrExists)
	}
	var expires time.Time
	if validity > 0 {
		expires = t.now.Add(validity)
	}
	if err := t.exec(`INSERT INTO accesses (name, token_hash, role, created, expires) VALUES (?, ?, ?, ?, ?)`,
		name, tokenHash, role, stamp(t.now), stamp(expires)); err != nil {
		return err
	}
	return t.audit("access.created", "access:"+name, "ok", "role "+string(role))
}

// SetLocal gives a token to the admin access of the data directory, which it
// creates the first time. If that access was revoked nothing brings it back, and
// the answer is false.
func (s *Store) SetLocal(ctx context.Context, tokenHash string) (valid bool, err error) {
	// Nearly always there is nothing to write.
	if a, err := s.AccessByToken(ctx, tokenHash); err == nil && a.Name == model.LocalAccess {
		return a.State != model.AccessRevoked, nil
	}
	err = s.write(ctx, func(t *txn) error {
		a, err := one(findAccesses(ctx, t, t.now, `WHERE name = ?`, model.LocalAccess))
		if errors.Is(err, ErrNotFound) {
			valid = true
			return t.addAccess(model.LocalAccess, tokenHash, model.RoleAdmin, 0)
		}
		if err != nil || a.State == model.AccessRevoked {
			return err
		}
		valid = true
		if err := t.execOne(`UPDATE accesses SET token_hash = ? WHERE name = ?`, tokenHash, a.Name); err != nil {
			return err
		}
		return t.audit("access.replaced", "access:"+a.Name, "ok", "")
	})
	return valid && err == nil, err
}

// Revoked is what went with an access.
type Revoked struct {
	Invitations int // of nodes, that nobody had used
	// LastAdmin is the admin that lasts longest, if an admin went and all that are
	// left expire.
	LastAdmin model.Access
	Jobs      []string // the unfinished ones of the access, now cancelled
	// Nodes work only for names of which no access is valid any more, the revoked
	// one among them. Others are the valid accesses of the same person.
	Nodes, Others []string
}

// Unused returns the names of a node's list that cover no valid access.
func Unused(only []string, accesses []model.Access) (unused []string) {
	for _, name := range only {
		if !slices.ContainsFunc(accesses, func(a model.Access) bool {
			return a.State == model.AccessValid && model.Covers(name, a.Name)
		}) {
			unused = append(unused, name)
		}
	}
	return unused
}

// RevokeAccess ends an access for good, and cancels its unfinished jobs. The last
// valid admin is ErrLastAdmin. With an admin go the invitations of nodes: who
// made each is not known, and a new one costs nothing.
func (s *Store) RevokeAccess(ctx context.Context, name string) (r Revoked, err error) {
	err = s.write(ctx, func(t *txn) error {
		all, err := findAccesses(ctx, t, t.now, `WHERE revoked = 0`)
		if err != nil {
			return err
		}
		found, last, others := false, false, 0
		var left model.Access // the admin that lasts longest
		role := model.RoleViewer
		for _, a := range all {
			admin := a.Role == model.RoleAdmin && a.State == model.AccessValid
			if a.Name == name {
				found, last, role = true, admin, a.Role
			} else if admin {
				others++
				if others == 1 || !left.Expires.IsZero() && (a.Expires.IsZero() || a.Expires.After(left.Expires)) {
					left = a
				}
			}
		}
		if !found {
			return ErrNotFound
		}
		if last && others == 0 {
			return ErrLastAdmin
		}
		if err := t.execOne(`UPDATE accesses SET revoked = ? WHERE name = ?`, stamp(t.now), name); err != nil {
			return err
		}
		if err := t.audit("access.revoked", "access:"+name, "ok", ""); err != nil {
			return err
		}
		if r.Jobs, err = t.cancelJobsOf(name); err != nil {
			return err
		}
		all = slices.DeleteFunc(all, func(a model.Access) bool { return a.Name == name })
		for _, a := range all {
			if a.State == model.AccessValid && model.Person(a.Name) == model.Person(name) {
				r.Others = append(r.Others, a.Name)
			}
		}
		slices.Sort(r.Others)
		if r.Nodes, err = t.deserted(name, all); err != nil || role != model.RoleAdmin {
			return err
		}
		if !left.Expires.IsZero() {
			r.LastAdmin = left
		}
		nodes, err := collect(ctx, t, scanString,
			`DELETE FROM join_codes WHERE token_hash = '' AND expires > ? RETURNING node_id`, stamp(t.now))
		if err != nil || len(nodes) == 0 {
			return err
		}
		r.Invitations = len(nodes)
		slices.Sort(nodes)
		return t.exec(`INSERT INTO audit (at, who, action, object, outcome, detail, count)
			VALUES (?, ?, 'node.uninvited', '', 'ok', ?, ?)`, stamp(t.now), t.who, model.OneLine(strings.Join(nodes, ", "), 200), len(nodes))
	})
	if err != nil {
		return Revoked{}, err
	}
	return r, nil
}

// deserted lists the nodes whose list had a name for the revoked access, and has
// none left that covers one of the valid accesses.
func (t *txn) deserted(revoked string, valid []model.Access) (ids []string, err error) {
	nodes, err := collect(t.ctx, t, func(r *sql.Rows) (n model.Node, err error) {
		var info string
		if err := r.Scan(&n.ID, &info); err != nil {
			return n, err
		}
		return n, json.Unmarshal([]byte(info), &n.Info)
	}, `SELECT id, info FROM nodes ORDER BY id`)
	for _, n := range nodes {
		only := n.Info.Limits.Only
		if len(only) > 0 && n.Info.Limits.Refuses(revoked) == "" && len(Unused(only, valid)) == len(only) {
			ids = append(ids, n.ID)
		}
	}
	return ids, err
}

// NoteAccesses records when accesses were last used and how many requests were
// refused, by whom.
func (s *Store) NoteAccesses(ctx context.Context, used map[string]time.Time, refused int, who string) error {
	return s.write(ctx, func(t *txn) error {
		for name, at := range used {
			if err := t.exec(`UPDATE accesses SET last_used = ? WHERE name = ?`, stamp(at), name); err != nil {
				return err
			}
		}
		if refused == 0 {
			return nil
		}
		return t.exec(`INSERT INTO audit (at, who, action, object, outcome, detail, count)
			VALUES (?, ?, 'access.refused', '', 'refused', '', ?)`, stamp(t.now), who, refused)
	})
}

type actor struct{}

// As returns a context whose changes the audit log ascribes to who. Without it
// they are the coordinator's own.
func As(ctx context.Context, who string) context.Context {
	return context.WithValue(ctx, actor{}, who)
}

// audit tells about a change, in its transaction.
func (t *txn) audit(action, object, outcome, detail string) error {
	return t.exec(`INSERT INTO audit (at, who, action, object, outcome, detail) VALUES (?, ?, ?, ?, ?, ?)`,
		stamp(t.now), t.who, action, object, outcome, model.OneLine(detail, 200))
}

func (t *txn) auditJob(action, id, outcome string) error {
	return t.execOne(`INSERT INTO audit (at, who, action, object, outcome, detail)
		SELECT ?, ?, ?, 'job:' || id, ?, project || '/' || name FROM jobs WHERE id = ?`,
		stamp(t.now), t.who, action, outcome, id)
}

// Audit returns what happened since a time and until another, both included and
// the second one zero for no end, oldest first: the last limit rows, and whether
// there are more.
func (s *Store) Audit(ctx context.Context, since, until time.Time, limit int) (events []model.Event, more bool, err error) {
	events, err = collect(ctx, s.db, func(r *sql.Rows) (model.Event, error) {
		var e model.Event
		var at int64
		err := r.Scan(&at, &e.Who, &e.Action, &e.Object, &e.Outcome, &e.Detail, &e.Count)
		e.Time = unstamp(at)
		return e, err
	}, `SELECT at, who, action, object, outcome, detail, count FROM
		(SELECT * FROM audit WHERE at >= ?1 AND (?2 = 0 OR at <= ?2) ORDER BY id DESC LIMIT ?3) ORDER BY id`,
		stamp(since), stamp(until), limit+1)
	if len(events) > limit {
		return events[1:], true, err
	}
	return events, false, err
}
