// Package fsinfo detects which filesystem the data directory sits on.
//
// It is the ONE place in the engine allowed to name storage backends
// (cifs, vfat, zfs, ...). See the "storage independence" principle in
// DESIGN.md (D6): everything else treats the store as a plain POSIX path.
//
// The detection itself lives in fsinfo_posix.go (statfs + /proc/mounts)
// and fsinfo_windows.go (GetVolumeInformationW); everything below is
// platform-neutral.
package fsinfo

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
