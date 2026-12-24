// Package store is the coordinator's durable state: jobs, their attempts and
// the nodes, in SQLite.
//
// Every change runs in one immediate transaction (see write), and every change
// of a job's or attempt's state is in lifecycle.go.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // database/sql driver

	"github.com/lorexoff/stormo/internal/model"
)

// Errors callers tell apart.
var (
	ErrNotFound  = errors.New("not found")
	ErrExists    = errors.New("already exists")
	ErrNotQueued = errors.New("job is not waiting for a node")
	ErrLeaseLost = errors.New("lease is no longer valid")
	ErrTooMany   = errors.New("too many unfinished jobs")
)

// Clock tells the time; tests control it.
type Clock func() time.Time

// Store is safe for concurrent use.
type Store struct {
	db  *sql.DB
	now Clock

	mu       sync.Mutex // guards counters
	counters Counters
}

// Open creates or reopens the database at path and brings it up to date.
func Open(path string, now Clock) (*Store, error) { return open(path, now, migrations, synced) }

// OpenUnsynced is Open without waiting for the disk: a power cut can lose or
// damage the database. For tests only.
func OpenUnsynced(path string, now Clock) (*Store, error) {
	return open(path, now, migrations, "&_pragma=synchronous(OFF)")
}

// synced makes a committed write survive a power cut. On macOS a plain fsync
// leaves it in the drive's cache; fullfsync flushes that too, for about 5 ms per
// write. Elsewhere SQLite ignores it.
const synced = "&_pragma=synchronous(FULL)&_pragma=fullfsync(ON)"

func open(path string, now Clock, migrations []string, durability string) (*Store, error) {
	// SQLite gives its side files the mode of the database, so create it first.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: the path is configuration
	if err != nil {
		return nil, err
	}
	if err := errors.Join(f.Chmod(0o600), f.Close()); err != nil {
		return nil, err
	}
	db, err := connect(path, durability)
	if err != nil {
		return nil, err
	}
	if err := migrate(db, path, migrations); err != nil {
		return nil, errors.Join(fmt.Errorf("open %s: %w", path, err), db.Close())
	}
	return newStore(db, now), nil
}

func connect(path, durability string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+url.PathEscape(path)+"?_txlock=immediate"+
		"&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)"+durability)
	if err != nil {
		return nil, err
	}
	// limit: one connection serialises reads too; give reads a second pool
	// if status queries ever delay heartbeats.
	db.SetMaxOpenConns(1)
	return db, nil
}

// OpenExisting opens the database of a coordinator that may be running: SQLite
// takes care of the writes of both. It creates nothing and migrates nothing.
func OpenExisting(path string, now Clock) (*Store, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := connect(path, synced)
	if err != nil {
		return nil, err
	}
	var version int
	err = db.QueryRow(`PRAGMA user_version`).Scan(&version)
	switch {
	case err != nil:
	case version > len(migrations):
		err = errNewer
	case version < len(migrations):
		err = errors.New("database is of an earlier stormo: start \"stormo server\" once, which updates it")
	default:
		return newStore(db, now), nil
	}
	return nil, errors.Join(fmt.Errorf("open %s: %w", path, err), db.Close())
}

func newStore(db *sql.DB, now Clock) *Store {
	return &Store{db: db, now: now, counters: Counters{Failed: map[model.Cause]uint64{}, Finished: map[model.JobState]uint64{}}}
}

// Close releases the database. Every other call must be over: it does not wait
// for them.
func (s *Store) Close() error { return s.db.Close() }

// uncut is ctx for the database, where every statement is short: a request that
// was given up ends between two of them. If ctx cut one, database/sql would roll
// back, and open a new connection in place of the interrupted one, in goroutines
// of its own, which can go on writing in the folder after Close.
func uncut(ctx context.Context) context.Context { return context.WithoutCancel(ctx) }

// txn is one write transaction and the time it runs at.
type txn struct {
	*sql.Tx
	ctx    context.Context
	now    time.Time
	who    string // for the audit log
	jumped bool   // the clock jumped since the previous write
	counts []func(*Counters)
}

// write runs fn in an immediate transaction, after correcting for clock jumps. An
// access that was revoked writes nothing any more: that is ErrRevoked.
// The clock is read once the transaction holds the lock, so times never go
// back between one write and the next unless the clock itself does.
func (s *Store) write(ctx context.Context, fn func(*txn) error) error {
	whole := uncut(ctx)
	tx, err := s.db.BeginTx(whole, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := ctx.Err(); err != nil {
		return err // given up while it waited for the connection
	}
	t := &txn{Tx: tx, ctx: whole, now: s.now(), who: "coordinator"}
	if who, ok := ctx.Value(actor{}).(string); ok {
		t.who = who
	}
	// It was valid when the request came, and can have waited for this transaction.
	if name, ok := strings.CutPrefix(t.who, "access:"); ok {
		revoked, err := collect(ctx, t, scanString, `SELECT name FROM accesses WHERE name = ? AND revoked != 0`, name)
		if err != nil {
			return err
		}
		if len(revoked) > 0 {
			return ErrRevoked
		}
	}
	if err := t.correctClock(); err != nil {
		return err
	}
	if err := fn(t); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, count := range t.counts {
		count(&s.counters)
	}
	return nil
}

// correctClock compares now with the previous write. A running coordinator
// writes at every sweep, so a gap longer than two heartbeats means the machine
// was suspended, the coordinator was down or the clock was set. Nodes could not
// renew meanwhile, so pending times move with the clock and every lease gets
// one period from now at most: however many jumps, they never add up.
func (t *txn) correctClock() error {
	now := stamp(t.now)
	var last int64
	err := t.QueryRowContext(t.ctx, `SELECT value FROM meta WHERE key = 'last_write'`).Scan(&last)
	if errors.Is(err, sql.ErrNoRows) {
		last = now
	} else if err != nil {
		return err
	}
	if gap := now - last; max(gap, -gap) > int64(2*model.HeartbeatEvery) {
		t.jumped = true
		if gap > int64(bigJump) {
			if err := t.exec(`INSERT INTO meta (key, value) VALUES ('jumped', ?1)
				ON CONFLICT (key) DO UPDATE SET value = ?1`, now); err != nil {
				return err
			}
		}
		if err := t.exec(`UPDATE attempts SET expires = min(expires + ?1, ?2) + ?3,
			deadline = iif(deadline = 0, 0, deadline + ?1), suspect_at = iif(suspect_at = 0, 0, suspect_at + ?1)
			WHERE state IN ('assigned', 'started', 'suspect')`, gap, now, int64(model.LeasePeriod)); err != nil {
			return err
		}
		if err := t.exec(`UPDATE jobs SET wait_since = wait_since + ? WHERE state = 'queued'`, gap); err != nil {
			return err
		}
		if err := t.exec(`UPDATE failures SET at = at + ?
			WHERE job_id IN (SELECT id FROM jobs WHERE state IN ('queued', 'running'))`, gap); err != nil {
			return err
		}
		if gap < 0 { // or a dead node would look just seen
			if err := t.exec(`UPDATE nodes SET last_seen = last_seen + ? WHERE last_seen != 0`, gap); err != nil {
				return err
			}
		}
	}
	return t.exec(`INSERT INTO meta (key, value) VALUES ('last_write', ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, now)
}

func (t *txn) exec(query string, args ...any) error {
	_, err := t.ExecContext(t.ctx, query, args...)
	return err
}

// execOne is exec for a statement that must change a row; if there is none it
// returns ErrNotFound.
func (t *txn) execOne(query string, args ...any) error {
	res, err := t.ExecContext(t.ctx, query, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return ErrNotFound
}

func stamp(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func unstamp(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

// querier is the database or a transaction on it.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// collect reads every row before returning, so the only connection is free.
func collect[T any](ctx context.Context, q querier, scan func(*sql.Rows) (T, error), query string, args ...any) ([]T, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(uncut(ctx), query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	if err := ctx.Err(); err != nil {
		return nil, err // given up while it waited for the connection
	}
	var all []T
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		all = append(all, v)
	}
	return all, rows.Err()
}

func one[T any](all []T, err error) (T, error) {
	var zero T
	if err != nil {
		return zero, err
	}
	if len(all) == 0 {
		return zero, ErrNotFound
	}
	return all[0], nil
}

func scanString(r *sql.Rows) (s string, err error) {
	err = r.Scan(&s)
	return s, err
}

// The node of a job is that of the attempt holding it, else of the pending
// assignment, else of the last attempt that ran.
const selectJobs = `SELECT id, project, name, snapshot_id, key, submitter, source, state, spec, setup, fresh, forced_node,
	wait, wait_reason, wait_since, outcome, created, finished,
	coalesce((SELECT node_id FROM attempts WHERE job_id = jobs.id
		ORDER BY state = 'started' DESC, state = 'assigned' DESC, number DESC, id DESC LIMIT 1), ''),
	(SELECT json_group_object(node_id, at) FROM failures WHERE job_id = jobs.id), commit_id, dirty, only
	FROM jobs `

func scanJob(r *sql.Rows) (model.Job, error) {
	var j model.Job
	var spec, outcome, failed, only string
	var waitSince, created, finished int64
	if err := r.Scan(&j.ID, &j.Project, &j.Name, &j.SnapshotID, &j.Key, &j.Submitter, &j.Source, &j.State, &spec, &j.Setup,
		&j.Fresh, &j.ForcedNode, &j.Wait, &j.WaitReason, &waitSince, &outcome, &created, &finished, &j.NodeID, &failed,
		&j.Commit, &j.Dirty, &only); err != nil {
		return j, err
	}
	j.WaitSince, j.Created, j.Finished = unstamp(waitSince), unstamp(created), unstamp(finished)
	var at map[string]int64
	if err := errors.Join(json.Unmarshal([]byte(spec), &j.Spec), json.Unmarshal([]byte(outcome), &j.Outcome),
		json.Unmarshal([]byte(failed), &at)); err != nil {
		return j, fmt.Errorf("job %s: %w", j.ID, err)
	}
	if only != "" {
		if err := json.Unmarshal([]byte(only), &j.Only); err != nil {
			return j, fmt.Errorf("job %s: %w", j.ID, err)
		}
		// Whatever the node says: one of an earlier version does not know.
		j.Outcome.Partial = j.State.Final()
	}
	j.Failed = make(map[string]time.Time, len(at))
	for node, n := range at {
		j.Failed[node] = unstamp(n)
	}
	return j, nil
}

// checkJobID returns ErrNotFound for an id no job can have. SQLite alone would
// take "01" or "1.0" for job 1.
func checkJobID(id string) error {
	if n, err := strconv.ParseInt(id, 10, 64); err != nil || n < 1 || strconv.FormatInt(n, 10) != id {
		return ErrNotFound
	}
	return nil
}

func getJob(ctx context.Context, q querier, id string) (model.Job, error) {
	if err := checkJobID(id); err != nil {
		return model.Job{}, err
	}
	return one(collect(ctx, q, scanJob, selectJobs+`WHERE id = ?`, id))
}

const selectAttempts = `SELECT lease, job_id, node_id, number, state, cause, assigned, started, expires, deadline, ended FROM attempts `

func scanAttempt(r *sql.Rows) (model.Attempt, error) {
	var a model.Attempt
	var assigned, started, expires, deadline, ended int64
	err := r.Scan(&a.Lease, &a.JobID, &a.NodeID, &a.Number, &a.State, &a.Cause, &assigned, &started, &expires, &deadline, &ended)
	a.Assigned, a.Started, a.Expires = unstamp(assigned), unstamp(started), unstamp(expires)
	a.Deadline, a.Ended = unstamp(deadline), unstamp(ended)
	return a, err
}

func getAttempt(ctx context.Context, q querier, lease string) (model.Attempt, error) {
	return one(collect(ctx, q, scanAttempt, selectAttempts+`WHERE lease = ?`, lease))
}

// Job returns one job, or ErrNotFound.
func (s *Store) Job(ctx context.Context, id string) (model.Job, error) { return getJob(ctx, s.db, id) }

// Queued lists the jobs waiting for a node, oldest first. A job with an
// unconfirmed assignment is not among them.
func (s *Store) Queued(ctx context.Context) ([]model.Job, error) {
	return collect(ctx, s.db, scanJob, selectJobs+`WHERE state = 'queued'
		AND NOT EXISTS (SELECT 1 FROM attempts WHERE job_id = jobs.id AND state = 'assigned') ORDER BY id`)
}

// Unfinished lists the last n queued and running jobs, the newest first.
func (s *Store) Unfinished(ctx context.Context, n int) ([]model.Job, error) {
	return collect(ctx, s.db, scanJob, selectJobs+`WHERE state IN ('queued', 'running') ORDER BY id DESC LIMIT ?`, n)
}

// Counts returns how many jobs are queued, those with an unconfirmed assignment
// included, and how many are running.
func (s *Store) Counts(ctx context.Context) (queued, running int, err error) {
	err = s.db.QueryRowContext(uncut(ctx), `SELECT count(*) FILTER (WHERE state = 'queued'), count(*) FILTER (WHERE state = 'running')
		FROM jobs WHERE state IN ('queued', 'running')`).Scan(&queued, &running)
	return queued, running, err
}

// LastRun returns the last finished job of a folder that has a result of its
// tests, or ErrNotFound.
func (s *Store) LastRun(ctx context.Context, submitter, project, name, source string) (model.Job, error) {
	return one(collect(ctx, s.db, scanJob, selectJobs+`WHERE project = ? AND name = ? AND submitter = ? AND source = ?
		AND state IN ('succeeded', 'failed') AND json_extract(outcome, '$.tests') IS NOT NULL
		ORDER BY finished DESC, id DESC LIMIT 1`, project, name, submitter, source))
}

// Bases returns the runs of all the tests of the job that ended before j, on its
// commit without changes, the last first.
// limit: only 20, so that a commit with hundreds of runs stays quick.
func (s *Store) Bases(ctx context.Context, j model.Job) ([]model.Job, error) {
	return collect(ctx, s.db, scanJob, selectJobs+`WHERE project = ? AND name = ? AND commit_id = ? AND commit_id != ''
		AND dirty = 0 AND only = '' AND state IN ('succeeded', 'failed') AND finished <= ? AND id != ?
		ORDER BY finished DESC, id DESC LIMIT 20`, j.Project, j.Name, j.Commit, stamp(j.Finished), j.ID)
}

// Attempts lists the attempts of a job, oldest first, or returns ErrNotFound.
func (s *Store) Attempts(ctx context.Context, jobID string) ([]model.Attempt, error) {
	if _, err := getJob(ctx, s.db, jobID); err != nil {
		return nil, err
	}
	return collect(ctx, s.db, scanAttempt, selectAttempts+`WHERE job_id = ? ORDER BY id`, jobID)
}

// Attempt returns the attempt holding a lease, or ErrNotFound.
func (s *Store) Attempt(ctx context.Context, lease string) (model.Attempt, error) {
	return getAttempt(ctx, s.db, lease)
}

// LiveSnapshots returns the snapshots of unfinished jobs and of those that
// finished at or after since.
func (s *Store) LiveSnapshots(ctx context.Context, since time.Time) (map[string]bool, error) {
	ids, err := collect(ctx, s.db, scanString,
		`SELECT DISTINCT snapshot_id FROM jobs WHERE state IN ('queued', 'running') OR finished >= ?`, stamp(since))
	live := make(map[string]bool, len(ids))
	for _, id := range ids {
		live[id] = true
	}
	return live, err
}
