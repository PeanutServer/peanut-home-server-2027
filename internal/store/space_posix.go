//go:build !windows

package store

import "syscall"

// fsFreeTotal reports the filesystem's free and total bytes at path,
// via statfs. ok=false when the path cannot be stat'd (drive not
// mounted, permission denied) - callers treat that as "unknown,
// optimistically has room" for placement and "offline" for display.
func fsFreeTotal(path string) (free, total int64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, false
	}
	return int64(st.Bavail) * int64(st.Bsize), int64(st.Blocks) * int64(st.Bsize), true
}
