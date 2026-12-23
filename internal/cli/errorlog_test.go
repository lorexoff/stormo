package cli

import (
	"io"
	"log"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Anybody who reaches the port can fail handshakes: they are counted, and
// told about once in a while.
func TestRefusedHandshakesDoNotFillTheLog(t *testing.T) {
	out := &syncBuffer{}
	h := &handshakeLog{log: slog.New(slog.NewTextHandler(out, nil)), every: 200 * time.Millisecond}
	l := log.New(h, "", 0)
	for range 3000 {
		l.Printf("http: TLS handshake error from %s: %s", "1.2.3.4:5", "EOF")
	}
	if n := strings.Count(out.String(), "\n"); n != 1 {
		t.Fatalf("%d lines:\n%s", n, out)
	}
	// The others are told about later, without another failure.
	eventually(t, "the count", func() bool { return strings.Contains(out.String(), "refused=2999") })
	out.Reset()
	l.Printf("http: TLS handshake error from 1.2.3.4:5: \n\x1b[31m%s", strings.Repeat("x", 4000))
	h.flush()
	got := out.String()
	if strings.Count(got, "\n") != 1 || len(got) > 500 || strings.Contains(got, "\x1b") || !strings.Contains(got, "1.2.3.4:5") {
		t.Errorf("what the client chose: %q", got)
	}
	// Other lines a stranger can cause, here by using up the descriptors, and a
	// handshake that offers as protocol the text of a panic.
	out.Reset()
	for range 100 {
		l.Printf("http: Accept error: accept tcp 127.0.0.1:7711: too many open files; retrying in 1s")
		l.Printf("http: TLS handshake error from 1.2.3.4:5: unsupported protocols (%q)", "http: panic serving")
	}
	h.flush()
	if n := strings.Count(out.String(), "\n"); n > 4 {
		t.Errorf("%d lines:\n%s", n, out)
	}
	contains(t, out.String(), "Accept error")
	out.Reset()
	l.Print("http: panic serving 1.2.3.4:5: boom\ngoroutine 7\n" + strings.Repeat("y", 4000) + "end")
	contains(t, out.String(), "panic serving", "boom", "goroutine 7", "yyyend")
}

// The same with the server as it is wired: plain connections that fail the handshake.
func TestServerCountsRefusedHandshakes(t *testing.T) {
	l := newLocal(t)
	stop := l.started("server", "--listen", "127.0.0.1:0")
	host := l.listening(filepath.Join(l.app.Home, "server")).Host
	for range 50 {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", host)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(conn, "junk\r\n\r\n")
		_, _ = io.Copy(io.Discard, conn) // until the server gave up on it
		_ = conn.Close()
	}
	stop()
	n := 0
	for line := range strings.Lines(l.errs.String()) {
		if strings.Contains(line, "TLS handshake") {
			n++
		}
	}
	if n > 2 {
		t.Errorf("%d lines about handshakes:\n%s", n, l.errs)
	}
	contains(t, l.errs.String(), "refused=49")
}
