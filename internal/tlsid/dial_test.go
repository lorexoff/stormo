package tlsid

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

const (
	first  = "192.0.2.10:7711" // the address in the URL
	second = "198.51.100.10:7711"
	third  = "build.local:7711"
)

// network is some addresses in memory, each with its way to answer.
type network struct {
	answers map[string]func(ctx context.Context) (net.Conn, error)

	mu     sync.Mutex
	dialed []string
	open   int // connections that this side has not closed
}

type counted struct {
	net.Conn
	once sync.Once
	n    *network
}

func (c *counted) Close() error {
	c.once.Do(func() { c.n.mu.Lock(); c.n.open--; c.n.mu.Unlock() })
	return c.Conn.Close()
}

func (n *network) dial(ctx context.Context, _, address string) (net.Conn, error) {
	n.mu.Lock()
	n.dialed = append(n.dialed, address)
	n.mu.Unlock()
	conn, err := n.answers[address](ctx)
	if err != nil {
		return nil, err
	}
	n.mu.Lock()
	n.open++
	n.mu.Unlock()
	return &counted{Conn: conn, n: n}, nil
}

func (n *network) stillOpen() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.open
}

func dialError(err error) error { return &net.OpError{Op: "dial", Net: "tcp", Err: err} }

// dead never answers. Alone it has the 3 s of the dialer of a client.
func dead(ctx context.Context) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	<-ctx.Done()
	return nil, dialError(os.ErrDeadlineExceeded) // "i/o timeout", as net says it
}

func refused(context.Context) (net.Conn, error) {
	return nil, dialError(os.NewSyscallError("connect", syscall.ECONNREFUSED))
}

func unknown(context.Context) (net.Conn, error) {
	return nil, dialError(&net.DNSError{Err: "no such host", Name: "build.local", IsNotFound: true})
}

// pipe has a small buffer in each direction, as a network has: a client that refuses
// a certificate says so while the server is still writing.
func pipe() (near, far net.Conn) {
	near, a := net.Pipe()
	b, far := net.Pipe()
	pump := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		_, _ = dst.Close(), src.Close()
	}
	go pump(a, b)
	go pump(b, a)
	return near, far
}

// silent accepts the connection and says nothing.
func silent(context.Context) (net.Conn, error) {
	near, _ := net.Pipe()
	return near, nil
}

// machine serves requests with a configuration, and tells their addresses apart.
type machine struct {
	conns    chan net.Conn
	mu       sync.Mutex
	requests int
	names    []string // asked in the greetings
}

func (m *machine) Accept() (net.Conn, error) {
	if c, ok := <-m.conns; ok {
		return c, nil
	}
	return nil, net.ErrClosed
}
func (m *machine) Close() error   { return nil }
func (m *machine) Addr() net.Addr { return &net.UnixAddr{} }

func (m *machine) answer(ctx context.Context) (net.Conn, error) {
	near, far := pipe()
	select {
	case m.conns <- far:
		return near, nil
	case <-ctx.Done():
		_, _ = near.Close(), far.Close()
		return nil, ctx.Err()
	}
}

func (m *machine) got() (int, []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests, m.names
}

// late is a way to answer that takes its time.
func late(d time.Duration, answer func(context.Context) (net.Conn, error)) func(context.Context) (net.Conn, error) {
	return func(ctx context.Context) (net.Conn, error) {
		select {
		case <-time.After(d):
			return answer(ctx)
		case <-ctx.Done():
			return nil, dialError(os.ErrDeadlineExceeded)
		}
	}
}

func newMachine(t *testing.T, cert tls.Certificate) *machine {
	m := &machine{conns: make(chan net.Conn)}
	cfg := ServerConfig(cert)
	cfg.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.names = append(m.names, hello.ServerName)
		return nil, nil
	}
	srv := &http.Server{ReadHeaderTimeout: time.Minute, ErrorLog: log.New(io.Discard, "", 0),
		Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) { m.mu.Lock(); m.requests++; m.mu.Unlock() })}
	go func() { _ = srv.Serve(tls.NewListener(m, cfg)) }()
	t.Cleanup(func() { close(m.conns); _ = srv.Close() })
	return m
}

// transport is as clients and nodes make it.
func (n *network) transport(cfg *tls.Config) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = cfg
	transport.DialContext = n.dial
	return transport
}

// ask sends a request with a secret in its header and in its body, and returns how
// long the answer took.
func ask(t *testing.T, transport *http.Transport, coordinator string) (time.Duration, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "POST", "https://"+coordinator+"/", strings.NewReader("code"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer token")
	start := time.Now()
	res, err := (&http.Client{Transport: transport}).Do(req)
	if err == nil {
		_ = res.Body.Close()
	}
	return time.Since(start), err
}

type answers = map[string]func(context.Context) (net.Conn, error)

// inFakeTime runs a test with a clock that jumps. A goroutine left behind fails it.
func inFakeTime(t *testing.T, name string, test func(t *testing.T)) {
	t.Run(name, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			test(t)
			time.Sleep(10 * time.Second) // goodbyes of TLS that nobody reads
		})
	})
}

func TestTheFirstAddressThatProvesTheIdentityWins(t *testing.T) {
	cert, fingerprint := create(t, t.TempDir())
	otherCert, _ := create(t, t.TempDir())
	for name, test := range map[string]struct {
		bad  func(context.Context) (net.Conn, error) // nil: the machine with another key
		wait time.Duration
	}{
		"dead": {dead, between}, "silent": {silent, between}, "refused": {refused, 0}, "unknown name": {unknown, 0}, "other key": {nil, 0},
	} {
		inFakeTime(t, name, func(t *testing.T) {
			good, stranger := newMachine(t, cert), newMachine(t, otherCert)
			if test.bad == nil {
				test.bad = stranger.answer
			}
			n := &network{answers: answers{first: test.bad, second: test.bad, third: good.answer}}
			transport := n.transport(client(t, fingerprint))
			UseAddresses(transport, 3*time.Second, func() []string { return []string{first, second, third, third} })
			took, err := ask(t, transport, first)
			if err != nil || took != 2*test.wait {
				t.Errorf("answered in %s, want %s: %v", took, 2*test.wait, err)
			}
			synctest.Wait()
			if want := []string{first, second, third}; !slices.Equal(n.dialed, want) {
				t.Errorf("dialed %q", n.dialed)
			}
			if open := n.stillOpen(); open != 1 {
				t.Errorf("%d connections open, want that of the winner", open)
			}
			if requests, _ := good.got(); requests != 1 {
				t.Errorf("the coordinator got %d requests", requests)
			}
			if requests, _ := stranger.got(); requests != 0 {
				t.Error("another machine got the request")
			}
			transport.CloseIdleConnections()
		})
	}
}

func TestAnAddressThatAnswersLateIsClosed(t *testing.T) {
	cert, fingerprint := create(t, t.TempDir())
	inFakeTime(t, "late", func(t *testing.T) {
		good := newMachine(t, cert)
		// It takes no notice of the end of the others, as a connection just made.
		deaf := func(context.Context) (net.Conn, error) {
			time.Sleep(time.Second)
			return good.answer(context.Background())
		}
		n := &network{answers: answers{first: deaf, second: late(100*time.Millisecond, good.answer)}}
		transport := n.transport(client(t, fingerprint))
		UseAddresses(transport, 3*time.Second, func() []string { return []string{second} })
		if took, err := ask(t, transport, first); err != nil || took != between+100*time.Millisecond {
			t.Errorf("%s, %v", took, err)
		}
		time.Sleep(10 * time.Second)
		if open := n.stillOpen(); open != 1 {
			t.Errorf("%d connections open, want 1", open)
		}
		transport.CloseIdleConnections()
	})
}

// Eight that prove the identity in the same instant: some do before they hear that
// another one won.
func TestOneWinnerIsKept(t *testing.T) {
	cert, fingerprint := create(t, t.TempDir())
	inFakeTime(t, "together", func(t *testing.T) {
		good := newMachine(t, cert)
		for range 20 {
			n := &network{answers: answers{}}
			var all []string
			for i := range MaxHosts {
				a := string(rune('a'+i)) + ":1"
				all = append(all, a)
				n.answers[a] = late(2*time.Second-time.Duration(i)*between, good.answer)
			}
			transport := n.transport(client(t, fingerprint))
			UseAddresses(transport, 3*time.Second, func() []string { return all })
			if _, err := ask(t, transport, all[0]); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if open := n.stillOpen(); open != 1 {
				t.Fatalf("%d connections open, want 1", open)
			}
			transport.CloseIdleConnections()
		}
	})
}

// The list is read at each new connection, and the first address that is good again
// is used again.
func TestAddressesAreReadAtEachConnection(t *testing.T) {
	cert, fingerprint := create(t, t.TempDir())
	inFakeTime(t, "list", func(t *testing.T) {
		good := newMachine(t, cert)
		n := &network{answers: answers{first: refused, second: good.answer, third: good.answer}}
		transport := n.transport(client(t, fingerprint))
		list := []string{second}
		transport.DialContext = nil
		UseAddresses(transport, 3*time.Second, func() []string { return list })
		transport.DialContext = n.dial // as tests of the agent do, after it is made
		for _, change := range []func(){
			func() {},
			func() { list = []string{third} },
			func() { n.answers[first] = good.answer },
		} {
			change()
			if _, err := ask(t, transport, first); err != nil {
				t.Error(err)
			}
			transport.CloseIdleConnections()
			synctest.Wait()
		}
		if want := []string{first, second, first, third, first}; !slices.Equal(n.dialed, want) {
			t.Errorf("dialed %q, want %q", n.dialed, want)
		}
	})
}

func TestNoAddressSaysWhyForEach(t *testing.T) {
	_, fingerprint := create(t, t.TempDir())
	otherCert, _ := create(t, t.TempDir())
	inFakeTime(t, "told", func(t *testing.T) {
		stranger := newMachine(t, otherCert)
		n := &network{answers: answers{first: dead, second: stranger.answer, third: unknown, "a:1": refused, "b:1": silent}}
		transport := n.transport(client(t, fingerprint))
		UseAddresses(transport, 3*time.Second, func() []string { return []string{second, third, "a:1", "b:1"} })
		took, err := ask(t, transport, first)
		var none *NoAddress
		if !errors.As(err, &none) || took != 3*time.Second {
			t.Fatalf("after %s: %v", took, err)
		}
		const want = "192.0.2.10:7711: i/o timeout; 198.51.100.10:7711: another machine answers there; " +
			"build.local:7711: no such host; a:1: connection refused; b:1: i/o timeout"
		if none.Error() != want {
			t.Errorf("got  %s\nwant %s", none, want)
		}
		// The key of a stranger at a told address must not stop the local fallback.
		if errors.Is(err, ErrFingerprint) {
			t.Error("it counts as another identity of the coordinator")
		}
		if op := (*net.OpError)(nil); !errors.As(err, &op) || op.Op != "dial" {
			t.Error("it does not say that nothing was sent")
		}
		synctest.Wait()
		if open := n.stillOpen(); open != 0 {
			t.Errorf("%d connections open", open)
		}
	})
	inFakeTime(t, "its own", func(t *testing.T) {
		stranger := newMachine(t, otherCert)
		n := &network{answers: answers{first: stranger.answer, second: dead}}
		transport := n.transport(client(t, fingerprint))
		UseAddresses(transport, 3*time.Second, func() []string { return []string{second} })
		if _, err := ask(t, transport, first); !errors.Is(err, ErrFingerprint) {
			t.Errorf("another key at the address of the coordinator: %v", err)
		}
	})
}

// One address must behave as it does without UseAddresses, in its texts and times too.
func TestOneAddressIsAsBefore(t *testing.T) {
	cert, fingerprint := create(t, t.TempDir())
	otherCert, _ := create(t, t.TempDir())
	for name, answer := range map[string]func(context.Context) (net.Conn, error){
		"dead": dead, "silent": silent, "refused": refused, "unknown name": unknown, "other key": nil, "good": nil,
		"slow": late(8*time.Second, silent), // more than the limit for several
	} {
		inFakeTime(t, name, func(t *testing.T) {
			switch name {
			case "good":
				answer = newMachine(t, cert).answer
			case "other key":
				answer = newMachine(t, otherCert).answer
			}
			var texts [2]string
			var times [2]time.Duration
			for i := range 2 {
				n := &network{answers: answers{first: answer}}
				transport := n.transport(client(t, fingerprint))
				if i == 1 {
					UseAddresses(transport, 3*time.Second, func() []string { return []string{first} })
				}
				took, err := ask(t, transport, first)
				if err != nil {
					texts[i] = err.Error()
				}
				times[i] = took
				transport.CloseIdleConnections()
				synctest.Wait()
				if open := n.stillOpen(); open != 0 {
					t.Errorf("%d connections open", open)
				}
			}
			if texts[0] != texts[1] || times[0] != times[1] || (name == "good") != (texts[0] == "") {
				t.Errorf("before, in %s: %s\nnow, in %s: %s", times[0], texts[0], times[1], texts[1])
			}
		})
	}
}

// What a stranger reads after the greeting is nothing: no token, no code of a join.
func TestAStrangerReadsNothing(t *testing.T) {
	_, fingerprint := create(t, t.TempDir())
	otherCert, _ := create(t, t.TempDir())
	inFakeTime(t, "bytes", func(t *testing.T) {
		read := make(chan int, 2)
		names := make(chan string, 2)
		stranger := func(context.Context) (net.Conn, error) {
			near, far := pipe()
			go func() {
				cfg := ServerConfig(otherCert)
				cfg.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
					names <- hello.ServerName
					if !slices.Equal(hello.SupportedProtos, []string{"http/1.1"}) {
						t.Errorf("the greeting offers %q", hello.SupportedProtos)
					}
					return nil, nil
				}
				b, _ := io.ReadAll(tls.Server(far, cfg))
				read <- len(b)
				_ = far.Close()
			}()
			return near, nil
		}
		const own = "build.example.com:7711"
		n := &network{answers: answers{own: stranger, second: stranger}}
		transport := n.transport(client(t, fingerprint))
		UseAddresses(transport, 3*time.Second, func() []string { return []string{second} })
		if _, err := ask(t, transport, own); !errors.Is(err, ErrFingerprint) {
			t.Error(err)
		}
		if a, b := <-read, <-read; a+b != 0 {
			t.Errorf("strangers read %d and %d bytes", a, b)
		}
		if a, b := <-names, <-names; a != "build.example.com" || b != "" {
			t.Errorf("asked for %q at its own address, and for %q at another one", a, b)
		}
	})
}

// With a certificate that the system trusts, the name is that of the coordinator
// wherever it is found.
func TestATrustedCertificateIsForTheNameOfTheCoordinator(t *testing.T) {
	const own, told = "build.example.com:443", "other.example.com:443"
	right, wrong := signed(t, "build.example.com"), signed(t, "other.example.com")
	trust := func() *tls.Config {
		cfg := client(t, "")
		cfg.RootCAs = x509.NewCertPool()
		cfg.RootCAs.AddCert(right.Leaf)
		cfg.RootCAs.AddCert(wrong.Leaf)
		return cfg
	}
	inFakeTime(t, "right", func(t *testing.T) {
		good := newMachine(t, right)
		n := &network{answers: answers{own: refused, told: good.answer}}
		transport := n.transport(trust())
		UseAddresses(transport, 3*time.Second, func() []string { return []string{told} })
		if _, err := ask(t, transport, own); err != nil {
			t.Error(err)
		}
		if _, names := good.got(); !slices.Equal(names, []string{"build.example.com"}) {
			t.Errorf("asked for %q", names)
		}
		transport.CloseIdleConnections()
	})
	var untrusted *tls.CertificateVerificationError
	inFakeTime(t, "wrong at a told address", func(t *testing.T) {
		stranger := newMachine(t, wrong)
		n := &network{answers: answers{own: refused, told: stranger.answer}}
		transport := n.transport(trust())
		UseAddresses(transport, 3*time.Second, func() []string { return []string{told} })
		_, err := ask(t, transport, own)
		if err == nil || errors.As(err, &untrusted) || !strings.Contains(err.Error(), told+": tls: failed to verify certificate") {
			t.Error(err)
		}
		if requests, _ := stranger.got(); requests != 0 {
			t.Error("another machine got the request")
		}
	})
	inFakeTime(t, "wrong at its own", func(t *testing.T) {
		n := &network{answers: answers{own: newMachine(t, wrong).answer, told: refused}}
		transport := n.transport(trust())
		UseAddresses(transport, 3*time.Second, func() []string { return []string{told} })
		if _, err := ask(t, transport, own); !errors.As(err, &untrusted) {
			t.Error(err)
		}
	})
}

// signed makes a certificate for a name, valid at the time of the false clock too.
func signed(t *testing.T, name string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{name},
		NotBefore: time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(2999, 1, 1, 0, 0, 0, 0, time.UTC)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}
