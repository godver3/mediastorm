//go:build !linux && !windows

package recordings

// diskFree is unknown here: only the size limit applies.
func diskFree(string) (int64, bool) { return 0, false }
