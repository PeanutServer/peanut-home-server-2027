//go:build windows

package store

import (
	"syscall"
	"unsafe"
)

// fsFreeTotal reports the volume's free and total bytes at path, via
// kernel32's GetDiskFreeSpaceExW. ok=false when the volume cannot be
// resolved or the call fails - callers treat that as "unknown,
// optimistically has room" for placement and "offline" for display.
func fsFreeTotal(path string) (free, total int64, ok bool) {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	getDiskFree := kernel32.NewProc("GetDiskFreeSpaceExW")
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, false
	}
	// Each output is a 64-bit value; on every Windows Go targets
	// (x86/x64/arm64, all little-endian) a [2]uint32 pair laid out
	// low-word-first reads correctly.
	var freeAvail, totalBytes, totalFree [2]uint32
	r1, _, _ := getDiskFree.Call(
		uintptr(unsafe.Pointer(name)),
		uintptr(unsafe.Pointer(&freeAvail[0])),
		uintptr(unsafe.Pointer(&totalBytes[0])),
		uintptr(unsafe.Pointer(&totalFree[0])),
	)
	if r1 == 0 {
		return 0, 0, false
	}
	to64 := func(a [2]uint32) int64 { return int64(a[0]) | int64(a[1])<<32 }
	return to64(freeAvail), to64(totalBytes), true
}
