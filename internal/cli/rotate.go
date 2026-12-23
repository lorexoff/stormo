package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lorexoff/stormo/internal/archive"
	"github.com/lorexoff/stormo/internal/platform"
)

const serviceLogLimit = 10 << 20

// keepLogSmall rotates the file that the log goes to, now and once an hour until
// ctx ends. A log outside the home is of the user, who sent it there.
func (a *App) keepLogSmall(ctx context.Context) {
	f, ok := a.Stderr.(*os.File)
	if !ok {
		return
	}
	rotate := func() {
		path, err := platform.PathOf(f)
		if err != nil {
			return // a terminal or a pipe
		}
		if ours, err := platform.Inside(a.Home, path); err != nil || !ours {
			return
		}
		if err := rotateLog(f, serviceLogLimit); err != nil {
			a.notice("rotate the log: %v", err)
		}
	}
	rotate()
	go func() {
		tick := time.NewTicker(time.Hour)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				rotate()
			}
		}
	}()
}

// rotateLog moves what f holds to <name>.1 and empties it, if it is a regular
// file over limit that is written by appending: the service log, which would
// grow for ever. It is emptied and not renamed, because launchd and systemd keep
// it open. What is written while it is copied is lost.
func rotateLog(f *os.File, limit int64) error {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= limit {
		return nil //nolint:nilerr // closed or not a file: nothing to rotate
	}
	flags, err := unix.FcntlInt(f.Fd(), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_APPEND == 0 {
		return err // emptied, it would be written after a hole
	}
	path, err := platform.PathOf(f)
	if err != nil {
		return err
	}
	in, err := os.Open(path) //nolint:gosec // G304: the file of our own standard error
	if err != nil {
		return err
	}
	defer in.Close()
	if opened, err := in.Stat(); err != nil || !os.SameFile(info, opened) {
		return errors.Join(err, errors.New(path+" is not the log any more"))
	}
	err = archive.WriteAtomic(path+".1", 0o600, func(w io.Writer) error {
		_, err := io.Copy(w, in)
		return err
	})
	if err != nil {
		return err
	}
	return f.Truncate(0)
}
