//go:build !linux && !windows

package main

// wholeSystemRoots: the root filesystem.
func wholeSystemRoots() []string { return []string{"/"} }

// wholeSkipTop: virtual and temporary filesystems.
var wholeSkipTop = map[string]bool{
	"proc": true, "sys": true, "dev": true, "run": true,
	"tmp": true, "media": true, "mnt": true, "snap": true,
}

// wholeSkipDeep: no platform-specific deep skips.
var wholeSkipDeep []string

// fileDevice: no device number on this platform; no filtering.
func fileDevice(string) (uint64, bool) { return 0, false }
