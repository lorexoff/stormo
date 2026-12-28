package archive

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// tmpPrefix marks files that are still being written.
const tmpPrefix = ".tmp-"

// WriteAtomic replaces path with what write produces: whoever reads it, also
// after a crash, finds the old content or the new one, never a part.
func WriteAtomic(path string, perm os.FileMode, write func(io.Writer) error) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), tmpPrefix+"*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			// After a successful Close this one only reports "already closed".
			_ = f.Close()
			if rmErr := os.Remove(f.Name()); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				err = errors.Join(err, rmErr)
			}
		}
	}()
	if err := write(f); err != nil {
		return err
	}
	if err := f.Chmod(perm); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	// With the dot it can only be a folder: to open a pipe would wait.
	dir, err := os.Open(filepath.Dir(path) + "/.")
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
