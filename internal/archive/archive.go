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
	id := m.ID()
	a.mu.RLock()
	defer a.mu.RUnlock()
	err = WriteAtomic(a.manifestPath(id), 0o600, func(w io.Writer) error {
		_, err := w.Write(b)
		return err
	})
	if err != nil {
		return "", nil, err
	}
	missing, err := a.confirm(id, m)
	if err != nil {
		return "", nil, err
	}
	return id, missing, nil
}

// Manifest returns a stored manifest.
func (a *Archive) Manifest(id string) (snapshot.Manifest, error) {
	var m snapshot.Manifest
	if err := checkHash(id); err != nil {
		return m, err
	}
	b, err := os.ReadFile(a.manifestPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return m, fmt.Errorf("manifest %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return snapshot.Manifest{}, fmt.Errorf("manifest %s: %w: %w", id, errDamaged, err)
	}
	if m.ID() != id {
		return snapshot.Manifest{}, fmt.Errorf("manifest %s: %w", id, errDamaged)
	}
	return m, nil
}

// Touch renews the dates of a snapshot and returns the contents it lacks.
func (a *Archive) Touch(id string) ([]string, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	m, err := a.Manifest(id)
	if err != nil {
		return nil, err
	}
	return a.confirm(id, m)
}

// confirm renews the dates of a stored manifest and of its contents, and lists
// those to upload. The caller holds mu.
func (a *Archive) confirm(id string, m snapshot.Manifest) ([]string, error) {
	var files []snapshot.Entry
	seen := map[string]bool{}
	for _, e := range m.Entries {
		if e.Link == "" && !seen[e.SHA256] {
			seen[e.SHA256] = true
			files = append(files, e)
		}
	}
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
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	var missing []string
	for n, e := range files {
		if lacks[n] {
			missing = append(missing, e.SHA256)
		}
	}
	// Last: a Prune that reads its clock during the loop above must find the
	// manifest, and so every content it refers to, newer than its cutoff.
	if err := a.touch(a.manifestPath(id)); err != nil {
		return nil, err
	}
	return missing, nil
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
		m, err := a.Manifest(id)
		switch {
		case errors.Is(err, errDamaged):
			if err := os.Remove(path); err != nil {
				errs = append(errs, err)
			}
		case err != nil:
			errs = append(errs, err)
			unknown = true
		default:
			for _, e := range m.Entries {
				refs[e.SHA256] = true
			}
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
