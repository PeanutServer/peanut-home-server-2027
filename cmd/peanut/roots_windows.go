//go:build windows

package main

import "os"

// wholeSystemRoots: the system drive (C:\ by default) — "the whole
// machine" for a Windows nut. Other drives are left alone: they are
// data drives the user can back up by naming them in the Shell.
func wholeSystemRoots() []string {
	if d := os.Getenv("SystemDrive"); d != "" {
		return []string{d + `\`}
	}
	if wd, err := os.Getwd(); err == nil && len(wd) >= 2 && wd[1] == ':' {
		return []string{wd[:2] + `\`}
	}
	return []string{`\`}
}

// wholeSkipTop: Windows system noise that should not fill the store.
// Keys are lowercase; the lookup lowercases path components.
var wholeSkipTop = map[string]bool{
	"$recycle.bin":               true,
	"windows.old":                true,
	"$winreagent":                true,
	"system volume information":  true,
	"recovery":                   true,
	"$windows~bt":                true,
	"programdata/microsoft/windows/defender": true,
}

// wholeSkipDeep: no multi-component skips needed on Windows.
var wholeSkipDeep []string

// fileDevice: Windows has no portable device number here; ok=false
// means no device filtering — the name list above does the work.
func fileDevice(string) (uint64, bool) { return 0, false }
