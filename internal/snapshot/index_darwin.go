package snapshot

import "syscall"

// ChangeTime is when anything of a file last changed, in nanoseconds.
func ChangeTime(st *syscall.Stat_t) int64 { return st.Ctimespec.Nano() }

// localDisk accepts only APFS. A network folder has the dates of another clock,
// and exFAT has no date for a change of the dates.
func localDisk(path string) bool {
	var fs syscall.Statfs_t
	if syscall.Statfs(path, &fs) != nil {
		return false
	}
	want := "apfs\x00"
	for i := range want {
		if byte(fs.Fstypename[i]) != want[i] { //nolint:gosec // G115: a C string
			return false
		}
	}
	return true
}
