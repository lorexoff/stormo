package cli

import (
	"log/slog"
	"strings"
	"sync"
	"time"
)

const (
	handshakeError = "http: TLS handshake error from "
	panicError     = "http: panic serving "
)

// handshakeLog is the error log of the server, without flags: its lines start
// with their text. A stranger can cause many of them, a failed handshake needing
// no token and not even TLS, so they are counted and told about once per every
// at most. Only a panic is a defect of ours, and stays whole.
type handshakeLog struct {
	log   *slog.Logger // it quotes what the client chose
	every time.Duration

	mu                sync.Mutex
	handshakes, other counted
}

// counted are the lines of a kind not told about yet.
type counted struct {
	n     int
	last  string
	told  time.Time
	timer *time.Timer // set while some are waiting
}

func (h *handshakeLog) Write(p []byte) (int, error) {
	line := strings.TrimSuffix(string(p), "\n")
	if strings.HasPrefix(line, panicError) {
		h.log.Error("a request panicked", "err", line)
		return len(p), nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	c, msg := &h.other, "errors of the HTTP server"
	if reason, ok := strings.CutPrefix(line, handshakeError); ok {
		c, msg, line = &h.handshakes, "TLS handshakes refused", reason
	}
	c.n++
	c.last = cutText(line, 200)
	switch wait := h.every - time.Since(c.told); {
	case c.timer != nil:
	case wait <= 0:
		h.tell(c, msg)
	default:
		c.timer = time.AfterFunc(wait, h.flush)
	}
	return len(p), nil
}

// flush tells about what is left, also before the server ends.
func (h *handshakeLog) flush() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.tell(&h.handshakes, "TLS handshakes refused")
	h.tell(&h.other, "errors of the HTTP server")
}

func (h *handshakeLog) tell(c *counted, msg string) {
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	if c.n == 0 {
		return
	}
	count := "count"
	if c == &h.handshakes {
		count = "refused"
	}
	h.log.Warn(msg, count, c.n, "last", c.last)
	c.n, c.told = 0, time.Now()
}

// cutText keeps the start of a text, as valid UTF-8.
func cutText(s string, limit int) string { return strings.ToValidUTF8(s[:min(len(s), limit)], "") }
