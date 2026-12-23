package services

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/platform"
)

// ownerName is no name of a project, which would have its folder there.
const ownerName = ".owner"

var ownerID = regexp.MustCompile(`^[0-9a-f]{32}\n$`)

// projectName returns the name of a job's project: stormo-, the owner and the job.
// The user can have a project called stormo-7, as Compose takes the name of the
// folder, and another agent on this Docker can have a job 7: what does not begin with
// projectName(workDir, "") is of somebody else and is never removed.
//
// The owner is a random id, kept in the folder where the jobs work, with the real
// path of that folder. The path alone would be the same on two computers that share
// a Docker server, the id alone in a copy of the folder.
func projectName(workDir, jobID string) (string, error) {
	dir, err := os.Open(workDir) //nolint:gosec // G304: a folder of Stormo
	if err != nil {
		return "", err
	}
	defer dir.Close()
	path, err := platform.PathOf(dir)
	if err != nil {
		return "", fmt.Errorf("real path of %s: %w", workDir, err)
	}
	id, err := owner(dir, path)
	if err != nil {
		return "", fmt.Errorf("owner of the services: %w", err)
	}
	// Six bytes are 12 digits: short, as the name begins that of every container.
	return fmt.Sprintf("stormo-%.6x-%s", sha256.Sum256([]byte(id+path)), jobID), nil
}

// owner reads the id kept in dir. If it is not there or not good it makes another:
// what the owner before left stays, as nothing proves any more whose it is.
func owner(dir *os.File, path string) (string, error) {
	// Those who start together agree on one id. Closing dir releases the lock.
	for {
		err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX) //nolint:gosec // G115: a descriptor fits
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EINTR) {
			return "", fmt.Errorf("lock %s: %w", path, err)
		}
	}
	file := filepath.Join(path, ownerName)
	b, err := os.ReadFile(file) //nolint:gosec // G304: a fixed name in a folder of Stormo
	if err == nil && ownerID.Match(b) {
		return string(b), nil
	}
	why := "its file is damaged"
	if err != nil {
		why = err.Error()
	}
	b = make([]byte, 16)
	_, _ = rand.Read(b) // it never fails
	id := hex.EncodeToString(b) + "\n"
	err = archive.WriteAtomic(file, 0o600, func(w io.Writer) error {
		_, err := io.WriteString(w, id)
		return err
	})
	if err != nil {
		return "", err
	}
	slog.Info("new owner for the containers of jobs: those of an earlier owner, if any, stay", "folder", path, "why", why)
	return id, nil
}
