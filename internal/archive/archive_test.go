package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lorexoff/stormo/internal/snapshot"
)

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func manifest(contents ...string) snapshot.Manifest {
	var m snapshot.Manifest
	for i, c := range contents {
		m.Entries = append(m.Entries, snapshot.Entry{Path: fmt.Sprintf("f%d", i), Mode: 0o644, Size: int64(len(c)), SHA256: sum(c)})
	}
	return m
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func open(t *testing.T) (*Archive, string, *clock) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "archive")
	c := &clock{time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	a, err := Open(dir, c.now)
	if err != nil {
		t.Fatal(err)
	}
	return a, dir, c
}

// store uploads a manifest with all its contents.
func store(t *testing.T, a *Archive, contents ...string) string {
	t.Helper()
	id, _, err := a.PutManifest(manifest(contents...))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range contents {
		if err := a.PutBlob(sum(c), strings.NewReader(c)); err != nil {
			t.Fatal(err)
		}
	}
	return id
}

func read(a *Archive, sha string) (string, error) {
	r, err := a.Blob(sha)
	if err != nil {
		return "", err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	return string(b), err
}

func prune(t *testing.T, a *Archive, keep map[string]bool, minAge time.Duration) {
	t.Helper()
	if err := a.Prune(keep, minAge); err != nil {
		t.Fatal(err)
	}
}

func files(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestPutThenGet(t *testing.T) {
	a, _, _ := open(t)
	id, missing, err := a.PutManifest(manifest("hello", "hello", "world"))
	if err != nil || id != manifest("hello", "hello", "world").ID() {
		t.Fatalf("id %q, %v", id, err)
	}
	if !slices.Equal(missing, []string{sum("hello"), sum("world")}) {
		t.Fatalf("missing %v", missing)
	}
	if err := a.PutBlob(sum("hello"), strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	missing, err = a.Touch(id)
	if err != nil || !slices.Equal(missing, []string{sum("world")}) {
		t.Fatalf("missing %v, %v", missing, err)
	}
	if got, err := read(a, sum("hello")); err != nil || got != "hello" {
		t.Fatalf("got %q, %v", got, err)
	}
	var m snapshot.Manifest
	f, err := a.Manifest(id)
	if err == nil {
		defer f.Close()
		err = json.NewDecoder(f).Decode(&m)
	}
	if err != nil || m.ID() != id {
		t.Fatalf("manifest %v, %v", m, err)
	}
}

func TestNotFound(t *testing.T) {
	a, _, _ := open(t)
	if _, err := a.Manifest(sum("no")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Manifest: %v", err)
	}
	if _, err := a.Touch(sum("no")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Touch: %v", err)
	}
	if _, err := a.Blob(sum("no")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Blob: %v", err)
	}
}

func TestPutRejectsHashMismatch(t *testing.T) {
	a, dir, _ := open(t)
	if err := a.PutBlob(sum("hello"), strings.NewReader("other")); !errors.Is(err, ErrHash) {
		t.Fatalf("got %v", err)
	}
	if left := files(t, dir); len(left) != 0 {
		t.Fatalf("rejected content left on disk: %v", left)
	}
}

type failing struct{ left int }

var errLost = errors.New("connection lost")

func (f *failing) Read(p []byte) (int, error) {
	if f.left == 0 {
		return 0, errLost
	}
	f.left--
	p[0] = 'x'
	return 1, nil
}

func TestPutInterruptedLeavesNoBlob(t *testing.T) {
	a, dir, _ := open(t)
	if err := a.PutBlob(sum("xxx"), &failing{left: 2}); !errors.Is(err, errLost) {
		t.Fatalf("got %v", err)
	}
	if left := files(t, dir); len(left) != 0 {
		t.Fatalf("partial blob left on disk: %v", left)
	}
}

func TestPutSameBlobTwiceIsSafe(t *testing.T) {
	a, _, _ := open(t)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- a.PutBlob(sum("same"), strings.NewReader("same"))
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got, err := read(a, sum("same")); err != nil || got != "same" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestRejectsInvalidInput(t *testing.T) {
	a, dir, _ := open(t)
	for _, bad := range []string{"", "ab", "../../etc/passwd", strings.ToUpper(sum("x")), "../" + sum("x")[3:]} {
		if err := a.PutBlob(bad, strings.NewReader("x")); !errors.Is(err, ErrInvalid) {
			t.Errorf("PutBlob(%q): %v", bad, err)
		}
		if _, err := a.Blob(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("Blob(%q): %v", bad, err)
		}
		if _, err := a.Manifest(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("Manifest(%q): %v", bad, err)
		}
		if _, err := a.Touch(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("Touch(%q): %v", bad, err)
		}
	}
	m := snapshot.Manifest{Entries: []snapshot.Entry{{Path: "../x", SHA256: sum("x")}}}
	if _, _, err := a.PutManifest(m); !errors.Is(err, ErrInvalid) {
		t.Errorf("PutManifest: %v", err)
	}
	if left := files(t, dir); len(left) != 0 {
		t.Fatalf("written: %v", left)
	}
}

func TestPruneKeepsReferenced(t *testing.T) {
	a, _, c := open(t)
	kept := store(t, a, "a")
	dropped := store(t, a, "b")
	c.advance(time.Second)
	prune(t, a, map[string]bool{kept: true}, 0)
	if got, err := read(a, sum("a")); err != nil || got != "a" {
		t.Fatalf("kept blob: %q, %v", got, err)
	}
	if _, err := a.Manifest(kept); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Manifest(dropped); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dropped manifest: %v", err)
	}
	if _, err := read(a, sum("b")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("dropped blob: %v", err)
	}
}

func TestRecentContentSurvives(t *testing.T) {
	a, _, c := open(t)
	id := store(t, a, "a")
	old := store(t, a, "old")
	c.advance(48 * time.Hour)
	if _, missing, err := a.PutManifest(manifest("a")); err != nil || len(missing) != 0 {
		t.Fatalf("missing %v, %v", missing, err)
	}
	if err := a.PutBlob(sum("loose"), strings.NewReader("loose")); err != nil {
		t.Fatal(err)
	}
	c.advance(23 * time.Hour)
	prune(t, a, nil, 24*time.Hour)
	for _, s := range []string{"a", "loose"} {
		if _, err := read(a, sum(s)); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if _, err := a.Manifest(id); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Manifest(old); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old manifest: %v", err)
	}
	if _, err := read(a, sum("old")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old blob: %v", err)
	}
}

func TestTruncatedManifestIsDropped(t *testing.T) {
	a, dir, c := open(t)
	id := store(t, a, "a")
	other := store(t, a, "b")
	path := filepath.Join(dir, "manifests", id+".json")
	if err := os.Truncate(path, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Manifest(id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before prune: %v", err)
	}
	c.advance(time.Second)
	prune(t, a, map[string]bool{id: true, other: true}, 24*time.Hour)
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("still on disk: %v", err)
	}
	if _, err := a.Manifest(id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after prune: %v", err)
	}
	if _, err := read(a, sum("b")); err != nil {
		t.Fatal(err)
	}
}

func TestUnreadableManifestKeepsBlobs(t *testing.T) {
	a, dir, c := open(t)
	old := store(t, a, "a")
	// A directory where a manifest should be cannot be read, so what it
	// refers to is unknown.
	unreadable := sum("unreadable")
	if err := os.Mkdir(filepath.Join(dir, "manifests", unreadable+".json"), 0o700); err != nil {
		t.Fatal(err)
	}
	c.advance(time.Second)
	if err := a.Prune(map[string]bool{unreadable: true}, 0); err == nil {
		t.Fatal("error swallowed")
	}
	if _, err := a.Manifest(old); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other manifests must still be pruned: %v", err)
	}
	if _, err := read(a, sum("a")); err != nil {
		t.Fatalf("blob removed while references are unknown: %v", err)
	}
}

// Only an unreadable manifest hides references: trouble in tmp does not stop
// the content sweep.
func TestUnreadableTmpStillSweepsBlobs(t *testing.T) {
	a, dir, c := open(t)
	store(t, a, "a")
	locked := filepath.Join(dir, "tmp", "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	c.advance(time.Second)
	if err := a.Prune(nil, 0); err == nil {
		t.Fatal("error swallowed")
	}
	if _, err := read(a, sum("a")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("blob not swept: %v", err)
	}
}

func TestCorruptBlobIsRequestedAgain(t *testing.T) {
	a, dir, _ := open(t)
	id := store(t, a, "hello")
	path := filepath.Join(dir, "blobs", sum("hello")[:2], sum("hello"))
	if err := os.WriteFile(path, []byte("jello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := read(a, sum("hello")); !errors.Is(err, ErrHash) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("still on disk: %v", err)
	}
	missing, err := a.Touch(id)
	if err != nil || !slices.Equal(missing, []string{sum("hello")}) {
		t.Fatalf("missing %v, %v", missing, err)
	}
}

func TestWrongSizeBlobIsMissing(t *testing.T) {
	a, dir, _ := open(t)
	id := store(t, a, "hello")
	if err := os.Truncate(filepath.Join(dir, "blobs", sum("hello")[:2], sum("hello")), 0); err != nil {
		t.Fatal(err)
	}
	missing, err := a.Touch(id)
	if err != nil || !slices.Equal(missing, []string{sum("hello")}) {
		t.Fatalf("missing %v, %v", missing, err)
	}
}

func TestOldReaderDoesNotRemoveRepairedBlob(t *testing.T) {
	a, dir, _ := open(t)
	store(t, a, "hello")
	path := filepath.Join(dir, "blobs", sum("hello")[:2], sum("hello"))
	if err := os.WriteFile(path, []byte("jello"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := a.Blob(sum("hello"))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := a.PutBlob(sum("hello"), strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); !errors.Is(err, ErrHash) {
		t.Fatalf("got %v", err)
	}
	if got, err := read(a, sum("hello")); err != nil || got != "hello" {
		t.Fatalf("repaired blob: %q, %v", got, err)
	}
}

// A Prune that started before Touch, and gets to run after it, must leave
// alone what Touch confirmed.
func TestPruneStartedBeforeTouch(t *testing.T) {
	var offset atomic.Int64
	var armed atomic.Bool
	started, resume := make(chan struct{}), make(chan struct{})
	a, err := Open(t.TempDir(), func() time.Time {
		now := time.Unix(1_800_000_000, 0).Add(time.Duration(offset.Add(1)))
		if armed.CompareAndSwap(true, false) {
			close(started)
			<-resume
		}
		return now
	})
	if err != nil {
		t.Fatal(err)
	}
	id := store(t, a, "a")
	armed.Store(true)
	done := make(chan error)
	go func() { done <- a.Prune(nil, 0) }()
	<-started
	var missing []string
	touched := make(chan struct{})
	go func() {
		defer close(touched)
		missing, err = a.Touch(id)
	}()
	select {
	case <-touched:
	case <-time.After(10 * time.Second):
		t.Fatal("Touch is blocked by a Prune that has only read the clock")
	}
	close(resume)
	if err != nil || len(missing) != 0 {
		t.Fatalf("missing %v, %v", missing, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := a.Manifest(id); err != nil {
		t.Fatal(err)
	}
	if _, err := read(a, sum("a")); err != nil {
		t.Fatal(err)
	}
}

// A Prune that starts while Touch is running must leave alone what Touch
// confirms.
func TestPruneStartedDuringTouch(t *testing.T) {
	var offset, calls atomic.Int64
	var armed atomic.Bool
	cutoffRead := make(chan struct{})
	done := make(chan error, 1)
	var a *Archive
	a, err := Open(t.TempDir(), func() time.Time {
		now := time.Unix(1_800_000_000, 0).Add(time.Duration(offset.Add(1)))
		if armed.Load() {
			switch calls.Add(1) {
			case 2: // Touch is halfway: start Prune and let it read the clock
				go func() { done <- a.Prune(nil, 0) }()
				<-cutoffRead
			case 3: // Prune reading the clock
				close(cutoffRead)
			}
		}
		return now
	})
	if err != nil {
		t.Fatal(err)
	}
	contents := []string{"a", "b", "c"}
	id := store(t, a, contents...)
	armed.Store(true)
	missing, err := a.Touch(id)
	if err != nil || len(missing) != 0 {
		t.Fatalf("missing %v, %v", missing, err)
	}
	if calls.Load() < 3 {
		t.Fatal("Prune did not start during Touch")
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := a.Manifest(id); err != nil {
		t.Fatal(err)
	}
	for _, c := range contents {
		if got, err := read(a, sum(c)); err != nil || got != c {
			t.Fatalf("confirmed content gone: %q, %v", got, err)
		}
	}
}

func TestPruneNeverRacesUpload(t *testing.T) {
	var armed atomic.Bool
	var delay atomic.Int64
	started := make(chan struct{}, 1)
	a, err := Open(t.TempDir(), func() time.Time {
		now := time.Now()
		if armed.CompareAndSwap(true, false) {
			started <- struct{}{}
			// Held between reading the clock and taking the lock, for a
			// different time each round, so that both orders happen.
			time.Sleep(time.Duration(delay.Load()))
		}
		return now
	})
	if err != nil {
		t.Fatal(err)
	}
	contents := []string{"a", "b", "c"}
	confirmed := 0
	for i := range 500 {
		done := make(chan error, 1)
		go func() { done <- a.Prune(nil, 0) }()
		id, _, err := a.PutManifest(manifest(contents...))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range contents {
			if err := a.PutBlob(sum(c), strings.NewReader(c)); err != nil {
				t.Fatal(err)
			}
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}

		// Touch runs against a Prune that is known to have started first.
		delay.Store(int64(i%10) * int64(100*time.Microsecond))
		armed.Store(true)
		go func() { done <- a.Prune(nil, 0) }()
		<-started
		missing, err := a.Touch(id)
		if err != nil && !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
		if pruneErr := <-done; pruneErr != nil {
			t.Fatal(pruneErr)
		}
		if err != nil || len(missing) != 0 {
			continue
		}
		confirmed++
		if _, err := a.Manifest(id); err != nil {
			t.Fatalf("round %d: confirmed manifest gone: %v", i, err)
		}
		for _, c := range contents {
			if got, err := read(a, sum(c)); err != nil || got != c {
				t.Fatalf("round %d: confirmed content gone: %q, %v", i, got, err)
			}
		}
	}
	if confirmed == 0 {
		t.Fatal("Touch never confirmed anything, the test proves nothing")
	}
	t.Logf("confirmed in %d rounds", confirmed)
}

func TestOldTemporaryFilesAreRemoved(t *testing.T) {
	a, dir, c := open(t)
	var old, recent []string
	for _, sub := range []string{"tmp", "manifests"} {
		for name, age := range map[string]time.Duration{".tmp-old": 25 * time.Hour, ".tmp-recent": 23 * time.Hour} {
			p := filepath.Join(dir, sub, name)
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			at := c.now().Add(-age)
			if err := os.Chtimes(p, at, at); err != nil {
				t.Fatal(err)
			}
			if age > 24*time.Hour {
				old = append(old, p)
			} else {
				recent = append(recent, p)
			}
		}
	}
	for _, minAge := range []time.Duration{0, 1000 * time.Hour} {
		prune(t, a, nil, minAge)
		for _, p := range old {
			if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s still there: %v", p, err)
			}
		}
		for _, p := range recent {
			if _, err := os.Stat(p); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestPermissions(t *testing.T) {
	a, dir, _ := open(t)
	store(t, a, "a")
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o600)
		if d.IsDir() {
			want = 0o700
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s: %o, want %o", p, got, want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Requests for snapshots do not wait for each other, however long one takes.
func TestTouchesDoNotWaitForEachOther(t *testing.T) {
	var armed atomic.Bool
	halfway, resume := make(chan struct{}), make(chan struct{})
	a, err := Open(t.TempDir(), func() time.Time {
		if armed.CompareAndSwap(true, false) {
			close(halfway)
			<-resume
		}
		return time.Now()
	})
	if err != nil {
		t.Fatal(err)
	}
	slow, small := store(t, a, "a"), store(t, a, "b")
	armed.Store(true)
	done := make(chan error, 31)
	touch := func(id string) {
		missing, err := a.Touch(id)
		if err == nil && len(missing) > 0 {
			err = fmt.Errorf("missing %v", missing)
		}
		done <- err
	}
	go touch(slow)
	<-halfway
	for range 30 {
		go touch(small)
	}
	for n := range 31 {
		if n == 30 { // all the small ones are over
			close(resume)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%d are done, the others wait", n)
		}
	}
}

func TestTouchNamesSoManyMissingContents(t *testing.T) {
	a, _, _ := open(t)
	var contents []string
	for i := range 2*confirmBatch + 1 {
		contents = append(contents, fmt.Sprint(i))
	}
	id, missing, err := a.PutManifest(manifest(contents...))
	if err != nil || len(missing) != len(contents) {
		t.Fatalf("%d of %d to upload, %v", len(missing), len(contents), err)
	}
	if missing, err = a.Touch(id); err != nil || len(missing) != MaxMissing || missing[0] != sum("0") {
		t.Errorf("%d missing, %v", len(missing), err)
	}
	// The last one alone, beyond the first batches.
	last := contents[len(contents)-1]
	for _, c := range contents[:len(contents)-1] {
		if err := a.PutBlob(sum(c), strings.NewReader(c)); err != nil {
			t.Fatal(err)
		}
	}
	if missing, err = a.Touch(id); err != nil || !slices.Equal(missing, []string{sum(last)}) {
		t.Errorf("%d missing, %v", len(missing), err)
	}
}

func TestManifestWithoutEntries(t *testing.T) {
	a, _, _ := open(t)
	for _, m := range []snapshot.Manifest{{}, {Entries: []snapshot.Entry{}}} {
		id, _, err := a.PutManifest(m)
		if err != nil || id != m.ID() {
			t.Fatal(id, err)
		}
		if missing, err := a.Touch(id); err != nil || len(missing) > 0 {
			t.Errorf("missing %v, %v", missing, err)
		}
	}
}
