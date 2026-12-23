package store

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

// Histogram counts durations, in seconds, up to each of Buckets.
type Histogram struct {
	Counts []uint64 // cumulative, one for each of Buckets
	Sum    float64
	Count  uint64
}

// Buckets are the bounds of every Histogram, in seconds.
var Buckets = []float64{1, 5, 15, 60, 300, 900, 1800, 3600, 7200}

func (h *Histogram) observe(d time.Duration) {
	if h.Counts == nil {
		h.Counts = make([]uint64, len(Buckets))
	}
	s := max(d.Seconds(), 0) // a clock set back
	for i, le := range Buckets {
		if s <= le {
			h.Counts[i]++
		}
	}
	h.Sum += s
	h.Count++
}

// Causes are those a failed attempt is counted under: the cause comes from the
// node, so any other one is "other".
var Causes = []model.Cause{model.CauseCommand, model.CauseArtifacts, model.CauseSetup, model.CauseTimeout, model.CauseConfig,
	model.CauseNodeLost, model.CauseMemory, model.CauseDisk, model.CauseSync, model.CauseServices, model.CauseTool,
	model.CauseAgentStopped, model.CauseCoordinator, model.CauseDeadline, causeOther}

const causeOther model.Cause = "other"

// Counters is what has happened since the store was opened.
//
// limit: in memory, so they start again with the coordinator, as Prometheus
// expects of counters; keeping them would be a table and a write more.
type Counters struct {
	Started  uint64                    // attempts
	Failed   map[model.Cause]uint64    // attempts, by cause
	Finished map[model.JobState]uint64 // jobs
	Wait     Histogram                 // from the submission of a job to its first start
	Duration Histogram                 // from the first start of a job to its end
}

// count notes what a transaction did; it counts once that is committed.
func (t *txn) count(f func(*Counters)) { t.counts = append(t.counts, f) }

func (t *txn) countFailed(cause model.Cause, n int) {
	if !slices.Contains(Causes, cause) {
		cause = causeOther
	}
	t.count(func(c *Counters) { c.Failed[cause] += uint64(n) }) //nolint:gosec // G115: a number of rows
}

// Counters returns a copy of the counters.
func (s *Store) Counters() Counters {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.counters
	c.Failed, c.Finished = maps.Clone(c.Failed), maps.Clone(c.Finished)
	c.Wait.Counts, c.Duration.Counts = slices.Clone(c.Wait.Counts), slices.Clone(c.Duration.Counts)
	return c
}

// Queue counts the queued jobs by what they wait for, and the running ones. It
// reads only the unfinished jobs, through their index.
func (s *Store) Queue(ctx context.Context) (queued map[model.WaitClass]int, running int, err error) {
	queued = map[model.WaitClass]int{}
	_, err = collect(ctx, s.db, func(r *sql.Rows) (struct{}, error) {
		var state model.JobState
		var wait model.WaitClass
		var n int
		err := r.Scan(&state, &wait, &n)
		if state == model.JobRunning {
			running += n
		} else {
			queued[wait] += n
		}
		return struct{}{}, err
	}, `SELECT state, wait, count(*) FROM jobs WHERE state IN ('queued', 'running') GROUP BY state, wait`)
	return queued, running, err
}

// pingLimit is less than those who ask are willing to wait.
const pingLimit = 2 * time.Second

// Ping reports whether the database answers in time. The limit is on the wait for
// the connection, which others can hold, and never cuts a statement.
func (s *Store) Ping(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, pingLimit)
	defer cancel()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	var n int
	return conn.QueryRowContext(uncut(ctx), `SELECT count(*) FROM meta`).Scan(&n)
}
