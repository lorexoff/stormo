package platform

import (
	"context"
	"errors"
	"syscall"
)

func totalRAM(context.Context) (uint64, error) {
	n, err := procMeminfo("MemTotal")
	if err == nil && n == 0 {
		err = errors.New("MemTotal is zero")
	}
	return n, err
}

func freeRAM(context.Context) (uint64, error) { return procMeminfo("MemAvailable") }

func loadAverage(context.Context) (float64, error) { return procLoadavg() }

// DiskFree is the space that the user can still fill on the disk that holds path.
func DiskFree(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Frsize), nil //nolint:gosec // G115: a block size is positive
}
