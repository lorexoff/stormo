package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// After the clock jumps ahead by more than bigJump nothing is deleted for
// settleAfterJump: a clock set wrong can be set right meanwhile. A shorter jump,
// which is nearly always a machine that was off, deletes a few days early at worst;
// if it counted, a laptop that is off every other day would never delete anything.
const (
	bigJump         = 7 * 24 * time.Hour
	settleAfterJump = 24 * time.Hour
)

// Forget deletes the jobs that finished longer than history ago, with their
// attempts, and the rows of the audit log older than audit. It returns the leases
// of the attempts, whose files nobody can ask for any more. settled is false after
// a jump of the clock: then it deletes nothing, and neither should the caller.
func (s *Store) Forget(ctx context.Context, history, audit time.Duration) (leases []string, settled bool, err error) {
	err = s.write(ctx, func(t *txn) error {
		var jumped int64
		err := t.QueryRowContext(t.ctx, `SELECT value FROM meta WHERE key = 'jumped'`).Scan(&jumped)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Either way: a clock set back since then has deleted nothing wrongly.
		if err == nil && t.now.Sub(unstamp(jumped)).Abs() < settleAfterJump {
			return nil
		}
		settled = true
		const old = `SELECT id FROM jobs WHERE state NOT IN ('queued', 'running') AND finished != 0 AND finished < ?1`
		before := stamp(t.now.Add(-history))
		leases, err = collect(ctx, t, scanString, `SELECT lease FROM attempts WHERE job_id IN (`+old+`)`, before)
		if err != nil {
			return err
		}
		for _, statement := range []string{
			`DELETE FROM failures WHERE job_id IN (` + old + `)`,
			`DELETE FROM attempts WHERE job_id IN (` + old + `)`,
			`DELETE FROM jobs WHERE id IN (` + old + `)`,
		} {
			if err := t.exec(statement, before); err != nil {
				return err
			}
		}
		return t.exec(`DELETE FROM audit WHERE at < ?`, stamp(t.now.Add(-audit)))
	})
	if err != nil {
		return nil, false, err
	}
	return leases, settled, nil
}
