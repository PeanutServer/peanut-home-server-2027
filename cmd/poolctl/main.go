// poolctl is Peanut's privileged helper. The daemon (running as the
// unprivileged "peanut" user) invokes it through a NOPASSWD sudoers
// entry for the few steps that need root: mapping a network drive and
// prepping the storage pool. Every subcommand prints one JSON line:
//
//	{"ok":true|false,"error":"...","message":"..."}
//
// Subcommands:
//
//	mount    <mountpoint> <cifs://server/share> <username> <password>
//	umount   <mountpoint>
//	prep     <dir>
//	probe    <cifs://server/share> <username> <password>
//	mounts
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"strings"
	"time"
)

type out struct {
	OK      bool   `json:"ok"`
	Error   string `json:"error,omitempty"`
	Message string `json:"message,omitempty"`
	Mounted string `json:"mounted,omitempty"`
	Mounts  string `json:"mounts,omitempty"`
}

func die(format string, a ...any) {
	printJSON(out{OK: false, Error: fmt.Sprintf(format, a...)})
	os.Exit(1)
}

func printJSON(o out) {
	b, _ := json.Marshal(o)
	fmt.Println(string(b))
}

func main() {
	if len(os.Args) < 2 {
		die("usage: poolctl <mount|umount|prep|probe|mounts> [args...]")
	}
	switch os.Args[1] {
	case "mount":
		doMount(os.Args[2:])
	case "umount":
		doUmount(os.Args[2:])
	case "prep":
		doPrep(os.Args[2:])
	case "probe":
		doProbe(os.Args[2:])
	case "mounts":
		doMounts()
	default:
		die("unknown subcommand %q", os.Args[1])
	}
}

// doMount maps a CIFS/SMB share onto the mountpoint.
func doMount(a []string) {
	if len(a) != 4 {
		die("mount: want <mountpoint> <cifs://server/share> <username> <password>")
	}
	mp, uri, un, pass := a[0], a[1], a[2], a[3]
	if !strings.HasPrefix(uri, "cifs://") {
		die("mount: %q is not a cifs:// URI", uri)
	}
	if _, err := os.Stat(mp); err != nil {
		if err := os.MkdirAll(mp, 0o755); err != nil {
			die("mount: %v", err)
		}
	}
	if mountedAt(mp) {
		printJSON(out{OK: true, Message: "already mapped", Mounted: mp})
		return
	}
	args := []string{uri, mp, "-o", "credentials=" + un + ":" + pass,
		"vers=3.0,seal,iocharset=utf8,nosuid,nodev",
		"uid=" + strUser("peanut"), "gid=" + strUser("peanut")}
	if output, err := runCmd("mount.cifs", args...); err != nil {
		die("mount: %v (%s)", err, strings.TrimSpace(output))
	}
	if output, err := runCmd("chmod", "0o770", mp); err != nil {
		die("mount: chmod: %v (%s)", err, strings.TrimSpace(output))
	}
	if !mountedAt(mp) {
		die("mount: %s not mounted after mount.cifs", mp)
	}
	printJSON(out{OK: true, Message: "mapped", Mounted: mp})
}

// doUmount unmaps the mountpoint (and cleans up the mountpoint dir).
func doUmount(a []string) {
	if len(a) != 1 {
		die("umount: want <mountpoint>")
	}
	mp := a[0]
	if !mountedAt(mp) {
		printJSON(out{OK: true, Message: "not mapped"})
		return
	}
	if output, err := runCmd("umount", mp); err != nil {
		if _, err2 := runCmd("umount", "-l", mp); err2 != nil {
			die("umount: %v (%s)", err, strings.TrimSpace(output))
		}
	}
	printJSON(out{OK: true, Message: "unmapped", Mounted: mp})
}

// doPrep makes the pool dir ready for the daemon: owned by the peanut
// user, 0750, with a store/ subdir.
func doPrep(a []string) {
	if len(a) != 1 {
		die("prep: want <dir>")
	}
	dir := a[0]
	if _, err := os.Stat(dir); err != nil {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			die("prep: %v", err)
		}
	}
	if _, err := runCmd("chown", strUser("peanut")+":"+strUser("peanut"), dir); err != nil {
		die("prep: chown: %v", err)
	}
	if _, err := runCmd("chmod", "0o750", dir); err != nil {
		die("prep: chmod: %v", err)
	}
	if err := os.MkdirAll(dir+"/store", 0o755); err != nil {
		die("prep: %v", err)
	}
	printJSON(out{OK: true, Message: "ready", Mounted: dir})
}

// doProbe does a throwaway mount to check a network share is reachable
// with the given credentials.
func doProbe(a []string) {
	if len(a) != 3 {
		die("probe: want <cifs://server/share> <username> <password>")
	}
	uri, un, pass := a[0], a[1], a[2]
	mp := "/run/peanut-probe"
	if err := os.MkdirAll(mp, 0o755); err != nil {
		die("probe: %v", err)
	}
	args := []string{uri, mp, "-o", "credentials=" + un + ":" + pass,
		"vers=3.0,seal,iocharset=utf8,nosuid,nodev", "uid=0,gid=0"}
	if output, err := runCmd("mount.cifs", args...); err != nil {
		die("probe: %v (%s)", err, strings.TrimSpace(output))
	}
	runCmd("umount", mp)
	printJSON(out{OK: true, Message: "reachable"})
}

// doMounts reports what is currently mounted under the standard Peanut
// mount namespace (the wizard's "already mapped" step).
func doMounts() {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		die("mounts: %v", err)
	}
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.Contains(line, "cifs") || strings.Contains(line, "smbfs") ||
			strings.Contains(line, "9p") || strings.Contains(line, "vfat") ||
			strings.Contains(line, "ntfs") {
			parts := strings.Fields(line)
			if len(parts) >= 2 {
				lines = append(lines, parts[1])
			}
		}
	}
	printJSON(out{OK: true, Mounts: strings.Join(lines, "\n")})
}

// mountedAt reports whether mp is a current mountpoint.
func mountedAt(mp string) bool {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[1] == mp {
			return true
		}
	}
	return false
}

func strUser(name string) string {
	u, err := user.Lookup(name)
	if err != nil {
		return "peanut"
	}
	return u.Uid
}

func runCmd(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	out, err := c.CombinedOutput()
	return string(out), err
}

var _ = time.Second
