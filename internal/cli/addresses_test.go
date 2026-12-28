package cli

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/tlsid"
)

// Names that lead nowhere by themselves: a told address of loopback is dropped.
const (
	first  = "192.0.2.10:7711"
	second = "198.51.100.10:7711"
)

// network gives each name of an address a real one of this machine; the others
// refuse. It remembers what was dialled.
type network struct {
	mu      sync.Mutex
	to      map[string]string
	dialled []string
}

func (n *network) set(name, address string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.to == nil {
		n.to = map[string]string{}
	}
	n.to[name] = address
}

func (n *network) dial(ctx context.Context, proto, name string) (net.Conn, error) {
	n.mu.Lock()
	n.dialled = append(n.dialled, name)
	address := n.to[name]
	n.mu.Unlock()
	if address == "" {
		address = "127.0.0.1:1"
	}
	return (&net.Dialer{}).DialContext(ctx, proto, address)
}

// named makes the coordinator of the world answer at first, and tell second.
func (w *world) named() *network {
	n := &network{}
	n.set(first, strings.TrimPrefix(w.url, "https://"))
	w.app.dial = n.dial
	w.configure("https://"+first, "")
	w.core.Tell([]string{second})
	return n
}

// move takes the coordinator from first to second.
func (w *world) move(n *network) {
	n.set(second, strings.TrimPrefix(w.url, "https://"))
	n.set(first, "")
	w.srv.CloseClientConnections()
}

func listed(t *testing.T, dir string) addressList {
	t.Helper()
	var l addressList
	b, err := os.ReadFile(filepath.Join(dir, addressesName))
	if err == nil {
		err = json.Unmarshal(b, &l)
	}
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// otherKey is a machine of somebody else at an address: it counts the connections
// and every byte of a request that reaches it.
func otherKey(t *testing.T) (address string, tried, received *atomic.Int64) {
	t.Helper()
	cert, err := tlsid.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	tried, received = &atomic.Int64{}, &atomic.Int64{}
	go func() {
		for {
			conn, err := l.Accept()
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
	return l.Addr().String(), tried, received
}

func TestAddressesAreLearnedAndUsed(t *testing.T) {
	w := newWorld(t)
	n := w.named()
	file := filepath.Join(w.app.Home, addressesName)
	config := read(t, filepath.Join(w.app.Home, "config.yaml"))

	w.want(model.ExitOK, "status")
	private(t, file)
	if l := listed(t, w.app.Home); l.Coordinator != fingerprint || !slices.Equal(l.Addresses, []string{second}) {
		t.Errorf("learned %+v", l)
	}
	before, _ := os.Stat(file)
	w.want(model.ExitOK, "status")
	if after, _ := os.Stat(file); !os.SameFile(before, after) {
		t.Error("written again with nothing new")
	}

	w.move(n)
	w.want(model.ExitOK, "status")
	if got := read(t, filepath.Join(w.app.Home, "config.yaml")); got != config {
		t.Errorf("the configuration changed:\n%s", got)
	}

	// A list of another coordinator, a damaged one and one of loopback count as none.
	good := read(t, file)
	for name, content := range map[string]string{
		"another coordinator": strings.Replace(good, fingerprint, "sha256:"+strings.Repeat("0", 64), 1),
		"damaged":             good[:len(good)/2],
		"loopback":            strings.Replace(good, second, strings.TrimPrefix(w.url, "https://"), 1),
	} {
		write(t, file, content, 0o600)
		if code := w.run("status"); code != model.ExitInfra {
			t.Errorf("%s: exit %d\n%s", name, code, w.errs)
		}
	}
}

// A header cannot move who the coordinator is, and nothing of a request reaches a
// machine that does not prove it.
func TestClientSendsNothingBeforeTheKeyIsProved(t *testing.T) {
	w := newWorld(t)
	n := w.named()
	thief, tried, received := otherKey(t)
	config := read(t, filepath.Join(w.app.Home, "config.yaml"))
	w.want(model.ExitOK, "status") // learns second

	// At a told address it is no answer: the other one is used, or the job runs here.
	n.set(second, thief)
	w.want(model.ExitOK, "status")
	n.set(first, "")
	w.want(model.ExitOK, "run", "lint")
	contains(t, w.errs.String(), "the coordinator does not answer: "+first+": connection refused; "+
		second+": another machine answers there", "running on this machine")
	if strings.Contains(w.errs.String(), "https://") {
		t.Errorf("an address said twice:\n%s", w.errs)
	}

	// At the address of the configuration it is an error, unless another proves it.
	n.set(first, thief)
	n.set(second, "")
	w.want(model.ExitConfig, "status")
	n.set(second, strings.TrimPrefix(w.url, "https://"))
	w.want(model.ExitOK, "status")

	if tried.Load() < 2 || received.Load() != 0 {
		t.Errorf("tried %d times, received %d bytes", tried.Load(), received.Load())
	}
	if got := read(t, filepath.Join(w.app.Home, "config.yaml")); got != config {
		t.Errorf("the configuration changed:\n%s", got)
	}
}

func TestConnectWithOtherAddresses(t *testing.T) {
	w := newWorld(t)
	n := &network{}
	n.set(second, strings.TrimPrefix(w.url, "https://"))
	w.app.dial = n.dial
	access := tlsid.Access{Host: first, Also: second, Fingerprint: fingerprint, Secret: "wrong"}

	w.want(model.ExitConfig, "connect", "--replace", access.String())
	if _, err := os.Stat(filepath.Join(w.app.Home, addressesName)); err == nil {
		t.Error("written for a coordinator that refused")
	}
	access.Secret = "api-token"
	w.want(model.ExitOK, "connect", "--replace", access.String())
	if l := listed(t, w.app.Home); !slices.Equal(l.Addresses, []string{second}) {
		t.Errorf("learned %+v", l)
	}
	contains(t, read(t, filepath.Join(w.app.Home, "config.yaml")), "coordinator: https://"+first)
	w.want(model.ExitOK, "status")

	// Another coordinator: the list of the old one is not tried.
	access = tlsid.Access{Host: "203.0.113.10:7711", Fingerprint: "sha256:" + strings.Repeat("0", 64), Secret: "api-token"}
	n.dialled = nil
	w.want(model.ExitInfra, "connect", "--replace", access.String())
	if !slices.Equal(n.dialled, []string{"203.0.113.10:7711"}) {
		t.Errorf("dialled %v", n.dialled)
	}
}

func TestJoinWithOtherAddresses(t *testing.T) {
	w := newWorld(t)
	n, access := w.newNode("n1")
	net := &network{}
	thief, tried, received := otherKey(t)
	net.set(first, thief)
	net.set(second, strings.TrimPrefix(w.url, "https://"))
	n.app.dial = net.dial
	access.Host, access.Also = first, second
	base := filepath.Join(n.app.Home, "agent")
	cfg, err := n.app.join(context.Background(), base, access.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Coordinator != "https://"+first || cfg.Fingerprint != fingerprint || !w.registered(cfg.Token) {
		t.Errorf("%+v", cfg)
	}
	if l := listed(t, base); l.Coordinator != fingerprint || !slices.Equal(l.Addresses, []string{second}) {
		t.Errorf("kept %+v", l)
	}
	if _, err := os.Stat(filepath.Join(n.app.Home, addressesName)); err == nil {
		t.Error("the list of the node is in the place of the client's")
	}
	_ = n.run("doctor")
	contains(t, n.out.String(), "https://"+first+" answers, at "+strings.TrimPrefix(w.url, "https://"))
	if tried.Load() == 0 || received.Load() != 0 {
		t.Errorf("tried %d times, received %d bytes", tried.Load(), received.Load())
	}
}

// The address dies while the code goes: the upload goes on at the other one.
func TestUploadSurvivesAChangeOfAddress(t *testing.T) {
	for name, files := range map[string]int{"files": 8, "one large file": 1} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.agent("n1")
			n := w.named()
			w.noisy(files)
			var once sync.Once
			w.onUpload(func(_ int64, rw http.ResponseWriter, r *http.Request, real http.Handler) {
				cut := false
				once.Do(func() { cut = true })
				if !cut {
					real.ServeHTTP(rw, r)
					return
				}
				// Less than the first whole file.
				r.Body = io.NopCloser(io.MultiReader(io.LimitReader(r.Body, 10), iotest.ErrReader(io.ErrUnexpectedEOF)))
				real.ServeHTTP(httptest.NewRecorder(), r)
				n.set(second, strings.TrimPrefix(w.url, "https://"))
				n.set(first, "")
				panic(http.ErrAbortHandler)
			})
			w.want(model.ExitOK, "run", "lint")
			contains(t, w.errs.String(), "going on with the last", "job 1: lint queued")
			if !slices.Contains(n.dialled, second) {
				t.Errorf("dialled %v", n.dialled)
			}
		})
	}
}

func TestUploadGivesUpAfterTwoEmptyRounds(t *testing.T) {
	w := newWorld(t)
	w.agent("n1")
	w.noisy(1)
	streams := 0
	w.onUpload(func(_ int64, _ http.ResponseWriter, r *http.Request, real http.Handler) {
		streams++
		r.Body = io.NopCloser(io.MultiReader(io.LimitReader(r.Body, 10), iotest.ErrReader(io.ErrUnexpectedEOF)))
		real.ServeHTTP(httptest.NewRecorder(), r)
		panic(http.ErrAbortHandler)
	})
	w.configure(w.url, "fallback: never\n")
	w.want(model.ExitInfra, "run", "lint")
	if streams != 2 {
		t.Errorf("%d streams", streams)
	}
}

func TestDoctorSaysWhichAddressAnswers(t *testing.T) {
	w := newWorld(t)
	n := w.named()
	real := strings.TrimPrefix(w.url, "https://")
	if got := w.doctor(model.ExitOK); strings.Contains(got["client.coordinator"][1], ", at ") {
		t.Errorf("one address: %s", got["client.coordinator"][1])
	}
	if _, err := os.Stat(filepath.Join(w.app.Home, addressesName)); err == nil {
		t.Error("doctor changes nothing")
	}
	w.want(model.ExitOK, "status")
	w.move(n)
	status(t, w.doctor(model.ExitOK), "client.coordinator", "ok", "https://"+first+" answers, at "+real)
	n.set(second, "")
	status(t, w.doctor(model.ExitConfig), "client.coordinator", "fail",
		first+": connection refused; "+second+": connection refused")
}

func TestToldAddresses(t *testing.T) {
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 7711}
	urls := []string{"a.example:1"}
	// Loopback is dropped by the server: with it only --url is told.
	got := tlsid.Tellable(told(t.Context(), urls, "127.0.0.1:0", addr))
	if !slices.Equal(got, urls) {
		t.Errorf("loopback: %v", got)
	}
	got = told(t.Context(), urls, "192.0.2.7:0", addr)
	if !slices.Equal(got, []string{"a.example:1", "192.0.2.7:7711"}) {
		t.Errorf("one address: %v", got)
	}
}

func TestServerTakesSeveralAddresses(t *testing.T) {
	l := newLocal(t)
	data := filepath.Join(l.app.Home, "server")
	stop := l.started("server", "--listen", "127.0.0.1:0", "--url", "a.example:1,b.example:2,a.example:1")
	got := l.listening(data)
	stop()
	if got.Host != "a.example:1" || got.Also != "b.example:2" {
		t.Errorf("%+v", got)
	}
	l.want(model.ExitConfig, "server", "--url", "a.example:1,nothing")
	contains(t, l.errs.String(), `"nothing"`)
}
