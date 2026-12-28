// Package nowait opens what a job may have replaced. To open a named pipe waits
// for whoever opens its other end, and no time limit ends that: neither os.Root
// nor a look at the name before, which can change meanwhile, avoids it.
package nowait

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// here after a name makes the system refuse, before it opens it, whatever is not
// a folder. os.Root does the same: it opens with O_DIRECTORY all but the last part.
const here = string(filepath.Separator) + "."

// Root opens a folder.
func Root(name string) (*os.Root, error) { return os.OpenRoot(name + here) }

// RootIn opens a folder below root.
func RootIn(root *os.Root, name string) (*os.Root, error) { return root.OpenRoot(name + here) }

// Open opens a regular file, to read it.
func Open(name string) (*os.File, error) { return OpenFile(name, os.O_RDONLY) }

// OpenIn is Open for a file below root.
func OpenIn(root *os.Root, name string) (*os.File, error) {
	return OpenFileIn(root, name, os.O_RDONLY)
}

// OpenFile is os.OpenFile for a regular file. A new one is private.
func OpenFile(name string, flag int) (*os.File, error) {
	f, err := os.OpenFile(name, flag|syscall.O_NONBLOCK, 0o600) //nolint:gosec // G304: the caller names it
	return regular(f, err)
}

// OpenFileIn is OpenFile below root.
func OpenFileIn(root *os.Root, name string, flag int) (*os.File, error) {
	f, err := root.OpenFile(name, flag|syscall.O_NONBLOCK, 0o600)
	return regular(f, err)
}

// ReadFile is os.ReadFile for a regular file.
func ReadFile(name string) ([]byte, error) {
	f, err := Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// ReadFileIn is ReadFile below root.
func ReadFileIn(root *os.Root, name string) ([]byte, error) {
	f, err := OpenIn(root, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

func regular(f *os.File, err error) (*os.File, error) {
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = &fs.PathError{Op: "open", Path: f.Name(), Err: errors.New("not a regular file")}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
