package snapshot

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock moves the clock of the machine, and the dates that files get from
// it. No test can give a file its ctime, so the real one is translated.
type fakeClock struct {
	since  []time.Time // real
	offset []time.Duration
	coarse bool // the disk keeps whole seconds
}

func (c *fakeClock) at(real time.Time) time.Time {
	t := real.Round(0)
	for i := len(c.since) - 1; i >= 0; i-- {
		if !real.Before(c.since[i]) {
			return t.Add(c.offset[i])
		}
	}
	return t
}

func (c *fakeClock) jump(d time.Duration) {
	total := d
	if n := len(c.offset); n > 0 {
		total += c.offset[n-1]
	}
	c.since, c.offset = append(c.since, time.Now()), append(c.offset, total)
	time.Sleep(10 * time.Millisecond) // Linux dates files with the last tick
}

func useClock(t *testing.T, coarse bool) *fakeClock {
	t.Helper()
	if !localDisk(t.TempDir()) {
		t.Fatal("the temporary folder is on a disk where the index is not used: set TMPDIR to a local one")
	}
	c := &fakeClock{coarse: coarse}
	date := func(ns int64) int64 {
		d := c.at(time.Unix(0, ns))
		if coarse {
			// Not a whole second, which is never trusted.
			d = d.Truncate(time.Second).Add(1)
		}
		return d.UnixNano()
	}
	now = func() time.Time { return c.at(time.Now()) }
	stampOf = func(info fs.FileInfo) (stamp, bool) {
		st, ok := statStamp(info)
		st.MTime, st.CTime = date(st.MTime), date(st.CTime)
		return st, ok
	}
	t.Cleanup(func() { now, stampOf = time.Now, statStamp })
	return c
}

func readIndex(t *testing.T, path string) indexFile {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f indexFile
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func writeIndex(t *testing.T, path string, f indexFile) {
	t.Helper()
	b, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func build(t *testing.T, dir, index string) Manifest {
	t.Helper()
	m, err := Build(dir, Options{Index: index})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// The index must never change what is copied or refused. 200 random changes,
// most of them made to look like no change, on a disk with exact dates and a
// clock that also goes back, and on one that keeps whole seconds.
func TestIndexGivesTheSameCopy(t *testing.T) {
	for _, coarse := range []bool{false, true} {
		t.Run(fmt.Sprintf("coarse=%v", coarse), func(t *testing.T) {
			clock := useClock(t, coarse)
			dir := gitRepo(t)
			r := rand.New(rand.NewPCG(7, 7))
			path := func(p string) string { return filepath.Join(dir, p) }
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			content := func() string { return fmt.Sprintf("%08d", r.IntN(1e8)) }
			var files []string
			for i := range 12 {
				p := fmt.Sprintf("d%d/s/f%d", i%3, i)
				files = append(files, p)
				write(t, dir, p, content())
			}
			run(t, dir, "git", "add", "-A")

			last := files[0]
			// changes are undone after the comparison when they return a function.
			changes := []struct {
				name string
				do   func(p string) (undo func())
			}{
				{"rewrite", func(p string) func() { write(t, dir, p, content()); return nil }},
				{"rewrite with the old date", func(p string) func() {
					info, err := os.Stat(path(p))
					must(err)
					write(t, dir, p, content())
					must(os.Chtimes(path(p), info.ModTime(), info.ModTime()))
					return nil
				}},
				{"replace as mv and cp -p do", func(p string) func() {
					info, err := os.Stat(path(p))
					must(err)
					write(t, dir, ".git/new", content())
					must(os.Chtimes(path(".git/new"), info.ModTime(), info.ModTime()))
					must(os.Rename(path(".git/new"), path(p)))
					return nil
				}},
				{"swap two files", func(p string) func() {
					other := files[r.IntN(len(files))]
					must(os.Rename(path(p), path(".git/swap")))
					if other != p {
						must(os.Rename(path(other), path(p)))
					}
					must(os.Rename(path(".git/swap"), path(other)))
					return nil
				}},
				{"swap two folders", func(string) func() {
					must(os.Rename(path("d0/s"), path(".git/swap")))
					must(os.Rename(path("d1/s"), path("d0/s")))
					must(os.Rename(path(".git/swap"), path("d1/s")))
					for i := range files { // each folder has its own names
						if _, err := os.Stat(path(files[i])); err != nil {
							files[i] = map[string]string{"d0": "d1", "d1": "d0"}[files[i][:2]] + files[i][2:]
						}
					}
					last = files[0]
					return nil
				}},
				{"git checkout", func(p string) func() {
					run(t, dir, "git", "add", "-A")
					write(t, dir, p, content())
					run(t, dir, "git", "checkout", "-q", "--", p)
					return nil
				}},
				{"chmod", func(p string) func() {
					must(os.Chmod(path(p), []fs.FileMode{0o644, 0o755, 0o600}[r.IntN(3)]))
					return nil
				}},
				{"delete", func(p string) func() {
					must(os.Remove(path(p)))
					return func() { write(t, dir, p, content()) }
				}},
				{"folder becomes a link", func(string) func() {
					must(os.Rename(path("d2"), path("real")))
					must(os.Symlink("real", path("d2")))
					return func() {
						must(os.Remove(path("d2")))
						must(os.Rename(path("real"), path("d2")))
					}
				}},
				{"signing material", func(string) func() {
					write(t, dir, "d0/a.pem", "secret")
					return func() { must(os.Remove(path("d0/a.pem"))) }
				}},
				{"nested repository", func(string) func() {
					write(t, dir, "nested/a", "x")
					run(t, path("nested"), "git", "init", "-q")
					return func() { must(os.RemoveAll(path("nested"))) }
				}},
				{"large untracked file", func(string) func() {
					write(t, dir, "large", "")
					must(os.Truncate(path("large"), maxUntrackedFile+1))
					return func() { must(os.Remove(path("large"))) }
				}},
				{"link that escapes", func(string) func() {
					must(os.Symlink("../../out", path("d0/out")))
					return func() { must(os.Remove(path("d0/out"))) }
				}},
				{"file becomes a link", func(p string) func() {
					must(os.Remove(path(p)))
					must(os.Symlink("f", path(p)))
					return func() { must(os.Remove(path(p))); write(t, dir, p, content()) }
				}},
			}
			index := filepath.Join(t.TempDir(), "index")
			jumps := []time.Duration{0, 0, 0, 300 * time.Millisecond, time.Second, 3 * time.Second, 10 * time.Second}
			if !coarse {
				jumps = append(jumps, time.Minute, -time.Second, -5*time.Second, -20*time.Second)
			}
			done, refused := map[string]bool{}, map[string]bool{}
			known := 0
			for step := range 200 {
				if d := jumps[r.IntN(len(jumps))]; d != 0 {
					clock.jump(d)
				}
				if r.IntN(2) == 0 { // or the same file again, at once
					last = files[r.IntN(len(files))]
				}
				c := changes[r.IntN(len(changes))]
				if r.IntN(2) == 0 {
					c = changes[r.IntN(2)] // the most ordinary and the most hidden
				}
				if _, err := os.Stat(index); err == nil {
					known += len(readIndex(t, index).Files)
				}
				undo := c.do(last)
				for _, when := range []string{"changed", "undone"} {
					got, gotErr := Build(dir, Options{Index: index})
					want, wantErr := Build(dir, Options{})
					if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) || reflect.TypeOf(gotErr) != reflect.TypeOf(wantErr) {
						t.Fatalf("step %d, %s, %s: error %v, without index %v", step, c.name, when, gotErr, wantErr)
					}
					if got.ID() != want.ID() || !reflect.DeepEqual(got, want) {
						t.Fatalf("step %d, %s of %s, %s:\n%+v\nwithout index\n%+v", step, c.name, last, when, got, want)
					}
					if wantErr != nil {
						refused[c.name] = true
					}
					if undo == nil {
						break
					}
					undo()
					undo = nil
				}
				done[c.name] = true
			}
			if len(done) != len(changes) || len(refused) != 4 {
				t.Fatalf("too few cases: done %v, refused %v", done, refused)
			}
			t.Logf("%d records in 200 steps", known)
			if known < 500 {
				t.Fatalf("the index was almost never used: %d records", known)
			}
		})
	}
}

// Without this, every test above would pass with an index that is never read.
func TestIndexSparesTheReading(t *testing.T) {
	clock := useClock(t, false)
	dir, index := gitRepo(t), filepath.Join(t.TempDir(), "sub", "index")
	clock.jump(3 * time.Second)
	want := build(t, dir, index)
	f := readIndex(t, index)
	if len(f.Files) != 2 {
		t.Fatalf("got %+v", f)
	}
	fake := strings.Repeat("a", 64)
	r := f.Files["tracked.txt"]
	r.SHA256 = fake
	f.Files["tracked.txt"] = r
	writeIndex(t, index, f)
	if e := find(build(t, dir, index), "tracked.txt"); e.SHA256 != fake {
		t.Fatal("an unchanged file was read again")
	}
	for name, spoil := range map[string]func(){
		"another version": func() { g := f; g.Version++; writeIndex(t, index, g) },
		"not JSON":        func() { write(t, filepath.Dir(index), "index", `{"version":1,"files":{"tra`) },
		"not a hash": func() {
			r.SHA256 = "../x"
			writeIndex(t, index, indexFile{indexVersion, map[string]record{"tracked.txt": r}})
		},
		"read in the future": func() {
			r.SHA256, r.Read = fake, now().Add(time.Minute).UnixNano()
			writeIndex(t, index, indexFile{indexVersion, map[string]record{"tracked.txt": r}})
		},
	} {
		spoil()
		if got := build(t, dir, index); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v", name, got)
		}
		if g := readIndex(t, index); g.Version != indexVersion || len(g.Files) != 2 {
			t.Errorf("%s: not repaired: %+v", name, g)
		}
	}
}

func TestIndexTrusts(t *testing.T) {
	const s = int64(time.Second)
	x := &index{device: 1}
	for name, c := range map[string]struct {
		device             uint64
		mtime, ctime, read int64
		want               bool
	}{
		"old":                   {1, 5*s + 1, 6*s + 1, 8*s + 1, true},
		"changed just before":   {1, 5*s + 1, 6*s + 2, 8*s + 1, false},
		"dated just before":     {1, 6*s + 2, 5*s + 1, 8*s + 1, false},
		"dated in the future":   {1, 9 * s, 5*s + 1, 8*s + 1, false},
		"changed in the future": {1, 5*s + 1, 9*s + 1, 8*s + 1, false},
		"whole seconds":         {1, 5 * s, 5 * s, 8 * s, false},
		"another disk":          {2, 5*s + 1, 6*s + 1, 8*s + 1, false},
	} {
		r := record{stamp: stamp{Device: c.device, MTime: c.mtime, CTime: c.ctime}, Read: c.read}
		if got := x.trusts(r); got != c.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

// A file written while it is read is read again, and refused if it never stops.
func TestBuildReadsAgainAFileThatChanges(t *testing.T) {
	for _, times := range []int64{1, maxReads - 1, maxReads} {
		dir := gitRepo(t)
		var changes atomic.Int64
		stampOf = func(info fs.FileInfo) (stamp, bool) {
			st, ok := statStamp(info)
			// Called before the reading: what it writes is what is read.
			if info.Name() == "tracked.txt" {
				if n := changes.Add(1); n%2 == 1 && n/2 < times {
					write(t, dir, "tracked.txt", fmt.Sprintf("content %d", n))
				}
			}
			return st, ok
		}
		m, err := Build(dir, Options{})
		stampOf = statStamp
		if times == maxReads {
			if err == nil || !strings.Contains(err.Error(), "tracked.txt keeps changing") {
				t.Fatalf("got %v", err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(m, build(t, dir, "")) {
			t.Fatalf("%d changes: %v %+v", times, err, m)
		}
	}
}

func TestIndexFile(t *testing.T) {
	clock := useClock(t, false)
	home := t.TempDir()
	dir, folder := gitRepo(t), filepath.Join(home, "cache", "index")
	index := filepath.Join(folder, strings.Repeat("1", 64))
	clock.jump(3 * time.Second)
	build(t, dir, index)
	for p, want := range map[string]fs.FileMode{filepath.Join(home, "cache"): 0o700, folder: 0o700, index: 0o600} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != want {
			t.Fatalf("%s: %v %v", p, info, err)
		}
	}
	// Unchanged: the same file stays, only marked as used. The others go.
	unused, forgotten, recent := strings.Repeat("2", 64), indexTmp+"1", strings.Repeat("3", 64)
	for _, name := range []string{unused, forgotten, recent, "notes"} {
		write(t, folder, name, "{}")
	}
	old := time.Now().Add(-31 * 24 * time.Hour)
	for _, name := range []string{unused, forgotten, "notes", filepath.Base(index)} {
		if err := os.Chtimes(filepath.Join(folder, name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	build(t, dir, index)
	after, err := os.Stat(index)
	if err != nil || !os.SameFile(before, after) || time.Since(after.ModTime()) > time.Hour {
		t.Fatalf("rewritten, or not marked as used: %v %v", after, err)
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{filepath.Base(index), recent, "notes"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("left %v", names)
	}
	// A disk that takes no index costs only time.
	write(t, home, "file", "")
	build(t, dir, filepath.Join(home, "file", "index"))
}

func TestIndexSharedByTwoRuns(t *testing.T) {
	clock := useClock(t, false)
	dir, index := gitRepo(t), filepath.Join(t.TempDir(), "index")
	clock.jump(3 * time.Second)
	want := build(t, dir, "")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 5 {
				_ = os.Remove(index) // so that each run writes it
				if m, err := Build(dir, Options{Index: index}); err != nil || !reflect.DeepEqual(m, want) {
					t.Errorf("got %v %+v", err, m)
				}
			}
		})
	}
	wg.Wait()
	build(t, dir, index)
	if f := readIndex(t, index); len(f.Files) != 2 {
		t.Fatalf("got %+v", f)
	}
	if left, err := os.ReadDir(filepath.Dir(index)); err != nil || len(left) != 1 {
		t.Fatalf("left %v %v", left, err)
	}
}
