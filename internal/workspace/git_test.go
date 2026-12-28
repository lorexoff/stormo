package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/snapshot"
)

// gitEnv has nothing of the user's configuration, also for a git that does not
// know GIT_CONFIG_GLOBAL. Config is what the user of the node has in its own.
func gitEnv(t *testing.T, config string) []string {
	t.Helper()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "XDG_CONFIG_HOME=" + home, "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C",
		"GIT_AUTHOR_NAME=ana", "GIT_AUTHOR_EMAIL=ana@localhost", "GIT_COMMITTER_NAME=ana", "GIT_COMMITTER_EMAIL=ana@localhost",
	}
}

func gitIn(t *testing.T, w *Workspace, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = w.Dir(), env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func syncGit(t *testing.T, w *Workspace, s source, m snapshot.Manifest, cacheDirs ...string) {
	t.Helper()
	if err := w.Sync(m, s.fetch, cacheDirs); err != nil {
		t.Fatal(err)
	}
	if err := w.Git(m, cacheDirs); err != nil {
		t.Fatal(err)
	}
}

// checkGit asks git itself whether the repository is whole and holds m, before
// anything refreshes the index.
func checkGit(t *testing.T, w *Workspace, m snapshot.Manifest) {
	t.Helper()
	env := gitEnv(t, "")
	for _, args := range [][]string{
		{"diff-index", "HEAD"}, {"diff-index", "--cached", "HEAD"}, {"status", "--porcelain"}, {"fsck", "--strict", "--no-dangling"},
	} {
		if out := gitIn(t, w, env, args...); out != "" {
			t.Fatalf("git %v: %s", args, out)
		}
	}
	var want []string
	for _, e := range m.Entries {
		want = append(want, e.Path)
	}
	slices.Sort(want)
	for _, args := range [][]string{{"ls-files", "-z"}, {"ls-tree", "-rz", "--name-only", "HEAD"}} {
		got := strings.FieldsFunc(gitIn(t, w, env, args...), func(r rune) bool { return r == 0 })
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("git %v: got %d files, want %d: %.300q", args, len(got), len(want), got)
		}
	}
}

func stored(t *testing.T, w *Workspace) gitStore {
	t.Helper()
	s := w.loadStore()
	if len(s.Files) == 0 {
		t.Fatal("no store")
	}
	return s
}

func TestGitHoldsTheCopy(t *testing.T) {
	w, s := open(t), source{}
	run := s.entry("bin/run", "#!/bin/sh\n")
	run.Mode = 0o755
	link := snapshot.Entry{Path: "link", Mode: 0o777, Link: "a/x"}
	base := []snapshot.Entry{
		s.entry("a/x", "x"), s.entry("a/deep/down/y", "y"), s.entry("a.b", "sorts before a/"), s.entry("a0", "sorts after a/"),
		s.entry("-d/z", "sorts before the root"), s.entry("!e/z", "z"), s.entry("empty", ""), s.entry("same as the link", "a/x"),
		s.entry("with space/è perché", "accents"), s.entry("with space/e\u0300", "the other way"), run, link,
	}
	moved := s.entry("a/deep/moved", "y")
	run2 := s.entry("a/x", "x")
	run2.Mode = 0o755
	link2 := link
	link2.Link = "a0"
	for _, step := range []struct {
		name string
		m    snapshot.Manifest
	}{
		{"cold", manifest(base...)},
		{"warm", manifest(base...)},
		{"changed", manifest(append([]snapshot.Entry{s.entry("a/x", "other")}, base[1:]...)...)},
		{"deleted", manifest(base[1:]...)},
		{"renamed", manifest(append([]snapshot.Entry{moved}, base[2:]...)...)},
		{"executable, and another link", manifest(append([]snapshot.Entry{run2, link2}, base[1:len(base)-1]...)...)},
		{"what was a folder is a file", manifest(s.entry("a", "file"))},
		{"what was a subfolder is the root", manifest(s.entry("x", "x"), s.entry("deep/down/y", "y"))},
		{"nothing", manifest()},
		{"first again", manifest(base...)},
	} {
		t.Run(step.name, func(t *testing.T) {
			syncGit(t, w, s, step.m)
			checkGit(t, w, step.m)
		})
	}
	const says = "Stormo <stormo@localhost> 946684800 The code of this job, as Stormo copied it\n"
	if got := gitIn(t, w, gitEnv(t, ""), "log", "--format=%an <%ae> %ct %s"); got != says {
		t.Errorf("got %q", got)
	}
}

func TestGitWithManyFilesInOneFolder(t *testing.T) {
	w, s := open(t), source{}
	var m snapshot.Manifest
	for i := range 5000 {
		m.Entries = append(m.Entries, s.entry(fmt.Sprintf("many/file %d", i), fmt.Sprint(i)))
	}
	syncGit(t, w, s, m)
	checkGit(t, w, m)
}

func TestSameFilesSameCommit(t *testing.T) {
	s := source{}
	m := manifest(s.entry("a/x", "x"), s.entry("b", "b"))
	var heads []string
	for range 2 {
		w := open(t)
		syncGit(t, w, s, m)
		heads = append(heads, read(t, w, ".git/HEAD"))
	}
	if heads[0] != heads[1] {
		t.Errorf("got %q", heads)
	}
}

// Content that is not read is not checked: so changing it shows who reads it.
func TestGitReadsNothingAgain(t *testing.T) {
	w, s := open(t), source{}
	m := manifest(s.entry("a/x", "x"), s.entry("b", "b"))
	syncGit(t, w, s, m)
	head, before := read(t, w, ".git/HEAD"), stored(t, w)
	if err := os.WriteFile(filepath.Join(w.Dir(), "b"), []byte("c"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.Git(m, nil); err != nil {
		t.Fatal(err)
	}
	if got := stored(t, w); read(t, w, ".git/HEAD") != head || len(got.Files) != len(before.Files) {
		t.Errorf("got %+v, before %+v", got.Files, before.Files)
	}
	if got := gitIn(t, w, gitEnv(t, ""), "diff-index", "--name-only", "HEAD"); got != "b\n" {
		t.Errorf("changed: %q", got)
	}
}

// Git gives a pack today's date when a job writes an object that is in it.
func TestAStashDoesNotStartTheStoreAgain(t *testing.T) {
	w, s := open(t), source{}
	m := manifest(s.entry("a/x", "x"), s.entry("b", "b"))
	syncGit(t, w, s, m)
	before := stored(t, w)
	if err := os.WriteFile(filepath.Join(w.Dir(), "b"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := gitEnv(t, "")
	gitIn(t, w, env, "stash")
	if got := read(t, w, "b"); got != "b" {
		t.Fatalf("stash left %q", got)
	}
	gitIn(t, w, env, "stash", "pop")
	gitIn(t, w, env, "checkout", "--", "b")
	pack := filepath.Join(w.storePath(), before.Files[0].Name)
	if err := os.Chtimes(pack, time.Now(), time.Now().Add(time.Second)); err != nil { // also with a git that does not
		t.Fatal(err)
	}
	was, err := os.Stat(pack)
	if err != nil {
		t.Fatal(err)
	}
	syncGit(t, w, s, m)
	if is, err := os.Stat(pack); err != nil || !os.SameFile(is, was) {
		t.Errorf("the pack was written again: %v", err)
	}
	checkGit(t, w, m)
}

func TestGitStoreStartsAgain(t *testing.T) {
	pack := func(w *Workspace, s gitStore) string { return filepath.Join(w.storePath(), s.Files[0].Name) }
	open600 := func(t *testing.T, name string, f func(*os.File) error) {
		t.Helper()
		if err := os.Chmod(name, 0o600); err != nil {
			t.Fatal(err)
		}
		file, err := os.OpenFile(name, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(f(file), file.Chmod(packPerm), file.Close()); err != nil {
			t.Fatal(err)
		}
	}
	for name, harm := range map[string]func(t *testing.T, w *Workspace, s gitStore){
		"damaged": func(t *testing.T, w *Workspace, s gitStore) {
			open600(t, pack(w, s), func(f *os.File) error { _, err := f.WriteAt([]byte("zz"), 20); return err })
		},
		"cut": func(t *testing.T, w *Workspace, s gitStore) {
			open600(t, pack(w, s), func(f *os.File) error {
				return errors.Join(f.Truncate(20), os.Chtimes(f.Name(), s.Files[0].MTime, s.Files[0].MTime))
			})
		},
		"writable": func(t *testing.T, w *Workspace, s gitStore) {
			if err := os.Chmod(pack(w, s), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"missing": func(t *testing.T, w *Workspace, s gitStore) {
			if err := os.Remove(filepath.Join(w.storePath(), s.Files[3].Name)); err != nil {
				t.Fatal(err)
			}
		},
		"list lost": func(t *testing.T, w *Workspace, _ gitStore) {
			if err := os.WriteFile(filepath.Join(w.storePath(), knownName), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"too many packs": func(t *testing.T, _ *Workspace, _ gitStore) {
			old := maxPacks
			maxPacks = 1
			t.Cleanup(func() { maxPacks = old })
		},
		"too much added": func(t *testing.T, _ *Workspace, _ gitStore) {
			old := packSlack
			packSlack = -1 << 10
			t.Cleanup(func() { packSlack = old })
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, s := open(t), source{}
			syncGit(t, w, s, manifest(s.entry("a/x", "x"), s.entry("b", "b")))
			m := manifest(s.entry("a/x", "x"), s.entry("b", "changed"))
			syncGit(t, w, s, m)
			two := stored(t, w)
			if len(two.Files) != 4 {
				t.Fatalf("got %+v", two.Files)
			}
			harm(t, w, two)
			syncGit(t, w, s, m)
			checkGit(t, w, m)
			left, err := os.ReadDir(w.storePath())
			if err != nil || len(left) != 3 { // a pack, its index, the list
				t.Errorf("left %v %v", left, err)
			}
			info, err := os.Stat(filepath.Join(w.storePath(), left[len(left)-1].Name()))
			if err != nil || info.Mode() != packPerm {
				t.Errorf("got %v %v", info, err)
			}
		})
	}
}

func TestGitStoreOverAFolderThatIsALink(t *testing.T) {
	w, s := open(t), source{}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "mine"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, w.storePath()); err != nil {
		t.Fatal(err)
	}
	m := manifest(s.entry("b", "b"))
	syncGit(t, w, s, m)
	checkGit(t, w, m)
	if left, err := os.ReadDir(outside); err != nil || len(left) != 1 {
		t.Errorf("left %v %v", left, err)
	}
}

func TestGitOffsetsOfTwoGiB(t *testing.T) {
	old := bigOffset
	bigOffset = 100
	t.Cleanup(func() { bigOffset = old })
	w, s := open(t), source{}
	var m snapshot.Manifest
	for i := range 50 {
		m.Entries = append(m.Entries, s.entry(fmt.Sprintf("f%d", i), strings.Repeat(fmt.Sprint(i), 20)))
	}
	syncGit(t, w, s, m)
	checkGit(t, w, m)
}

func TestGitOfTheJobBeforeIsGone(t *testing.T) {
	w, s := open(t), source{}
	m := manifest(s.entry("b", "b"))
	syncGit(t, w, s, m)
	hook := filepath.Join(w.Dir(), ".git/hooks/post-index-change")
	if err := os.MkdirAll(filepath.Dir(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ntouch ran\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	env := gitEnv(t, "")
	gitIn(t, w, env, "config", "core.fsmonitor", "touch ran; false")
	gitIn(t, w, env, "update-ref", "refs/heads/left", "HEAD")
	// Also where the names of the caches are those of git's own files.
	caches := []string{"hooks", "config", "refs", ".git"}
	syncGit(t, w, s, m, caches...)
	if exists(w, ".git/hooks") || strings.Contains(read(t, w, ".git/config"), "fsmonitor") || exists(w, ".git/refs/heads/left") {
		t.Error("something is left")
	}
	checkGit(t, w, m)
	if exists(w, "ran") {
		t.Error("what a job planted ran")
	}
}

func TestGitWhereAJobPutSomethingElse(t *testing.T) {
	s := source{}
	m := manifest(s.entry("b", "b"))
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "HEAD"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, put := range map[string]func(git string) error{
		"a link to a folder": func(git string) error { return os.Symlink(outside, git) },
		"a file":             func(git string) error { return os.WriteFile(git, []byte("gitdir: "+outside), 0o600) },
		"a closed folder": func(git string) error {
			return errors.Join(os.MkdirAll(filepath.Join(git, "objects/aa"), 0o700), os.Chmod(filepath.Join(git, "objects"), 0))
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := open(t)
			syncGit(t, w, s, m)
			git := filepath.Join(w.Dir(), ".git")
			if err := errors.Join(os.RemoveAll(git), put(git)); err != nil {
				t.Fatal(err)
			}
			if err := w.Git(m, nil); err != nil { // without Sync, which would remove it first
				t.Fatal(err)
			}
			checkGit(t, w, m)
			if b, err := os.ReadFile(filepath.Join(outside, "HEAD")); err != nil || string(b) != "mine" {
				t.Errorf("outside: %q %v", b, err)
			}
			if left, err := os.ReadDir(outside); err != nil || len(left) != 1 {
				t.Errorf("outside: %v %v", left, err)
			}
		})
	}
}

func TestGitComparesTheBytesAsTheyAre(t *testing.T) {
	w, s := open(t), source{}
	m := manifest(s.entry(".gitattributes", "* text=auto eol=crlf ident filter=evil working-tree-encoding=UTF-16\n"),
		s.entry("sub/.gitattributes", "*.txt text eol=crlf filter=evil\n"),
		s.entry("sub/a.txt", "one\ntwo\r\n$Id$\n"), s.entry("b", "one\r\ntwo\r\n"))
	syncGit(t, w, s, m)
	ran := filepath.Join(t.TempDir(), "ran")
	env := gitEnv(t, "[core]\n\tautocrlf = true\n[filter \"evil\"]\n\trequired = true\n"+
		"\tclean = \"touch '"+ran+"'; cat\"\n\tsmudge = \"touch '"+ran+"'; cat\"\n")
	for _, e := range m.Entries { // git has to read them
		if err := os.Chtimes(filepath.Join(w.Dir(), e.Path), time.Now(), time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if got := gitIn(t, w, env, "status", "--porcelain"); got != "" {
		t.Errorf("status: %s", got)
	}
	if err := os.Remove(filepath.Join(w.Dir(), "sub/a.txt")); err != nil {
		t.Fatal(err)
	}
	gitIn(t, w, env, "checkout", "--", "sub/a.txt")
	if got := read(t, w, "sub/a.txt"); got != "one\ntwo\r\n$Id$\n" {
		t.Errorf("checkout wrote %q", got)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the filter ran")
	}
}

func TestGitIgnoresTheCaches(t *testing.T) {
	w, s := open(t), source{}
	m := manifest(s.entry("b", "b"))
	caches := []string{"node_modules", "a/b", "#odd [x]?! ", `back\slash`}
	syncGit(t, w, s, m, caches...)
	for _, p := range []string{"node_modules/x", "deep/node_modules/x", "a/b/x", "#odd [x]?! /x", `back\slash/x`, "deep/a/b/seen", "#odd x/seen"} {
		name := filepath.Join(w.Dir(), p)
		if err := errors.Join(os.MkdirAll(filepath.Dir(name), 0o700), os.WriteFile(name, nil, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	got := gitIn(t, w, gitEnv(t, ""), "ls-files", "-o", "--exclude-standard")
	if want := "#odd x/seen\ndeep/a/b/seen\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// A job can change a file and give it its old date back.
func TestAFileThatIsNotWhatItSeemsComesAgain(t *testing.T) {
	w, s := open(t), source{}
	m := manifest(s.entry("b", "good"))
	if err := w.Sync(m, s.fetch, nil); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(w.Dir(), "b")
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.WriteFile(name, []byte("evil"), 0o600), os.Chtimes(name, info.ModTime(), info.ModTime())); err != nil {
		t.Fatal(err)
	}
	if err := w.Git(m, nil); !errors.Is(err, ErrHash) {
		t.Fatalf("got %v", err)
	}
	syncGit(t, w, s, m)
	checkGit(t, w, m)
	if got := read(t, w, "b"); got != "good" {
		t.Errorf("got %q", got)
	}
}

func TestGitIsNoResultOfTheSetup(t *testing.T) {
	w, s := open(t), source{}
	m := manifest(s.entry("b", "b"))
	caches := []string{"logs", "node_modules"} // git makes a folder with the first name
	setup := Setup{Command: "x", Manifest: m, CacheDirs: caches}
	syncGit(t, w, s, m, caches...)
	done, err := w.BeginSetup(setup)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(w.Dir(), ".git/logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := w.Undeclared(m, nil); err != nil || len(got) != 0 {
		t.Errorf("got %v %v", got, err)
	}
	if err := done(); err != nil {
		t.Fatal(err)
	}
	syncGit(t, w, s, m, caches...)
	if !w.SetupDone(setup) {
		t.Error("the setup would run at every job")
	}
}

func TestResetEmptiesTheGitStore(t *testing.T) {
	w, s := open(t), source{}
	syncGit(t, w, s, manifest(s.entry("b", "b")))
	if err := w.Reset(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(w.storePath()); err == nil || exists(w, ".git") {
		t.Error("something is left")
	}
}

func TestAStoreWithWhatIsNotAHashStartsAgain(t *testing.T) {
	for _, value := range []string{"zz", strings.Repeat("g", 40), "ab"} {
		w, s := open(t), source{}
		m := manifest(s.entry("a", "1"), s.entry("b", "2"))
		syncGit(t, w, s, m)
		store := stored(t, w)
		for key := range store.Known {
			store.Known[key] = value
		}
		b, err := json.Marshal(store)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(w.storePath(), knownName), b, 0o600); err != nil {
			t.Fatal(err)
		}
		syncGit(t, w, s, m)
		checkGit(t, w, m)
	}
}

func TestALockThatIsNotAFileIsRemoved(t *testing.T) {
	for name, put := range map[string]func(string) error{
		"pipe":   func(p string) error { return syscall.Mkfifo(p, 0o600) },
		"folder": func(p string) error { return os.MkdirAll(filepath.Join(p, "in"), 0o700) },
		"link":   func(p string) error { return os.Symlink("nowhere/at/all", p) },
	} {
		w := open(t)
		lock := filepath.Join(w.meta, lockName)
		if err := put(lock); err != nil {
			t.Fatal(err)
		}
		unlock, err := w.Lock()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := w.lock(); !errors.Is(err, ErrLocked) {
			t.Errorf("%s: taken twice: %v", name, err)
		}
		unlock()
	}
}
