package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A release without the two real keys could not be updated from, and its tag can
// never be moved.
func TestBuildNeedsTheTwoKeys(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"go.mod", "go.sum", "scripts/build.sh", "scripts/keys.go", "internal/config", "internal/model",
		"internal/nowait", "internal/update"} {
		to := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("cp", "-R", filepath.Join("..", filepath.FromSlash(name)), to).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	key := func(name string) string {
		file := filepath.Join(t.TempDir(), name)
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", name, "-f", file).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v: %s", err, out)
		}
		pub, err := os.ReadFile(file + ".pub")
		if err != nil {
			t.Fatal(err)
		}
		return name + ` namespaces="stormo-release,git" ` + string(pub)
	}
	one, two := key("release"), key("recovery")
	const placeholder = `recovery namespaces="stormo-release,git" PLACEHOLDER not-a-key` + "\n"
	const refusal = "build: a release needs the two real keys in internal/update/allowed_signers"
	for _, c := range []struct {
		name, signers string
		refused       bool
	}{
		{"placeholders", placeholder + placeholder, true},
		{"one placeholder", one + placeholder, true},
		{"one key", one, true},
		{"the same key twice", one + one, true},
		{"two keys", one + two, false},
	} {
		if err := os.WriteFile(filepath.Join(dir, "internal", "update", "allowed_signers"), []byte(c.signers), 0o644); err != nil {
			t.Fatal(err)
		}
		dist := t.TempDir()
		// With good keys it goes on, and stops because this copy has no git.
		out, err := exec.Command("sh", filepath.Join(dir, "scripts", "build.sh"), "v0.0.1", dist).CombinedOutput()
		if err == nil || strings.Contains(string(out), refusal) != c.refused {
			t.Errorf("%s: %v: %s", c.name, err, out)
		}
		if !c.refused && (strings.Count(string(out), "SHA256:") != 2 || !strings.Contains(string(out), "not a git repository")) {
			t.Errorf("%s: %s", c.name, out)
		}
		if files, err := os.ReadDir(dist); err != nil || len(files) != 0 {
			t.Errorf("%s: %d files were made, %v", c.name, len(files), err)
		}
	}
}
