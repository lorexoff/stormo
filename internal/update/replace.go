package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/lorexoff/stormo/internal/nowait"
)

// newPrefix marks the files of an update that is not over.
const newPrefix = ".stormo-update-"

// lockPatience is for the moment in which "stormo doctor" has the lock, to look.
const lockPatience = time.Second

// tryLimit is how long the new program has to say its version: its first start is
// slow on a computer short of memory.
const tryLimit = time.Minute

// reached is told each step that a crash can leave behind. Changed by tests only.
var reached = func(step string) {}

// Program is the file that an update replaces. One update at a time holds it.
type Program struct {
	Path     string // the file itself, where the links lead
	Previous string // where Replace puts the program of before

	folder *os.File // holds the lock
	fresh  string   // the new program, checked but not in its place
}

// Lock keeps other updates away from the program at path, also where this user
// cannot write.
func Lock(path string) (*Program, error) {
	file, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, refuse("find the program to replace: %v", err)
	}
	dir := filepath.Dir(file)
	folder, err := os.Open(dir + "/.") //nolint:gosec // G304: the folder of our own program
	if err != nil {
		return nil, refuse("open the folder of the program: %v", err)
	}
	p := &Program{Path: file, Previous: file + ".previous", folder: folder}
	// The kernel releases it if this process dies.
	for end := time.Now().Add(lockPatience); ; time.Sleep(10 * time.Millisecond) {
		err = syscall.Flock(int(folder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) //nolint:gosec // G115: a descriptor fits
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(end) {
			break
		}
	}
	if err != nil {
		p.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, refuse("another update of %s is running: wait for it", file)
		}
		return nil, fmt.Errorf("lock %s: %w", dir, err)
	}
	return p, nil
}

// Open is Lock for who replaces the program: it says at once if its folder cannot
// be written, with fs.ErrPermission if another user could. It leaves the program as
// it is.
func Open(path string) (*Program, error) {
	p, err := Lock(path)
	if err != nil {
		return nil, err
	}
	dir := filepath.Dir(p.Path)
	f, err := os.CreateTemp(dir, newPrefix+"*")
	if err != nil {
		p.Close()
		if errors.Is(err, fs.ErrPermission) && os.Geteuid() != 0 {
			return nil, &refused{fmt.Sprintf("you cannot write in %s", dir), fs.ErrPermission}
		}
		return nil, refuse("write in the folder of the program: %v", err)
	}
	_ = f.Close()
	// That one, and those of updates that were killed: with the lock, nobody uses them.
	entries, err := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), newPrefix) && e.Type().IsRegular() {
			err = errors.Join(err, os.Remove(filepath.Join(dir, e.Name()))) //nolint:gosec // G703: our own name, in the folder of our own program
		}
	}
	if err != nil {
		p.Close()
		return nil, refuse("clean the folder of the program: %v", err)
	}
	return p, nil
}

// Close lets others update the program. What was fetched and not used goes away.
func (p *Program) Close() {
	if p.fresh != "" {
		_ = os.Remove(p.fresh) //nolint:gosec // G703: made by beside
		p.fresh = ""
	}
	_ = p.folder.Close()
}

// Fetch puts the program of r beside the present one, checks it and tries it. The
// present one stays.
func (p *Program) Fetch(ctx context.Context, r *Release) error {
	fresh, err := p.beside(func(f *os.File) error {
		h := sha256.New()
		if err := fetch(ctx, io.MultiWriter(f, h), r.folder, r.Version, r.name, maxProgram); err != nil {
			return err
		}
		reached("fetched")
		if hex.EncodeToString(h.Sum(nil)) != r.sum {
			return refuse("%s is not the file that was signed: nothing was changed", r.name)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := try(ctx, fresh, r.Version); err != nil {
		_ = os.Remove(fresh) //nolint:gosec // G703: made by beside
		return err
	}
	p.fresh = fresh
	reached("tried")
	return nil
}

// try runs a program that is good, to see that it starts on this computer.
func try(ctx context.Context, program, version string) error {
	limited, cancel := context.WithTimeout(ctx, tryLimit)
	defer cancel()
	cmd := exec.CommandContext(limited, program, "version", "--json") //nolint:gosec // G204: its hash was signed
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && len(exit.Stderr) > 0 {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exit.Stderr)))
		}
		return refuse("%s does not run on this computer: nothing was changed: %v", version, err)
	}
	var said struct{ Version, Platform string }
	if err := json.Unmarshal(out, &said); err != nil {
		return refuse("%s does not say its version: nothing was changed", version)
	}
	if want := runtime.GOOS + "/" + runtime.GOARCH; said.Version != version || said.Platform != want {
		return refuse("the program of %s for %s says that it is %q for %q: nothing was changed", version, want, said.Version, said.Platform)
	}
	return nil
}

// Replace puts what Fetch got in the place of the program, and keeps the one of
// before in Previous. There is a whole program at each moment, and after an error
// it is the one of before.
func (p *Program) Replace() error {
	if p.fresh == "" {
		return errors.New("replace the program: nothing was fetched")
	}
	old, err := nowait.Open(p.Path)
	if err != nil {
		return err
	}
	defer old.Close()
	previous, err := p.beside(func(f *os.File) error {
		_, err := io.Copy(f, old)
		return err
	})
	if err != nil {
		return fmt.Errorf("keep the present program: %w", err)
	}
	reached("copied")
	if err := os.Rename(previous, p.Previous); err != nil { //nolint:gosec // G703: beside our own program
		_ = os.Remove(previous) //nolint:gosec // G703: made by beside
		return fmt.Errorf("keep the present program: %w", err)
	}
	if err := p.folder.Sync(); err != nil {
		return fmt.Errorf("keep the present program: %w", err)
	}
	reached("kept")
	if err := os.Rename(p.fresh, p.Path); err != nil { //nolint:gosec // G703: our own program
		return fmt.Errorf("replace the program: %w", err)
	}
	p.fresh = ""
	reached("replaced")
	_ = p.folder.Sync() // without it a power failure can bring the old one back, whole
	return nil
}

// PutBack puts Previous in the place of the program. Then there is no Previous.
func (p *Program) PutBack() error {
	if err := os.Rename(p.Previous, p.Path); err != nil { //nolint:gosec // G703: our own program
		return fmt.Errorf("put the program of before back: %w", err)
	}
	reached("put back")
	_ = p.folder.Sync()
	return nil
}

// beside writes a new file in the folder of the program, that who can run the
// program can run, and that is whole on the disk.
func (p *Program) beside(write func(*os.File) error) (path string, err error) {
	present, err := os.Stat(p.Path) //nolint:gosec // G703: our own program
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Dir(p.Path), newPrefix+"*") // only for this user while it is not checked
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name()) //nolint:gosec // G703: made here
		}
	}()
	if err := write(f); err != nil {
		return "", err
	}
	// With sudo the program stays of its owner.
	if stat, ok := present.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
		if err := f.Chown(int(stat.Uid), int(stat.Gid)); err != nil {
			return "", err
		}
	}
	if err := f.Chmod(present.Mode().Perm() | 0o700); err != nil {
		return "", err
	}
	if err := f.Sync(); err != nil {
		return "", err
	}
	return f.Name(), f.Close()
}
