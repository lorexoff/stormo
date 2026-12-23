package platform

import (
	"bytes"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// PathOf returns the name of an open file.
func PathOf(f *os.File) (string, error) {
	var buf [1024]byte // MAXPATHLEN
	// x/sys has no wrapper that takes a buffer for F_GETPATH.
	//lint:ignore SA1019 see above
	_, _, errno := unix.Syscall(unix.SYS_FCNTL, f.Fd(), unix.F_GETPATH, uintptr(unsafe.Pointer(&buf[0]))) //nolint:staticcheck,gosec // G103: the kernel fills the buffer
	if errno != 0 {
		return "", errno
	}
	name, _, _ := bytes.Cut(buf[:], []byte{0})
	return string(name), nil
}
