package e2e

import (
	endian "encoding/binary"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/platform"
)

// BenchmarkRun measures what a user waits for, with the real programs, a project
// of 6,400 files and a simulated line of 1 Gb/s with 2 ms from one end to the
// other and back. Run it with "make bench". Target: a run with one file changed
// adds at most 1 s; its command does nothing, so all of it is added.
//
// The numbers mean little without the load of the machine, given with them: over
// the number of its processors they say how busy it is.
func BenchmarkRun(b *testing.B) {
	c := newCluster(b, options{slow: newLine(b, 125e6, time.Millisecond)}, "n1")
	c.bigProject(6400)
	time.Sleep(2500 * time.Millisecond) // younger files are read at each run
	load := func() float64 { return platform.Refresh(b.Context(), model.NodeInfo{}).Load }
	timed := func() float64 {
		start := time.Now()
		c.ok("run", "short")
		return float64(time.Since(start).Milliseconds())
	}
	before := load()
	first := timed()
	var changed []float64
	for i := range 9 {
		c.must(os.WriteFile(filepath.Join(c.project, "apps/a1/src/m1/f1.ts"), fmt.Append(nil, "v", i), 0o600))
		changed = append(changed, timed())
	}
	slices.Sort(changed)
	b.ReportMetric(0, "ns/op")
	b.ReportMetric(first, "first-ms")
	b.ReportMetric(changed[0], "changed-best-ms")
	b.ReportMetric(changed[len(changed)/2], "changed-median-ms")
	b.ReportMetric(before, "load-before")
	b.ReportMetric(load(), "load-after")
}

// bigProject fills the project with files of ordinary sizes: 16 of 2 MB, and a
// quarter that does not compress.
func (c *cluster) bigProject(files int) {
	c.t.Helper()
	r := rand.New(rand.NewPCG(1, 2))
	for i := range files {
		size := 500 + r.IntN(12_000)
		if i%400 == 0 {
			size = 2 << 20
		}
		b := make([]byte, 0, size+32)
		for len(b) < size {
			if i%4 == 0 {
				b = endian.LittleEndian.AppendUint64(b, r.Uint64())
			} else {
				b = fmt.Appendf(b, "line %d of %d\n", len(b), i)
			}
		}
		p := filepath.Join(c.project, fmt.Sprintf("apps/a%d/src/m%d/f%d.ts", i%8, i%640, i))
		c.must(os.MkdirAll(filepath.Dir(p), 0o700))
		c.must(os.WriteFile(p, b, 0o600))
	}
	c.must(os.WriteFile(filepath.Join(c.project, "stormo.yaml"),
		[]byte("project: example\njobs: { short: { run: \"true\", weight: light } }\n"), 0o600))
	c.git("add", "-A")
	c.git("-c", "user.name=e2e", "-c", "user.email=e2e@example.invalid", "commit", "-qm", "big")
}

// line is a network as slow as told, on loopback.
type line struct {
	address string
	target  chan string
	speed   float64 // bytes per second, each way
	delay   time.Duration
}

func newLine(t testing.TB, speed float64, delay time.Duration) *line {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	n := &line{address: l.Addr().String(), target: make(chan string, 1), speed: speed, delay: delay}
	go func() {
		target := <-n.target
		var up, down way
		for {
			near, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				far, err := net.Dial("tcp", target)
				if err != nil {
					_ = near.Close()
					return
				}
				go n.carry(far, near, &up)
				n.carry(near, far, &down)
			}()
		}
	}()
	return n
}

func (l *line) leadTo(address string) { l.target <- address }

// way is one direction, which all connections share.
type way struct {
	mu   sync.Mutex
	free time.Time // when what was given to it has left
}

func (w *way) arrival(n int, speed float64, delay time.Duration) time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	if now := time.Now(); w.free.Before(now) {
		w.free = now
	}
	w.free = w.free.Add(time.Duration(float64(n) / speed * float64(time.Second)))
	return w.free.Add(delay)
}

func (l *line) carry(to, from net.Conn, w *way) {
	type piece struct {
		b  []byte
		at time.Time
	}
	pieces := make(chan piece, 64)
	go func() {
		defer close(pieces)
		for {
			b := make([]byte, 16<<10)
			n, err := from.Read(b)
			if n > 0 {
				pieces <- piece{b[:n], w.arrival(n, l.speed, l.delay)}
			}
			if err != nil {
				return
			}
		}
	}()
	for p := range pieces {
		time.Sleep(time.Until(p.at))
		if _, err := to.Write(p.b); err != nil {
			_ = from.Close()
		}
	}
	_ = to.(*net.TCPConn).CloseWrite()
}
