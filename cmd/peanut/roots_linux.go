//go:build linux

package main

import "syscall"

// wholeSystemRoots: the root filesystem — "the whole machine".
func wholeSystemRoots() []string { return []string{"/"} }

// wholeSkipTop: top-level directory names under / that are virtual,
// temporary, or not worth backing up. The device filter catches the
// rest (mounted filesystems); this avoids even descending into them.
var wholeSkipTop = map[string]bool{
	"proc": true, "sys": true, "dev": true, "run": true,
	"tmp": true, "media": true, "mnt": true, "snap": true,
}

// wholeSkipDeep: multi-component skips (temp space, package caches,
// and the Shell's own data when it runs on this very machine).
var wholeSkipDeep = []string{"var/tmp", "var/cache", "var/lib/peanut"}

// fileDevice returns the device number of p — used to keep a
// whole-system backup on one filesystem.
func fileDevice(p string) (uint64, bool) {
	var st syscall.Stat_t
	if err := syscall.Stat(p, &st); err != nil {
		return 0, false
	}
	return uint64(st.Dev), true
}
