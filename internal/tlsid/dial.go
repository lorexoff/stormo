package tlsid

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

// between is how long an address has before the next one is tried beside it.
const between = 250 * time.Millisecond

// NoAddress means that none of several addresses led to the coordinator, and says
// why for each one. Nothing was sent.
type NoAddress struct{ reasons []string }

func (e *NoAddress) Error() string { return strings.Join(e.reasons, "; ") }

// Unwrap makes it a failed dial, as the error of a single address that is dead.
func (e *NoAddress) Unwrap() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: errors.New(e.Error())}
}

// errHandshake has the text of net/http, which does not export its own.
var errHandshake = errors.New("net/http: TLS handshake timeout")

// UseAddresses lets a transport, with a TLSClientConfig of ClientConfig, find the
// coordinator at other addresses than the one in its URL. That one says who the
// coordinator is and comes first; others, asked at each new connection, says only
// where else to try. The first address that proves the identity wins: a wrong one
// can waste time and nothing else. The limit is for all the addresses together; one
// alone has the limits of the transport.
//
// Go does not check a connection that DialTLSContext returns: nobody else may set
// that field.
func UseAddresses(t *http.Transport, limit time.Duration, others func() []string) {
	t.DialTLSContext = func(ctx context.Context, network, coordinator string) (net.Conn, error) {
		addresses := []string{coordinator}
		for _, a := range others() {
			if !slices.Contains(addresses, a) {
				addresses = append(addresses, a)
			}
		}
		if len(addresses) == 1 {
			return prove(ctx, t, network, coordinator, coordinator)
		}
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		return race(ctx, t, network, addresses)
	}
}

// race tries the addresses in order, a new one when the last had its time or as soon
// as one fails. The caller ends ctx, and with it the attempts that lost.
func race(ctx context.Context, t *http.Transport, network string, addresses []string) (net.Conn, error) {
	type result struct {
		i    int
		conn net.Conn
		err  error
	}
	results, over := make(chan result), make(chan struct{})
	defer close(over)
	try := func(i int) {
		conn, err := prove(ctx, t, network, addresses[i], addresses[0])
		select {
		case results <- result{i, conn, err}:
		case <-over:
			if err == nil {
				_ = conn.Close()
			}
		}
	}
	errs := make([]error, len(addresses))
	next := time.NewTimer(0)
	defer next.Stop()
	for started, failed := 0, 0; failed < len(addresses); {
		select {
		case <-next.C:
			if started < len(addresses) {
				go try(started)
				started++
				next.Reset(between)
			}
		case r := <-results:
			if r.err == nil {
				return r.conn, nil
			}
			errs[r.i] = r.err
			failed++
			next.Reset(0)
		}
	}
	// Only at its own address is another identity the user's problem. A told one, such
	// as 10.0.0.5, belongs to somebody else in another network: it counts as no answer.
	var untrusted *tls.CertificateVerificationError
	if errors.Is(errs[0], ErrFingerprint) || errors.As(errs[0], &untrusted) {
		return nil, errs[0]
	}
	reasons := make([]string, len(addresses))
	for i, err := range errs {
		reasons[i] = addresses[i] + ": " + reason(err)
	}
	return nil, &NoAddress{reasons}
}

// prove connects to an address and returns the connection only if the coordinator is
// at its other end: the handshake checks it.
func prove(ctx context.Context, t *http.Transport, network, address, coordinator string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(coordinator)
	if err != nil {
		return nil, err
	}
	cfg := t.TLSClientConfig.Clone()
	// With a pinned key the name proves nothing, and a stranger must not learn it.
	if cfg.ServerName == "" && (address == coordinator || !cfg.InsecureSkipVerify) {
		cfg.ServerName = host
	}
	// As in ServerConfig: with HTTP/2 a dead connection would be used again.
	cfg.NextProtos = []string{"http/1.1"}
	raw, err := t.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	if t.TLSHandshakeTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, t.TLSHandshakeTimeout, errHandshake)
		defer cancel()
	}
	conn := tls.Client(raw, cfg)
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = raw.Close()
		if errors.Is(err, context.DeadlineExceeded) && errors.Is(context.Cause(ctx), errHandshake) {
			return nil, errHandshake
		}
		return nil, err
	}
	return conn, nil
}

// reason is an error without the address, which the caller has said.
func reason(err error) string {
	var (
		name *net.DNSError
		sys  *os.SyscallError
		op   *net.OpError
	)
	switch {
	case errors.Is(err, ErrFingerprint):
		return "another machine answers there"
	case errors.Is(err, context.DeadlineExceeded):
		return "i/o timeout"
	case errors.As(err, &name):
		return name.Err
	case errors.As(err, &sys):
		return sys.Err.Error()
	case errors.As(err, &op):
		return op.Err.Error()
	}
	return err.Error()
}
