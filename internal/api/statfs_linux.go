package api

import (
	"syscall"
	"unsafe"
)

func statfsCall(path string, st *fsStat) error {
	var s syscall.Statfs_t
	if err := syscall.Statfs(path, &s); err != nil {
		return err
	}
	st.Bsize = uint64(s.Bsize)
	st.Blocks = s.Blocks
	st.Bavail = s.Bavail
	return nil
}

var _ = unsafe.Pointer(nil)
