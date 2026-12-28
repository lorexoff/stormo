// Package workspace keeps one stable directory per project, person and lane,
// updated in place so build caches survive between jobs.
package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/config"
	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/platform"
	"github.com/lorexoff/stormo/internal/snapshot"
)

// ErrLocked means another job holds the lane.
var ErrLocked = errors.New("workspace in use")

const lockName = "lock"

// Workspace is one lane of one folder of a project on a node.
type Workspace struct {
	root string
	src  string
	meta string
}

type fileState struct {
	SHA   string    `json:"sha"`
	Link  string    `json:"link,omitempty"`
	Mode  uint32    `json:"mode"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
}

// ValidFolder reports whether s can be the folder of a project under the root: a
// project, or what model.WorkspaceName gives for a person.
func ValidFolder(s string) bool {
	project, person, of := strings.Cut(s, "@")
	return config.ValidName(project) && (!of || config.ValidName(person))
}

// Open prepares the lane's directories. The folder is a project, or a project
// and a person.
func Open(root, folder string, lane int) (*Workspace, error) {
	if !ValidFolder(folder) {
		return nil, fmt.Errorf("invalid project name %q", folder)
	}
	base := filepath.Join(root, folder, fmt.Sprintf("lane-%d", lane))
	w := &Workspace{root: root, src: filepath.Join(base, "src"), meta: filepath.Join(base, "meta")}
	for _, dir := range []string{base, w.src, w.meta} {
		if err := ownDir(dir); err != nil {
			return nil, err
		}
	}
	return w, nil
}

// Root is the folder that holds the lanes of every project.
func (w *Workspace) Root() string { return w.root }

// Dir is where jobs run.
func (w *Workspace) Dir() string { return w.src }

// Lock takes the lane or returns ErrLocked. The kernel releases it if the
// agent dies, so a crash never leaves a lane blocked. The processes that such
// an agent left in the lane are stopped first.
func (w *Workspace) Lock() (func(), error) {
	unlock, err := w.lock()
	if err != nil {
		return nil, err
	}
	held.Store(w.meta, time.Now())
	return func() {
		held.Store(w.meta, time.Now())
		unlock()
	}, nil
}

// lock is Lock for who empties the lane, which is not a use of it.
func (w *Workspace) lock() (func(), error) {
	name := filepath.Join(w.meta, lockName)
	// A job can leave a pipe or a folder there, which would refuse every later
	// job. Nobody can hold such a lock.
	if info, err := os.Lstat(name); err == nil && !info.Mode().IsRegular() {
		root, err := openRoot(w.meta)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		if err := removeAll(root, lockName); err != nil {
			return nil, err
		}
	}
	unlock, err := platform.TryLock(name)
	if errors.Is(err, platform.ErrLocked) {
		return nil, ErrLocked
	}
	if err != nil {
		return nil, err
	}
	w.endGroups()
	return unlock, nil
}

// Cached reports whether the directory rel is a declared cache.
func Cached(rel string, cacheDirs []string) bool { return cached(rel, cacheDirs) }

// cached reports whether rel is a declared cache, a directory or a file. A name
// without a slash matches at any depth, as node_modules does in a monorepo.
func cached(rel string, cacheDirs []string) bool {
	for _, dir := range cacheDirs {
		if strings.Contains(dir, "/") {
			if rel == dir {
				return true
			}
		} else if path.Base(rel) == dir {
			return true
		}
	}
	return false
}

// ErrHash means that a content is not the one of its hash: another copy of it may
// be good.
var ErrHash = errors.New("content hash mismatch")

// Fetch gets contents and passes each to save once, in any order.
type Fetch func(shas []string, save func(sha string, r io.Reader) error) error

// Sync makes the directory match the manifest. In the cache directories it only
// touches the files of the copies, this one and the one before.
// It trusts nothing in the manifest: paths come from the client.
func (w *Workspace) Sync(m snapshot.Manifest, fetch Fetch, cacheDirs []string) error {
	if err := m.Validate(); err != nil {
		return err
	}
	wanted, parents := index(m)
	if w.ignoresCase() {
		if err := clash(m, parents); err != nil {
			return err
		}
	}
	root, err := openRoot(w.src)
	if err != nil {
		return err
	}
	defer root.Close()
	// Without one of its caches, what the last setup did is lost.
	if slices.ContainsFunc(w.lastSetup().CacheDirs, func(dir string) bool { return !slices.Contains(cacheDirs, dir) }) {
		if err := w.forgetSetup(); err != nil {
			return err
		}
	}
	if err := w.clean(root, wanted, parents, cacheDirs); err != nil {
		return err
	}
	state := w.loadState()
	if err := w.removeGone(root, state, wanted); err != nil {
		return err
	}
	// Saved before the first write: if this copy stops halfway, the next one
	// still knows which files it may have left in a cache.
	for p := range wanted {
		if _, ok := state[p]; !ok {
			state[p] = fileState{}
		}
	}
	if err := w.saveState(state); err != nil {
		return err
	}
	files := &writer{folder: folder{root: root}, owner: make(map[snapshot.FileID]string, len(m.Entries))}
	defer files.close()
	put := func(e snapshot.Entry, r io.Reader) error {
		err := withAccess(root, path.Dir(e.Path), func() error {
			st, err := files.apply(e, r)
			if err == nil {
				state[e.Path] = st
			}
			return err
		})
		if clash := (*snapshot.ClashError)(nil); errors.As(err, &clash) {
			state[clash.A], state[clash.B] = fileState{}, fileState{} // neither can be relied on
			return wayOut(clash)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", e.Path, err)
		}
		return nil
	}
	look := &folder{root: root}
	defer look.close()
	var shas []string // to fetch
	missing := map[string][]snapshot.Entry{}
	for _, e := range m.Entries {
		var there fs.FileInfo
		err := withAccess(root, path.Dir(e.Path), func() (err error) {
			if err := makeWay(root, e.Path, cacheDirs); err != nil {
				return err
			}
			there, err = current(look, state[e.Path], e)
			return err
		})
		if err != nil {
			return fmt.Errorf("%s: %w", e.Path, err)
		}
		switch {
		case there != nil:
			files.owner[snapshot.IDOf(there)] = e.Path
		case e.Link != "":
			if err := put(e, nil); err != nil {
				return errors.Join(err, w.saveState(state))
			}
		default:
			if missing[e.SHA256] == nil {
				shas = append(shas, e.SHA256)
			}
			missing[e.SHA256] = append(missing[e.SHA256], e)
		}
	}
	if len(shas) == 0 {
		return w.saveState(state)
	}
	err = fetch(shas, func(sha string, r io.Reader) error {
		same := missing[sha]
		if same == nil {
			return fmt.Errorf("content %s was not asked for", sha)
		}
		if err := put(same[0], r); err != nil {
			return err
		}
		for _, e := range same[1:] {
			if err := putCopy(root, same[0].Path, e, put); err != nil {
				return err
			}
		}
		delete(missing, sha)
		return nil
	})
	if err == nil && len(missing) > 0 {
		err = fmt.Errorf("%d contents did not come", len(missing))
	}
	// Also after a failure: what came does not have to come again.
	return errors.Join(err, w.saveState(state))
}

// putCopy gives e the content of a file just written.
func putCopy(root *os.Root, from string, e snapshot.Entry, put func(snapshot.Entry, io.Reader) error) error {
	// Open before e takes its place: the disk may take the two names for one.
	f, err := nowait.OpenIn(root, filepath.FromSlash(from))
	if err != nil {
		return err
	}
	defer f.Close()
	return put(e, f)
}

// makeWay removes what a job left in a cache where a file of the copy, or one
// of its folders, goes. Outside the caches clean has done it.
func makeWay(root *os.Root, rel string, cacheDirs []string) error {
	inCache := false
	for i := range len(rel) + 1 {
		if i < len(rel) && rel[i] != '/' {
			continue
		}
		inCache = inCache || cached(rel[:i], cacheDirs)
		if !inCache {
			continue
		}
		name := filepath.FromSlash(rel[:i])
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.IsDir() != (i < len(rel)) { // a link is not followed: it goes
			return removeAll(root, name)
		}
	}
	return nil
}

// removeAll also removes what is in a directory that a job has closed.
func removeAll(root *os.Root, name string) error {
	err := root.RemoveAll(name)
	if errors.Is(err, fs.ErrPermission) {
		if err := openTree(root); err != nil {
			return err
		}
		err = root.RemoveAll(name)
	}
	return err
}

// index returns the entries of m by path, and every directory they need.
func index(m snapshot.Manifest) (wanted map[string]snapshot.Entry, parents map[string]bool) {
	wanted = make(map[string]snapshot.Entry, len(m.Entries))
	parents = map[string]bool{}
	for _, e := range m.Entries {
		wanted[e.Path] = e
		for dir := path.Dir(e.Path); dir != "."; dir = path.Dir(dir) {
			parents[dir] = true
		}
	}
	return wanted, parents
}

// removeGone deletes the files of the last copy that this one does not have.
// It runs after clean, so those still there are in a cache; what else is in the
// cache stays, also where it took the place of such a file.
func (w *Workspace) removeGone(root *os.Root, state map[string]fileState, wanted map[string]snapshot.Entry) error {
	removed := false
	for p := range state {
		if _, ok := wanted[p]; ok {
			continue
		}
		name := filepath.FromSlash(p)
		err := withAccess(root, path.Dir(p), func() error {
			if err := realParents(root, name); err != nil {
				return err
			}
			info, err := root.Lstat(name)
			if err != nil || info.IsDir() {
				return err
			}
			removed = true
			return root.Remove(name)
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errParent) {
			return err
		}
		delete(state, p)
	}
	if removed { // the setup may have to put something in its place
		return w.forgetSetup()
	}
	return nil
}

var errParent = errors.New("parent is not a directory")

// realParents fails if something above name is a link or a file: name would be
// somewhere else, or nowhere.
func realParents(root *os.Root, name string) error {
	for i, c := range name {
		if c != filepath.Separator {
			continue
		}
		info, err := root.Lstat(name[:i])
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%w: %s", errParent, name[:i])
		}
	}
	return nil
}

// ownDir makes dir a directory of the lane. A job may have left a link or a
// file in its place: that goes, never what a link points to.
func ownDir(dir string) error {
	if info, err := os.Lstat(dir); err == nil && !info.IsDir() {
		if err := os.Remove(dir); err != nil {
			return err
		}
	}
	return os.MkdirAll(dir, 0o700)
}

// openRoot opens a directory of the lane, also when a job has closed it.
func openRoot(dir string) (*os.Root, error) {
	if err := ownDir(dir); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if info.Mode()&0o500 != 0o500 {
		if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // G302: a directory
			return nil, err
		}
	}
	return nowait.Root(dir)
}

// withAccess calls f, and once more if it lacks the permission: with dir and
// the directories above it open to their owner.
func withAccess(root *os.Root, dir string, f func() error) error {
	err := f()
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	if err := grant(root, "."); err != nil {
		return err
	}
	for i := range len(dir) + 1 {
		if i < len(dir) && dir[i] != '/' {
			continue
		}
		err := grant(root, filepath.FromSlash(dir[:i]))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errParent) {
			break // f says what it means
		}
		if err != nil {
			return err
		}
	}
	return f()
}

// grant gives the owner full access to a directory, never to what a link
// points to.
func grant(root *os.Root, dir string) error {
	info, err := root.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s", errParent, dir)
	}
	if info.Mode()&0o700 == 0o700 {
		return nil
	}
	return root.Chmod(dir, info.Mode()|0o700)
}

// clean removes everything the manifest does not explain. It removes file by
// file, because an unexplained directory may still hold a cache further down.
func (w *Workspace) clean(root *os.Root, wanted map[string]snapshot.Entry, parents map[string]bool, cacheDirs []string) error {
	var stale []string
	err := filepath.WalkDir(w.src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name, err := filepath.Rel(w.src, p)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(name)
		if d.IsDir() {
			if rel != "." && cached(rel, cacheDirs) {
				return filepath.SkipDir
			}
			if rel != "." && !parents[rel] {
				stale = append(stale, rel)
			}
			// What is in a directory that cannot be listed cannot be removed, and
			// the job expects one it can write to.
			if info, err := d.Info(); err == nil && info.Mode()&0o700 == 0o700 {
				return nil
			}
			return grant(root, name)
		}
		if cached(rel, cacheDirs) && !parents[rel] {
			return nil
		}
		e, ok := wanted[rel]
		isLink := d.Type()&fs.ModeSymlink != 0
		if ok && !parents[rel] && isLink == (e.Link != "") {
			return nil
		}
		return remove(root, rel)
	})
	if err != nil {
		return err
	}
	// Deepest first. A directory that keeps a cache is not empty and stays.
	for i := len(stale) - 1; i >= 0; i-- {
		_ = remove(root, stale[i])
	}
	return nil
}

func remove(root *os.Root, rel string) error {
	return withAccess(root, path.Dir(rel), func() error { return root.Remove(filepath.FromSlash(rel)) })
}

// current returns what the disk says of the file of an entry, nil if it is not
// what the copy left there.
func current(files *folder, st fileState, e snapshot.Entry) (fs.FileInfo, error) {
	if st.SHA != e.SHA256 || st.Link != e.Link || st.Mode != e.Mode {
		return nil, nil
	}
	info, err := files.lstat(e.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	// An empty pipe has the size and can have the date of an empty file.
	if err == nil && info.Mode().Type() != typeOf(e) {
		return nil, nil
	}
	// A chmod leaves the time of the file as it was.
	if err != nil || info.Size() != st.Size || !info.ModTime().Equal(st.MTime) ||
		info.Mode().IsRegular() && info.Mode().Perm() != os.FileMode(e.Mode) {
		return nil, err
	}
	return info, nil
}

func typeOf(e snapshot.Entry) fs.FileMode {
	if e.Link != "" {
		return fs.ModeSymlink
	}
	return 0
}

// folder keeps the last folder of root it was asked for open, so that each file
// is not looked up from the root again.
type folder struct {
	root *os.Root
	dir  string // "" when at is nil
	at   *os.Root
}

func (f *folder) close() {
	if f.at != nil {
		_ = f.at.Close()
	}
	f.at, f.dir = nil, ""
}

func (f *folder) open(dir string) (*os.Root, error) {
	if f.at != nil && f.dir == dir {
		return f.at, nil
	}
	f.close()
	at, err := nowait.RootIn(f.root, filepath.FromSlash(dir))
	if err != nil {
		return nil, err
	}
	f.at, f.dir = at, dir
	return at, nil
}

func (f *folder) lstat(p string) (fs.FileInfo, error) {
	at, err := f.open(path.Dir(p))
	if err != nil {
		return nil, err
	}
	return at.Lstat(path.Base(p))
}

// writer writes entries.
type writer struct {
	folder
	// owner names the entry that each file already in place belongs to.
	owner map[snapshot.FileID]string
}

// make returns the folder of an entry, which it creates if needed.
func (w *writer) make(dir string) (*os.Root, error) {
	if w.at != nil && w.dir == dir {
		return w.at, nil
	}
	name := filepath.FromSlash(dir)
	if dir != "." {
		if err := w.root.MkdirAll(name, 0o700); err != nil {
			return nil, err
		}
	}
	// The filesystem may fold two spellings into one (macOS ignores case), so
	// the manifest check alone cannot rule out a link among the parents.
	if err := realParents(w.root, filepath.Join(name, "x")); err != nil {
		return nil, err
	}
	return w.open(dir)
}

// apply writes an entry, with the content in r if it is a file.
func (w *writer) apply(e snapshot.Entry, r io.Reader) (fileState, error) {
	at, err := w.make(path.Dir(e.Path))
	if err != nil {
		return fileState{}, err
	}
	name := path.Base(e.Path)
	info, err := create(at, name, e, r)
	if errors.Is(err, fs.ErrExist) {
		if err := w.makeRoom(at, name, e.Path); err != nil {
			return fileState{}, err
		}
		info, err = create(at, name, e, r) // r is still whole: nothing was opened
	}
	if err != nil {
		return fileState{}, err
	}
	w.owner[snapshot.IDOf(info)] = e.Path
	return fileState{SHA: e.SHA256, Link: e.Link, Mode: e.Mode, Size: info.Size(), MTime: info.ModTime()}, nil
}

// makeRoom removes what is in the place of the entry p, unless it is another
// entry: then the disk takes the two names for the same. A file that both names
// have, each as it is written, is a hard link that a job has made.
func (w *writer) makeRoom(at *os.Root, name, p string) error {
	info, err := at.Lstat(name)
	if err != nil {
		return err
	}
	if other, ok := w.owner[snapshot.IDOf(info)]; ok && other != p {
		folders := snapshot.NewFolders(w.root)
		for _, one := range []string{other, p} {
			has, err := folders.Has(one)
			if err != nil {
				return err
			}
			if !has {
				return &snapshot.ClashError{A: min(other, p), B: max(other, p)}
			}
		}
	}
	return at.Remove(name)
}

// create makes the file or link of an entry, where nothing may be. What it could
// not finish it removes.
func create(at *os.Root, name string, e snapshot.Entry, r io.Reader) (info fs.FileInfo, err error) {
	if e.Link != "" {
		if err := at.Symlink(e.Link, name); err != nil {
			return nil, err
		}
		return at.Lstat(name)
	}
	f, err := at.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, os.FileMode(e.Mode))
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = at.Remove(name)
		}
	}()
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), r); err != nil {
		return nil, err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != e.SHA256 {
		return nil, fmt.Errorf("%w: want %s, got %s", ErrHash, e.SHA256, got)
	}
	if err := f.Chmod(os.FileMode(e.Mode)); err != nil {
		return nil, err
	}
	info, err = f.Stat()
	if err != nil {
		return nil, err
	}
	return info, f.Close()
}

func (w *Workspace) statePath() string { return filepath.Join(w.meta, "state.json") }

func (w *Workspace) loadState() map[string]fileState {
	state := map[string]fileState{}
	if b, err := nowait.ReadFile(w.statePath()); err == nil {
		// A corrupt file only costs a full rewrite.
		_ = json.Unmarshal(b, &state)
	}
	return state
}

func (w *Workspace) saveState(state map[string]fileState) error {
	b, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writeFile(w.statePath(), b)
}

// writeFile leaves the old content or the new one, also after a crash.
func writeFile(name string, b []byte) error {
	return archive.WriteAtomic(name, 0o600, func(f io.Writer) error {
		_, err := f.Write(b)
		return err
	})
}

// Reset wipes the lane, caches included.
func (w *Workspace) Reset() error {
	// First: a reset that stops halfway must not pass for a finished setup.
	if err := w.forgetSetup(); err != nil {
		return err
	}
	if err := empty(w.src, func(string) bool { return false }); err != nil {
		return err
	}
	// The lock file stays: removing it would let a second job lock a new inode
	// while this one still holds the old. So do the groups that still run.
	return empty(w.meta, func(name string) bool { return name == lockName || strings.HasPrefix(name, groupPrefix) })
}

func empty(dir string, keep func(name string) bool) error {
	root, err := openRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if keep(e.Name()) {
			continue
		}
		if err := removeAll(root, e.Name()); err != nil {
			return err
		}
	}
	return nil
}

// openTree gives the owner full access to every directory under root.
func openTree(root *os.Root) error {
	if err := grant(root, "."); err != nil {
		return err
	}
	return fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		return grant(root, filepath.FromSlash(p))
	})
}
