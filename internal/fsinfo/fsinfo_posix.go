//go:build !windows

package fsinfo

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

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
