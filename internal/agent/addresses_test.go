package agent

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/tlsid"
)

// A node learns the addresses, survives the death of one in the middle of a job,
// and sends nothing to a machine with another key.
func TestAnotherAddressOfTheCoordinator(t *testing.T) {
	const first, second, third = "192.0.2.10:7711", "198.51.100.10:7711", "203.0.113.10:7711"
	c := newCoordinator(t)
	real := strings.TrimPrefix(c.url, "https://")
	c.core.Tell([]string{second})

	cert, err := tlsid.LoadOrCreate(t.TempDir())
	must(t, err)
	thief, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = thief.Close() })
	var tried, received atomic.Int64
	go func() {
		for {
			conn, err := thief.Accept()
			if err != nil {
				return
			}
			tried.Add(1)
			go func() {
				defer conn.Close()
				n, _ := io.Copy(io.Discard, tls.Server(conn, tlsid.ServerConfig(cert)))
				received.Add(n)
			}()
		}
	}()

	// first answers until it moves; second is somebody else's; third is where it moves to.
	var moved atomic.Bool
	var mu sync.Mutex
	var open []net.Conn
	c.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		to := "127.0.0.1:1"
		switch {
		case address == first && !moved.Load(), address == third && moved.Load():
			to = real
		case address == second:
			to = thief.Addr().String()
		}
		conn, err := (&net.Dialer{}).DialContext(ctx, network, to)
		if err == nil && to == real {
			mu.Lock()
			open = append(open, conn)
			mu.Unlock()
		}
		return conn, err
	}
	var told []string
	cfg := c.config()
	cfg.URL = "https://" + first
	cfg.Others = func() []string { return []string{second, third} }
	cfg.Told = func(s string) {
		mu.Lock()
		defer mu.Unlock()
		if !slices.Contains(told, s) {
			told = append(told, s)
		}
	}
	id := c.submit(config.Job{Run: "sleep 1", Weight: "light"})
	c.start(cfg)
	eventually(t, "the job runs", func() bool { return c.job(id).Job.State == model.JobRunning })
	moved.Store(true)
	mu.Lock()
	for _, conn := range open {
		_ = conn.Close()
	}
	mu.Unlock()
	if got := c.finished(id); got.State != model.JobSucceeded {
		t.Errorf("job %s", got.State)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(told, []string{second}) {
		t.Errorf("told %v", told)
	}
	if tried.Load() == 0 || received.Load() != 0 {
		t.Errorf("tried %d times, received %d bytes", tried.Load(), received.Load())
	}
}
