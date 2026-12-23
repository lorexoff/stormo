// Package tlsid gives the coordinator an identity, its TLS key, and lets
// clients and nodes connect to that identity only.
package tlsid

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/archive"
)

const fingerprintPrefix = "sha256:"

// ErrFingerprint means that the other side is not the pinned coordinator. The
// connection ended before any request.
var ErrFingerprint = errors.New("the certificate is not the one of the known coordinator: " +
	"either its key was replaced, for example with a new data directory, and this machine needs a new access string, " +
	"or another machine answers in its place; nothing was sent to it")

// KeyName is the file of the private key that LoadOrCreate makes.
const KeyName = "key.pem"

// CertName is the file of the certificate that goes with it.
const CertName = "cert.pem"

// LoadOrCreate reads the certificate in dir, creating it the first time. The
// key is the identity: a lost certificate is made again, a lost key is an error.
// The caller makes sure that dir has one user at a time.
func LoadOrCreate(dir string) (tls.Certificate, error) {
	var none tls.Certificate
	keyFile, certFile := filepath.Join(dir, KeyName), filepath.Join(dir, CertName)
	_, certErr := os.Stat(certFile)
	info, err := os.Stat(keyFile)
	switch {
	case errors.Is(err, fs.ErrNotExist) && errors.Is(certErr, fs.ErrNotExist):
		if err := createKey(keyFile); err != nil {
			return none, err
		}
	case errors.Is(err, fs.ErrNotExist):
		return none, fmt.Errorf("%s is missing: put it back, or remove %s to get a new identity, "+
			"which every client and node must be given", keyFile, certFile)
	case err != nil:
		return none, err
	case info.Mode().Perm()&0o077 != 0:
		return none, fmt.Errorf("other users can access the key in %s (mode %04o): run chmod 600 %s", keyFile, info.Mode().Perm(), keyFile)
	}
	if errors.Is(certErr, fs.ErrNotExist) {
		if err := createCert(keyFile, certFile); err != nil {
			return none, err
		}
	}
	return tls.LoadX509KeyPair(certFile, keyFile)
}

func createKey(path string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}
	return writePEM(path, "PRIVATE KEY", der)
}

// createCert signs a certificate that never expires: clients look at its key.
func createCert(keyFile, certFile string) error {
	b, err := os.ReadFile(keyFile) //nolint:gosec // G304: in the coordinator's data directory
	if err != nil {
		return err
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return fmt.Errorf("%s does not hold a key", keyFile)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return fmt.Errorf("%s: %w", keyFile, err)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return fmt.Errorf("%s does not hold an ECDSA key", keyFile)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "stormo coordinator"},
		NotBefore:    time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:     time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return err
	}
	return writePEM(certFile, "CERTIFICATE", der)
}

func writePEM(path, kind string, der []byte) error {
	return archive.WriteAtomic(path, 0o600, func(w io.Writer) error {
		return pem.Encode(w, &pem.Block{Type: kind, Bytes: der})
	})
}

// Fingerprint names the key of a certificate.
func Fingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	return fingerprintPrefix + hex.EncodeToString(sum[:])
}

func parseFingerprint(s string) ([]byte, error) {
	digits, ok := strings.CutPrefix(s, fingerprintPrefix)
	b, err := hex.DecodeString(digits)
	if !ok || err != nil || len(b) != sha256.Size {
		return nil, errors.New("the fingerprint must be sha256: and 64 hexadecimal digits")
	}
	return b, nil
}

// ServerConfig accepts TLS 1.3 only, and HTTP/1.1 only: there, a request given
// up closes its connection, so the next one never waits on a dead one.
func ServerConfig(cert tls.Certificate) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, NextProtos: []string{"http/1.1"}}
}

// ClientConfig connects only to the coordinator with that fingerprint, whatever
// names and dates its certificate holds. Without a fingerprint the certificate
// must be valid for the name and the authorities of the system.
func ClientConfig(fingerprint string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS13}
	if fingerprint == "" {
		return cfg, nil
	}
	want, err := parseFingerprint(fingerprint)
	if err != nil {
		return nil, err
	}
	// This turns off the usual verification only: VerifyConnection takes its
	// place, on every connection and before anything is sent on it.
	cfg.InsecureSkipVerify = true //nolint:gosec // G402: replaced by the check below
	cfg.VerifyConnection = func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return ErrFingerprint
		}
		shown := Fingerprint(state.PeerCertificates[0])
		if got, err := parseFingerprint(shown); err != nil || !bytes.Equal(got, want) {
			return fmt.Errorf("%w (it shows %s)", ErrFingerprint, shown)
		}
		return nil
	}
	return cfg, nil
}
