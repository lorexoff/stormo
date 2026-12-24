// Package archive stores the coordinator's code snapshots: manifests by ID
// and file contents by hash.
package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"iter"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lorexoff/stormo/internal/snapshot"
)

var (
	// ErrNotFound means the archive does not have what was asked for.
	ErrNotFound = errors.New("not in the archive")
	// ErrHash means a content does not match its hash.
	ErrHash = errors.New("content hash mismatch")
	// ErrInvalid means the caller sent a malformed manifest, ID or hash.
	ErrInvalid = errors.New("invalid input")

	// errDamaged marks a manifest that was read but is not what was written.
	errDamaged = fmt.Errorf("damaged manifest: %w", ErrNotFound)
)

// staleUpload is how long a temporary file stays, so that a running upload is
// never cut.
const staleUpload = 24 * time.Hour

const (
	confirmers = 8
	minShare   = 64 // contents worth a goroutine

	confirmBatch = 4096 // entries of a manifest held at once

	// MaxMissing is how many missing contents Touch names.
	MaxMissing = 1000
)

// Archive keeps manifests in manifests/<id>.json and contents in
// blobs/<first two hash chars>/<hash>. The date of a file is its mtime.
type Archive struct {
	dir string
	now func() time.Time
	// mu is held for writing while removing, and for reading while publishing
	// or confirming content.
	mu sync.RWMutex
}

// Open creates the archive directories if needed.
func Open(dir string, now func() time.Time) (*Archive, error) {
	a := &Archive{dir: dir, now: now}
	for _, sub := range []string{"manifests", "blobs", "tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return nil, err
		}
	}
	return a, nil
}

func checkHash(s string) error {
	if !snapshot.ValidHash(s) {
		return fmt.Errorf("%w: not a SHA-256: %q", ErrInvalid, s)
	}
	return nil
}

func (a *Archive) manifestPath(id string) string {
	return filepath.Join(a.dir, "manifests", id+".json")
}

func (a *Archive) blobPath(sha string) string { return filepath.Join(a.dir, "blobs", sha[:2], sha) }

// touch sets the date of a file to the archive's clock.
func (a *Archive) touch(path string) error {
	now := a.now()
	return os.Chtimes(path, now, now)
}

// PutManifest stores m and returns its ID and the contents still to upload.
func (a *Archive) PutManifest(m snapshot.Manifest) (string, []string, error) {
	if err := m.Validate(); err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(b) // as m.ID does
	id := hex.EncodeToString(sum[:])
	a.mu.RLock()
	defer a.mu.RUnlock()
	err = WriteAtomic(a.manifestPath(id), 0o600, func(w io.Writer) error {
		_, err := w.Write(b)
		return err
	})
	if err != nil {
		return "", nil, err
	}
	missing, err := a.confirm(id, math.MaxInt, func(yield func(snapshot.Entry, error) bool) {
		for _, e := range m.Entries {
			if !yield(e, nil) {
				return
			}
		}
	})
	if err != nil {
		return "", nil, err
	}
	return id, missing, nil
}

// Manifest opens a stored manifest, in JSON. Its ID is the hash of these bytes,
// which are checked before.
//
// A manifest can take 64 MiB, and many requests can ask for one at the same time:
// nothing here or in Entries holds it whole.
func (a *Archive) Manifest(id string) (io.ReadCloser, error) {
	if err := checkHash(id); err != nil {
		return nil, err
	}
	f, err := os.Open(a.manifestPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("manifest %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	if err == nil && hex.EncodeToString(h.Sum(nil)) != id {
		err = fmt.Errorf("manifest %s: %w", id, errDamaged)
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

// Entries reads a stored manifest one entry at a time. After an error there are
// no more.
func (a *Archive) Entries(id string) iter.Seq2[snapshot.Entry, error] {
	return func(yield func(snapshot.Entry, error) bool) {
		f, err := a.Manifest(id)
		if err != nil {
			yield(snapshot.Entry{}, err)
			return
		}
		defer f.Close()
		d := json.NewDecoder(f)
		// {"entries":[ or, if there are none, {"entries":null
		var last json.Token
		for range 3 {
			if last, err = d.Token(); err != nil {
				yield(snapshot.Entry{}, fmt.Errorf("manifest %s: %w", id, err))
				return
			}
		}
		for last != nil && d.More() {
			var e snapshot.Entry
			if err := d.Decode(&e); err != nil {
				yield(e, fmt.Errorf("manifest %s: %w", id, err))
				return
			}
			if !yield(e, nil) {
				return
			}
		}
	}
}

// Touch renews the dates of a snapshot and returns the contents it lacks, the
// first MaxMissing at most. If there are that many, it has not looked further.
func (a *Archive) Touch(id string) ([]string, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.confirm(id, MaxMissing, a.Entries(id))
}

// confirm renews the dates of a stored manifest and of its contents, and lists
// those to upload, until there are most of them. The caller holds mu.
func (a *Archive) confirm(id string, most int, entries iter.Seq2[snapshot.Entry, error]) (missing []string, err error) {
	lacks := map[string]bool{}
	files := make([]snapshot.Entry, 0, confirmBatch)
	seen := map[string]bool{} // in files
	confirm := func() error {
		absent, err := a.confirmBlobs(files)
		for _, sha := range absent {
			if !lacks[sha] {
				lacks[sha] = true
				missing = append(missing, sha)
			}
		}
		files = files[:0]
		clear(seen)
		return err
	}
	for e, err := range entries {
		if err != nil {
			return nil, err
		}
		if e.Link != "" || seen[e.SHA256] {
			continue
		}
		seen[e.SHA256] = true
		// Without the path, which can be long.
		if files = append(files, snapshot.Entry{Size: e.Size, SHA256: e.SHA256}); len(files) < confirmBatch {
			continue
		}
		if err := confirm(); err != nil {
			return nil, err
		}
		if len(missing) >= most {
			return missing[:most], nil
		}
	}
	if err := confirm(); err != nil {
		return nil, err
	}
	// Last: a Prune that reads its clock during the loop above must find the
	// manifest, and so every content it refers to, newer than its cutoff.
	if err := a.touch(a.manifestPath(id)); err != nil {
		return nil, err
	}
	return missing[:min(len(missing), most)], nil
}

// confirmBlobs renews the dates of different contents and lists those to upload.
func (a *Archive) confirmBlobs(files []snapshot.Entry) (missing []string, err error) {
	// Thousands of dates take a while: several at a time, in shares of the list.
	lacks := make([]bool, len(files))
	share := max(minShare, (len(files)+confirmers-1)/confirmers)
	errs := make([]error, confirmers)
	var wg sync.WaitGroup
	for i := 0; i*share < len(files); i++ {
		wg.Go(func() {
			for n := i * share; n < min(len(files), (i+1)*share) && errs[i] == nil; n++ {
				lacks[n], errs[i] = a.confirmBlob(files[n])
			}
		})
	}
	wg.Wait()
	for n, e := range files {
		if lacks[n] {
			missing = append(missing, e.SHA256)
		}
	}
	return missing, errors.Join(errs...)
}

// confirmBlob renews the date of a content, or reports that it is to upload.
func (a *Archive) confirmBlob(e snapshot.Entry) (missing bool, err error) {
	path := a.blobPath(e.SHA256)
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// Contents are not fsynced one by one (on macOS that adds minutes to a
	// first upload), so a power cut may leave one short: the size gives it
	// away here, the hash when it is read.
	if info.Size() != e.Size {
		return true, nil
	}
	return false, a.touch(path)
}

// PutBlob stores r under sha. The content appears only once fully written and
// verified, and replaces what was there.
func (a *Archive) PutBlob(sha string, r io.Reader) error {
	if err := checkHash(sha); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Join(a.dir, "tmp"), tmpPrefix+"*")
	if err != nil {
		return err
	}
	stored := false
	defer func() {
		if !stored { // a leftover is Prune's job
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), r); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sha {
		return fmt.Errorf("%w: want %s, got %s", ErrHash, sha, got)
	}
	if err := f.Close(); err != nil {
		return err
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	path := a.blobPath(sha)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := a.touch(f.Name()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	stored = true
	return nil
}

// Content is a stored content with its size.
type Content struct {
	io.ReadCloser
	Size int64
}

// Blob opens a content. Reading it to the end verifies the hash: a damaged
// content yields ErrHash instead of io.EOF and is removed.
func (a *Archive) Blob(sha string) (Content, error) {
	if err := checkHash(sha); err != nil {
		return Content{}, err
	}
	f, err := os.Open(a.blobPath(sha))
	if errors.Is(err, fs.ErrNotExist) {
		return Content{}, fmt.Errorf("blob %s: %w", sha, ErrNotFound)
	}
	if err != nil {
		return Content{}, err
	}
	info, err := f.Stat()
	if err != nil {
		return Content{}, errors.Join(err, f.Close())
	}
	return Content{&verified{a: a, f: f, sha: sha, h: sha256.New()}, info.Size()}, nil
}

type verified struct {
	a   *Archive
	f   *os.File
	sha string
	h   hash.Hash
	err error
}

func (v *verified) Read(p []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	n, err := v.f.Read(p)
	v.h.Write(p[:n])
	if errors.Is(err, io.EOF) && hex.EncodeToString(v.h.Sum(nil)) != v.sha {
		err = fmt.Errorf("blob %s: %w", v.sha, ErrHash)
		if rmErr := v.a.drop(v.sha, v.f); rmErr != nil {
			err = errors.Join(err, rmErr)
		}
	}
	v.err = err
	return n, err
}

func (v *verified) Close() error { return v.f.Close() }

// drop removes a damaged content, unless an upload has replaced the file that
// was read in the meantime.
func (a *Archive) drop(sha string, read *os.File) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	was, err := read.Stat()
	if err != nil {
		return err
	}
	is, err := os.Stat(a.blobPath(sha))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || !os.SameFile(was, is) {
		return err
	}
	return os.Remove(a.blobPath(sha))
}

// Prune removes the manifests that are neither in keep nor younger than
// minAge, then the contents that no remaining manifest refers to and are not
// younger than minAge. It goes on past errors and returns them all. What does not
// have the name of a file of the archive stays: the user names the folder.
func (a *Archive) Prune(keep map[string]bool, minAge time.Duration) error {
	// The clock is read before waiting for the lock: what gets confirmed while
	// this call waits is newer than the cutoff and stays.
	start := a.now()
	cutoff, stale := start.Add(-minAge), start.Add(-staleUpload)
	a.mu.Lock()
	defer a.mu.Unlock()

	var errs []error
	refs := map[string]bool{}
	// A manifest that cannot be read may refer to any content.
	unknown := false

	// remove deletes a file whose date is before limit, and reports whether
	// the file is still there.
	remove := func(path string, d fs.DirEntry, limit time.Time) bool {
		info, err := d.Info()
		if err == nil {
			if !info.ModTime().Before(limit) {
				return true
			}
			err = os.Remove(path)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
			return true
		}
		return false
	}
	walk := func(sub string, visit func(path string, d fs.DirEntry)) {
		err := filepath.WalkDir(filepath.Join(a.dir, sub), func(path string, d fs.DirEntry, err error) error {
			switch {
			case errors.Is(err, fs.ErrNotExist): // an upload just finished with it
			case err != nil:
				errs = append(errs, err)
			case !d.IsDir():
				visit(path, d)
			}
			return nil
		})
		if err != nil {
			errs = append(errs, err)
		}
	}

	manifests := filepath.Join(a.dir, "manifests")
	entries, err := os.ReadDir(manifests)
	if err != nil {
		return err
	}
	for _, d := range entries {
		path := filepath.Join(manifests, d.Name())
		if strings.HasPrefix(d.Name(), tmpPrefix) {
			remove(path, d, stale)
			continue
		}
		id, ok := strings.CutSuffix(d.Name(), ".json")
		if !ok || !snapshot.ValidHash(id) {
			continue
		}
		if !keep[id] && !remove(path, d, cutoff) {
			continue
		}
		var err error
		for e, wrong := range a.Entries(id) {
			if err = wrong; err == nil {
				refs[e.SHA256] = true
			}
		}
		switch {
		case errors.Is(err, errDamaged):
			if err := os.Remove(path); err != nil {
				errs = append(errs, err)
			}
		case err != nil:
			errs = append(errs, err)
			unknown = true
		}
	}

	walk("tmp", func(path string, d fs.DirEntry) {
		if strings.HasPrefix(d.Name(), tmpPrefix) {
			remove(path, d, stale)
		}
	})
	if !unknown {
		walk("blobs", func(path string, d fs.DirEntry) {
			if snapshot.ValidHash(d.Name()) && !refs[d.Name()] {
				remove(path, d, cutoff)
			}
		})
	}
	return errors.Join(errs...)
}
