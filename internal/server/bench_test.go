package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/snapshot"
	"github.com/lorexoff/stormo/internal/store"
)

// benchCore is a coordinator as in production: real clock, synced database.
func benchCore(b *testing.B, nodes int) *Core {
	c, err := NewCore(Config{DataDir: b.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		b.Fatal(err)
	}
	ctx, cancel := context.WithCancel(b.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = c.Run(ctx) }()
	b.Cleanup(func() { cancel(); <-done; c.Close() })
	for i := range nodes {
		if _, err := c.AddNode(ctx, fmt.Sprintf("n%d", i), false); err != nil {
			b.Fatal(err)
		}
	}
	return c
}

func cpuTime(b *testing.B) time.Duration {
	var u syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &u); err != nil {
		b.Fatal(err)
	}
	return time.Duration(u.Utime.Nano() + u.Stime.Nano())
}

// BenchmarkIdleCoordinator reports the CPU used with 10 nodes waiting for work.
// Target: at most 0.1% of a core.
func BenchmarkIdleCoordinator(b *testing.B) {
	const nodes = 10
	c := benchCore(b, nodes)
	for i := range nodes {
		go func() { _, _ = c.Poll(b.Context(), fmt.Sprintf("n%d", i)) }()
	}
	time.Sleep(500 * time.Millisecond) // let the start settle
	var used, wall time.Duration
	for b.Loop() {
		cpu, start := cpuTime(b), time.Now()
		time.Sleep(5 * time.Second)
		used, wall = used+cpuTime(b)-cpu, wall+time.Since(start)
	}
	b.ReportMetric(100*used.Seconds()/wall.Seconds(), "%cpu")
}

// BenchmarkSubmitToAssign measures from Submit to the node having the job.
// Target: at most 20 ms.
func BenchmarkSubmitToAssign(b *testing.B) {
	ctx := b.Context()
	c := benchCore(b, 1)
	snap, err := c.PutSnapshot(manifest("x"))
	if err == nil {
		err = c.PutBlob(sha("x"), strings.NewReader("x"))
	}
	if err != nil {
		b.Fatal(err)
	}
	r := api.SubmitRequest{Project: "example", Name: "test", SnapshotID: snap.ID, Fresh: true,
		Spec: config.Job{Run: "true", Weight: config.WeightHeavy}}
	got := make(chan *api.Assignment)
	b.ResetTimer()
	for range b.N {
		b.StopTimer()
		if _, err := c.Heartbeat(ctx, "n0", api.HeartbeatRequest{Info: healthy()}); err != nil {
			b.Fatal(err)
		}
		go func() {
			a, _ := c.Poll(ctx, "n0")
			got <- a
		}()
		for !c.ready("n0") {
			time.Sleep(100 * time.Microsecond)
		}
		time.Sleep(5 * time.Millisecond) // the passes woken above are over
		b.StartTimer()
		if _, err := c.Submit(ctx, "api", r); err != nil {
			b.Fatal(err)
		}
		a := <-got
		b.StopTimer()
		if a == nil {
			b.Fatal("no assignment")
		}
		if err := c.Confirm(ctx, "n0", a.Lease); err != nil {
			b.Fatal(err)
		}
		if err := c.Complete(ctx, "n0", a.Lease, model.Outcome{Success: true}); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}

// BenchmarkContents moves 2,000 files of 8 KB, a third of them random bytes, in
// one stream over a TLS connection on loopback.
func BenchmarkContents(b *testing.B) {
	c := benchCore(b, 1)
	if err := c.store.AddAccess(b.Context(), "bench", hash([]byte(apiToken)), model.RoleUser, 0); err != nil {
		b.Fatal(err)
	}
	srv := httptest.NewTLSServer(Handler(c))
	defer srv.Close()
	token, err := c.AddNode(b.Context(), "n0", true)
	if err != nil {
		b.Fatal(err)
	}
	var stream bytes.Buffer
	out := api.NewContentWriter(&stream)
	m := snapshot.Manifest{}
	var shas []string
	for i := range 2000 {
		text := strings.Repeat(fmt.Sprintln("line", i), 8192/10)
		if i%3 == 0 {
			text = noise(8192)
		}
		m.Entries = append(m.Entries, snapshot.Entry{Path: fmt.Sprintf("f%04d", i), Mode: 0o644, Size: int64(len(text)), SHA256: sha(text)})
		shas = append(shas, sha(text))
		if err := out.Add(sha(text), int64(len(text)), strings.NewReader(text)); err != nil {
			b.Fatal(err)
		}
	}
	if err := out.Close(); err != nil {
		b.Fatal(err)
	}
	send := func(b *testing.B, token, path string, body []byte, read func(io.Reader) error) {
		b.Helper()
		req, err := http.NewRequestWithContext(b.Context(), "POST", srv.URL+path, bytes.NewReader(body))
		if err != nil {
			b.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set(api.HeaderProtocol, "1")
		res, err := srv.Client().Do(req)
		if err != nil {
			b.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode >= 300 {
			b.Fatal(res.Status)
		}
		if err := read(res.Body); err != nil {
			b.Fatal(err)
		}
	}
	b.Run("up", func(b *testing.B) {
		for b.Loop() {
			send(b, apiToken, "/v1/blobs", stream.Bytes(), func(io.Reader) error { return nil })
		}
	})
	snap, err := c.PutSnapshot(m)
	if err != nil || len(snap.Missing) > 0 {
		b.Fatalf("%d missing, %v", len(snap.Missing), err)
	}
	if _, err := c.Heartbeat(b.Context(), "n0", api.HeartbeatRequest{Info: healthy()}); err != nil {
		b.Fatal(err)
	}
	if _, err := c.Submit(b.Context(), "api", api.SubmitRequest{Project: "example", Name: "test", SnapshotID: snap.ID,
		Spec: config.Job{Run: "true", Weight: config.WeightHeavy}}); err != nil {
		b.Fatal(err)
	}
	a, err := c.TryPoll(b.Context(), "n0")
	if err != nil || a == nil {
		b.Fatalf("no assignment, %v", err)
	}
	if err := c.Confirm(b.Context(), "n0", a.Lease); err != nil {
		b.Fatal(err)
	}
	body, err := json.Marshal(api.ContentsRequest{Snapshot: snap.ID, SHA256: shas})
	if err != nil {
		b.Fatal(err)
	}
	b.Run("down", func(b *testing.B) {
		for b.Loop() {
			send(b, token, "/v1/agent/blobs", body, func(r io.Reader) error {
				n := 0
				err := api.ReadContents(r, func(string, io.Reader) error { n++; return nil })
				if n != len(shas) {
					return fmt.Errorf("%d contents, %w", n, err)
				}
				return err
			})
		}
	})
}

// BenchmarkQueue makes one pass over 5,000 waiting jobs of three people, from 40
// folders or each from its own, sent by enough accesses for the limit of each: when no node can take any, and when the first goes.
func BenchmarkQueue(b *testing.B) {
	for _, folders := range []int{40, 5000} {
		c, err := NewCore(Config{DataDir: b.TempDir(), Unsynced: true, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			b.Fatal(err)
		}
		defer c.Close()
		ctx := b.Context()
		beat := func() {
			for i := range 10 {
				if _, err := c.Heartbeat(ctx, fmt.Sprintf("n%d", i), api.HeartbeatRequest{Info: healthy()}); err != nil {
					b.Fatal(err)
				}
			}
		}
		for i := range 10 {
			if _, err := c.AddNode(ctx, fmt.Sprintf("n%d", i), false); err != nil {
				b.Fatal(err)
			}
		}
		beat()
		for i := range 5000 {
			if _, _, err := c.store.Enqueue(ctx, store.NewJob{Project: "example", Name: "test", Submitter: fmt.Sprintf("%s.%d", []string{"ana", "ana.agent", "bob", "carl"}[i%4], i/4%2),
				Source: fmt.Sprintf("/src/%d", i%folders), Spec: config.Job{Run: "true", Weight: config.WeightHeavy}}); err != nil {
				b.Fatal(err)
			}
		}
		if err := c.Dispatch(ctx); err != nil { // it writes why each one waits
			b.Fatal(err)
		}
		b.Run(fmt.Sprintf("%d folders/nothing", folders), func(b *testing.B) {
			beat()
			for b.Loop() {
				if err := c.Dispatch(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("%d folders/one", folders), func(b *testing.B) {
			beat()
			for b.Loop() {
				a, err := c.TryPoll(ctx, "n0")
				if err != nil || a == nil {
					b.Fatal(a, err)
				}
				b.StopTimer()
				// Confirmed and failed for a reason that puts it back in the queue would
				// bar the node for a while: a cancelled job leaves the others as they are.
				if err := c.Cancel(ctx, a.Job.ID); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
		})
	}
}
