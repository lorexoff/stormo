package cli

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/tlsid"
)

func pair(t *testing.T) (cert, key, print string) {
	t.Helper()
	dir := t.TempDir()
	c, err := tlsid.LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem"), tlsid.Fingerprint(c.Leaf)
}

// A renewed certificate is served without a restart; a broken one is not.
func TestOwnCertificateIsReadAgain(t *testing.T) {
	certFile, keyFile, first := pair(t)
	out := &syncBuffer{}
	now := time.Now()
	c, err := newOwnCert(certFile, keyFile, slog.New(slog.NewTextHandler(out, nil)))
	if err != nil {
		t.Fatal(err)
	}
	c.now = func() time.Time { return now }
	shown := func() string {
		got, err := c.get(nil)
		if err != nil {
			t.Fatal(err)
		}
		return tlsid.Fingerprint(got.Leaf)
	}
	if shown() != first {
		t.Fatal("not the certificate of the files")
	}
	replace := func(to, content string) {
		write(t, to, content, 0o600)
		// The clock of the file system can be coarse.
		later := now.Add(time.Hour)
		if err := os.Chtimes(to, later, later); err != nil {
			t.Fatal(err)
		}
	}
	newCert, newKey, second := pair(t)
	replace(certFile, read(t, newCert))
	replace(keyFile, read(t, newKey))
	if shown() != first {
		t.Error("looked again within a minute")
	}
	now = now.Add(time.Minute)
	if shown() != second {
		t.Error("the renewed certificate is not served")
	}
	replace(certFile, "half written")
	for range 3 {
		now = now.Add(time.Minute)
		if shown() != second {
			t.Error("the old certificate is not kept")
		}
	}
	if n := strings.Count(out.String(), "\n"); n != 1 {
		t.Errorf("%d lines:\n%s", n, out)
	}
}

// A key that every user can read is refused, one of a group is shared on
// purpose.
func TestOwnKeyEveryoneCanReadIsRefused(t *testing.T) {
	l := newLocal(t)
	certFile, keyFile, _ := pair(t)
	args := []string{"server", "--listen", "127.0.0.1:0", "--url", "build.example.com:7711", "--tls-cert", certFile, "--tls-key", keyFile}
	if err := os.Chmod(keyFile, 0o644); err != nil {
		t.Fatal(err)
	}
	// Not l.want: a server that starts would run for ever.
	stop := l.started(args...)
	eventually(t, "the refusal", func() bool { return strings.Contains(l.errs.String(), "chmod o-r "+keyFile) })
	if code := stop(); code != model.ExitConfig {
		t.Errorf("exit %d", code)
	}
	if err := os.Chmod(keyFile, 0o640); err != nil {
		t.Fatal(err)
	}
	l.errs.Reset()
	stop = l.started(args...)
	l.listening(filepath.Join(l.app.Home, "server"))
	if code := stop(); code != model.ExitOK {
		t.Errorf("exit %d: %s", code, l.errs)
	}
}
