//go:build linux

package recordings

import "syscall"

// diskFree is the space an unprivileged process can still write on the
// filesystem that holds path.
func diskFree(path string) (int64, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, false
	}
	return int64(st.Bavail) * int64(st.Bsize), true
}
