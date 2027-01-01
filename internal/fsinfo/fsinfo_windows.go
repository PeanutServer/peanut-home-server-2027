//go:build windows

package fsinfo

import (
	"path/filepath"
	"syscall"
	"unsafe"
)

// Detect inspects the volume containing path and reports its filesystem
// type. Windows has no /proc/mounts and no statfs magic numbers, so it
// asks kernel32 for the volume's filesystem name instead ("NTFS",
// "FAT32", "exFAT", ...). Best effort: an empty FSType only means the
// volume could not be named.
func Detect(path string) (Info, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return Info{}, err
	}
	fstype := volumeFileSystemName(abs)
	return Info{
		Mountpoint: abs,
		FSType:     fstype,
		Network:    networkTypes[fstype],
		Quirky:     quirkyTypes[fstype],
	}, nil
}

// volumeFileSystemName asks kernel32's GetVolumeInformationW for the
// filesystem name of the volume that contains path. Empty when the
// volume cannot be resolved or the call fails.
func volumeFileSystemName(path string) string {
	vol := filepath.VolumeName(path)
	if vol == "" {
		return ""
	}
	vol += `\`
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	getVol := kernel32.NewProc("GetVolumeInformationW")
	root, err := syscall.UTF16PtrFromString(vol)
	if err != nil {
		return ""
	}
	volBuf := make([]uint16, 256)
	fsBuf := make([]uint16, 256)
	r1, _, _ := getVol.Call(
		uintptr(unsafe.Pointer(root)),
		uintptr(unsafe.Pointer(&volBuf[0])), uintptr(len(volBuf)),
		0, 0, 0,
		uintptr(unsafe.Pointer(&fsBuf[0])), uintptr(len(fsBuf)),
	)
	if r1 == 0 {
		return ""
	}
	return syscall.UTF16ToString(fsBuf)
}
