package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/lorexoff/stormo/internal/snapshot"
)

type source map[string]string

func (s source) entry(path, content string) snapshot.Entry {
	h := sha256.Sum256([]byte(content))
	sha := hex.EncodeToString(h[:])
	s[sha] = content
	return snapshot.Entry{Path: path, Mode: 0o644, Size: int64(len(content)), SHA256: sha}
}

func (s source) fetch(shas []string, save func(string, io.Reader) error) error {
	for _, sha := range shas {
		c, ok := s[sha]
		if !ok {
			return errors.New("blob not found")
		}
		if err := save(sha, strings.NewReader(c)); err != nil {
			return err
		}
	}
	return nil
}

func open(t *testing.T) *Workspace {
	t.Helper()
	w, err := Open(t.TempDir(), "example", 0)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func manifest(entries ...snapshot.Entry) snapshot.Manifest {
	return snapshot.Manifest{Entries: entries}
}

func read(t *testing.T, w *Workspace, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(w.Dir(), rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(w *Workspace, rel string) bool {
	_, err := os.Lstat(filepath.Join(w.Dir(), rel))
	return err == nil
}

func TestSyncWritesFiles(t *testing.T) {
	w, s := open(t), source{}
	if err := w.Sync(manifest(s.entry("a/b.txt", "hello")), s.fetch, nil); err != nil {
		t.Fatal(err)
	}
	if read(t, w, "a/b.txt") != "hello" {
		t.Fatal("wrong content")
	}
}

func TestSyncWritesOnlyChangedFiles(t *testing.T) {
	w, s := open(t), source{}
	same := s.entry("same.txt", "x")
	if err := w.Sync(manifest(same, s.entry("b.txt", "1")), s.fetch, nil); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	p := filepath.Join(w.Dir(), "same.txt")
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	if err := w.Sync(manifest(same, s.entry("b.txt", "1")), s.fetch, nil); err != nil {
		t.Fatal(err)
	}
	// The file was touched outside Sync, so it is rewritten once; after that
	// the recorded state matches and it stays put.
	before, _ := os.Stat(p)
	if err := w.Sync(manifest(same, s.entry("b.txt", "2")), s.fetch, nil); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(p)
	if !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("unchanged file rewritten")
	}
	if read(t, w, "b.txt") != "2" {
		t.Fatal("changed file not written")
	}
}

func TestSyncRestoresFileChangedByPreviousJob(t *testing.T) {
	w, s := open(t), source{}
	m := manifest(s.entry("a.txt", "original"))
	if err := w.Sync(m, s.fetch, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Dir(), "a.txt"), []byte("formatted"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := w.Sync(m, s.fetch, nil); err != nil {
		t.Fatal(err)
	}
	if read(t, w, "a.txt") != "original" {
		t.Fatal("job leftovers kept")
	}
}

func TestSyncRemovesFilesGoneFromManifest(t *testing.T) {
	w, s := open(t), source{}
	if err := w.Sync(manifest(s.entry("old/a.txt", "x"), s.entry("keep.txt", "y")), s.fetch, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Dir(), "generated.txt"), []byte("z"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := w.Sync(manifest(s.entry("keep.txt", "y")), s.fetch, nil); err != nil {
		t.Fatal(err)
	}
	if exists(w, "old") || exists(w, "generated.txt") || !exists(w, "keep.txt") {
		t.Fatal("stale files not removed")
	}
}

func TestSyncKeepsCacheDirs(t *testing.T) {
	w, s := open(t), source{}
	m := manifest(s.entry("a.txt", "x"))
	if err := w.Sync(m, s.fetch, []string{"node_modules", "ios/Pods"}); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"node_modules/x/i.js", "apps/api/node_modules/y/i.js", "ios/Pods/p", "build/out"} {
		p := filepath.Join(w.Dir(), rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("c"), 0o644)
	}
	if err := w.Sync(m, s.fetch, []string{"node_modules", "ios/Pods"}); err != nil {
		t.Fatal(err)
	}
	if !exists(w, "node_modules/x/i.js") || !exists(w, "apps/api/node_modules/y/i.js") || !exists(w, "ios/Pods/p") {
		t.Fatal("cache removed")
	}
	if exists(w, "build/out") {
		t.Fatal("undeclared directory kept")
	}
}

func TestSyncRestoresSymlinksAndExecBit(t *testing.T) {
	w, s := open(t), source{}
	script := s.entry("run.sh", "#!/bin/sh\n")
	script.Mode = 0o755
	link := snapshot.Entry{Path: "dir/link", Link: "../run.sh", Mode: 0o777}
	broken := snapshot.Entry{Path: "broken", Link: "missing", Mode: 0o777}
	if err := w.Sync(manifest(script, link, broken), s.fetch, nil); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(filepath.Join(w.Dir(), "run.sh"))
	if info.Mode()&0o111 == 0 {
		t.Fatal("exec bit lost")
	}
	if got, _ := os.Readlink(filepath.Join(w.Dir(), "dir/link")); got != "../run.sh" {
		t.Fatalf("link: %q", got)
	}
	if got, _ := os.Readlink(filepath.Join(w.Dir(), "broken")); got != "missing" {
		t.Fatalf("broken link: %q", got)
	}
}

func TestSyncReplacesFileWithDirectory(t *testing.T) {
	w, s := open(t), source{}
	if err := w.Sync(manifest(s.entry("a", "file")), s.fetch, nil); err != nil {
		t.Fatal(err)
	}
	if err := w.Sync(manifest(s.entry("a/b", "nested")), s.fetch, nil); err != nil {
		t.Fatal(err)
	}
	if read(t, w, "a/b") != "nested" {
		t.Fatal("wrong content")
	}
	if err := w.Sync(manifest(s.entry("a", "file")), s.fetch, nil); err != nil {
		t.Fatal(err)
	}
	if read(t, w, "a") != "file" {
		t.Fatal("wrong content")
	}
}

func TestSyncRejectsEscapingPath(t *testing.T) {
	w, s := open(t), source{}
	if err := w.Sync(manifest(s.entry("../evil", "x")), s.fetch, nil); err == nil {
		t.Fatal("path outside workspace accepted")
	}
}

func TestSyncRejectsEscapingLink(t *testing.T) {
	w, s := open(t), source{}
	m := manifest(snapshot.Entry{Path: "esc", Link: "../../etc/passwd"})
	if err := w.Sync(m, s.fetch, nil); err == nil {
		t.Fatal("escaping link accepted")
	}
}

func TestSyncRejectsCorruptBlob(t *testing.T) {
	w, s := open(t), source{}
	e := s.entry("a.txt", "good")
	s[e.SHA256] = "tampered"
	if err := w.Sync(manifest(e), s.fetch, nil); err == nil {
		t.Fatal("corrupt content accepted")
	}
}

func TestLockIsExclusive(t *testing.T) {
	dir := t.TempDir()
	a, _ := Open(dir, "p", 0)
	b, _ := Open(dir, "p", 0)
	unlock, err := a.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Lock(); !errors.Is(err, ErrLocked) {
		t.Fatalf("got %v", err)
	}
	unlock()
	again, err := b.Lock()
	if err != nil {
		t.Fatal(err)
	}
	again()
}

func TestLanesAreSeparate(t *testing.T) {
	dir := t.TempDir()
	a, _ := Open(dir, "p", 0)
	b, _ := Open(dir, "p", 1)
	if a.Dir() == b.Dir() {
		t.Fatal("lanes share a directory")
	}
}

func TestSetupRepeatsWhenCommandChanges(t *testing.T) {
	w, s := open(t), source{}
	m := manifest(s.entry("pnpm-lock.yaml", "v1"))
	finish(t, w, Setup{Command: "pnpm install", Manifest: m})
	if w.SetupDone(Setup{Command: "pnpm install --frozen-lockfile", Manifest: m}) {
		t.Fatal("changed setup command ignored")
	}
}

func TestResetClearsEverythingIncludingCache(t *testing.T) {
	w, s := open(t), source{}
	m := manifest(s.entry("a.txt", "x"))
	w.Sync(m, s.fetch, []string{"node_modules"})
	put(t, w, "lock") // the name of a file in meta that stays
	os.MkdirAll(filepath.Join(w.Dir(), "node_modules"), 0o755)
	setup := Setup{Command: "setup", Manifest: m}
	finish(t, w, setup)
	if err := w.Reset(); err != nil {
		t.Fatal(err)
	}
	if exists(w, "node_modules") || exists(w, "a.txt") || exists(w, "lock") {
		t.Fatal("reset left files")
	}
	if w.SetupDone(setup) {
		t.Fatal("reset kept setup state")
	}
	if err := w.Sync(m, s.fetch, nil); err != nil {
		t.Fatal(err)
	}
	if read(t, w, "a.txt") != "x" {
		t.Fatal("sync after reset failed")
	}
}

func TestOpenRejectsInvalidProjectName(t *testing.T) {
	for _, name := range []string{"../../escape", "A", "", strings.Repeat("a", 64)} {
		root := filepath.Join(t.TempDir(), "a", "work")
		if _, err := Open(root, name, 0); err == nil {
			t.Errorf("%q accepted", name)
		}
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Errorf("%q: directories created", name)
		}
	}
	if _, err := Open(t.TempDir(), "my-app.v2", 0); err != nil {
		t.Fatal(err)
	}
}

// link is a symlink entry, as snapshot produces it.
func (s source) link(path, target string) snapshot.Entry {
	e := s.entry(path, target)
	e.Link = target
	return e
}

// A link that is also the parent of another entry moves that entry, so the
// lexical escape check on the child's own target no longer holds.
func TestSyncRejectsAmbiguousPaths(t *testing.T) {
	s := source{}
	for name, bad := range map[string]snapshot.Manifest{
		"link is a parent": manifest(s.entry("t/k", "k"), s.link("a/b", "../t"), s.link("a/b/l", "../../x")),
		"file is a parent": manifest(s.entry("a", "1"), s.entry("a/b", "2")),
		"not clean":        manifest(s.entry("a", "1"), s.entry("d//e", "2")),
		"repeated":         manifest(s.entry("a", "1"), s.entry("a", "2")),
	} {
		t.Run(name, func(t *testing.T) {
			w := open(t)
			if err := w.Sync(manifest(s.entry("keep.txt", "y")), s.fetch, nil); err != nil {
				t.Fatal(err)
			}
			if err := w.Sync(bad, s.fetch, nil); err == nil {
				t.Error("accepted")
			}
			got, err := os.ReadDir(w.Dir())
			if err != nil || len(got) != 1 || got[0].Name() != "keep.txt" {
				t.Fatalf("workspace changed: %v %v", got, err)
			}
		})
	}
}

// On a case-insensitive filesystem a/B and a/b are one directory.
func TestSyncDoesNotWriteThroughAliasedLink(t *testing.T) {
	w, s := open(t), source{}
	err := w.Sync(manifest(s.entry("t/k", "k"), s.link("a/B", "../t"), s.link("a/b/l", "../../x")), s.fetch, nil)
	if exists(w, "t/l") {
		t.Fatalf("link created through a/B, it points outside the workspace (err: %v)", err)
	}
}

// A copy that stops halfway goes on from what came, also in another run.
func TestSyncGoesOnFromWhatCame(t *testing.T) {
	w, s := open(t), source{}
	m := manifest(s.entry("a", "1"), s.entry("b", "2"), s.entry("c", "1"), s.entry("d", "3"))
	var asked [][]string
	fetch := func(shas []string, save func(string, io.Reader) error) error {
		asked = append(asked, slices.Clone(shas))
		if len(asked) == 1 {
			if err := save(shas[0], strings.NewReader(s[shas[0]])); err != nil {
				return err
			}
			return save(shas[1], io.MultiReader(strings.NewReader(s[shas[1]]), iotest.ErrReader(errors.New("cut"))))
		}
		return s.fetch(shas, save)
	}
	if err := w.Sync(m, fetch, nil); err == nil {
		t.Fatal("no error")
	}
	if read(t, w, "a") != "1" || read(t, w, "c") != "1" || exists(w, "b") {
		t.Fatal("not only what came")
	}
	if err := w.Sync(m, fetch, nil); err != nil {
		t.Fatal(err)
	}
	if read(t, w, "b") != "2" || read(t, w, "d") != "3" {
		t.Fatal("wrong content")
	}
	if len(asked) != 2 || len(asked[0]) != 3 || !slices.Equal(asked[1], asked[0][1:]) {
		t.Fatalf("asked for %v", asked)
	}
	// Up to date: nothing to ask for.
	if err := w.Sync(m, fetch, nil); err != nil || len(asked) != 2 {
		t.Fatalf("%v, asked for %v", err, asked)
	}
}

func TestSyncKeepsNoWrongContent(t *testing.T) {
	w, s := open(t), source{}
	e, other := s.entry("a", "good"), s.entry("b", "other")
	for name, fetch := range map[string]Fetch{
		"altered": func(shas []string, save func(string, io.Reader) error) error {
			return save(shas[0], strings.NewReader("evil"))
		},
		"short": func(shas []string, save func(string, io.Reader) error) error {
			return save(shas[0], strings.NewReader("goo"))
		},
		"missing": func([]string, func(string, io.Reader) error) error { return nil },
		"unrelated": func(_ []string, save func(string, io.Reader) error) error {
			return save(other.SHA256, strings.NewReader("other"))
		},
	} {
		if err := w.Sync(manifest(e), fetch, nil); err == nil || exists(w, "a") || exists(w, "b") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
