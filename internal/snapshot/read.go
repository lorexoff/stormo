package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lorexoff/stormo/internal/nowait"
)

const (
	maxReaders = 8
	// batchFiles are read by one reader, which opens their folder once.
	batchFiles = 16
	// maxReads is how many times a file that changes meanwhile is read.
	maxReads = 3
)

// result is the outcome for one path. ok is false for paths that are gone or
// are not files, such as a deleted tracked file; err is errDirectory for a
// directory.
type result struct {
	Entry
	record record // of a regular file
	stamp  stamp  // of a file or a symlink
	ok     bool
	err    error
}

// readAll returns the result of each file, in the same order. Parents holds
// every folder above them.
func readAll(root *os.Root, files []string, parents map[string]bool, idx *index) []result {
	inDir := map[string][]int{}
	for i, p := range files {
		d := path.Dir(strings.TrimSuffix(p, "/"))
		inDir[d] = append(inDir[d], i)
	}
	type batch struct {
		dir   string
		files []int
	}
	var batches []batch
	for d, list := range inDir {
		for len(list) > 0 {
			n := min(len(list), batchFiles)
			batches = append(batches, batch{d, list[:n]})
			list = list[n:]
		}
	}
	real := realDirs(root, parents)
	results := make([]result, len(files))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(maxReaders, runtime.NumCPU()) {
		wg.Go(func() {
			buf := make([]byte, 128<<10)
			for {
				n := int(next.Add(1)) - 1
				if n >= len(batches) {
					return
				}
				b := batches[n]
				if ok, err := real[b.dir](); !ok {
					for _, i := range b.files {
						results[i].err = err
					}
					continue
				}
				// Paths are then looked up from their folder and not from root, which
				// opens every folder above them each time.
				at, err := nowait.RootIn(root, filepath.FromSlash(b.dir))
				for _, i := range b.files {
					if err != nil {
						results[i] = read(root, files[i], files[i], idx, buf)
						continue
					}
					name := files[i]
					if b.dir != "." {
						name = strings.TrimPrefix(name, b.dir+"/")
					}
					results[i] = read(at, name, files[i], idx, buf)
				}
				if err == nil {
					_ = at.Close()
				}
			}
		})
	}
	wg.Wait()
	return results
}

// realDirs returns, for each folder, a check made once: it is there, and
// neither it nor a folder above it is a symlink. The filters judge the path as
// written, so it must be the file read: a symlinked parent would make
// d/release.txt really be private/release.txt.
func realDirs(root *os.Root, dirs map[string]bool) map[string]func() (bool, error) {
	real := make(map[string]func() (bool, error), len(dirs)+1)
	real["."] = func() (bool, error) { return true, nil }
	for d := range dirs {
		real[d] = sync.OnceValues(func() (bool, error) {
			info, err := root.Lstat(filepath.FromSlash(d))
			if errors.Is(err, fs.ErrNotExist) {
				return false, nil
			}
			if err != nil || info.Mode()&os.ModeSymlink != 0 {
				return false, err
			}
			return real[path.Dir(d)]()
		})
	}
	return real
}

// read looks at the file p of the project, which is name inside at.
func read(at *os.Root, name, p string, idx *index, buf []byte) result {
	name = filepath.FromSlash(name)
	for range maxReads {
		r, changed, err := readOnce(at, name, p, idx, buf)
		if changed {
			continue
		}
		// Errors name the file as seen from the project.
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) && pathErr.Path == name {
			pathErr.Path = filepath.FromSlash(p)
		}
		r.err = err
		return r
	}
	return result{err: fmt.Errorf("%s keeps changing while it is copied: run again when nothing writes it, or leave it out with snapshot.exclude", p)}
}

func readOnce(at *os.Root, name, p string, idx *index, buf []byte) (r result, changed bool, err error) {
	// Before anything else, so that a later change has a later date.
	start := now()
	info, err := at.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return result{}, false, nil
	}
	if err != nil {
		return result{}, false, err
	}
	st, ok := stampOf(info)
	if !ok {
		return result{}, false, fmt.Errorf("%s: no file information", p)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		link, err := at.Readlink(name)
		if err != nil {
			return result{}, false, err
		}
		if LinkEscapes(p, link) {
			return result{}, false, fmt.Errorf("symlink %s points outside the project: %s", p, link)
		}
		return result{Entry: Entry{Path: p, Mode: 0o777, Link: link}, stamp: st, ok: true}, false, nil
	}
	if info.IsDir() {
		return result{}, false, errDirectory
	}
	if !info.Mode().IsRegular() {
		return result{}, false, nil
	}
	rec, ok := idx.lookup(p, st, start)
	if !ok {
		f, err := at.Open(name)
		if err != nil {
			return result{}, false, err
		}
		defer f.Close()
		h := sha256.New()
		// The plain Reader keeps io.CopyBuffer from ignoring the buffer.
		n, err := io.CopyBuffer(h, struct{ io.Reader }{f}, buf)
		if err != nil {
			return result{}, false, err
		}
		// Of the open file: this also finds one put in its place before Open.
		if info, err = f.Stat(); err != nil {
			return result{}, false, err
		}
		if after, ok := stampOf(info); !ok || after != st || n != st.Size {
			return result{}, true, nil
		}
		rec = record{stamp: st, Read: start.UnixNano(), SHA256: hex.EncodeToString(h.Sum(nil))}
	}
	// Only the exec bit matters: umask differences must not change the ID.
	mode := uint32(0o644)
	if info.Mode()&0o111 != 0 {
		mode = 0o755
	}
	return result{Entry: Entry{Path: p, Mode: mode, Size: st.Size, SHA256: rec.SHA256}, record: rec, stamp: st, ok: true}, false, nil
}
