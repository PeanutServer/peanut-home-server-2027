package fsinfo

import "testing"

func TestJournalModeFor(t *testing.T) {
	cases := []struct {
		fstype string
		want   string
	}{
		{"ext4", "WAL"}, {"xfs", "WAL"}, {"btrfs", "WAL"}, {"zfs", "WAL"},
		{"tmpfs", "WAL"}, {"", "WAL"},
		{"cifs", "DELETE"}, {"smbfs", "DELETE"}, {"nfs", "DELETE"},
		{"nfs4", "DELETE"}, {"vboxsf", "DELETE"}, {"vmhgfs", "DELETE"},
		{"sshfs", "DELETE"}, {"fuse", "DELETE"},
		{"vfat", "WAL"}, // quirky but local: WAL fine, the warning covers it
	}
	for _, c := range cases {
		if got := JournalModeFor(c.fstype); got != c.want {
			t.Errorf("JournalModeFor(%q) = %s, want %s", c.fstype, got, c.want)
		}
	}
}

func TestWarning(t *testing.T) {
	if w := (Info{FSType: "ext4"}).Warning(); w != "" {
		t.Errorf("ext4: unexpected warning %q", w)
	}
	if w := (Info{FSType: "cifs", Network: true}).Warning(); w == "" {
		t.Error("cifs: expected a warning")
	}
	if w := (Info{FSType: "vfat", Quirky: true}).Warning(); w == "" {
		t.Error("vfat: expected a warning")
	}
}

func TestUnescapeMount(t *testing.T) {
	if got := unescapeMount("/mnt/usb\\040stick"); got != "/mnt/usb stick" {
		t.Errorf("got %q", got)
	}
	if got := unescapeMount("/plain/path"); got != "/plain/path" {
		t.Errorf("got %q", got)
	}
}

func TestDetectRealDir(t *testing.T) {
	info, err := Detect(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if info.FSType == "" {
		t.Error("expected a detected filesystem type")
	}
}
