package snapshot

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	indexVersion = 1
	indexTmp     = ".tmp-"
	// settleTime is how old the dates of a file must be when it is read. Within
	// it, a second change could leave the same dates on a disk that rounds them.
	settleTime = 2 * time.Second
	indexKept  = 30 * 24 * time.Hour
)

// Tests replace them to play with dates that no test can give to a file.
var (
	now     = time.Now
	stampOf = statStamp
)

// stamp is what the disk says of a file without reading it. Any change of the
// content changes the stamp, except within settleTime.
// limit: a write through a memory mapping is an exception, as for git, and
// nothing in stat tells. On macOS the old content is copied for as long as the
// program keeps the mapping open; on Linux the dates may stay old even after, if
// the page was already waiting to be written. The way out is to delete the index.
type stamp struct {
	Size   int64  `json:"s"`
	Mode   uint32 `json:"p"`
	MTime  int64  `json:"m"`
	CTime  int64  `json:"c"`
	Inode  uint64 `json:"i"`
	Device uint64 `json:"d"`
}

func statStamp(info fs.FileInfo) (stamp, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return stamp{}, false
	}
	return stamp{
		Size: info.Size(), Mode: uint32(info.Mode()), MTime: info.ModTime().UnixNano(), CTime: changeTime(st),
		Inode: st.Ino, Device: uint64(st.Dev), //nolint:gosec,unconvert // G115: only compared; the type depends on the system
	}, true
}

// record says that a file with this stamp has this content.
type record struct {
	stamp
	Read   int64  `json:"r"` // the clock just before the file was opened
	SHA256 string `json:"h"`
}

// index remembers the hash of files, by path. It holds only records that can be
// trusted; a file without one is read. A nil index trusts and keeps nothing.
type index struct {
	path   string
	device uint64
	files  map[string]record
}

type indexFile struct {
	Version int               `json:"version"`
	Files   map[string]record `json:"files"`
}

// openIndex returns nil where the dates of files are not reliable. An index
// that cannot be read, or of another version, is the same as an empty one.
func openIndex(file, root string) *index {
	if file == "" || !localDisk(root) {
		return nil
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil
	}
	st, ok := stampOf(info)
	if !ok {
		return nil
	}
	x := &index{path: file, device: st.Device}
	if b, err := os.ReadFile(file); err == nil { //nolint:gosec // G304: the caller names the index
		var saved indexFile
		if json.Unmarshal(b, &saved) == nil && saved.Version == indexVersion {
			x.files = saved.Files
		}
	}
	return x
}

// lookup returns the record of an unchanged file. One read in the future was
// recorded before the clock was set back: its dates may come again.
func (x *index) lookup(p string, st stamp, at time.Time) (record, bool) {
	if x == nil {
		return record{}, false
	}
	r, ok := x.files[p]
	return r, ok && r.stamp == st && r.Read <= at.UnixNano() && ValidHash(r.SHA256)
}

// trusts reports whether a later change of a file just read is sure to change
// its stamp.
func (x *index) trusts(r record) bool {
	return x != nil &&
		// Another disk, mounted inside the project.
		r.Device == x.device &&
		// Whole seconds: the disk rounds, and a clock set back could give the same
		// second to two different contents.
		r.CTime%int64(time.Second) != 0 &&
		max(r.MTime, r.CTime) <= r.Read-int64(settleTime)
}

// save replaces the index with files, if they differ. There is no lock: of two
// runs the last one wins, and what the other knew is only read again. For the
// same reason errors are ignored.
func (x *index) save(files map[string]record) {
	if x == nil {
		return
	}
	dir := filepath.Dir(x.path)
	defer prune(dir) // last: this index is in use
	same := len(files) == len(x.files)
	for p, r := range files {
		same = same && x.files[p] == r
	}
	if same {
		t := time.Now()
		_ = os.Chtimes(x.path, t, t) // prune looks at this date
		return
	}
	b, err := json.Marshal(indexFile{indexVersion, files})
	if err != nil {
		return
	}
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	f, err := os.CreateTemp(dir, indexTmp+"*") // mode 0600
	if err != nil {
		return
	}
	_, err = f.Write(b)
	if closed := f.Close(); err == nil {
		err = closed
	}
	// Not synced: a file damaged by a crash is not valid JSON, and is ignored.
	if err == nil {
		err = os.Rename(f.Name(), x.path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
}

// prune removes the indexes of projects that are no longer run.
func prune(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !ValidHash(e.Name()) && !strings.HasPrefix(e.Name(), indexTmp) {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > indexKept {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
