package snapshot

import "syscall"

// ChangeTime is when anything of a file last changed, in nanoseconds.
func ChangeTime(st *syscall.Stat_t) int64 { return st.Ctim.Nano() }

// localDisk accepts the file systems known to date every change with the clock
// of this machine. Network and shared folders (NFS, SMB, FUSE, 9p, virtiofs)
// have the dates of another one.
func localDisk(path string) bool {
	var fs syscall.Statfs_t
	if syscall.Statfs(path, &fs) != nil {
		return false
	}
	switch uint32(fs.Type) { //nolint:gosec // G115: the numbers are 32 bits, the field is not everywhere
	case 0xEF53, // ext4
		0x58465342, // XFS
		0x9123683E, // Btrfs
		0xF2F52010, // F2FS
		0x2FC12FC1, // ZFS
		0x794C7630, // overlayfs
		0x01021994: // tmpfs
		return true
	}
	return false
}
