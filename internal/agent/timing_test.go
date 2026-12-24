package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lorexoff/stormo/internal/api"
	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/tlsid"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newTextLog(w io.Writer) *slog.Logger { return slog.New(slog.NewTextHandler(w, nil)) }

// pipes is a listener in memory, so that connections follow the test's clock.
type pipes struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (p *pipes) Accept() (net.Conn, error) {
	select {
	case c := <-p.conns:
		return c, nil
	case <-p.done:
		return nil, net.ErrClosed
	}
}
func (p *pipes) Close() error   { p.once.Do(func() { close(p.done) }); return nil }
func (p *pipes) Addr() net.Addr { return &net.UnixAddr{} }

// dial connects through a small buffer in each direction, as a network has: TLS
// says goodbye when it closes, and nobody may be reading any more.
func (p *pipes) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, near := net.Pipe()
	far, srv := net.Pipe()
	select {
	case p.conns <- srv:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	pump := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		_, _ = dst.Close(), src.Close()
	}
	go pump(far, near)
	go pump(near, far)
	return client, nil
}

// serveInMemory serves until the test ends and returns how to connect.
func serveInMemory(t *testing.T, handler http.Handler) func(context.Context, string, string) (net.Conn, error) {
	l := &pipes{conns: make(chan net.Conn), done: make(chan struct{})}
	serving, stop := context.WithCancel(context.Background())
	srv := &http.Server{Handler: handler, BaseContext: func(net.Listener) context.Context { return serving },
		ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)}
	go func() { _ = srv.Serve(tls.NewListener(l, tlsid.ServerConfig(identity))) }()
	t.Cleanup(func() {
		stop() // a handler that left the body unread does not see the client go
		_ = srv.Close()
	})
	return l.dial
}

// inFakeTime runs an agent against handler until test returns. Time jumps ahead
// whenever everything waits, and a goroutine of the agent left behind fails the
// test. What prepare puts in the spool is there when the agent starts.
func inFakeTime(t *testing.T, handler http.HandlerFunc, prepare func(cfg *Config), test func(t *testing.T, a *agent)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		t.Cleanup(func() { time.Sleep(time.Second) }) // the server closes connections after half a second
		dial := serveInMemory(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(api.HeaderProtocol, strconv.Itoa(api.Protocol))
			handler(w, r)
		}))
		cfg := Config{
			URL: "https://localhost", Fingerprint: fingerprint, Token: "t", WorkRoot: filepath.Join(t.TempDir(), "work"), SpoolDir: filepath.Join(t.TempDir(), "spool"),
			Detect:  func(context.Context) model.NodeInfo { return healthy() },
			Refresh: func(_ context.Context, i model.NodeInfo) model.NodeInfo { return i },
			Log:     newTextLog(t.Output()),
		}
		if prepare != nil {
			prepare(&cfg)
		}
		a, err := newAgent(cfg)
		must(t, err)
		a.transport.DialContext = dial
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); a.run(ctx) }()
		test(t, a)
		cancel()
		<-done
		synctest.Wait()
		stacks := make([]byte, 1<<20)
		stacks = stacks[:runtime.Stack(stacks, true)]
		for _, g := range strings.Split(string(stacks), "\n\n")[1:] { // the first is this one
			if strings.Contains(g, "agent.(*agent)") || strings.Contains(g, "http.(*persistConn)") {
				t.Errorf("left behind:\n%s", g)
			}
		}
	})
}

// calls records when each route was called.
type calls struct {
	mu sync.Mutex
	at map[string][]time.Time
}

func (c *calls) add(r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.at == nil {
		c.at = map[string][]time.Time{}
	}
	name := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	c.at[name] = append(c.at[name], time.Now())
}

func (c *calls) gaps(name string) []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []time.Duration
	for i := 1; i < len(c.at[name]); i++ {
		out = append(out, c.at[name][i].Sub(c.at[name][i-1]).Round(time.Second))
	}
	return out
}

const testLease = "0123456789abcdef0123456789abcdef"

// spooled puts a finished attempt with these artifacts in the spool.
func spooled(t *testing.T, cfg *Config, artifacts map[string]string) {
	t.Helper()
	dir := filepath.Join(cfg.SpoolDir, testLease)
	must(t, os.MkdirAll(dir, 0o700))
	rec := record{Job: "7", Outcome: &model.Outcome{Success: true, Stage: "done"}}
	for name, content := range artifacts {
		must(t, os.WriteFile(artifactFile(dir, len(rec.Artifacts)), []byte(content), 0o600))
		rec.Artifacts = append(rec.Artifacts, name)
	}
	must(t, rec.save(dir))
}

func seconds(n ...int) []time.Duration {
	out := make([]time.Duration, len(n))
	for i, s := range n {
		out[i] = time.Duration(s) * time.Second
	}
	return out
}

func TestCoordinatorErrorsBackOff(t *testing.T) {
	var c calls
	var mu sync.Mutex
	down := true
	handler := func(w http.ResponseWriter, r *http.Request) {
		c.add(r)
		mu.Lock()
		defer mu.Unlock()
		if down {
			answer(w, http.StatusServiceUnavailable, model.ExitInfra)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/heartbeat") {
			_, _ = io.WriteString(w, "{}")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
	inFakeTime(t, handler, func(cfg *Config) { spooled(t, cfg, nil) }, func(t *testing.T, a *agent) {
		time.Sleep(4*time.Minute + 10*time.Second) // 1+2+4+8+16+32 and three times 60 s
		want := seconds(1, 2, 4, 8, 16, 32, 60, 60, 60)
		for _, route := range []string{"complete", "poll"} {
			if got := c.gaps(route); !slices.Equal(got, want) {
				t.Errorf("%s: waits %v, want %v", route, got, want)
			}
		}
		// A heartbeat that waited 60 s would let the 45 s lease expire.
		if got := c.gaps("heartbeat"); len(got) != 16 || slices.Max(got) != 15*time.Second {
			t.Errorf("heartbeat: waits %v", got)
		}
		if left := attemptsIn(t, a.cfg.SpoolDir); len(left) != 1 {
			t.Fatalf("spool %v", left)
		}
		mu.Lock()
		down = false
		mu.Unlock()
		time.Sleep(time.Minute)
		if left := attemptsIn(t, a.cfg.SpoolDir); len(left) != 0 {
			t.Fatalf("not delivered: %v", left)
		}
	})
}

func TestWrongTokenBacksOff(t *testing.T) {
	var c calls
	var log lockedBuffer
	inFakeTime(t, func(w http.ResponseWriter, r *http.Request) {
		c.add(r)
		answer(w, http.StatusUnauthorized, model.ExitConfig)
	}, func(cfg *Config) { cfg.Log = newTextLog(&log) }, func(t *testing.T, _ *agent) {
		time.Sleep(5 * time.Minute)
		// After 45 s of refused heartbeats it asks for no more work.
		if got := c.gaps("poll"); !slices.Equal(got, seconds(1, 2, 4, 8, 16)) {
			t.Errorf("poll: waits %v", got)
		}
		if got := c.gaps("heartbeat"); !slices.Equal(got, seconds(15, 15, 15, 15, 16, 32, 60, 60, 60)) {
			t.Errorf("heartbeat: waits %v", got)
		}
	})
	if !strings.Contains(log.String(), "level=ERROR") {
		t.Fatalf("no error in the log: %s", log.String())
	}
}

func TestHungRequestTimesOut(t *testing.T) {
	var c calls
	inFakeTime(t, func(w http.ResponseWriter, r *http.Request) {
		c.add(r)
		<-r.Context().Done() // the connection stays open, without an answer
	}, func(cfg *Config) {
		cfg.HeartbeatEvery = 5 * time.Second // over by the time the request is given up
		spooled(t, cfg, nil)
	}, func(t *testing.T, _ *agent) {
		time.Sleep(3 * time.Minute)
		c.mu.Lock()
		defer c.mu.Unlock()
		for name, limit := range map[string]time.Duration{
			"heartbeat": 10 * time.Second,
			"complete":  10*time.Second + time.Second, // and its first wait
			"poll":      40*time.Second + time.Second,
		} {
			at := c.at[name]
			if len(at) < 2 {
				t.Errorf("%s: %d requests in 3 min", name, len(at))
			} else if gap := at[1].Sub(at[0]); gap > limit {
				t.Errorf("%s: next request after %v, limit %v", name, gap, limit)
			}
		}
	})
}

// Another agent with the same token ends every request for work at once.
func TestEarlyEmptyAnswerIsNotRepeatedAtOnce(t *testing.T) {
	var c calls
	var mu sync.Mutex
	late := false
	inFakeTime(t, func(w http.ResponseWriter, r *http.Request) {
		c.add(r)
		mu.Lock()
		wait := late
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/poll") && wait {
			select {
			case <-time.After(30 * time.Second):
			case <-r.Context().Done():
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}, nil, func(t *testing.T, _ *agent) {
		time.Sleep(21 * time.Second)
		if got := c.gaps("poll"); !slices.Equal(got, seconds(5, 5, 5, 5)) {
			t.Fatalf("waits %v", got)
		}
		mu.Lock()
		late = true
		mu.Unlock()
		time.Sleep(90 * time.Second)
		if got := c.gaps("poll")[4:]; !slices.Equal(got, seconds(5, 30, 30)) {
			t.Fatalf("waits after full requests %v", got)
		}
	})
}

// An upload may take long, but not without progress.
func TestUploadLimitIsAboutProgress(t *testing.T) {
	const size = 1 << 20
	for name, slow := range map[string]bool{"stalled": false, "slow": true} {
		t.Run(name, func(t *testing.T) {
			var c calls
			var mu sync.Mutex
			var received int
			var expect []string
			inFakeTime(t, func(w http.ResponseWriter, r *http.Request) {
				c.add(r)
				if !strings.Contains(r.URL.Path, "/artifacts/") {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				mu.Lock()
				expect = append(expect, r.Header.Get("Expect"))
				mu.Unlock()
				if !slow {
					<-r.Context().Done()
					return
				}
				n := 0
				for buf := make([]byte, 128<<10); ; time.Sleep(20 * time.Second) {
					k, err := io.ReadFull(r.Body, buf)
					n += k
					if err != nil {
						break
					}
				}
				mu.Lock()
				received = n
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			}, func(cfg *Config) { spooled(t, cfg, map[string]string{"big": strings.Repeat("x", size)}) }, func(t *testing.T, a *agent) {
				time.Sleep(5 * time.Minute)
				gaps := c.gaps("big")
				if !slow {
					// 30 s for the limit, plus the growing waits.
					if len(gaps) < 4 || !slices.Equal(gaps[:4], seconds(31, 32, 34, 38)) {
						t.Fatalf("waits %v", gaps)
					}
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if len(gaps) != 0 || received != size || expect[0] != "100-continue" {
					t.Fatalf("repeated %v, received %d, Expect %q", gaps, received, expect)
				}
				if left := attemptsIn(t, a.cfg.SpoolDir); len(left) != 0 {
					t.Fatalf("spool %v", left)
				}
			})
		})
	}
}

// A coordinator that cannot give the code is a fault of the attempt, reported
// after 2 minutes.
func TestDownloadsGiveUp(t *testing.T) {
	var mu sync.Mutex
	var assigned bool
	var began, ended time.Time
	var got model.Outcome
	inFakeTime(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/poll") && !assigned:
			assigned = true
			_ = json.NewEncoder(w).Encode(api.Assignment{Lease: testLease, Job: model.Job{ID: "7", Project: "example", Submitter: "test"}})
		case strings.Contains(r.URL.Path, "/snapshots/"):
			if began.IsZero() {
				began = time.Now()
			}
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(api.Error{Error: strings.Repeat("y", 60<<10), ExitCode: model.ExitInfra})
		case strings.HasSuffix(r.URL.Path, "/complete"):
			ended = time.Now()
			if err := json.Unmarshal(body, &got); err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}, nil, func(t *testing.T, _ *agent) {
		time.Sleep(10 * time.Minute)
		mu.Lock()
		defer mu.Unlock()
		// Tried after 0, 1, 3, 7, 15, 31, 63 and 123 s.
		if got.Cause != model.CauseSync || ended.Sub(began).Round(time.Second) != 123*time.Second {
			t.Fatalf("cause %q after %v", got.Cause, ended.Sub(began))
		}
	})
}

// The coordinator accepts 1 MiB in all.
func TestLongSummaryIsCut(t *testing.T) {
	var mu sync.Mutex
	size := 0
	inFakeTime(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/complete") {
			mu.Lock()
			size = len(body)
			// Only the summary of the job itself is cut.
			var o model.Outcome
			if err := json.Unmarshal(body, &o); err != nil || !strings.Contains(o.Summary, "...\nnot delivered: out/report.xml") ||
				!strings.HasSuffix(o.Summary, "and 80 more") || o.Tests == nil || len(o.Tests.Problems) != model.MaxProblems || o.Tests.Failed != 100 {
				t.Errorf("%v: summary ends with %q", err, o.Summary[max(0, len(o.Summary)-100):])
			}
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}, func(cfg *Config) {
		spooled(t, cfg, nil)
		text := strings.Repeat("\x01", 2<<20) // 6 bytes each in JSON
		o := model.Outcome{Cause: model.CauseCommand, ExitCode: 1, Reason: text, Summary: text, Tests: &model.Tests{Failed: 100}, Tools: map[string]string{}}
		wide := strings.Repeat("<", 1000) // 6 bytes each too, and kept
		for i := range 100 {
			o.Tests.Failures = append(o.Tests.Failures, model.Failure{Package: wide, Test: wide, File: wide, Message: wide})
			o.Tests.Problems = append(o.Tests.Problems, wide)
			o.Tools[strconv.Itoa(i)+wide] = wide
		}
		o.Bound() // as the runner has done
		var missing []string
		for range 100 {
			missing = append(missing, missed("out/report.xml"+text, errors.New(text)))
		}
		must(t, record{Job: "7", Outcome: &o, Missing: missing}.save(filepath.Join(cfg.SpoolDir, testLease)))
	}, func(t *testing.T, _ *agent) {
		time.Sleep(time.Second)
		mu.Lock()
		defer mu.Unlock()
		if size == 0 || size > 1<<20 {
			t.Fatalf("%d bytes", size)
		}
	})
}

// heartbeatInfo decodes the info of a heartbeat, or returns false.
func heartbeatInfo(r *http.Request) (model.NodeInfo, bool) {
	var b api.HeartbeatRequest
	if !strings.HasSuffix(r.URL.Path, "/heartbeat") || json.NewDecoder(r.Body).Decode(&b) != nil {
		return model.NodeInfo{}, false
	}
	return b.Info, true
}

func TestHeartbeatDuringSlowDetection(t *testing.T) {
	c := newCoordinator(t)
	cfg := c.config()
	var mu sync.Mutex
	slow := false
	detecting := make(chan struct{}, 1)
	cfg.Detect = func(ctx context.Context) model.NodeInfo {
		mu.Lock()
		wait := slow
		mu.Unlock()
		if wait {
			detecting <- struct{}{}
			select {
			case <-time.After(5 * time.Second):
			case <-ctx.Done():
			}
		}
		return healthy()
	}
	stop := c.start(cfg)
	eventually(t, "the node", func() bool { return len(c.beats()) > 0 })
	stop()
	mu.Lock()
	slow = true
	mu.Unlock()
	c.start(cfg)
	<-detecting
	before := len(c.beats())
	time.Sleep(time.Second)
	if n := len(c.beats()) - before; n < 20 {
		t.Fatalf("%d heartbeats in 1 s", n)
	}
}

// The coordinator would refuse jobs if every tool looked missing.
func TestNothingIsSentBeforeTheFirstDetection(t *testing.T) {
	var c calls
	inFakeTime(t, func(w http.ResponseWriter, r *http.Request) {
		c.add(r)
		if info, ok := heartbeatInfo(r); ok && len(info.OS) == 0 {
			t.Error("empty information sent")
		}
		w.WriteHeader(http.StatusNoContent)
	}, func(cfg *Config) {
		n := 0
		cfg.Detect = func(ctx context.Context) model.NodeInfo {
			_ = sleep(ctx, 20*time.Second)
			if n++; n == 1 {
				return model.NodeInfo{} // nothing could be read
			}
			return healthy()
		}
	}, func(t *testing.T, _ *agent) {
		time.Sleep(99 * time.Second) // 20 s, one minute, 20 s
		c.mu.Lock()
		if len(c.at) != 0 {
			t.Errorf("requests before the first detection: %v", c.at)
		}
		c.mu.Unlock()
		time.Sleep(2 * time.Second)
		c.mu.Lock()
		defer c.mu.Unlock()
		if len(c.at["heartbeat"]) != 1 || len(c.at["poll"]) != 1 {
			t.Errorf("after it: %v", c.at)
		}
	})
}

// detections returns the waits between detections. unknown names what the nth
// one could not determine.
func detections(t *testing.T, during time.Duration, unknown func(n int) []string) (gaps []time.Duration, last model.NodeInfo) {
	t.Helper()
	var mu sync.Mutex
	var at []time.Time
	inFakeTime(t, func(w http.ResponseWriter, r *http.Request) {
		if info, ok := heartbeatInfo(r); ok {
			mu.Lock()
			last = info
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}, func(cfg *Config) {
		cfg.Detect = func(context.Context) model.NodeInfo {
			mu.Lock()
			defer mu.Unlock()
			at = append(at, time.Now())
			info := healthy()
			info.Tools = map[string]string{"go": "1.27", "gradle": "8.1"}
			for _, name := range unknown(len(at)) {
				if name == "devices" {
					info.Devices = []string{model.Unknown}
					continue
				}
				info.Tools[name] = model.Unknown
			}
			return info
		}
		cfg.Refresh = func(_ context.Context, i model.NodeInfo) model.NodeInfo { i.Load++; return i }
	}, func(*testing.T, *agent) {
		time.Sleep(during)
		mu.Lock()
		defer mu.Unlock()
		for i := 1; i < len(at); i++ {
			gaps = append(gaps, at[i].Sub(at[i-1]).Round(time.Second))
		}
	})
	return gaps, last
}

func minutes(n ...int) []time.Duration {
	out := make([]time.Duration, len(n))
	for i, m := range n {
		out[i] = time.Duration(m) * time.Minute
	}
	return out
}

func TestDetectionSchedule(t *testing.T) {
	// Unknown until the third detection, then hourly: a known version stays.
	gaps, last := detections(t, 2*time.Hour+10*time.Minute, func(n int) []string {
		if n < 3 {
			return []string{"gradle"}
		}
		if n > 3 {
			return []string{"go"}
		}
		return nil
	})
	if !slices.Equal(gaps, minutes(1, 2, 60, 60)) {
		t.Errorf("detections after %v", gaps)
	}
	if last.Tools["go"] != "1.27" || last.Tools["gradle"] != "8.1" {
		t.Errorf("known versions lost: %v", last.Tools)
	}
	if last.Load == 0 {
		t.Error("the changing values were never read again")
	}
}

// A tool that never answers must not keep the node detecting for ever.
func TestDetectionOfWhatStaysUnknown(t *testing.T) {
	gaps, _ := detections(t, 4*time.Hour+10*time.Minute, func(int) []string { return []string{"gradle"} })
	if !slices.Equal(gaps, minutes(1, 2, 4, 8, 16, 32, 60, 60, 60)) {
		t.Errorf("always the same: detections after %v", gaps)
	}
	gaps, _ = detections(t, time.Hour, func(n int) []string {
		switch {
		case n <= 3:
			return []string{"gradle"}
		case n <= 5:
			return []string{"gradle", "devices"}
		}
		return []string{"devices"} // gradle got known
	})
	if !slices.Equal(gaps, minutes(1, 2, 4, 1, 2, 1, 2, 4, 8, 16)) {
		t.Errorf("changing: detections after %v", gaps)
	}
}

func TestKeepKnown(t *testing.T) {
	info := func(devices []string, tools ...string) model.NodeInfo {
		i := healthy()
		i.Devices = devices
		for n := 0; n < len(tools); n += 2 {
			i.Tools[tools[n]] = tools[n+1]
		}
		return i
	}
	unknown := []string{model.Unknown}
	got := keepKnown(info([]string{"ios-simulator"}, "go", "1.27", "php", "8", "old", "1", "bun", model.Unknown),
		info(unknown, "go", model.Unknown, "php", "9", "new", model.Unknown, "bun", model.Unknown))
	want := map[string]string{"go": "1.27", "php": "9", "new": model.Unknown, "bun": model.Unknown}
	if len(got.Tools) != len(want) || !slices.Equal(got.Devices, []string{"ios-simulator"}) {
		t.Fatalf("got %v %v", got.Tools, got.Devices)
	}
	for name, v := range want {
		if got.Tools[name] != v {
			t.Errorf("%s: %q, want %q", name, got.Tools[name], v)
		}
	}
	if u := unknowns(got); !slices.Equal(u, []string{"tool bun", "tool new"}) {
		t.Errorf("unknown: %v", u)
	}
	if got := keepKnown(info(nil), info(unknown)); !slices.Equal(got.Devices, unknown) || !slices.Equal(unknowns(got), []string{"devices"}) {
		t.Errorf("devices %v", got.Devices)
	}
	if got := keepKnown(info([]string{"ios-simulator"}), info(nil)); len(got.Devices) != 0 || len(unknowns(got)) != 0 {
		t.Errorf("devices %v", got.Devices)
	}
}
