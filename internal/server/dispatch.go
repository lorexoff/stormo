package server

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/sched"
	"github.com/lorexoff/stormo/internal/store"
)

var errRevoked = errors.New("the node's token was replaced or the node was removed")

// caller is a node as it was when its token was checked.
type caller struct {
	node      string
	since     uint64 // Core.revocations, read before the check
	tokenHash string // of the request, if one came
}

// caller returns the node as registered now. Only tests call it, and what is here for
// them: the handler has the caller from the token of the request.
func (c *Core) caller(nodeID string) caller { return caller{node: nodeID, since: c.registrations()} }

func (c *Core) registrations() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.revocations
}

// check returns errRevoked if the caller's token is no longer the node's.
func (c *Core) check(who caller) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.checkLocked(who)
}

func (c *Core) checkLocked(who caller) error {
	if c.revoked[who.node] > who.since {
		return errRevoked
	}
	return nil
}

// revoke makes the requests that came with the node's old token invalid, and
// ends its open request for work. Call it once the store has the change.
func (c *Core) revoke(nodeID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revocations++
	c.revoked[nodeID] = c.revocations
	if r := c.waiting[nodeID]; r != nil {
		delete(c.waiting, nodeID)
		r.answer <- nil
	}
}

// request is a node's open request for work. While it is in Core.waiting the
// node is ready and the request may just leave. Whoever takes it out sends
// exactly one answer, nil for none.
type request struct {
	who    caller
	ctx    context.Context
	answer chan *api.Assignment // capacity 1
}

// Poll waits for a job for the node. It returns nil if ctx ends first, if the
// node polls again, or if its registration changes.
//
// Only tests call it: the handler knows the token of the request too.
func (c *Core) Poll(ctx context.Context, nodeID string) (*api.Assignment, error) {
	return c.poll(ctx, c.caller(nodeID))
}

func (c *Core) poll(ctx context.Context, who caller) (*api.Assignment, error) {
	if err := c.begin(); err != nil {
		return nil, err
	}
	defer c.busy.Done()
	r, err := c.ask(ctx, who)
	if err != nil {
		return nil, err
	}
	c.signal()
	select {
	case a := <-r.answer:
		return a, nil
	case <-ctx.Done():
	case <-c.done:
	}
	return c.leave(r), nil
}

// TryPoll offers the node to one scheduling pass and returns what it got.
//
// Only tests call it: they need an answer at once, without a request that waits.
func (c *Core) TryPoll(ctx context.Context, nodeID string) (*api.Assignment, error) {
	if err := c.begin(); err != nil {
		return nil, err
	}
	defer c.busy.Done()
	r, err := c.ask(ctx, c.caller(nodeID))
	if err != nil {
		return nil, err
	}
	err = c.Dispatch(ctx)
	if a := c.leave(r); a != nil {
		return a, nil
	}
	return nil, err
}

// ask opens a request, in place of an older one of the same node.
func (c *Core) ask(ctx context.Context, who caller) (*request, error) {
	r := &request{who: who, ctx: ctx, answer: make(chan *api.Assignment, 1)}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.checkLocked(who); err != nil {
		return nil, err
	}
	if older := c.waiting[who.node]; older != nil {
		older.answer <- nil
	}
	c.waiting[who.node] = r
	return r, nil
}

// leave withdraws a request. If it was taken, its answer is on the way: a job
// may have been assigned already, and dropping it would cost 30 s.
func (c *Core) leave(r *request) *api.Assignment {
	c.mu.Lock()
	if c.waiting[r.who.node] == r {
		delete(c.waiting, r.who.node)
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	return <-r.answer
}

func (c *Core) ready(nodeID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.waiting[nodeID] != nil
}

// claim takes the node's request, if it is still open, to answer it with settle.
func (c *Core) claim(nodeID string) *request {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.waiting[nodeID]
	delete(c.waiting, nodeID)
	return r
}

// settle answers a claimed request, or reopens it if there is no assignment. A
// newer request of the node takes its place: the older one is likely dead. One
// with an old token gets nothing; if the job was assigned, that expires.
func (c *Core) settle(r *request, a *api.Assignment) {
	nodeID := r.who.node
	c.mu.Lock()
	defer c.mu.Unlock()
	if newer := c.waiting[nodeID]; newer != nil {
		r.answer <- nil
		// Chosen for the machine that was there before: that one expires.
		if a != nil && c.checkLocked(r.who) == nil {
			delete(c.waiting, nodeID)
			newer.answer <- a
		}
		return
	}
	if c.checkLocked(r.who) != nil {
		r.answer <- nil
		return
	}
	if a == nil && r.ctx.Err() == nil && !c.closed {
		c.waiting[nodeID] = r
		return
	}
	r.answer <- a
}

// Tick moves on the attempts whose time is up, then schedules.
func (c *Core) Tick(ctx context.Context) error {
	c.logRefusedJoins(0)
	c.endExpired()
	return errors.Join(c.store.Sweep(ctx), c.noteAccesses(ctx, false), c.Dispatch(ctx))
}

// Dispatch looks once at every queued job, in the order of sched.Turns, and gives
// out those that a waiting node can take. A job that fails is logged and looked at
// again in the next pass, at the latest at the next tick.
func (c *Core) Dispatch(ctx context.Context) error {
	c.pass.Lock()
	defer c.pass.Unlock()
	jobs, err := c.store.Queued(ctx)
	if err != nil {
		return err
	}
	c.forgetReasons(jobs)
	c.noteCommands(jobs)
	if len(jobs) == 0 {
		return nil
	}
	since := c.registrations() // before the nodes are read
	nodes, err := c.store.Nodes(ctx)
	if err != nil {
		return err
	}
	left, narrow := make([]int, len(jobs)), make([]bool, len(jobs))
	for i, j := range jobs {
		left[i], narrow[i] = i, sched.Narrow(j, nodes)
	}
	for sorted := -1; len(left) > 0; left = left[1:] {
		if c.turns.Last != sorted { // at the start, and after each assignment
			c.turns.Order(jobs, narrow, left)
			sorted = c.turns.Last
		}
		j := jobs[left[0]]
		if err := c.place(ctx, j, nodes, since); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			c.log.Error("schedule", "job", j.ID, "err", err)
		}
	}
	return nil
}

// place assigns a job, gives it up or records why it waits. It counts an
// assigned job in nodes and in the turns, for the jobs after it. since is
// Core.registrations as it was when nodes were read: what they say of a node
// replaced after that is of another machine.
func (c *Core) place(ctx context.Context, j model.Job, nodes []model.Node, since uint64) error {
	current := func(nodeID string) bool { return c.check(caller{node: nodeID, since: since}) == nil }
	ready := func(nodeID string) bool { return c.ready(nodeID) && current(nodeID) }
	for {
		d := sched.Choose(j, nodes, ready, c.cfg.Now(), c.cfg.Limits)
		if d.Verdict == sched.Assign {
			r := c.claim(d.NodeID)
			if r == nil {
				continue // the request ended after Choose looked
			}
			if !current(d.NodeID) {
				c.settle(r, nil) // replaced after Choose looked: the request stays
				continue
			}
			a, err := c.assign(ctx, j, d.NodeID)
			c.settle(r, a)
			if err != nil || a == nil {
				return err
			}
			for i := range nodes {
				if nodes[i].ID != d.NodeID {
					continue
				}
				c.turns.Served(j, nodes[i])
				if j.Spec.Weight == config.WeightLight {
					nodes[i].Light++
				} else {
					nodes[i].Heavy++
				}
			}
			return nil
		}
		c.setReason(j.ID, d.Reason)
		if d.Verdict == sched.Reject {
			if err := c.store.GiveUp(ctx, j, d.Reason); err != nil {
				return fmt.Errorf("give up: %w", err)
			}
			return nil
		}
		// Reasons carry values that change at every heartbeat, and a write
		// costs about 5 ms on macOS: only the class is worth it.
		if d.Class != j.Wait {
			if err := c.store.SetWait(ctx, j.ID, d.Class, d.Reason); err != nil {
				return fmt.Errorf("record why it waits: %w", err)
			}
		}
		return nil
	}
}

// assign stores the assignment. It returns nil without an error if the job is
// no longer waiting.
func (c *Core) assign(ctx context.Context, j model.Job, nodeID string) (*api.Assignment, error) {
	a, err := c.store.Assign(ctx, j.ID, nodeID)
	if errors.Is(err, store.ErrNotQueued) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("assign to %s: %w", nodeID, err)
	}
	c.setReason(j.ID, "")
	c.log.Info("job assigned", "job", j.ID, "node", nodeID)
	j.NodeID, j.Wait, j.WaitReason, j.WaitSince = nodeID, model.WaitNone, "", a.Assigned
	return &api.Assignment{Lease: a.Lease, Job: j}, nil
}

func (c *Core) setReason(jobID, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if reason == "" {
		delete(c.reasons, jobID)
		return
	}
	c.reasons[jobID] = reason
}

// forgetReasons drops the reasons of jobs that no longer wait.
func (c *Core) forgetReasons(waiting []model.Job) {
	c.mu.Lock()
	defer c.mu.Unlock()
	kept := make(map[string]string, len(waiting))
	for _, j := range waiting {
		if reason, ok := c.reasons[j.ID]; ok {
			kept[j.ID] = reason
		}
	}
	c.reasons = kept
}

// noteCommands keeps the queued jobs that need commands, which the next heartbeat of
// each node asks about: the oldest of each person, then the second of each, so that
// nobody's jobs fill all the questions.
func (c *Core) noteCommands(queued []model.Job) {
	var turns [][]model.Job // the first of each person, then the second of each...
	had := map[string]int{}
	for _, j := range queued {
		for name := range j.Spec.Needs.Tools {
			if !slices.Contains(config.Tools, name) {
				person := model.Person(j.Submitter)
				n := had[person]
				had[person]++
				if n == len(turns) {
					turns = append(turns, nil)
				}
				turns[n] = append(turns[n], model.Job{Submitter: j.Submitter, ForcedNode: j.ForcedNode, Spec: config.Job{Needs: j.Spec.Needs}})
				break
			}
		}
	}
	asking := slices.Concat(turns...)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asking, c.askers = asking, len(had)
}
