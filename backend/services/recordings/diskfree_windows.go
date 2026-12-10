//go:build windows

package recordings

import "golang.org/x/sys/windows"

// diskFree is the space the caller can still write on the volume that
// holds path.
func diskFree(path string) (int64, bool) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, false
	}
	var available, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(p, &available, &total, &free); err != nil {
		return 0, false
	}
	return int64(available), true
}
