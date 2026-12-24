package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/sched"
)

// speedAttempts is how far back the speed of a computer looks.
const speedAttempts = 40

// speedWindow is how many attempts of all computers are looked at, the latest:
// status must not cost more as the history grows, and the database has one
// connection, so a long query holds up the nodes.
const speedWindow = 5000

type span struct{ id, started, ended int64 }

// CleanRuns returns, of the last speedAttempts attempts of each registered
// node, the runs whose time says how fast the computer is: a success of the
// whole job, not fresh, mostly alone there, and with the coordinator awake.
func (s *Store) CleanRuns(ctx context.Context) ([]sched.Run, error) {
	nodes, err := s.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	var runs []sched.Run
	for _, n := range nodes {
		r, err := s.cleanRuns(ctx, n.ID)
		if err != nil {
			return nil, fmt.Errorf("runs of node %s: %w", n.ID, err)
		}
		runs = append(runs, r...)
	}
	return runs, nil
}

func (s *Store) cleanRuns(ctx context.Context, node string) ([]sched.Run, error) {
	type attempt struct {
		span
		job, spec string
		deadline  int64
		clean     bool
	}
	last, err := collect(ctx, s.db, func(r *sql.Rows) (a attempt, err error) {
		var project, name string
		err = r.Scan(&a.id, &a.started, &a.ended, &a.deadline, &a.clean, &project, &name, &a.spec)
		a.job = project + "/" + name
		return a, err
	}, `SELECT a.id, a.started, a.ended, a.deadline,
		a.state = 'done' AND json_extract(a.outcome, '$.success') IS 1 AND j.only = '' AND j.fresh = 0,
		j.project, j.name, j.spec
		FROM attempts a JOIN jobs j ON j.id = a.job_id WHERE a.node_id = ? AND a.number > 0
		AND a.id > (SELECT max(id) FROM attempts) - ? ORDER BY a.id DESC LIMIT ?`,
		node, speedWindow, speedAttempts)
	if err != nil {
		return nil, err
	}
	var since int64
	for _, a := range last {
		if a.clean && (since == 0 || a.started < since) {
			since = a.started
		}
	}
	if since == 0 {
		return nil, nil
	}
	// Whatever ran there meanwhile, the older ones too. One not over has no end.
	others, err := collect(ctx, s.db, func(r *sql.Rows) (o span, err error) {
		err = r.Scan(&o.id, &o.started, &o.ended)
		return o, err
	}, `SELECT id, started, ended FROM attempts WHERE state IN ('started', 'suspect', 'superseded', 'done')
		AND node_id = ? AND started > 0 AND (ended = 0 OR ended > ?)
		AND id > (SELECT max(id) FROM attempts) - ?`, node, since, speedWindow)
	if err != nil {
		return nil, err
	}
	now := stamp(s.now())
	var runs []sched.Run
	for _, a := range last {
		if !a.clean || a.ended <= a.started {
			continue
		}
		var spec config.Job
		if err := json.Unmarshal([]byte(a.spec), &spec); err != nil {
			return nil, err
		}
		timeout := spec.Timeout
		if timeout <= 0 {
			timeout = model.DefaultTimeout
		}
		// The deadline moves with the clock when the coordinator slept, see
		// correctClock: then the time from start to end is not that of the run.
		if a.deadline-a.started != int64(timeout+model.DeliveryGrace) {
			continue
		}
		took, company := a.ended-a.started, int64(0)
		for _, o := range others {
			if o.id == a.id {
				continue
			}
			end := o.ended
			if end == 0 {
				end = now
			}
			company += max(0, min(a.ended, end)-max(a.started, o.started))
		}
		if company <= took/4 {
			runs = append(runs, sched.Run{Node: node, Job: a.job, Took: time.Duration(took)})
		}
	}
	return runs, nil
}
