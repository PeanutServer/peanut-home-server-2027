// Package fsinfo detects which filesystem the data directory sits on.
//
// It is the ONE place in the engine allowed to name storage backends
// (cifs, vfat, zfs, ...). See the "storage independence" principle in
// DESIGN.md (D6): everything else treats the store as a plain POSIX path.
package fsinfo

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Info describes the filesystem hosting a path.
type Info struct {
	Mountpoint string // the mount point containing the path
	FSType     string // kernel-reported type: "ext4", "cifs", "vboxsf", ...
	Network    bool   // shared over a network or a VM boundary
	Quirky     bool   // works, but not ideal as a long-term backup target
}

// networkTypes: filesystem types on a network or across a VM boundary
// (SMB/CIFS shares, NFS, VirtualBox/VMware shared folders, sshfs).
var networkTypes = map[string]bool{
	"cifs": true, "smbfs": true, "nfs": true, "nfs4": true,
	"9p": true, "9p2000": true,
	"vboxsf": true, "vmhgfs": true,
	"sshfs": true, "fuse.sshfs": true,
	"ceph": true, "fuse.ceph": true,
	"glusterfs": true, "fuse.glusterfs": true,
	"davfs": true,
}

// quirkyTypes: work fine, but are not ideal long-term backup targets
// (unjournaled or FUSE-backed).
var quirkyTypes = map[string]bool{
	"vfat": true, "fat": true, "exfat": true,
	"ntfs": true, "ntfs-3g": true,
	"fuse": true,
}

// Detect inspects the mount containing path and reports its filesystem
// type. Best effort: an empty Info (FSType "") is returned only when both
// /proc/mounts and statfs give nothing.
func Detect(path string) (Info, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return Info{}, err
	}
	mp, fstype := lookupMount(abs)
	if fstype == "" {
		mp, fstype = abs, magicName(abs)
	}
	return Info{
		Mountpoint: mp,
		FSType:     fstype,
		Network:    networkTypes[fstype],
		Quirky:     quirkyTypes[fstype],
	}, nil
}

// Warning returns a human-readable advisory for this filesystem, or ""
// when it is a plain local disk.
func (i Info) Warning() string {
	switch {
	case i.Network:
		return "network or VM-shared storage: index runs in rollback-journal mode; fine for a home share, local disk is faster"
	case i.FSType == "vfat" || i.FSType == "fat" || i.FSType == "exfat":
		return "unjournaled filesystem: a power loss can leave stray temp files (self-heals on next open); ext/NTFS preferred for long-term use"
	case i.Quirky:
		return "FUSE-backed filesystem: works well, but a local disk is faster for the index"
	}
	return ""
}

// JournalModeFor picks the SQLite journal mode for a filesystem type:
// rollback journal (DELETE) on network/FUSE mounts, where POSIX locking is
// less reliable and WAL side files can go stale across a network blip;
// WAL everywhere else.
func JournalModeFor(fstype string) string {
	if networkTypes[fstype] || fstype == "fuse" {
		return "DELETE"
	}
	return "WAL"
}

type mount struct{ point, fstype string }

func lookupMount(path string) (string, string) {
	data, err := os.ReadFile("/proc/mounts")
	if err != nil {
		return "", ""
	}
	best := mount{}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		mp := unescapeMount(f[1])
		if path != mp && !strings.HasPrefix(path, mp+"/") {
			continue
		}
		if len(mp) > len(best.point) {
			best = mount{point: mp, fstype: f[2]}
		}
	}
	return best.point, best.fstype
}

// unescapeMount reverses the \NNN octal escapes in /proc/mounts.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+4 <= len(s) {
			if o, err := parseOctal(s[i+1 : i+4]); err == nil {
				b.WriteByte(o)
				i += 4
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func parseOctal(s string) (byte, error) {
	if len(s) != 3 {
		return 0, errBadOctal
	}
	var v byte
	for _, c := range s {
		if c < '0' || c > '7' {
			return 0, errBadOctal
		}
		v = v*8 + byte(c-'0')
	}
	return v, nil
}

var errBadOctal = errors.New("bad octal")

// magicName is the statfs fallback when /proc/mounts is unavailable.
func magicName(path string) string {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return ""
	}
	switch st.Type {
	case 0xEF53:
		return "ext4"
	case 0x58465342:
		return "xfs"
	case 0x9123683E:
		return "btrfs"
	case 0x2FC12FC1:
		return "zfs"
	case 0x4244:
		return "vfat"
	case 0x5346544e:
		return "ntfs"
	case 0x65735546:
		return "fuse"
	case 0x01021994:
		return "tmpfs"
	case 0x6969:
		return "nfs"
	case 0x794c7630:
		return "overlay"
	default:
		return ""
	}
}
