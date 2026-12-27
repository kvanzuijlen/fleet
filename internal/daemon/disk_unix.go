//go:build unix

package daemon

import "syscall"

// availableDiskBytes returns the non-root available bytes on the filesystem containing dir.
func availableDiskBytes(dir string) (uint64, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil || st.Bsize <= 0 {
		return 0, false
	}
	return st.Bavail * uint64(st.Bsize), true
}
