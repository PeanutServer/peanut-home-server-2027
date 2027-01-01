package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultsWhenMissing(t *testing.T) {
	c, err := Load(filepath.Join(t.TempDir(), "nope.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":9465" || c.DataDir != "/var/lib/peanut" || *c.TLS != false || c.HighWaterMark != 0.9 {
		t.Fatalf("bad defaults: %+v", c)
	}
	if c.ShellNumber != 1 {
		t.Fatalf("ShellNumber default = %d, want 1", c.ShellNumber)
	}
}

func TestOverridesFromFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "peanut.toml")
	toml := "listen = \":127.0.0.1:9090\"\ndata_dir = \"/srv/peanut\"\nhostname = \"my-shell\"\ntls = false\nhigh_water_mark = 0.7\nshell_name = \"My Shell\"\nshell_number = 7\nadmin_user = \"root\"\nadmin_hash = \"pbkdf2:1\"\npool = \"/srv/pool\"\nbeacon_port = 12345\n"
	if err := os.WriteFile(p, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":127.0.0.1:9090" || c.DataDir != "/srv/peanut" || c.Hostname != "my-shell" ||
		*c.TLS != false || c.HighWaterMark != 0.7 || c.ShellName != "My Shell" ||
		c.AdminUser != "root" || c.AdminHash != "pbkdf2:1" || c.Pool != "/srv/pool" ||
		c.BeaconPort != 12345 {
		t.Fatalf("bad parse: %+v", c)
	}
	if c.ShellNumber != 7 {
		t.Fatalf("ShellNumber = %d, want 7", c.ShellNumber)
	}
	if c.Version() != "0.5.13" {
		t.Fatalf("version = %q", c.Version())
	}
}

func TestPoolMigrationFromDataDir(t *testing.T) {
	dir := t.TempDir()
	// a pre-wizard config: no pool field, but data_dir already has a store
	if err := os.MkdirAll(filepath.Join(dir, "store"), 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "peanut.toml")
	if err := os.WriteFile(p, []byte("data_dir = \""+dir+"\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Pool != dir {
		t.Fatalf("pool not migrated: %+v", c)
	}
	if !c.PoolSet() {
		t.Fatal("PoolSet should be true after migration")
	}
}

func TestShellNameDefault(t *testing.T) {
	p := filepath.Join(t.TempDir(), "peanut.toml")
	in := Default()
	in.ShellName = "" // fresh install: the product default must fill in
	if err := Save(p, in); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if got.ShellName != "PeanutServer2027" {
		t.Fatalf("default shell name: got %q", got.ShellName)
	}
}

func TestSaveRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "peanut.toml")
	in := Default()
	in.ShellName = "Home Shell"
	in.Pool = "/mnt/backup"
	in.AdminUser = "admin"
	in.AdminHash = "pbkdf2:9"
	if err := Save(p, in); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if got.ShellName != "Home Shell" || got.Pool != "/mnt/backup" ||
		got.AdminUser != "admin" || got.AdminHash != "pbkdf2:9" {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}
}

// TestPoolDrivesMigration: a legacy single-pool config migrates into
// PoolDrives (one drive, MAX limit) and Pool mirrors the first drive.
func TestPoolDrivesMigration(t *testing.T) {
	c := &Config{Pool: "/mnt/oldpool"}
	c.normalize()
	if len(c.PoolDrives) != 1 || c.PoolDrives[0].Path != "/mnt/oldpool" || c.PoolDrives[0].LimitGB != 0 {
		t.Fatalf("legacy pool should migrate to one MAX drive, got %+v", c.PoolDrives)
	}
	if c.Pool != "/mnt/oldpool" {
		t.Fatalf("Pool should mirror the first drive, got %q", c.Pool)
	}
	if !c.PoolSet() {
		t.Fatal("PoolSet should be true")
	}
	// SetPoolDrives keeps Pool in sync.
	c.SetPoolDrives([]PoolDrive{{Path: "/a", LimitGB: 5}, {Path: "/b"}})
	if c.Pool != "/a" || len(c.PoolDrives) != 2 || c.PoolDrives[0].LimitGB != 5 {
		t.Fatalf("SetPoolDrives out of sync: %+v pool=%q", c.PoolDrives, c.Pool)
	}
	c.SetPoolDrives(nil)
	if c.Pool != "" || c.PoolSet() {
		t.Fatal("empty drive list should clear the pool")
	}
}

func TestCommitFromStamp(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "build_commit")
	if _, ok := commitFromStamp(p); ok {
		t.Fatal("missing stamp file should report ok=false")
	}
	if err := os.WriteFile(p, []byte("abc1234\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if s, ok := commitFromStamp(p); !ok || s != "abc1234" {
		t.Fatalf("stamp = %q ok=%v", s, ok)
	}
	if err := os.WriteFile(p, []byte("   \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := commitFromStamp(p); ok {
		t.Fatal("blank stamp should report ok=false")
	}
}
