package snapshot

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"

	"github.com/lorexoff/stormo/internal/nowait"
)

// ClashError means that a disk takes two names for the same, so the content of
// one of them is missing.
type ClashError struct {
	A, B string
	More int // other names in the same condition
}

func (e *ClashError) Error() string {
	format, more := "%q and %q", ""
	if strings.ContainsFunc(e.A+e.B, func(r rune) bool { return unicode.Is(unicode.Mn, r) }) {
		format = "%+q and %+q" // two ways to write an accent look the same
	}
	if e.More > 0 {
		more = fmt.Sprintf(" (and %d more)", e.More)
	}
	return "the disk of this machine takes " + fmt.Sprintf(format, e.A, e.B) + more + " for the same name"
}

// FileID tells the files of a machine apart, whatever their names.
type FileID struct{ Device, Inode uint64 }

// IDOf returns the identity of the file that info is about.
func IDOf(info fs.FileInfo) FileID {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return FileID{}
	}
	return FileID{uint64(st.Dev), st.Ino} //nolint:gosec,unconvert // G115: only compared; the type depends on the system
}

// Folders lists the folders below root, each once.
type Folders struct {
	root  *os.Root
	names map[string]map[string]bool
}

// NewFolders returns the folders of root as they are from now on.
func NewFolders(root *os.Root) *Folders {
	return &Folders{root, map[string]map[string]bool{}}
}

// Has reports whether p is on the disk under exactly that name, not only under
// one that the disk takes for the same.
func (f *Folders) Has(p string) (bool, error) {
	for ; p != "."; p = path.Dir(p) {
		dir := path.Dir(p)
		if f.names[dir] == nil {
			names, err := f.list(dir)
			if err != nil {
				return false, err
			}
			f.names[dir] = names
		}
		if !f.names[dir][path.Base(p)] {
			return false, nil
		}
	}
	return true, nil
}

func (f *Folders) list(dir string) (map[string]bool, error) {
	at, err := nowait.RootIn(f.root, filepath.FromSlash(dir))
	if err != nil {
		return nil, err
	}
	defer at.Close()
	d, err := at.Open(".")
	if err != nil {
		return nil, err
	}
	defer d.Close()
	list, err := d.Readdirnames(-1)
	names := make(map[string]bool, len(list))
	for _, name := range list {
		names[name] = true
	}
	return names, err
}

// clashes finds the names listed by git that are one file on this disk: it would
// be read twice, and sent once under a name that is not its own. Names that the
// disk has, each as git writes it, are hard links.
type clashes struct {
	folders *Folders
	seen    map[FileID]*sameFile
	found   *ClashError
}

type sameFile struct {
	name   string // the first; or one that the disk does not have as it is
	absent bool   // it does not have name
	looked bool   // absent is known
}

func (c *clashes) add(p string, st stamp) error {
	id := FileID{st.Device, st.Inode}
	first := c.seen[id]
	if first == nil {
		c.seen[id] = &sameFile{name: p}
		return nil
	}
	if !first.looked {
		has, err := c.folders.Has(first.name)
		if err != nil {
			return err
		}
		first.looked, first.absent = true, !has
	}
	has, err := c.folders.Has(p)
	if err != nil || has && !first.absent {
		return err
	}
	if c.found == nil {
		c.found = &ClashError{A: min(p, first.name), B: max(p, first.name)}
	} else {
		c.found.More++
	}
	if !has {
		first.name, first.absent = p, true
	}
	return nil
}
