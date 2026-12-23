package server

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/store"
	"github.com/lorexoff/stormo/internal/tlsid"
)

// The files of a data directory that hold a secret, or name its holder.
const (
	APITokenName = "api-token" // the token of the access "local"
	AccessName   = "access"    // its access string, written again at every start
)

// Backup writes a copy of the database of a coordinator, which may be running,
// to file. With withFiles the copy is a tar archive of a data directory: the
// database, then the code, the logs and the artifacts of the jobs, the API
// token, the key and the certificate. The file appears once complete.
func Backup(ctx context.Context, dataDir, file string, withFiles bool, now store.Clock) error {
	if err := outside(dataDir, file); err != nil {
		return err
	}
	s, err := store.OpenExisting(filepath.Join(dataDir, "stormo.db"), now)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	// A folder of its own: two backups do not write into one another, and the
	// copy is private from its first byte.
	work, err := os.MkdirTemp(filepath.Dir(file), ".stormo-backup-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	db := filepath.Join(work, "stormo.db")
	if err := s.Backup(db); err != nil {
		return fmt.Errorf("copy the database: %w", err)
	}
	if !withFiles {
		return os.Rename(db, file) // synced by the copy
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer root.Close()
	copied, err := os.OpenRoot(work)
	if err != nil {
		return err
	}
	defer copied.Close()
	return archive.WriteAtomic(file, 0o600, func(out io.Writer) error {
		w := tar.NewWriter(out)
		if err := addFile(w, copied, "stormo.db", "stormo.db"); err != nil {
			return err
		}
		for _, name := range []string{APITokenName, tlsid.KeyName, tlsid.CertName} {
			if err := addFile(w, root, name, name); err != nil {
				return err
			}
		}
		// After the database: what a job of the copy needs was there before it.
		for _, dir := range []string{"archive", "leases"} {
			if err := addTree(ctx, w, root, dir); err != nil {
				return err
			}
		}
		return w.Close()
	})
}

// outside refuses a file in the data directory: it could take the place of the
// database, or end up in itself.
func outside(dataDir, file string) error {
	data, err := os.Stat(dataDir)
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		return err
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		abs = filepath.Join(dir, filepath.Base(abs))
	}
	for dir := filepath.Dir(abs); ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(dir); err == nil && os.SameFile(info, data) {
			return fmt.Errorf("%s is in the data directory: write the backup elsewhere", file)
		}
		if dir == filepath.Dir(dir) {
			return nil
		}
	}
}

// addTree adds the folders and files under dir, except the uploads that are not
// complete. Links are not followed. What disappears meanwhile is left out.
func addTree(ctx context.Context, w *tar.Writer, root *os.Root, dir string) error {
	return fs.WalkDir(root.FS(), dir, func(name string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		parts := strings.Split(name, "/")
		upload := strings.HasPrefix(path.Base(name), ".tmp-") && parts[0] == "archive" ||
			d.IsDir() && (name == "archive/tmp" || len(parts) == 3 && parts[0] == "leases" && parts[2] == "tmp")
		switch {
		case upload && d.IsDir():
			return fs.SkipDir
		case d.IsDir():
			return w.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: 0o700})
		case upload || !d.Type().IsRegular():
			return nil
		}
		return addFile(w, root, filepath.FromSlash(name), name)
	})
}

// addFile adds a file as long as it is now: a log may still grow. One that is
// not there is left out; one that is there is added whole, or it is an error.
func addFile(w *tar.Writer, root *os.Root, from, name string) error {
	f, err := root.Open(from)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	// Dates say what the pruning may delete: they are kept.
	h := &tar.Header{Typeflag: tar.TypeReg, Name: name, Size: info.Size(), Mode: 0o600, ModTime: info.ModTime()}
	if err := w.WriteHeader(h); err != nil {
		return err
	}
	if _, err := io.CopyN(w, f, info.Size()); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}
