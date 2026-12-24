package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
)

const (
	// How long a repeated submission finds the job it already created.
	idempotencyPeriod = 24 * time.Hour
	// Assignments in a row that may expire unconfirmed before the job ends.
	maxUnconfirmed = 10
	// MaxUnfinished is how many jobs of an access can be queued or running.
	MaxUnfinished = 1000
)

// NewJob is what a submission asks for.
type NewJob struct {
	Project, Name, SnapshotID, Key, IdempotencyKey, Submitter, Source, Setup, ForcedNode string

	Spec  config.Job
	Fresh bool

	Commit string // of the tree, "" if unknown
	Dirty  bool   // the tree has changes since Commit
	Only   []model.Failure
}

// Enqueue adds a job. It returns an existing one instead when the submission
// repeats an idempotency key or, unless Fresh, when the same submitter has the
// same content (Key) queued or running. If the submitter has MaxUnfinished jobs
// already, a new one is ErrTooMany.
//
// The submitter is the access that ctx names, see As: a revocation has cancelled
// what there was, and write lets nothing come after it.
func (s *Store) Enqueue(ctx context.Context, j NewJob) (id string, existed bool, err error) {
	spec, err := json.Marshal(j.Spec)
	if err != nil {
		return "", false, err
	}
	var only []byte
	if len(j.Only) > 0 {
		if only, err = json.Marshal(j.Only); err != nil {
			return "", false, err
		}
	}
	err = s.write(ctx, func(t *txn) error {
		if id, err = existing(ctx, t, t.now, j); err == nil {
			existed = true
			return nil
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		var unfinished int
		if err := t.QueryRowContext(t.ctx, `SELECT count(*) FROM jobs WHERE state IN ('queued', 'running') AND submitter = ?`,
			j.Submitter).Scan(&unfinished); err != nil {
			return err
		}
		if unfinished >= MaxUnfinished {
			return ErrTooMany
		}
		res, err := t.ExecContext(t.ctx, `INSERT INTO jobs (project, name, snapshot_id, key, idempotency_key, submitter, source,
			setup, forced_node, fresh, spec, wait_since, created, commit_id, dirty, only)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			j.Project, j.Name, j.SnapshotID, j.Key, j.IdempotencyKey, j.Submitter, j.Source,
			j.Setup, j.ForcedNode, j.Fresh, string(spec), stamp(t.now), stamp(t.now), j.Commit, j.Dirty, string(only))
		if err != nil {
			return err
		}
		n, err := res.LastInsertId()
		if err != nil {
			return err
		}
		id = strconv.FormatInt(n, 10)
		return t.auditJob("job.submitted", id, "ok")
	})
	if err != nil {
		return "", false, err
	}
	return id, existed, nil
}

// Existing returns the job Enqueue would return instead of adding one, or
// ErrNotFound. Another submission may still get in before Enqueue.
func (s *Store) Existing(ctx context.Context, j NewJob) (string, error) {
	return existing(ctx, s.db, s.now(), j)
}

func existing(ctx context.Context, q querier, now time.Time, j NewJob) (string, error) {
	if j.IdempotencyKey != "" {
		id, err := one(collect(ctx, q, scanString, `SELECT id FROM jobs
			WHERE submitter = ? AND idempotency_key = ? AND idempotency_key != '' AND created > ? ORDER BY id DESC LIMIT 1`,
			j.Submitter, j.IdempotencyKey, stamp(now.Add(-idempotencyPeriod))))
		if !errors.Is(err, ErrNotFound) {
			return id, err
		}
	}
	if j.Fresh || j.Key == "" {
		return "", ErrNotFound
	}
	return one(collect(ctx, q, scanString, `SELECT id FROM jobs
		WHERE state IN ('queued', 'running') AND submitter = ? AND key = ? ORDER BY id LIMIT 1`, j.Submitter, j.Key))
}

// SetWait records why a queued job is waiting. WaitSince moves only when the
// class changes. It does nothing to a job that is no longer queued.
func (s *Store) SetWait(ctx context.Context, jobID string, c model.WaitClass, reason string) error {
	if err := checkJobID(jobID); err != nil {
		return err
	}
	return s.write(ctx, func(t *txn) error {
		return t.execOne(`UPDATE jobs SET
			wait_since = iif(state = 'queued' AND wait != ?1, ?3, wait_since),
			wait_reason = iif(state = 'queued', ?2, wait_reason),
			wait = iif(state = 'queued', ?1, wait) WHERE id = ?4`, c, reason, stamp(t.now), jobID)
	})
}

// GiveUp closes a queued job no node can take, as decided on j. It does nothing
// if the job has changed since j was read. The wait changes with every clock
// jump, so time spent asleep never counts, whichever write corrected the clock.
//
// It also does nothing while an attempt is live: a silent node may still come
// back with the result. Then it does not even write, because it is called again
// at every scheduling pass.
func (s *Store) GiveUp(ctx context.Context, j model.Job, reason string) error {
	if err := checkJobID(j.ID); err != nil {
		return err
	}
	live, err := collect(ctx, s.db, scanString,
		`SELECT lease FROM attempts WHERE job_id = ? AND state IN ('assigned', 'started', 'suspect')`, j.ID)
	if err != nil || len(live) > 0 {
		return err
	}
	return s.write(ctx, func(t *txn) error {
		is, err := getJob(ctx, t, j.ID)
		if err != nil || is.State != model.JobQueued {
			return err
		}
		if j.State != is.State || j.Wait != is.Wait || stamp(j.WaitSince) != stamp(is.WaitSince) {
			return nil
		}
		live, err := t.liveLeases(`job_id = ?`, j.ID)
		if err != nil || len(live) > 0 {
			return err
		}
		return t.closeJob(j.ID, model.JobNoNode, model.Outcome{ExitCode: model.ExitNoNode, Reason: reason})
	})
}

// Assign offers a queued job to a node, which has StartConfirm to accept it.
func (s *Store) Assign(ctx context.Context, jobID, nodeID string) (model.Attempt, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return model.Attempt{}, err
	}
	var a model.Attempt
	err := s.write(ctx, func(t *txn) error {
		j, err := getJob(ctx, t, jobID)
		if err != nil {
			return err
		}
		if j.State != model.JobQueued {
			return ErrNotQueued
		}
		pending, err := t.liveLeases(`job_id = ? AND state = 'assigned'`, j.ID)
		if err != nil {
			return err
		}
		if len(pending) > 0 {
			return ErrNotQueued
		}
		if err := t.hasNode(nodeID); err != nil {
			return err
		}
		// It may have been drained since the nodes were read.
		_, err = one(collect(ctx, t, scanString, `SELECT id FROM nodes WHERE id = ? AND drained = 0`, nodeID))
		if errors.Is(err, ErrNotFound) {
			return ErrNotQueued
		}
		if err != nil {
			return err
		}
		lease := hex.EncodeToString(b)
		if err := t.exec(`INSERT INTO attempts (lease, job_id, node_id, state, assigned, expires) VALUES (?, ?, ?, 'assigned', ?, ?)`,
			lease, j.ID, nodeID, stamp(t.now), stamp(t.now.Add(model.StartConfirm))); err != nil {
			return err
		}
		if err := t.resetWait(j.ID); err != nil {
			return err
		}
		a, err = getAttempt(ctx, t, lease)
		return err
	})
	if err != nil {
		return model.Attempt{}, err
	}
	return a, nil
}

// Confirm starts an assigned attempt and supersedes a suspect one of the same
// job. Repeating it, because the answer was lost, changes nothing.
func (s *Store) Confirm(ctx context.Context, nodeID, lease string) error {
	return s.write(ctx, func(t *txn) error {
		a, err := t.held(nodeID, lease)
		if err != nil {
			return err
		}
		switch a.State {
		case model.AttemptAssigned:
		case model.AttemptStarted, model.AttemptSuspect:
			return nil
		default:
			return ErrLeaseLost
		}
		j, err := getJob(ctx, t, a.JobID)
		if err != nil {
			return err
		}
		lost, err := t.liveLeases(`job_id = ? AND state = 'suspect'`, j.ID)
		if err != nil {
			return err
		}
		t.countFailed(model.CauseNodeLost, len(lost))
		if err := t.supersede(`job_id = ? AND state = 'suspect'`, model.CauseNodeLost, j.ID); err != nil {
			return err
		}
		timeout := j.Spec.Timeout
		if timeout <= 0 {
			timeout = model.DefaultTimeout
		}
		if err := t.execOne(`UPDATE attempts SET state = 'started', started = ?, expires = ?, deadline = ?,
			number = 1 + (SELECT count(*) FROM attempts WHERE job_id = ? AND number > 0) WHERE lease = ?`,
			stamp(t.now), stamp(t.now.Add(model.LeasePeriod)), stamp(t.now.Add(timeout+model.DeliveryGrace)), j.ID, lease); err != nil {
			return err
		}
		t.count(func(c *Counters) { c.Started++ })
		if a, err = getAttempt(ctx, t, lease); err != nil {
			return err
		}
		if a.Number == 1 {
			wait := t.now.Sub(j.Created)
			t.count(func(c *Counters) { c.Wait.observe(wait) })
		}
		return t.execOne(`UPDATE jobs SET state = 'running' WHERE id = ?`, j.ID)
	})
}

// Heartbeat records what a node reports and renews the leases it holds. A
// suspect attempt resumes, ahead of an assignment nobody confirmed yet. The
// node must stop the leases returned. With the hash of a token, "" for none, the
// node must still have that one: it may have been replaced since it was checked.
//
// A node that takes the jobs of somebody whose jobs it did not take is drained, by
// the same write: who may use a computer grows only with an administrator.
func (s *Store) Heartbeat(ctx context.Context, nodeID string, info model.NodeInfo, projects, held []string, tokenHash string) (stop []string, err error) {
	infoJSON, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	projectsJSON, err := json.Marshal(projects)
	if err != nil {
		return nil, err
	}
	err = s.write(ctx, func(t *txn) error {
		if err := t.drainIfWidened(nodeID, info.Limits.Only, tokenHash); err != nil {
			return err
		}
		if err := t.execOne(`UPDATE nodes SET info = ?1, projects = ?2, last_seen = ?3 WHERE id = ?4 AND (?5 = '' OR token_hash = ?5)`,
			string(infoJSON), string(projectsJSON), stamp(t.now), nodeID, tokenHash); err != nil {
			return err
		}
		for _, lease := range held {
			err := t.renew(nodeID, lease)
			if errors.Is(err, ErrLeaseLost) {
				stop = append(stop, lease)
			} else if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return stop, nil
}

// drainIfWidened compares the list of a node with that of its last heartbeat. The
// info of one that was never seen, or was replaced since, is empty and has none.
// A node that is drained already gets no row, or one that changes its list all the
// time would fill the audit log: Resume says what it is given back with.
func (t *txn) drainIfWidened(nodeID string, only []string, tokenHash string) error {
	stored, err := one(collect(t.ctx, t, scanString,
		`SELECT info FROM nodes WHERE id = ?1 AND (?2 = '' OR token_hash = ?2)`, nodeID, tokenHash))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var last model.NodeInfo
	if err := json.Unmarshal([]byte(stored), &last); err != nil {
		return fmt.Errorf("node %s: %w", nodeID, err)
	}
	if !model.Widens(last.Limits.Only, only) {
		return nil
	}
	err = t.execOne(`UPDATE nodes SET drained = 1 WHERE id = ? AND drained = 0`, nodeID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return t.audit("node.widened", "node:"+nodeID, "ok", whose(last.Limits.Only)+" -> "+whose(only))
}

// whose is a list of a node for the audit log.
func whose(only []string) string {
	if len(only) == 0 {
		return "everybody"
	}
	return strings.Join(only, ",")
}

func (t *txn) renew(nodeID, lease string) error {
	a, err := t.held(nodeID, lease)
	if err != nil {
		return err
	}
	switch a.State {
	case model.AttemptStarted:
	case model.AttemptSuspect:
		if err := t.supersede(`job_id = ? AND state = 'assigned'`, model.CauseNone, a.JobID); err != nil {
			return err
		}
		if err := t.execOne(`UPDATE jobs SET state = 'running' WHERE id = ?`, a.JobID); err != nil {
			return err
		}
		if err := t.resetWait(a.JobID); err != nil {
			return err
		}
	default:
		return ErrLeaseLost
	}
	return t.execOne(`UPDATE attempts SET state = 'started', suspect_at = 0, expires = ? WHERE lease = ?`,
		stamp(t.now.Add(model.LeasePeriod)), lease)
}

// unproved returns why a success does not hold, or "". The coordinator takes no
// green from a node that its own numbers do not show.
func unproved(spec config.Job, o model.Outcome) string {
	t := o.Tests
	switch {
	case o.ExitCode != 0:
		return "reported a success with exit code " + strconv.Itoa(o.ExitCode)
	case spec.Suite != nil && (t == nil || t.Executed <= 0 || t.Failed > 0 || len(t.Failures) > 0 || len(t.Problems) > 0 || t.Incomplete):
		return "reported a success that its tests do not show"
	}
	return ""
}

// Complete records the result of a started or suspect attempt. Repeating the
// same delivery is not an error and changes nothing. A success that its tests do
// not show is recorded as a fault of the node.
func (s *Store) Complete(ctx context.Context, nodeID, lease string, o model.Outcome) error {
	if o.Success {
		o.Cause = model.CauseNone
	}
	return s.write(ctx, func(t *txn) error {
		a, err := t.held(nodeID, lease)
		if err != nil {
			return err
		}
		// Before the states, so that a repeated delivery is changed in the same way.
		if o.Success {
			j, err := getJob(ctx, t, a.JobID)
			if err != nil {
				return err
			}
			if why := unproved(j.Spec, o); why != "" {
				o.Success, o.Cause, o.ExitCode, o.Stage = false, model.CauseTool, model.ExitInfra, "verify"
				o.Reason = "node " + nodeID + " " + why
			}
		}
		switch a.State {
		case model.AttemptStarted, model.AttemptSuspect:
			return t.closeAttempt(a, o)
		case model.AttemptDone:
			recorded, err := one(collect(ctx, t, scanString, `SELECT outcome FROM attempts WHERE lease = ?`, lease))
			if err != nil {
				return err
			}
			delivered, err := json.Marshal(o)
			if err != nil {
				return err
			}
			if recorded == string(delivered) {
				return nil
			}
		}
		return ErrLeaseLost
	})
}

// CheckLease returns the attempt if the node may still write its logs and
// artifacts, else ErrLeaseLost.
func (s *Store) CheckLease(ctx context.Context, nodeID, lease string) (model.Attempt, error) {
	a, err := heldBy(ctx, s.db, nodeID, lease)
	if err != nil {
		return model.Attempt{}, err
	}
	if a.State != model.AttemptStarted && a.State != model.AttemptSuspect {
		return model.Attempt{}, ErrLeaseLost
	}
	return a, nil
}

// HasJobOn reports whether the node has a job on a snapshot, assigned or
// running. A suspect attempt counts: it may only have missed some heartbeats.
func (s *Store) HasJobOn(ctx context.Context, nodeID, snapshotID string) (has bool, err error) {
	err = s.db.QueryRowContext(uncut(ctx), `SELECT EXISTS (SELECT 1 FROM attempts a JOIN jobs j ON j.id = a.job_id
		WHERE a.node_id = ? AND a.state IN ('assigned', 'started', 'suspect') AND j.snapshot_id = ?)`, nodeID, snapshotID).Scan(&has)
	return has, err
}

// Cancel closes a queued or running job. Its node learns at the next heartbeat.
func (s *Store) Cancel(ctx context.Context, jobID string) error {
	return s.cancel(ctx, jobID, func(model.Job) bool { return true })
}

// CancelOwn is Cancel for a job of an access that submitter covers; any other is
// ErrNotOwner.
func (s *Store) CancelOwn(ctx context.Context, jobID, submitter string) error {
	return s.cancel(ctx, jobID, func(j model.Job) bool { return model.Covers(submitter, j.Submitter) })
}

func (s *Store) cancel(ctx context.Context, jobID string, may func(model.Job) bool) error {
	return s.write(ctx, func(t *txn) error {
		j, err := getJob(ctx, t, jobID)
		if err != nil {
			return err
		}
		if !may(j) {
			return ErrNotOwner
		}
		if j.State.Final() {
			return nil
		}
		return t.closeJob(j.ID, model.JobCancelled, model.Outcome{ExitCode: model.ExitJobFailed, Reason: "cancelled"})
	})
}

// cancelJobsOf closes the queued and running jobs of an access and returns their
// ids.
func (t *txn) cancelJobsOf(submitter string) ([]string, error) {
	ids, err := collect(t.ctx, t, scanString,
		`SELECT id FROM jobs WHERE state IN ('queued', 'running') AND submitter = ? ORDER BY id`, submitter)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		o := model.Outcome{ExitCode: model.ExitJobFailed, Reason: "cancelled: access " + submitter + " was revoked"}
		if err := t.closeJob(id, model.JobCancelled, o); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// RemoveNode forgets a node and releases its jobs at once.
func (s *Store) RemoveNode(ctx context.Context, id string) error {
	return s.write(ctx, func(t *txn) error {
		if err := t.execOne(`DELETE FROM nodes WHERE id = ?`, id); err != nil {
			return err
		}
		if err := t.exec(`DELETE FROM join_codes WHERE node_id = ?`, id); err != nil {
			return err
		}
		if err := t.audit("node.removed", "node:"+id, "ok", ""); err != nil {
			return err
		}
		// Never confirmed means never run: the job just goes on waiting.
		if err := t.supersede(`node_id = ? AND state = 'assigned'`, model.CauseNone, id); err != nil {
			return err
		}
		leases, err := t.liveLeases(`node_id = ?`, id)
		if err != nil {
			return err
		}
		for _, lease := range leases {
			a, err := getAttempt(ctx, t, lease)
			if err != nil {
				return err
			}
			if err := t.closeAttempt(a, model.Outcome{Cause: model.CauseNodeLost, ExitCode: model.ExitInfra, Reason: "node " + id + " was removed"}); err != nil {
				return err
			}
		}
		return nil
	})
}

// Sweep moves on every attempt whose time is up. It looks only at attempts, so
// a crash, a restart and a silent node all take the same path. Right after a
// clock jump it expires nothing: nodes get one lease period to show up.
func (s *Store) Sweep(ctx context.Context) error {
	return s.write(ctx, func(t *txn) error {
		if t.jumped {
			return nil
		}
		leases, err := t.liveLeases(`TRUE`)
		if err != nil {
			return err
		}
		for _, lease := range leases {
			if err := t.expire(lease); err != nil {
				return err
			}
		}
		return nil
	})
}

func (t *txn) expire(lease string) error {
	// Read again: closing an earlier attempt may have changed this one.
	a, err := getAttempt(t.ctx, t, lease)
	if err != nil {
		return err
	}
	due := func(at time.Time) bool { return !t.now.Before(at) }
	switch a.State {
	case model.AttemptAssigned:
		if !due(a.Expires) {
			return nil
		}
		return t.expireAssignment(a)
	case model.AttemptStarted, model.AttemptSuspect:
		if due(a.Deadline) {
			return t.closeAttempt(a, model.Outcome{Cause: model.CauseDeadline, ExitCode: model.ExitInfra, Reason: "no result from node " + a.NodeID + " before the deadline"})
		}
		if a.State == model.AttemptStarted {
			if !due(a.Expires) {
				return nil
			}
			return t.suspect(a)
		}
		return t.expireSuspect(a)
	}
	return nil
}

// expireAssignment takes back a job its node never confirmed. That is not an
// attempt, but too many in a row end the job, or it could go round for ever. A
// suspect attempt may still deliver, so it keeps the job open.
func (t *txn) expireAssignment(a model.Attempt) error {
	// The cause tells it from one superseded for another reason.
	if err := t.supersede(`lease = ?`, model.CauseNodeLost, a.Lease); err != nil {
		return err
	}
	if err := t.recordFailure(a); err != nil {
		return err
	}
	live, err := t.liveLeases(`job_id = ?`, a.JobID)
	if err != nil || len(live) > 0 {
		return err
	}
	expired, err := collect(t.ctx, t, scanString, `SELECT lease FROM attempts
		WHERE job_id = ?1 AND number = 0 AND cause = 'node_lost'
		AND id > (SELECT coalesce(max(id), 0) FROM attempts WHERE job_id = ?1 AND number > 0)`, a.JobID)
	if err != nil || len(expired) < maxUnconfirmed {
		return err
	}
	return t.closeJob(a.JobID, model.JobInfraFailed, model.Outcome{Cause: model.CauseNodeLost, ExitCode: model.ExitInfra,
		Reason: fmt.Sprintf("%d nodes in a row took this job but never confirmed", maxUnconfirmed)})
}

// suspect marks an attempt whose node went silent. The job goes back to the
// queue, unless losing this attempt would end it: then it stays with the node.
func (t *txn) suspect(a model.Attempt) error {
	if err := t.execOne(`UPDATE attempts SET state = 'suspect', suspect_at = ? WHERE lease = ?`, stamp(t.now), a.Lease); err != nil {
		return err
	}
	_, requeue, err := t.next(a, model.CauseNodeLost)
	if err != nil || !requeue {
		return err
	}
	return t.requeue(a)
}

// expireSuspect gives up on a silent node whose job nobody else can take. A
// queued job needs no such limit: another node takes it, or the deadline passes.
func (t *txn) expireSuspect(a model.Attempt) error {
	due, err := collect(t.ctx, t, scanString, `SELECT a.lease FROM attempts a JOIN jobs j ON j.id = a.job_id
		WHERE a.lease = ? AND j.state = 'running' AND a.suspect_at <= ?`, a.Lease, stamp(t.now.Add(-model.NeverRetryGrace)))
	if err != nil || len(due) == 0 {
		return err
	}
	return t.closeAttempt(a, model.Outcome{Cause: model.CauseNodeLost, ExitCode: model.ExitInfra, Reason: "node " + a.NodeID + " did not come back"})
}

// closeAttempt records the result of a started or suspect attempt and moves
// the job on: to a final state, which supersedes a concurrent assignment, or
// back to the queue, which leaves one in place.
func (t *txn) closeAttempt(a model.Attempt, o model.Outcome) error {
	outcome, err := json.Marshal(o)
	if err != nil {
		return err
	}
	if err := t.execOne(`UPDATE attempts SET state = 'done', cause = ?, outcome = ?, ended = ? WHERE lease = ?`,
		o.Cause, string(outcome), stamp(t.now), a.Lease); err != nil {
		return err
	}
	if o.Success {
		return t.closeJob(a.JobID, model.JobSucceeded, o)
	}
	t.countFailed(o.Cause, 1)
	state, requeue, err := t.next(a, o.Cause)
	if err != nil {
		return err
	}
	if requeue {
		return t.requeue(a)
	}
	return t.closeJob(a.JobID, state, o)
}

// next applies the retry policy to the job of a started attempt.
func (t *txn) next(a model.Attempt, now model.Cause) (model.JobState, bool, error) {
	j, err := getJob(t.ctx, t, a.JobID)
	if err != nil {
		return "", false, err
	}
	causes, err := collect(t.ctx, t, scanString,
		`SELECT cause FROM attempts WHERE job_id = ? AND number > 0 AND number < ? ORDER BY number`, a.JobID, a.Number)
	if err != nil {
		return "", false, err
	}
	past := make([]model.Cause, len(causes))
	for i, c := range causes {
		past[i] = model.Cause(c)
	}
	state, requeue := next(j.Spec.Retry == config.RetryNever, past, now)
	return state, requeue, nil
}

// requeue puts the job of a failed attempt back in the queue. If it is there
// already, because the attempt was suspect, its wait goes on undisturbed.
func (t *txn) requeue(a model.Attempt) error {
	if err := t.recordFailure(a); err != nil {
		return err
	}
	err := t.execOne(`UPDATE jobs SET state = 'queued' WHERE id = ? AND state = 'running'`, a.JobID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return t.resetWait(a.JobID)
}

func (t *txn) resetWait(jobID string) error {
	return t.execOne(`UPDATE jobs SET wait = '', wait_reason = '', wait_since = ? WHERE id = ?`, stamp(t.now), jobID)
}

func (t *txn) recordFailure(a model.Attempt) error {
	return t.exec(`INSERT INTO failures (job_id, node_id, at) VALUES (?, ?, ?)
		ON CONFLICT (job_id, node_id) DO UPDATE SET at = excluded.at`, a.JobID, a.NodeID, stamp(t.now))
}

// closeJob is the only way to a final state. No attempt outlives it.
func (t *txn) closeJob(id string, state model.JobState, o model.Outcome) error {
	if err := t.supersede(`job_id = ?`, model.CauseNone, id); err != nil {
		return err
	}
	outcome, err := json.Marshal(o)
	if err != nil {
		return err
	}
	if err := t.execOne(`UPDATE jobs SET state = ?, outcome = ?, finished = ?, wait = '', wait_reason = ''
		WHERE id = ? AND state IN ('queued', 'running')`, state, string(outcome), stamp(t.now), id); err != nil {
		return err
	}
	first, err := collect(t.ctx, t, func(r *sql.Rows) (at int64, err error) { return at, r.Scan(&at) },
		`SELECT started FROM attempts WHERE job_id = ? AND number = 1`, id)
	if err != nil {
		return err
	}
	t.count(func(c *Counters) {
		c.Finished[state]++
		if len(first) > 0 {
			c.Duration.observe(t.now.Sub(unstamp(first[0])))
		}
	})
	action := "job.finished"
	if state == model.JobCancelled {
		action = "job.cancelled"
	}
	return t.auditJob(action, id, string(state))
}

// supersede ends the live attempts matching a condition.
func (t *txn) supersede(where string, cause model.Cause, arg any) error {
	return t.exec(`UPDATE attempts SET state = 'superseded', cause = ?, ended = ?
		WHERE state IN ('assigned', 'started', 'suspect') AND `+where, cause, stamp(t.now), arg)
}

func (t *txn) liveLeases(where string, args ...any) ([]string, error) {
	return collect(t.ctx, t, scanString,
		`SELECT lease FROM attempts WHERE state IN ('assigned', 'started', 'suspect') AND `+where+` ORDER BY id`, args...)
}

func (t *txn) held(nodeID, lease string) (model.Attempt, error) {
	return heldBy(t.ctx, t, nodeID, lease)
}

// heldBy returns the attempt if the lease was given to that node.
func heldBy(ctx context.Context, q querier, nodeID, lease string) (model.Attempt, error) {
	a, err := getAttempt(ctx, q, lease)
	if errors.Is(err, ErrNotFound) || (err == nil && a.NodeID != nodeID) {
		return model.Attempt{}, ErrLeaseLost
	}
	return a, err
}
