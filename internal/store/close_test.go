package store

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Once every call is over, Close leaves nobody at work in the folder, also if a
// request was given up halfway just before. It does not wait for a call still
// going on: that is for the caller, as serve does. SQLite removes its side files when the last
// connection closes: one still there is a connection at work.
func TestCloseWaitsForTheConnection(t *testing.T) {
	for i := range 40 {
		dir := t.TempDir()
		s, err := OpenUnsynced(filepath.Join(dir, "db"), time.Now)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		var calls sync.WaitGroup
		calls.Go(func() {
			for ctx.Err() == nil {
				_ = s.write(ctx, func(x *txn) error {
					return x.exec(`INSERT INTO meta (key, value) VALUES ('k', 1) ON CONFLICT DO UPDATE SET value = value + 1`)
				})
				_, _ = s.Nodes(ctx)
			}
		})
		time.Sleep(2*time.Millisecond + time.Duration(i)*50*time.Microsecond)
		cancel()
		calls.Wait()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
			t.Fatalf("round %d: after Close: %v, %v", i, files, err)
		}
	}
}

// A request given up before the end leaves nothing behind.
func TestCancelledWriteIsNotCommitted(t *testing.T) {
	s, err := OpenUnsynced(filepath.Join(t.TempDir(), "db"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithCancel(t.Context())
	err = s.write(ctx, func(x *txn) error {
		defer cancel()
		return x.exec(`INSERT INTO meta (key, value) VALUES ('k', 1)`)
	})
	if err == nil {
		t.Error("no error")
	}
	var n int
	if err := s.db.QueryRowContext(t.Context(), `SELECT count(*) FROM meta WHERE key = 'k'`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d rows, %v", n, err)
	}
}
