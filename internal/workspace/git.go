package workspace

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"crypto/sha1" //nolint:gosec // G505: what git names its objects with
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/nowait"
	"github.com/lorexoff/stormo/internal/snapshot"
)

const (
	gitDir    = ".git"
	knownName = "known.json"
	packPerm  = 0o444

	// The date is not 1970, which zip refuses.
	commitText = "author Stormo <stormo@localhost> 946684800 +0000\n" +
		"committer Stormo <stormo@localhost> 946684800 +0000\n\n" +
		"The code of this job, as Stormo copied it\n"
	// Over every .gitattributes, so that git compares the bytes as they are and
	// runs no filter.
	gitAttributes = "* -text !eol -ident !filter !working-tree-encoding\n"
)

// Tests lower them.
var (
	// bigOffset is the first offset that goes in the 64-bit table of a pack index.
	bigOffset int64 = 1 << 31
	// maxPacks and packSlack say when the store starts again: every copy that
	// differs adds a pack, and nothing leaves one. The packs after the first may
	// take packSlack more than it.
	maxPacks        = 50
	packSlack int64 = 64 << 20
)

// gitStore is what meta/git holds: the packs of this lane, kept from one job to
// the next.
type gitStore struct {
	// Known gives the git object of a content by its SHA-256, of a link by that of
	// its target, of a tree or a commit by a key made of what is in it. So what a
	// pack will hold is known before a file is read.
	Known map[string]string `json:"known"`
	Files []packFile        `json:"files"` // a pack, its index, the next pack
}

type packFile struct {
	Name  string    `json:"name"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
}

// Git makes the folder of the job a git repository with one commit, which holds
// the files of m. Sync has just put them there. Git itself is never run: the
// folder belongs to jobs, and what they leave could run as Stormo.
func (w *Workspace) Git(m snapshot.Manifest, cacheDirs []string) error {
	lane, err := openRoot(filepath.Dir(w.src))
	if err != nil {
		return err
	}
	defer lane.Close()
	src, err := openRoot(w.src)
	if err != nil {
		return err
	}
	defer src.Close()
	if err := removeAll(src, gitDir); err != nil { // first: a job may have left a link there
		return err
	}
	c := newCommit(m)
	store := w.loadStore()
	warm := len(store.Files) > 0
	err = w.commit(lane, src, c, &store)
	if err != nil && warm && !errors.Is(err, ErrHash) {
		// Whatever is wrong with the store, a new one does without it.
		if err := removeAll(src, gitDir); err != nil {
			return err
		}
		store = gitStore{}
		err = w.commit(lane, src, c, &store)
	}
	if err != nil {
		return fmt.Errorf("git repository of the copy: %w", err)
	}
	return w.writeGit(src, c, store, cacheDirs)
}

func (w *Workspace) storePath() string { return filepath.Join(w.meta, "git") }

// loadStore returns the store, empty if it cannot be relied on.
func (w *Workspace) loadStore() gitStore {
	var s gitStore
	b, err := nowait.ReadFile(filepath.Join(w.storePath(), knownName))
	if err != nil || json.Unmarshal(b, &s) != nil || len(s.Files) < 2 || len(s.Files) > 2*maxPacks {
		return gitStore{}
	}
	for _, object := range s.Known { // what is not a hash would fail every commit
		if b, err := hex.DecodeString(object); err != nil || len(b) != sha1.Size {
			return gitStore{}
		}
	}
	var later int64
	for i := range s.Files {
		f := &s.Files[i]
		info, err := os.Lstat(filepath.Join(w.storePath(), f.Name))
		if err != nil || info.Mode() != packPerm || info.Size() != f.Size {
			return gitStore{}
		}
		// Git dates a pack again when a job writes an object that is in it.
		if !info.ModTime().Equal(f.MTime) {
			if !sound(filepath.Join(w.storePath(), f.Name)) {
				return gitStore{}
			}
			f.MTime = info.ModTime()
		}
		if i > 1 {
			later += f.Size
		}
	}
	if later > s.Files[0].Size+packSlack {
		return gitStore{}
	}
	return s
}

// sound reports whether a pack or an index still ends with the hash of what is
// before it.
func sound(name string) bool {
	f, err := nowait.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() < sha1.Size {
		return false
	}
	h := sha1.New() //nolint:gosec // G401: the format of git
	if _, err := io.CopyN(h, f, info.Size()-sha1.Size); err != nil {
		return false
	}
	end, err := io.ReadAll(f)
	return err == nil && bytes.Equal(end, h.Sum(nil))
}

// commit puts in the store what it lacks of c, and links its packs into .git.
func (w *Workspace) commit(lane, src *os.Root, c *commit, store *gitStore) error {
	dir, err := openRoot(w.storePath())
	if err != nil {
		return err
	}
	_ = dir.Close()
	if store.Known == nil {
		store.Known = map[string]string{}
	}
	// What a store given up, or a run cut short, has left.
	err = empty(w.storePath(), func(name string) bool {
		return slices.ContainsFunc(store.Files, func(f packFile) bool { return f.Name == name }) ||
			name == knownName && len(store.Files) > 0
	})
	if err != nil {
		return err
	}
	if err := w.addPack(src, c, store); err != nil {
		return err
	}
	// Last: it names only what is there.
	b, err := json.Marshal(store)
	if err != nil {
		return err
	}
	if known, err := nowait.ReadFile(filepath.Join(w.storePath(), knownName)); err != nil || !bytes.Equal(known, b) {
		if err := writeFile(filepath.Join(w.storePath(), knownName), b); err != nil {
			return err
		}
	}
	packs := path.Join(gitDir, "objects/pack")
	if err := src.MkdirAll(filepath.FromSlash(packs), 0o700); err != nil {
		return err
	}
	for _, f := range store.Files {
		from := path.Join(filepath.Base(w.meta), filepath.Base(w.storePath()), f.Name)
		to := path.Join(filepath.Base(w.src), packs, f.Name)
		if err := lane.Link(filepath.FromSlash(from), filepath.FromSlash(to)); err != nil {
			return err
		}
	}
	return nil
}

// commit is the one commit of a copy, before git's hashes are known.
type commit struct {
	entries []snapshot.Entry  // by path, as in the index
	trees   []tree            // each after those inside it: the root is the last
	links   map[string]string // the target of each link, by its key
}

type tree struct {
	key   string
	items []treeItem
}

type treeItem struct{ mode, name, key string }

const (
	modeFile = "100644"
	modeExec = "100755"
	modeLink = "120000"
	modeTree = "40000"
)

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func gitMode(e snapshot.Entry) string {
	switch {
	case e.Link != "":
		return modeLink
	case e.Mode&0o100 != 0:
		return modeExec
	}
	return modeFile
}

func (c *commit) keyOf(e snapshot.Entry) string {
	if e.Link != "" {
		return hashOf(e.Link)
	}
	return e.SHA256
}

func (c *commit) key() string { return "commit " + c.trees[len(c.trees)-1].key }

func newCommit(m snapshot.Manifest) *commit {
	c := &commit{links: map[string]string{}}
	c.entries = slices.SortedFunc(slices.Values(m.Entries), func(a, b snapshot.Entry) int { return strings.Compare(a.Path, b.Path) })
	dirs := map[string][]treeItem{".": nil}
	for _, e := range c.entries {
		if e.Link != "" {
			c.links[c.keyOf(e)] = e.Link
		}
		dir := path.Dir(e.Path)
		_, there := dirs[dir]
		dirs[dir] = append(dirs[dir], treeItem{gitMode(e), path.Base(e.Path), c.keyOf(e)})
		for !there {
			up := path.Dir(dir)
			_, there = dirs[up]
			dirs[up] = append(dirs[up], treeItem{mode: modeTree, name: path.Base(dir)})
			dir = up
		}
	}
	keys := make(map[string]string, len(dirs))
	names := slices.Sorted(maps.Keys(dirs))
	// The root sorts before some names that start with a sign: it goes last.
	names = append([]string{"."}, slices.DeleteFunc(names, func(d string) bool { return d == "." })...)
	for _, dir := range slices.Backward(names) { // a folder comes after the one that holds it
		items := dirs[dir]
		for i := range items {
			if items[i].mode == modeTree {
				items[i].key = keys[path.Join(dir, items[i].name)]
			}
		}
		// Git sorts a folder as if its name ended with a slash.
		slices.SortFunc(items, func(a, b treeItem) int { return strings.Compare(a.sortName(), b.sortName()) })
		h := sha256.New()
		for _, it := range items {
			fmt.Fprintf(h, "%s %s\x00%s\x00", it.mode, it.name, it.key)
		}
		keys[dir] = "tree " + hex.EncodeToString(h.Sum(nil))
		c.trees = append(c.trees, tree{keys[dir], items})
	}
	return c
}

func (i treeItem) sortName() string {
	if i.mode == modeTree {
		return i.name + "/"
	}
	return i.name
}

// addPack writes one pack with the objects of c that the store does not know.
func (w *Workspace) addPack(src *os.Root, c *commit, store *gitStore) error {
	seen := map[string]bool{}
	name := sha1.New() //nolint:gosec // G401: only a name
	lacks := func(key string) bool {
		if store.Known[key] != "" || seen[key] {
			return false
		}
		seen[key] = true
		_, _ = io.WriteString(name, key+"\n")
		return true
	}
	var blobs []snapshot.Entry
	for _, e := range c.entries {
		if lacks(c.keyOf(e)) {
			blobs = append(blobs, e)
		}
	}
	var trees []tree
	for _, t := range c.trees {
		if lacks(t.key) {
			trees = append(trees, t)
		}
	}
	lacksCommit := lacks(c.key())
	if len(seen) == 0 {
		return nil
	}
	added := make(map[string]string, len(seen))
	idOf := func(key string) string {
		if id := added[key]; id != "" {
			return id
		}
		return store.Known[key]
	}
	base := "pack-" + hex.EncodeToString(name.Sum(nil))
	var p *packer
	err := archive.WriteAtomic(filepath.Join(w.storePath(), base+".pack"), packPerm, func(f io.Writer) error {
		var err error
		if p, err = newPacker(f, len(seen)); err != nil {
			return err
		}
		files := &folder{root: src}
		defer files.close()
		for _, e := range blobs {
			var id string
			if e.Link != "" {
				id, err = p.add("blob", []byte(e.Link))
			} else {
				id, err = p.addFile(files, e)
			}
			if errors.Is(err, ErrHash) {
				// So that the next copy brings the file again.
				state := w.loadState()
				state[e.Path] = fileState{}
				err = errors.Join(err, w.saveState(state))
			}
			if err != nil {
				return fmt.Errorf("%s: %w", e.Path, err)
			}
			added[c.keyOf(e)] = id
		}
		for _, t := range trees {
			var b bytes.Buffer
			for _, it := range t.items {
				id, err := hex.DecodeString(idOf(it.key))
				if err != nil {
					return err
				}
				b.WriteString(it.mode + " " + it.name + "\x00")
				b.Write(id)
			}
			if added[t.key], err = p.add("tree", b.Bytes()); err != nil {
				return err
			}
		}
		if lacksCommit {
			root := idOf(c.trees[len(c.trees)-1].key)
			if added[c.key()], err = p.add("commit", []byte("tree "+root+"\n"+commitText)); err != nil {
				return err
			}
		}
		return p.close()
	})
	if err != nil {
		return err
	}
	if err := archive.WriteAtomic(filepath.Join(w.storePath(), base+".idx"), packPerm, p.writeIndex); err != nil {
		return err
	}
	for _, file := range []string{base + ".pack", base + ".idx"} {
		info, err := os.Lstat(filepath.Join(w.storePath(), file))
		if err != nil {
			return err
		}
		store.Files = append(store.Files, packFile{file, info.Size(), info.ModTime()})
	}
	maps.Copy(store.Known, added)
	return nil
}

// packer writes a pack, version 2, one object after the other.
type packer struct {
	out     *bufio.Writer
	sum     hash.Hash // of the whole pack
	crc     hash.Hash32
	z       *zlib.Writer
	buf     []byte
	size    int64
	objects []packed
}

type packed struct {
	id     string // the bytes
	crc    uint32
	offset int64
}

var packTypes = map[string]byte{"commit": 1, "tree": 2, "blob": 3}

func newPacker(f io.Writer, objects int) (*packer, error) {
	p := &packer{out: bufio.NewWriterSize(f, 1<<20), sum: sha1.New(), crc: crc32.NewIEEE(), buf: make([]byte, 128<<10)} //nolint:gosec // G401: the format of git
	z, err := zlib.NewWriterLevel(p, zlib.BestSpeed)
	if err != nil {
		return nil, err
	}
	p.z = z
	head := binary.BigEndian.AppendUint32([]byte("PACK"), 2)
	_, err = p.Write(binary.BigEndian.AppendUint32(head, uint32(objects))) //nolint:gosec // G115: a manifest is far smaller
	return p, err
}

// Write is where every byte of the pack passes, but for its hash at the end.
func (p *packer) Write(b []byte) (int, error) {
	n, err := p.out.Write(b)
	_, _ = p.sum.Write(b[:n]) // a hash never fails
	_, _ = p.crc.Write(b[:n])
	p.size += int64(n)
	return n, err
}

func (p *packer) add(kind string, content []byte) (string, error) {
	return p.stream(kind, int64(len(content)), bytes.NewReader(content))
}

// addFile reads the file of an entry, which must still be what the copy put
// there.
func (p *packer) addFile(files *folder, e snapshot.Entry) (string, error) {
	at, err := files.open(path.Dir(e.Path))
	if err != nil {
		return "", err
	}
	f, err := nowait.OpenIn(at, path.Base(e.Path))
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	h := sha256.New()
	id, err := p.stream("blob", info.Size(), io.TeeReader(f, h))
	if err != nil {
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != e.SHA256 {
		return "", fmt.Errorf("%w: want %s, got %s", ErrHash, e.SHA256, got)
	}
	return id, nil
}

// stream adds an object and returns its name.
func (p *packer) stream(kind string, size int64, r io.Reader) (string, error) {
	offset := p.size
	p.crc.Reset()
	// The type and four bits of the size, then seven bits at a time.
	head := []byte{packTypes[kind]<<4 | byte(size&15)}
	for rest := size >> 4; rest > 0; rest >>= 7 {
		head[len(head)-1] |= 0x80
		head = append(head, byte(rest&0x7f))
	}
	if _, err := p.Write(head); err != nil {
		return "", err
	}
	h := sha1.New() //nolint:gosec // G401: the format of git
	fmt.Fprintf(h, "%s %d\x00", kind, size)
	p.z.Reset(p)
	n, err := io.CopyBuffer(io.MultiWriter(h, p.z), struct{ io.Reader }{r}, p.buf)
	if err != nil {
		return "", err
	}
	if n != size {
		return "", fmt.Errorf("%w: it changes while it is read", ErrHash)
	}
	if err := p.z.Close(); err != nil {
		return "", err
	}
	id := h.Sum(nil)
	p.objects = append(p.objects, packed{string(id), p.crc.Sum32(), offset})
	return hex.EncodeToString(id), nil
}

func (p *packer) close() error {
	if _, err := p.out.Write(p.sum.Sum(nil)); err != nil {
		return err
	}
	return p.out.Flush()
}

// writeIndex writes the index of the pack, version 2.
func (p *packer) writeIndex(f io.Writer) error {
	slices.SortFunc(p.objects, func(a, b packed) int { return strings.Compare(a.id, b.id) })
	be := binary.BigEndian
	b := be.AppendUint32([]byte("\xfftOc"), 2)
	n := 0
	for first := range 256 { // how many objects start with this byte or a lower one
		for n < len(p.objects) && int(p.objects[n].id[0]) <= first {
			n++
		}
		b = be.AppendUint32(b, uint32(n)) //nolint:gosec // G115: a manifest is far smaller
	}
	for _, o := range p.objects {
		b = append(b, o.id...)
	}
	for _, o := range p.objects {
		b = be.AppendUint32(b, o.crc)
	}
	var big []byte
	for _, o := range p.objects {
		if o.offset < bigOffset {
			b = be.AppendUint32(b, uint32(o.offset)) //nolint:gosec // G115: below 1<<31
			continue
		}
		b = be.AppendUint32(b, 1<<31|uint32(len(big)/8)) //nolint:gosec // G115: a manifest is far smaller
		big = be.AppendUint64(big, uint64(o.offset))     //nolint:gosec // G115: never negative
	}
	b = append(append(b, big...), p.sum.Sum(nil)...)
	return writeSummed(f, b)
}

// writeSummed writes b and its SHA-1, as the files of git end.
func writeSummed(f io.Writer, b []byte) error {
	sum := sha1.Sum(b) //nolint:gosec // G401: the format of git
	_, err := f.Write(append(b, sum[:]...))
	return err
}

// writeGit writes what .git needs besides its objects.
func (w *Workspace) writeGit(src *os.Root, c *commit, store gitStore, cacheDirs []string) error {
	for _, dir := range []string{"refs", "info"} {
		if err := src.Mkdir(filepath.Join(gitDir, dir), 0o700); err != nil {
			return err
		}
	}
	index, err := c.index(src, store.Known)
	if err != nil {
		return err
	}
	var exclude strings.Builder
	for _, dir := range cacheDirs {
		exclude.WriteString(excluded(dir) + "\n")
	}
	config := fmt.Sprintf("[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = false\n\tignorecase = %t\n"+
		"[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n", w.ignoresCase())
	for name, content := range map[string][]byte{
		"config": []byte(config), "info/attributes": []byte(gitAttributes), "info/exclude": []byte(exclude.String()),
		"index": index, "HEAD": []byte(store.Known[c.key()] + "\n"),
	} {
		// Only a process that a job left behind can have put something there.
		f, err := src.OpenFile(filepath.Join(gitDir, filepath.FromSlash(name)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = f.Write(content)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	return nil
}

// excluded is the pattern of git for a cache: as cached, a name at any depth or
// a path from the root.
func excluded(dir string) string {
	name := strings.TrimRight(dir, " ")
	pattern := strings.NewReplacer(`\`, `\\`, "[", `\[`, "?", `\?`, "*", `\*`, "!", `\!`, "#", `\#`).Replace(name) +
		strings.Repeat(`\ `, len(dir)-len(name))
	if strings.Contains(dir, "/") {
		return "/" + pattern
	}
	return pattern
}

// index is the index of git, version 2. It has what the disk says of each file:
// without, git would take them all for changed until it reads them.
func (c *commit) index(src *os.Root, known map[string]string) ([]byte, error) {
	files := &folder{root: src}
	defer files.close()
	be := binary.BigEndian
	b := be.AppendUint32([]byte("DIRC"), 2)
	b = be.AppendUint32(b, uint32(len(c.entries))) //nolint:gosec // G115: a manifest is far smaller
	for _, e := range c.entries {
		info, err := files.lstat(e.Path)
		if err != nil {
			return nil, err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return nil, fmt.Errorf("%s: no file information", e.Path)
		}
		id, err := hex.DecodeString(known[c.keyOf(e)])
		if err != nil {
			return nil, err
		}
		mode := map[string]uint32{modeFile: 0o100644, modeExec: 0o100755, modeLink: 0o120000}[gitMode(e)]
		changed := time.Unix(0, snapshot.ChangeTime(st))
		start := len(b)
		for _, field := range []uint32{ // git keeps the low 32 bits
			uint32(changed.Unix()), uint32(changed.Nanosecond()), //nolint:gosec // G115: as above
			uint32(info.ModTime().Unix()), uint32(info.ModTime().Nanosecond()), //nolint:gosec // G115: as above
			uint32(st.Dev), uint32(st.Ino), mode, st.Uid, st.Gid, uint32(info.Size()), //nolint:gosec // G115: as above
		} {
			b = be.AppendUint32(b, field)
		}
		b = append(b, id...)
		b = be.AppendUint16(b, uint16(min(len(e.Path), 0xfff))) //nolint:gosec // G115: bounded
		b = append(b, e.Path...)
		// From one to eight zeros, up to a multiple of eight.
		b = append(b, make([]byte, 8-(len(b)-start)%8)...)
	}
	var out bytes.Buffer
	err := writeSummed(&out, b)
	return out.Bytes(), err
}
