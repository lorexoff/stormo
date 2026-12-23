package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
)

// dump returns the whole content of the tables of jobs and nodes.
func (e *env) dump() string {
	e.t.Helper()
	var b strings.Builder
	for _, table := range []string{"jobs", "attempts", "failures", "nodes", "join_codes"} {
		rows, err := e.s.db.Query(`SELECT * FROM ` + table + ` ORDER BY 1, 2`)
		e.must(err)
		columns, err := rows.Columns()
		e.must(err)
		for rows.Next() {
			row := make([]any, len(columns))
			for i := range row {
				row[i] = new(any)
			}
			e.must(rows.Scan(row...))
			b.WriteString(table)
			for i := range row {
				fmt.Fprintf(&b, " %s=%v", columns[i], *row[i].(*any))
			}
			b.WriteByte('\n')
		}
		e.must(rows.Close())
		e.must(rows.Err())
	}
	return b.String()
}

// join uses a code. When it succeeds the node has the token, also if the use
// before it failed halfway.
func (e *env) join(code, node string) func(context.Context) error {
	return func(ctx context.Context) error {
		got, changed, err := e.s.UseCode(ctx, code, "new-token")
		if err != nil {
			return err
		}
		n, err := e.s.NodeByToken(ctx, "new-token")
		if err != nil {
			return err
		}
		if got != node || !changed || n.ID != node {
			return fmt.Errorf("joined %q, changed %v, the token is of %q", got, changed, n.ID)
		}
		return nil
	}
}

// A write that fails, as with a full disk, tells so and leaves nothing of what
// it had already written, whichever table it fails on. Then it can be repeated.
func TestFailedWriteChangesNothing(t *testing.T) {
	ops := map[string]struct {
		tables  string // that the operation writes
		prepare func(e *env) (run func(ctx context.Context) error)
	}{
		"assign": {"attempts", func(e *env) func(context.Context) error {
			id := e.enqueue(NewJob{Key: "a"})
			return func(ctx context.Context) error { _, err := e.s.Assign(ctx, id, "n1"); return err }
		}},
		"confirm": {"jobs attempts", func(e *env) func(context.Context) error {
			lease := e.assign(e.enqueue(NewJob{Key: "a"}), "n1")
			return func(ctx context.Context) error { return e.s.Confirm(ctx, "n1", lease) }
		}},
		"complete": {"jobs attempts", func(e *env) func(context.Context) error {
			lease := e.start(e.enqueue(NewJob{Key: "a"}), "n1")
			return func(ctx context.Context) error { return e.s.Complete(ctx, "n1", lease, success) }
		}},
		"complete and requeue": {"jobs attempts failures", func(e *env) func(context.Context) error {
			lease := e.start(e.enqueue(NewJob{Key: "a"}), "n1")
			return func(ctx context.Context) error { return e.s.Complete(ctx, "n1", lease, failure(model.CauseMemory)) }
		}},
		"cancel": {"jobs attempts", func(e *env) func(context.Context) error {
			id := e.enqueue(NewJob{Key: "a"})
			e.start(id, "n1")
			return func(ctx context.Context) error { return e.s.Cancel(ctx, id) }
		}},
		"remove node": {"jobs attempts nodes", func(e *env) func(context.Context) error {
			e.start(e.enqueue(NewJob{Key: "a"}), "n1")
			e.assign(e.enqueue(NewJob{Key: "b"}), "n1")
			return func(ctx context.Context) error { return e.s.RemoveNode(ctx, "n1") }
		}},
		"heartbeat": {"attempts nodes", func(e *env) func(context.Context) error {
			lease := e.start(e.enqueue(NewJob{Key: "a"}), "n1")
			e.clk.add(5 * time.Second)
			return func(ctx context.Context) error {
				_, err := e.s.Heartbeat(ctx, "n1", model.NodeInfo{CPUs: 1}, nil, []string{lease}, "")
				return err
			}
		}},
		"join": {"nodes join_codes", func(e *env) func(context.Context) error {
			e.must(e.s.AddCode(e.t.Context(), "code", "n9", false, time.Hour))
			return e.join("code", "n9")
		}},
		"join in place of a node": {"nodes join_codes", func(e *env) func(context.Context) error {
			e.must(e.s.AddCode(e.t.Context(), "code", "n1", true, time.Hour))
			return e.join("code", "n1")
		}},
		"sweep": {"jobs attempts", func(e *env) func(context.Context) error {
			e.start(e.enqueue(NewJob{Key: "a"}), "n1")
			e.assign(e.enqueue(NewJob{Key: "b"}), "n2")
			e.advance(model.LeasePeriod - 5*time.Second)
			e.clk.add(10 * time.Second)
			return e.s.Sweep
		}},
	}
	for name, op := range ops {
		for _, table := range strings.Fields(op.tables) {
			t.Run(name+"/"+table, func(t *testing.T) {
				e := newEnv(t)
				run := op.prepare(e)
				before := e.dump()
				for _, on := range []string{"INSERT", "UPDATE", "DELETE"} {
					_, err := e.s.db.Exec(fmt.Sprintf(`CREATE TRIGGER fail_%s BEFORE %s ON %s BEGIN SELECT RAISE(ABORT, 'disk full'); END`, on, on, table))
					e.must(err)
				}
				if err := run(t.Context()); err == nil || !strings.Contains(err.Error(), "disk full") {
					t.Errorf("err = %v, want the failure of the write", err)
				}
				if after := e.dump(); after != before {
					t.Errorf("before:\n%s\nafter:\n%s", before, after)
				}
				for _, on := range []string{"INSERT", "UPDATE", "DELETE"} {
					_, err := e.s.db.Exec(`DROP TRIGGER fail_` + on)
					e.must(err)
				}
				e.must(run(t.Context()))
				e.checkInvariants()
			})
		}
	}
}
