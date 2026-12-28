package platform

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// ProcessStart tells a process from a later one with the same number: it
// returns when pid started, in a form that is only good for a comparison.
func ProcessStart(pid int) (string, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", err
	}
	// The time counts from the boot.
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	ticks, err := startTicks(string(stat))
	return strings.TrimSpace(string(boot)) + " " + ticks, err
}

// GroupDirs returns the working directories of the processes of a group, as far
// as they can be known.
func GroupDirs(_ context.Context, pgid int) []string { return procGroupDirs(pgid) }

// groupEnding is for macOS: here a signal reaches what has not ended yet.
func groupEnding(int) bool { return false }

// processEnded reports whether pid has ended and waits to be collected.
func processEnded(pid int) bool {
	stat, err := readSys(fmt.Sprintf("proc/%d/stat", pid))
	return err == nil && statEnded(statFields(stat))
}
