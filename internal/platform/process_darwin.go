package platform

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// ProcessStart tells a process from a later one with the same number: it
// returns when pid started, in a form that is only good for a comparison.
func ProcessStart(pid int) (string, error) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if errors.Is(err, unix.EIO) { // an empty answer
		err = unix.ESRCH
	}
	if err != nil {
		return "", fmt.Errorf("start time of process %d: %w", pid, err)
	}
	started := k.Proc.P_starttime
	if int(k.Proc.P_pid) != pid || started.Sec == 0 {
		return "", errors.New("start time of process unknown")
	}
	return fmt.Sprintf("%d.%06d", started.Sec, started.Usec), nil
}

// GroupDirs returns the working directories of the processes of a group, as far
// as they can be known.
func GroupDirs(ctx context.Context, pgid int) []string {
	// In another locale lsof does not print an accent as it is. It fails when
	// it could not look at everything, but what it prints is good.
	out, _, _ := output(ctx, "/usr/bin/env", "LC_ALL=en_US.UTF-8",
		"/usr/sbin/lsof", "-w", "-a", "-g", strconv.Itoa(pgid), "-d", "cwd", "-Fpn")
	var dirs []string
	for line := range strings.Lines(out) {
		if dir, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), "n"); ok {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// Of sys/proc.h.
const (
	zombie  = 5      // SZOMB
	exiting = 0x2000 // P_WEXIT
)

// groupEnding reports whether something of a group that signals no longer reach is
// still in its exit, which on a busy machine can last: it runs nothing any more, but
// it is there, with what the system has not yet taken from it.
func groupEnding(pgid int) bool {
	all, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	return err == nil && slices.ContainsFunc(all, func(k unix.KinfoProc) bool {
		return k.Proc.P_stat != zombie && k.Proc.P_flag&exiting != 0
	})
}

// processEnded reports whether pid has ended and waits to be collected.
func processEnded(pid int) bool {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	return err == nil && k.Proc.P_stat == zombie
}
