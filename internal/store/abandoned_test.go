package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Requests given up while they wait for the only connection do no work once they
// get it: after a stall of the disk, retries would add up.
func TestAbandonedRequestsDoNothing(t *testing.T) {
	var clock atomic.Int64 // how many transactions read it
	s, err := OpenUnsynced(filepath.Join(t.TempDir(), "db"), func() time.Time { clock.Add(1); return time.Now() })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	held, release := make(chan struct{}), make(chan struct{})
	var calls sync.WaitGroup
	calls.Go(func() {
		if err := s.write(t.Context(), func(*txn) error { close(held); <-release; return nil }); err != nil {
			t.Error(err)
		}
	})
	<-held
	before := clock.Load()
	ctx, cancel := context.WithCancel(t.Context())
	var ran atomic.Int64
	for range 50 {
		calls.Go(func() {
			if err := s.write(ctx, func(*txn) error { ran.Add(1); return nil }); !errors.Is(err, context.Canceled) {
				t.Errorf("got %v", err)
			}
		})
	}
	for s.db.Stats().WaitCount < 50 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	close(release)
	calls.Wait()
	if ran.Load() != 0 || clock.Load() != before {
		t.Errorf("%d ran, %d corrected the clock", ran.Load(), clock.Load()-before)
	}
	// The connection is good for the next one.
	if err := s.write(t.Context(), func(*txn) error { return nil }); err != nil {
		t.Error(err)
	}
}
