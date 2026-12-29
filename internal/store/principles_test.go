package store

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestStorageIndependence (principle 2, D6): storage-backend names may only
// appear in internal/fsinfo, the one layer that detects the mount. If a
// future change drags zfs/cifs/vboxsf/... into the engine proper, this
// test fails and the principle is broken.
func TestStorageIndependenceBackendNamesOnlyInFsinfo(t *testing.T) {
	root := moduleRoot(t)
	re := regexp.MustCompile(`(?i)\b(zfs|lvm|cifs|smb|nfs|9p|vboxsf|vmhgfs|ntfs|vfat|exfat|fuse|ceph|glusterfs|sshfs|davfs)\b`)
	violations := []string{}
	for _, sub := range []string{"cmd", "internal"} {
		filepath.Walk(filepath.Join(root, sub), func(p string, fi os.FileInfo, err error) error {
			if err != nil || fi.IsDir() || !strings.HasSuffix(p, ".go") {
				return nil
			}
			if strings.HasSuffix(p, "_test.go") {
				return nil
			}
			if strings.HasPrefix(p, filepath.Join(root, "internal", "fsinfo")) {
				return nil
			}
			// The privileged mount layer names backends by necessity:
			// it shells out to mount.cifs for the wizard's map-drive step.
			if strings.HasPrefix(p, filepath.Join(root, "internal", "helper")) ||
				strings.HasPrefix(p, filepath.Join(root, "cmd", "poolctl")) {
				return nil
			}
			data, rerr := os.ReadFile(p)
			if rerr != nil {
				return nil
			}
			if loc := re.FindAllString(string(data), -1); len(loc) > 0 {
				violations = append(violations, p+":"+strings.Join(loc, ","))
			}
			return nil
		})
	}
	if len(violations) > 0 {
		t.Errorf("storage-backend names outside internal/fsinfo: %v", violations)
	}
}

func moduleRoot(t *testing.T) string {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above " + dir)
		}
		dir = parent
	}
}
