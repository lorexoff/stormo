package platform

import (
	"os"
	"strconv"
)

// PathOf returns the name of an open file.
func PathOf(f *os.File) (string, error) {
	return os.Readlink("/proc/self/fd/" + strconv.Itoa(int(f.Fd()))) //nolint:gosec // G115: a descriptor fits
}
