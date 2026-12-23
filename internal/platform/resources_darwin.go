package platform

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"syscall"
)

// System tools are called by full path: an agent started by launchd may not
// have them in its PATH.

func totalRAM(ctx context.Context) (uint64, error) {
	out, _, err := output(ctx, "/usr/sbin/sysctl", "-n", "hw.memsize")
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseUint(strings.TrimSpace(out), 10, 64)
	if err == nil && n == 0 {
		err = errors.New("hw.memsize is zero")
	}
	return n, err
}

func freeRAM(ctx context.Context) (uint64, error) {
	out, _, err := output(ctx, "/usr/bin/vm_stat")
	if err != nil {
		return 0, err
	}
	return parseVMStat(out)
}

func loadAverage(ctx context.Context) (float64, error) {
	out, _, err := output(ctx, "/usr/sbin/sysctl", "-n", "vm.loadavg")
	if err != nil {
		return 0, err
	}
	return parseLoadavg(out)
}

// DiskFree is the space that the user can still fill on the disk that holds path.
func DiskFree(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}
