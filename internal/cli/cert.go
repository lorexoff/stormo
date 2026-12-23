package cli

import (
	"crypto/tls"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"
)

// loadOwn reads the user's certificate. A key of a group is shared on purpose,
// as certbot and its like do; one that every user can read is not a key.
func loadOwn(certFile, keyFile string) (tls.Certificate, error) {
	info, err := os.Stat(keyFile) //nolint:gosec // G703: the user names the file
	if err != nil {
		return tls.Certificate{}, err
	}
	if info.Mode().Perm()&0o004 != 0 {
		return tls.Certificate{}, fmt.Errorf("every user of this machine can read the key in %s (mode %04o): run chmod o-r %s",
			keyFile, info.Mode().Perm(), keyFile)
	}
	return tls.LoadX509KeyPair(certFile, keyFile)
}

// ownCert serves the user's certificate and reads it again when its files have
// changed, so that a renewal needs no restart.
type ownCert struct {
	certFile, keyFile string
	log               *slog.Logger
	now               func() time.Time // changed by tests only

	mu     sync.Mutex
	cert   *tls.Certificate
	read   string // the files as last read, whether that worked or not
	looked time.Time
}

func newOwnCert(certFile, keyFile string, log *slog.Logger) (*ownCert, error) {
	o := &ownCert{certFile: certFile, keyFile: keyFile, log: log, now: time.Now, read: stamp(certFile, keyFile)}
	cert, err := loadOwn(certFile, keyFile)
	o.cert = &cert
	return o, err
}

// stamp changes when a file or what a link points to does.
func stamp(paths ...string) string {
	s := ""
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil {
			s += fmt.Sprint(info.ModTime().UnixNano(), info.Size(), info.Mode())
		}
		s += ";"
	}
	return s
}

// get is tls.Config.GetCertificate.
func (o *ownCert) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if now := o.now(); now.Sub(o.looked).Abs() >= time.Minute {
		o.looked = now
		if found := stamp(o.certFile, o.keyFile); found != o.read {
			o.read = found
			if cert, err := loadOwn(o.certFile, o.keyFile); err != nil {
				o.log.Error("the new certificate is not usable, the old one stays", "err", err)
			} else {
				o.cert = &cert
			}
		}
	}
	return o.cert, nil
}
