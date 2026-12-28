package platform

import (
	"errors"
	"runtime"
	"syscall"
	"time"
)

// groupGrace is how long a process group has to end after SIGTERM.
const groupGrace = 2 * time.Second

// EndGroup stops a process group, first with SIGTERM and, if some of it is
// still there after groupGrace, with SIGKILL. It returns as soon as the group is
// gone, at once if it already was, and reports whether it is.
func EndGroup(pgid int) bool {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if !signalGroup(pgid, sig) {
			return true
		}
		for end := time.Now().Add(groupGrace); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
			if !GroupAlive(pgid) {
				return true
			}
		}
	}
	return false
}

// EndProcess kills pid, if it is still the process that started at start, and
// reports whether that one is gone. It is for one that left its group.
func EndProcess(pid int, start string) bool {
	same := func() bool {
		now, err := ProcessStart(pid)
		return err == nil && now == start && !processEnded(pid)
	}
	for end := time.Now().Add(groupGrace); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if pid <= 1 || !same() {
			return true
		}
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	return false
}

// GroupAlive reports whether something of the group still runs.
func GroupAlive(pgid int) bool { return signalGroup(pgid, 0) }

// signalGroup reports whether something of the group was running.
func signalGroup(pgid int, sig syscall.Signal) bool {
	// kill(-1) would reach every process of the user, kill(0) this one's group.
	if pgid <= 1 {
		return false
	}
	err := syscall.Kill(-pgid, sig)
	return groupThere(runtime.GOOS, err) && !procGroupEnded(pgid) || errors.Is(err, syscall.EPERM) && groupEnding(pgid)
}

// groupThere reads the answer to a signal. EPERM means that none of the group
// could be signalled: on Linux because it is of another user, as after sudo; on
// macOS also because only processes that have already ended are left.
func groupThere(goos string, err error) bool {
	return err == nil || goos == "linux" && errors.Is(err, syscall.EPERM)
}
