package snapshot

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run(t, dir, "git", "init", "-q")
	run(t, dir, "git", "config", "user.email", "t@example.com")
	run(t, dir, "git", "config", "user.name", "t")
	write(t, dir, ".gitignore", "ignored.txt\n.env\n")
	write(t, dir, "tracked.txt", "one")
	run(t, dir, "git", "add", "-A")
	run(t, dir, "git", "commit", "-q", "-m", "init")
	return dir
}

func run(t testing.TB, dir string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

func write(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func find(m Manifest, path string) *Entry {
	for i := range m.Entries {
		if m.Entries[i].Path == path {
			return &m.Entries[i]
		}
	}
	return nil
}

func TestBuildIncludesUncommittedAndUntracked(t *testing.T) {
	dir := gitRepo(t)
	write(t, dir, "tracked.txt", "changed")
	write(t, dir, "new.txt", "new")
	write(t, dir, "ignored.txt", "no")
	m, err := Build(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	tracked := find(m, "tracked.txt")
	if tracked == nil || tracked.Size != int64(len("changed")) {
		t.Fatalf("modified file not captured: %+v", tracked)
	}
	if find(m, "new.txt") == nil {
		t.Fatal("untracked file missing")
	}
	if find(m, "ignored.txt") != nil {
		t.Fatal("ignored file included")
	}
}

func TestBuildSkipsDeletedTrackedFile(t *testing.T) {
	dir := gitRepo(t)
	if err := os.Remove(filepath.Join(dir, "tracked.txt")); err != nil {
		t.Fatal(err)
	}
	m, err := Build(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if find(m, "tracked.txt") != nil {
		t.Fatal("deleted file still listed")
	}
}

func TestBuildKeepsSpacesUnicodeAndSymlinks(t *testing.T) {
	dir := gitRepo(t)
	write(t, dir, "a b/è.txt", "x")
	if err := os.Symlink("tracked.txt", filepath.Join(dir, "good")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing.txt", filepath.Join(dir, "broken")); err != nil {
		t.Fatal(err)
	}
	m, err := Build(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if find(m, "a b/è.txt") == nil {
		t.Fatal("path with space and accent missing")
	}
	if e := find(m, "good"); e == nil || e.Link != "tracked.txt" {
		t.Fatalf("valid link not kept: %+v", e)
	}
	if e := find(m, "broken"); e == nil || e.Link != "missing.txt" {
		t.Fatalf("broken link not kept: %+v", e)
	}
}

func TestBuildRejectsSymlinkEscapingRoot(t *testing.T) {
	dir := gitRepo(t)
	if err := os.Symlink("../outside", filepath.Join(dir, "esc")); err != nil {
		t.Fatal(err)
	}
	if _, err := Build(dir, Options{}); err == nil {
		t.Fatal("escaping symlink accepted")
	}
}

func TestBuildRejectsForbiddenFiles(t *testing.T) {
	for _, name := range []string{"a.jks", "a.keystore", "a.p12", "a.mobileprovision", "android/key.properties"} {
		dir := gitRepo(t)
		write(t, dir, name, "secret")
		_, err := Build(dir, Options{})
		var forbidden *ForbiddenError
		if !errors.As(err, &forbidden) || len(forbidden.Paths) != 1 || forbidden.Paths[0] != name {
			t.Fatalf("%s: got %v", name, err)
		}
	}
}

func TestBuildRejectsForbiddenTrackedFile(t *testing.T) {
	dir := gitRepo(t)
	write(t, dir, "a.jks", "secret")
	run(t, dir, "git", "add", "-A")
	run(t, dir, "git", "commit", "-q", "-m", "key")
	var forbidden *ForbiddenError
	if _, err := Build(dir, Options{}); !errors.As(err, &forbidden) {
		t.Fatalf("got %v", err)
	}
}

func TestBuildSkipsUntrackedDotEnv(t *testing.T) {
	dir := gitRepo(t)
	write(t, dir, ".env", "S=1")
	write(t, dir, ".env.local", "S=1")
	write(t, dir, "web/.env.production", "VITE_X=1")
	run(t, dir, "git", "add", "web/.env.production")
	m, err := Build(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if find(m, ".env") != nil || find(m, ".env.local") != nil {
		t.Fatal("untracked env file included")
	}
	if find(m, "web/.env.production") == nil {
		t.Fatal("tracked env file dropped")
	}
}

func TestBuildRejectsLargeUntracked(t *testing.T) {
	dir := gitRepo(t)
	p := filepath.Join(dir, "big.bin")
	if err := os.WriteFile(p, make([]byte, 51<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	var tooLarge *TooLargeError
	if _, err := Build(dir, Options{}); !errors.As(err, &tooLarge) || tooLarge.Paths[0] != "big.bin" {
		t.Fatalf("got %v", err)
	}
	m, err := Build(dir, Options{Exclude: []string{"big.bin"}})
	if err != nil {
		t.Fatal(err)
	}
	if find(m, "big.bin") != nil {
		t.Fatal("excluded file present")
	}
}

func TestBuildKeepsExecutableBit(t *testing.T) {
	dir := gitRepo(t)
	write(t, dir, "run.sh", "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(dir, "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	m, err := Build(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if e := find(m, "run.sh"); e == nil || e.Mode&0o111 == 0 {
		t.Fatalf("exec bit lost: %+v", e)
	}
}

func TestManifestIDStable(t *testing.T) {
	dir := gitRepo(t)
	a, _ := Build(dir, Options{})
	b, _ := Build(dir, Options{})
	if a.ID() != b.ID() {
		t.Fatal("same content, different id")
	}
	write(t, dir, "tracked.txt", "two")
	c, _ := Build(dir, Options{})
	if a.ID() == c.ID() {
		t.Fatal("changed content, same id")
	}
}

func TestBuildRejectsForbiddenAnyCase(t *testing.T) {
	for _, name := range []string{"Release.JKS", "dist.P12", "KEY.PROPERTIES", "app.MobileProvision"} {
		dir := gitRepo(t)
		write(t, dir, name, "secret")
		var forbidden *ForbiddenError
		if _, err := Build(dir, Options{}); !errors.As(err, &forbidden) {
			t.Fatalf("%s: got %v", name, err)
		}
	}
}

func TestBuildRejectsOtherSigningMaterial(t *testing.T) {
	for _, name := range []string{"AuthKey.p8", "cert.pfx", "dist.pem", "server.key", "dist.cer", "dist.der", "a.provisionprofile", "a.bks", "keystore.properties", "signing.properties"} {
		dir := gitRepo(t)
		write(t, dir, name, "secret")
		var forbidden *ForbiddenError
		if _, err := Build(dir, Options{}); !errors.As(err, &forbidden) {
			t.Fatalf("%s: got %v", name, err)
		}
	}
}

func TestBuildAllowsDeclaredFixture(t *testing.T) {
	dir := gitRepo(t)
	write(t, dir, "test/fixtures/cert.pem", "public test certificate")
	run(t, dir, "git", "add", "-A")
	m, err := Build(dir, Options{Allow: []string{"test/fixtures/cert.pem"}})
	if err != nil {
		t.Fatal(err)
	}
	if find(m, "test/fixtures/cert.pem") == nil {
		t.Fatal("allowed fixture missing")
	}
}

// allow lists exact paths of tracked files that would be refused.
func TestBuildRejectsUselessAllow(t *testing.T) {
	for allowed, want := range map[string]string{
		"missing.pem":     "not a tracked file",
		"untracked.pem":   "not a tracked file",
		"deleted.pem":     "does not exist",
		"tracked.txt":     "not refused",
		"test/*.pem":      "not a tracked file",
		"./test/cert.pem": "not a tracked file",
	} {
		dir := gitRepo(t)
		write(t, dir, "deleted.pem", "x")
		write(t, dir, "test/cert.pem", "x")
		run(t, dir, "git", "add", "-A")
		if err := os.Remove(filepath.Join(dir, "deleted.pem")); err != nil {
			t.Fatal(err)
		}
		write(t, dir, "untracked.pem", "x")
		_, err := Build(dir, Options{Allow: []string{"test/cert.pem", allowed}})
		if err == nil || !strings.Contains(err.Error(), "snapshot.allow") || !strings.Contains(err.Error(), allowed) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", allowed, err)
		}
	}
}

func TestBuildSkipsUntrackedEnvVariants(t *testing.T) {
	dir := gitRepo(t)
	for _, name := range []string{".ENV", ".envrc", ".env-prod", ".env_local", "prod.env"} {
		write(t, dir, name, "S=1")
	}
	m, err := Build(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".ENV", ".envrc", ".env-prod", ".env_local", "prod.env"} {
		if find(m, name) != nil {
			t.Fatalf("%s included", name)
		}
	}
}

func TestBuildRejectsSymlinkEscapingThroughAnotherLink(t *testing.T) {
	dir := gitRepo(t)
	if err := os.Mkdir(filepath.Join(dir, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..", filepath.Join(dir, "x", "up")); err != nil {
		t.Fatal(err)
	}
	// Lexically this stays inside; physically x/up/.. leaves the project.
	if err := os.Symlink("x/up/..", filepath.Join(dir, "esc")); err != nil {
		t.Fatal(err)
	}
	if _, err := Build(dir, Options{}); err == nil {
		t.Fatal("link through another link accepted")
	}
}

func TestBuildRejectsBackslashSymlink(t *testing.T) {
	dir := gitRepo(t)
	if err := os.Symlink(`..\..\secret`, filepath.Join(dir, "win")); err != nil {
		t.Fatal(err)
	}
	if _, err := Build(dir, Options{}); err == nil {
		t.Fatal("backslash link accepted")
	}
}

func TestBuildDoesNotReadThroughSymlinkedParent(t *testing.T) {
	dir := gitRepo(t)
	write(t, dir, "d/secret.txt", "tracked")
	run(t, dir, "git", "add", "-A")
	run(t, dir, "git", "commit", "-q", "-m", "d")
	outside := t.TempDir()
	write(t, outside, "secret.txt", "outside")
	if err := os.RemoveAll(filepath.Join(dir, "d")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "d")); err != nil {
		t.Fatal(err)
	}
	if m, err := Build(dir, Options{}); err == nil && find(m, "d/secret.txt") != nil {
		t.Fatal("read a file outside the project through a symlinked parent")
	}
}

func TestBuildSkipsFileBehindSymlinkedParentInsideRoot(t *testing.T) {
	dir := gitRepo(t)
	write(t, dir, "d/release.txt", "tracked")
	run(t, dir, "git", "add", "-A")
	run(t, dir, "git", "commit", "-q", "-m", "d")
	write(t, dir, "private/release.txt", "other content")
	if err := os.RemoveAll(filepath.Join(dir, "d")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("private", filepath.Join(dir, "d")); err != nil {
		t.Fatal(err)
	}
	m, err := Build(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if find(m, "d/release.txt") != nil {
		t.Fatal("read through a symlinked parent")
	}
	if e := find(m, "d"); e == nil || e.Link != "private" {
		t.Fatalf("link itself not captured: %+v", e)
	}
}

// An access string of Stormo lets whoever reads it use the coordinator.
func TestAccessStringIsNotCopied(t *testing.T) {
	dir := gitRepo(t)
	for name, content := range map[string]string{"main.go": "package main\n", "old.Access": "x", "n1.access": "secret", "ci.pem": "k"} {
		write(t, dir, name, content)
	}
	run(t, dir, "git", "add", "old.Access", "n1.access", "ci.pem") // snapshot.allow takes tracked files
	_, err := Build(dir, Options{})
	var forbidden *ForbiddenError
	if !errors.As(err, &forbidden) || len(forbidden.Paths) != 3 {
		t.Fatalf("%v", err)
	}
	for _, want := range []string{"signing material must not leave this machine: ci.pem;",
		"access strings of Stormo must not leave this machine: n1.access, old.Access; move them out of the project", "snapshot.allow"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("no %q in %v", want, err)
		}
	}
	m, err := Build(dir, Options{Allow: []string{"n1.access", "old.Access", "ci.pem"}})
	if err != nil || len(m.Entries) != 6 { // the four, .gitignore and tracked.txt
		t.Fatalf("%v %v", m.Entries, err)
	}
}
