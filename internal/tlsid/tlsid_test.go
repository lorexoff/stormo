package tlsid

import (
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func create(t *testing.T, dir string) (tls.Certificate, string) {
	t.Helper()
	cert, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	return cert, Fingerprint(cert.Leaf)
}

func TestIdentityLastsAsLongAsItsKey(t *testing.T) {
	dir := t.TempDir()
	_, first := create(t, dir)
	if len(first) != len("sha256:")+64 || !strings.HasPrefix(first, "sha256:") {
		t.Fatalf("fingerprint %q", first)
	}
	key, crt := filepath.Join(dir, "key.pem"), filepath.Join(dir, "cert.pem")
	for _, f := range []string{key, crt} {
		if info, err := os.Stat(f); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", f, info, err)
		}
	}
	if _, again := create(t, dir); again != first {
		t.Error("another identity after a restart")
	}
	// As after a crash between the two files: the key is the identity.
	if err := os.Remove(crt); err != nil {
		t.Fatal(err)
	}
	if _, again := create(t, dir); again != first {
		t.Error("another identity for the same key")
	}
	if _, other := create(t, t.TempDir()); other == first {
		t.Error("two coordinators with the same identity")
	}

	if err := os.Chmod(key, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreate(dir); err == nil || !strings.Contains(err.Error(), "chmod 600 "+key) {
		t.Errorf("key readable by others: %v", err)
	}
	// A new key would be a new identity: only the user can want that.
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreate(dir); err == nil || !strings.Contains(err.Error(), "key.pem") {
		t.Errorf("lost key: %v", err)
	}
	if err := os.WriteFile(key, []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreate(dir); err == nil {
		t.Error("broken key accepted")
	}
}

// get asks a server with the configuration of a client.
func get(t *testing.T, url string, cfg *tls.Config) error {
	t.Helper()
	transport := &http.Transport{TLSClientConfig: cfg}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(t.Context(), "GET", url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer secret")
	res, err := (&http.Client{Transport: transport}).Do(req)
	if err == nil {
		_ = res.Body.Close()
	}
	return err
}

func serve(t *testing.T, cfg *tls.Config) (url string, requests *int) {
	t.Helper()
	requests = new(int)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { *requests++ }))
	srv.TLS = cfg
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.URL, requests
}

func client(t *testing.T, fingerprint string) *tls.Config {
	t.Helper()
	cfg, err := ClientConfig(fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestOnlyThePinnedCoordinatorGetsARequest(t *testing.T) {
	cert, fingerprint := create(t, t.TempDir())
	_, other := create(t, t.TempDir())
	url, requests := serve(t, ServerConfig(cert))
	if err := get(t, url, client(t, fingerprint)); err != nil || *requests != 1 {
		t.Fatalf("right fingerprint: %v, %d requests", err, *requests)
	}
	if err := get(t, url, client(t, other)); !errors.Is(err, ErrFingerprint) || !strings.Contains(err.Error(), fingerprint) {
		t.Errorf("wrong fingerprint: %v", err)
	}
	// Without a fingerprint the certificate must be one the system trusts.
	var untrusted *tls.CertificateVerificationError
	if err := get(t, url, client(t, "")); !errors.As(err, &untrusted) {
		t.Errorf("own certificate not known to the system: %v", err)
	}
	if *requests != 1 {
		t.Errorf("%d requests left, want 1", *requests)
	}
}

func TestOldTLSIsRefused(t *testing.T) {
	cert, fingerprint := create(t, t.TempDir())
	url, requests := serve(t, ServerConfig(cert))
	old := client(t, fingerprint)
	old.MinVersion, old.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
	if err := get(t, url, old); err == nil {
		t.Error("the server takes TLS 1.2")
	}
	oldServer := ServerConfig(cert)
	oldServer.MinVersion, oldServer.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
	oldURL, oldRequests := serve(t, oldServer)
	for _, f := range []string{fingerprint, ""} {
		if err := get(t, oldURL, client(t, f)); err == nil || !strings.Contains(err.Error(), "version") {
			t.Errorf("a client with fingerprint %q takes TLS 1.2: %v", f, err)
		}
	}
	if *requests+*oldRequests != 0 {
		t.Error("a request left")
	}
}

func TestClientConfigRefusesAMalformedFingerprint(t *testing.T) {
	good := "sha256:" + strings.Repeat("ab", 32)
	for _, f := range []string{"sha256:", good[7:], good + "ab", good[:len(good)-2], "sha1:" + good[7:], strings.Replace(good, "ab", "zz", 1), " "} {
		if cfg, err := ClientConfig(f); err == nil {
			t.Errorf("%q accepted: %v", f, cfg)
		}
	}
}
