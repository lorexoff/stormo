package server

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"

	"github.com/lorexoff/stormo/internal/model"
	"github.com/lorexoff/stormo/internal/store"
)

// Nodes run project code, so what they send is bounded.
const (
	maxLogSize           = 256 << 20 // per attempt
	defaultArtifactQuota = 2 << 30   // bytes per attempt
	defaultArtifactFiles = 10000     // files and directories per attempt
	maxArtifactPath      = 1024
	maxFileName          = 255
)

var (
	errTooLarge = errors.New("too large")
	errQuota    = fmt.Errorf("artifacts over the quota of the attempt: %w", errTooLarge)
	errEntries  = fmt.Errorf("too many artifacts and folders in the attempt: %w", errTooLarge)
)

// Every attempt has a directory named after its lease, with
//
//	log         its output
//	artifacts/  its files, under their own names
//	tmp/        uploads that are not complete
//
// so a write that arrives after the lease was lost harms nobody. Only leases
// read from the database become paths.
func (c *Core) leaseDir(lease string) string { return filepath.Join(c.cfg.DataDir, "leases", lease) }

// leaseName is what the store generates.
var leaseName = regexp.MustCompile(`^[0-9a-f]{32}$`)

// writeLog writes at an offset, so a block sent again after a lost answer
// lands on itself. Blocks come in order, one at a time: a reader that follows
// the log would skip what is filled in later.
func (c *Core) writeLog(ctx context.Context, who caller, lease string, offset int64, b []byte) error {
	if offset < 0 {
		return refuse(model.ExitConfig, "invalid offset %d", offset)
	}
	if offset > maxLogSize-int64(len(b)) {
		return fmt.Errorf("log over %d MiB: %w", maxLogSize>>20, errTooLarge)
	}
	a, err := c.store.CheckLease(ctx, who.node, lease)
	if err != nil {
		return err
	}
	if err := c.check(who); err != nil {
		return err
	}
	if err := c.needRoom(minFreeLogs); err != nil {
		return err
	}
	dir := c.leaseDir(a.Lease)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "log"), os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: named after a stored lease
	if err != nil {
		return err
	}
	_, err = c.writeAt(f, b, offset)
	return errors.Join(err, f.Close())
}

// started returns the lease of the attempt whose files a job shows: the last
// one that started, or "" if none has.
func (c *Core) started(ctx context.Context, jobID string) (string, error) {
	attempts, err := c.store.Attempts(ctx, jobID)
	if err != nil {
		return "", fmt.Errorf("job %q: %w", jobID, err)
	}
	var last model.Attempt
	for _, a := range attempts {
		if a.Number > last.Number {
			last = a
		}
	}
	return last.Lease, nil
}

// openLog opens the log of a job at an offset. The file is nil if there is no
// output yet.
func (c *Core) openLog(ctx context.Context, jobID string, from int64) (lease string, f *os.File, err error) {
	if from < 0 {
		return "", nil, refuse(model.ExitConfig, "invalid offset %d", from)
	}
	lease, err = c.started(ctx, jobID)
	if err != nil || lease == "" {
		return "", nil, err
	}
	f, err = os.Open(filepath.Join(c.leaseDir(lease), "log"))
	if errors.Is(err, fs.ErrNotExist) {
		return lease, nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return "", nil, errors.Join(err, f.Close())
	}
	return lease, f, nil
}

// checkArtifactPath accepts what every platform can store under that name. The
// path comes from a node, which runs project code.
func checkArtifactPath(p string) error {
	ok := p != "." && len(p) <= maxArtifactPath && path.Clean(p) == p && filepath.IsLocal(filepath.FromSlash(p)) &&
		utf8.ValidString(p) && !strings.ContainsRune(p, 0)
	for _, name := range strings.Split(p, "/") {
		ok = ok && len(name) <= maxFileName
	}
	if !ok {
		return refuse(model.ExitConfig, "invalid artifact path %q", p)
	}
	return nil
}

// usage counts what an attempt stores, with what its running uploads have
// reserved, so that together they respect the quota without a lock while they
// receive data.
type usage struct {
	uploads int // running, guarded by Core.mu
	load    sync.Once
	loadErr error

	mu      sync.Mutex // guards what follows, and the move of a complete file
	bytes   int64
	entries int
}

// openUsage returns the usage of an attempt, counted from the disk when no
// other upload is running. Call closeUsage after use, whatever the error.
func (c *Core) openUsage(lease string) (*usage, error) {
	c.mu.Lock()
	u := c.uploads[lease]
	if u == nil {
		u = &usage{}
		c.uploads[lease] = u
	}
	u.uploads++
	c.mu.Unlock()
	u.load.Do(func() { u.loadErr = u.count(c.leaseDir(lease)) })
	return u, u.loadErr
}

func (c *Core) closeUsage(lease string, u *usage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if u.uploads--; u.uploads == 0 {
		delete(c.uploads, lease)
	}
}

// count prepares the directory of an attempt. Directories count as entries:
// they cost an inode like files do.
//
// limit: walks the artifacts at every upload that runs alone; keep the
// counts in the database if attempts with thousands of artifacts get slow.
func (u *usage) count(dir string) error {
	tmp, artifacts := filepath.Join(dir, "tmp"), filepath.Join(dir, "artifacts")
	// No upload is running, so anything here is left from a crash.
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := errors.Join(os.MkdirAll(tmp, 0o700), os.MkdirAll(artifacts, 0o700)); err != nil {
		return err
	}
	return filepath.WalkDir(artifacts, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == artifacts {
			return err
		}
		u.entries++
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		u.bytes += info.Size()
		return nil
	})
}

// saveArtifact stores a file of an attempt. It appears under its name once
// complete, in place of an earlier upload.
func (c *Core) saveArtifact(ctx context.Context, who caller, lease, name string, r io.Reader) error {
	if err := checkArtifactPath(name); err != nil {
		return err
	}
	a, err := c.store.CheckLease(ctx, who.node, lease)
	if err != nil {
		return err
	}
	u, err := c.openUsage(a.Lease)
	defer c.closeUsage(a.Lease, u)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(c.leaseDir(a.Lease))
	if err != nil {
		return err
	}
	defer root.Close()

	up := &upload{u: u, writeAt: c.writeAt, quota: c.artifactQuota, entries: c.artifactFiles}
	target := path.Join("artifacts", name)
	info, err := root.Lstat(target)
	replaces := err == nil
	if replaces {
		up.credit = info.Size() // given back when the new file takes its place
	}
	if err := up.reserveEntry(replaces); err != nil {
		return err
	}
	stored := false
	defer func() {
		if !stored {
			up.release()
		}
	}()

	tmp := path.Join("tmp", rand.Text())
	if up.f, err = root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err != nil {
		return err
	}
	defer func() {
		if !stored {
			_ = up.f.Close()
			if err := root.Remove(tmp); err != nil {
				c.log.Warn("remove an incomplete upload", "err", err)
			}
		}
	}()
	if _, err := io.Copy(up, c.whileRoom(r, minFreeResults)); err != nil {
		return err
	}
	// Artifacts have no hash that would give away a file cut by a power loss.
	if err := errors.Join(up.f.Sync(), up.f.Close()); err != nil {
		return err
	}
	if err := c.check(who); err != nil {
		return err
	}
	created, err := up.publish(root, tmp, name)
	if err != nil {
		return err
	}
	stored = true
	return syncFolders(root, target, created)
}

// upload writes a file and reserves its size as it grows.
type upload struct {
	u       *usage
	f       *os.File
	writeAt func(*os.File, []byte, int64) (int, error)
	quota   int64 // bytes of the attempt
	entries int   // files and directories of the attempt
	credit  int64 // size of the file it replaces, on top of the quota
	size    int64
}

func (up *upload) reserveEntry(replaces bool) error {
	up.u.mu.Lock()
	defer up.u.mu.Unlock()
	if !replaces && up.u.entries >= up.entries {
		return errEntries
	}
	up.u.entries++
	return nil
}

func (up *upload) Write(p []byte) (int, error) {
	up.u.mu.Lock()
	fits := up.u.bytes+int64(len(p)) <= up.quota+up.credit
	if fits {
		up.u.bytes += int64(len(p))
	}
	up.u.mu.Unlock()
	if !fits {
		return 0, errQuota
	}
	offset := up.size
	up.size += int64(len(p))
	return up.writeAt(up.f, p, offset)
}

func (up *upload) release() {
	up.u.mu.Lock()
	defer up.u.mu.Unlock()
	up.u.bytes -= up.size
	up.u.entries--
}

// publish moves a complete file to its name and returns how many folders it had
// to create. The limits are checked again here, because the size that the upload
// was allowed to replace may be gone already.
func (up *upload) publish(root *os.Root, tmp, name string) (created int, err error) {
	u := up.u
	u.mu.Lock()
	defer u.mu.Unlock()
	parts := strings.Split(name, "/")
	var old fs.FileInfo
	at := "artifacts"
	for i, part := range parts {
		info, err := root.Lstat(path.Join(at, part))
		if errors.Is(err, fs.ErrNotExist) {
			created = len(parts) - 1 - i
			break
		}
		if err != nil {
			return 0, err
		}
		if err := checkSpelling(root, at, part, info, name); err != nil {
			return 0, err
		}
		at = path.Join(at, part)
		if last := i == len(parts)-1; info.IsDir() == last {
			return 0, refuse(model.ExitConfig, "artifact path %q: %q is both a file and a directory", name, strings.TrimPrefix(at, "artifacts/"))
		} else if last {
			old = info
		}
	}
	var freed int64
	if old != nil {
		freed = old.Size()
	}
	if u.bytes-freed > up.quota {
		return 0, errQuota
	}
	if created > 0 && u.entries+created > up.entries {
		return 0, errEntries
	}
	// Counted first, and also if what follows fails: some folders may be there,
	// and counting too many is harmless until the next count from the disk.
	u.entries += created
	target := path.Join("artifacts", name)
	if err := root.MkdirAll(path.Dir(target), 0o700); err != nil {
		return 0, err
	}
	if err := root.Rename(tmp, target); err != nil {
		return 0, err
	}
	u.bytes -= freed
	if old != nil {
		u.entries--
	}
	return created, nil
}

// checkSpelling refuses a name that exists in dir only because the disk ignores
// case or takes different forms of an accent for equal: the artifact would
// replace, or be listed under, another one.
func checkSpelling(root *os.Root, dir, name string, found fs.FileInfo, artifact string) error {
	d, err := root.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if err != nil || slices.Contains(names, name) {
		return err
	}
	other := name
	for _, n := range names {
		if info, err := root.Lstat(path.Join(dir, n)); err == nil && os.SameFile(info, found) {
			other = n
		}
	}
	return refuse(model.ExitConfig, "artifact path %+q: the coordinator's disk cannot tell it from the existing %+q",
		artifact, strings.TrimPrefix(path.Join(dir, other), "artifacts/"))
}

// syncFolders makes a published name survive a power cut, with the folders
// created for it.
func syncFolders(root *os.Root, target string, created int) error {
	for dir := path.Dir(target); created >= 0; dir, created = path.Dir(dir), created-1 {
		d, err := root.Open(dir)
		if err != nil {
			return err
		}
		if err := errors.Join(d.Sync(), d.Close()); err != nil {
			return err
		}
	}
	return nil
}

// artifacts lists the files of a job's last started attempt.
func (c *Core) artifacts(ctx context.Context, jobID string) (lease string, names []string, err error) {
	names = []string{}
	lease, err = c.started(ctx, jobID)
	if err != nil || lease == "" {
		return "", names, err
	}
	dir := filepath.Join(c.leaseDir(lease), "artifacts")
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		names = append(names, filepath.ToSlash(rel))
		return err
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", nil, err
	}
	return lease, names, nil
}

// openArtifact opens a file of a job's last started attempt.
func (c *Core) openArtifact(ctx context.Context, jobID, name string) (lease string, f *os.File, err error) {
	if err := checkArtifactPath(name); err != nil {
		return "", nil, err
	}
	lease, err = c.started(ctx, jobID)
	if err != nil {
		return "", nil, err
	}
	missing := fmt.Errorf("artifact %q of job %s: %w", name, jobID, store.ErrNotFound)
	if lease == "" {
		return "", nil, missing
	}
	root, err := os.OpenRoot(c.leaseDir(lease))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, missing
	}
	if err != nil {
		return "", nil, err
	}
	defer root.Close()
	f, err = root.Open(path.Join("artifacts", name))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return "", nil, missing
	}
	if err != nil {
		return "", nil, err
	}
	info, err := f.Stat()
	if err == nil && info.IsDir() {
		err = missing
	}
	if err != nil {
		return "", nil, errors.Join(err, f.Close())
	}
	return lease, f, nil
}

// retain applies the retention rules, except for a day after the clock jumped.
func (c *Core) retain(ctx context.Context) error {
	forgotten, settled, err := c.store.Forget(ctx, c.cfg.KeepHistory, auditRetention)
	if err != nil || !settled {
		return err
	}
	// If this is cut short, prune takes the rest when it is old.
	var errs []error
	for _, lease := range forgotten {
		errs = append(errs, os.RemoveAll(c.leaseDir(lease)))
	}
	return errors.Join(append(errs, c.prune(ctx))...)
}

// prune removes old files. A snapshot in use, or touched in the last
// 24 hours, always stays.
func (c *Core) prune(ctx context.Context) error {
	now := c.cfg.Now()
	live, err := c.store.LiveSnapshots(ctx, now.Add(-c.cfg.KeepSnapshots))
	if err != nil {
		return err
	}
	errs := []error{c.archive.Prune(live, minSnapshotAge)}
	dirs, err := os.ReadDir(filepath.Join(c.cfg.DataDir, "leases"))
	errs = append(errs, err)
	for _, d := range dirs {
		if ctx.Err() != nil {
			break
		}
		if !leaseName.MatchString(d.Name()) { // not ours: the user names the data folder
			continue
		}
		a, err := c.store.Attempt(ctx, d.Name())
		ended := a.Ended
		if errors.Is(err, store.ErrNotFound) { // the database is older than the files
			var info fs.FileInfo
			if info, err = d.Info(); err == nil {
				ended = info.ModTime()
			}
		}
		if err == nil && !ended.IsZero() && ended.Before(now.Add(-c.cfg.KeepFiles)) {
			err = os.RemoveAll(filepath.Join(c.cfg.DataDir, "leases", d.Name()))
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
