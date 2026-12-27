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
	if c.Listen != ":9465" || c.DataDir != "/var/lib/peanut" || c.Hostname == "" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if c.TLS == nil || !*c.TLS {
		t.Fatal("TLS default should be on")
	}
	if c.HighWaterMark != 0.9 {
		t.Fatalf("high water = %f", c.HighWaterMark)
	}
}

func TestOverridesFromFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "peanut.toml")
	if err := os.WriteFile(p, []byte("listen = \":8080\"\ndata_dir = \"/srv/peanut\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if c.Listen != ":8080" || c.DataDir != "/srv/peanut" {
		t.Fatalf("overrides not applied: %+v", c)
	}
	// untouched fields keep defaults
	if c.HighWaterMark != 0.9 {
		t.Fatalf("unrelated default clobbered: %f", c.HighWaterMark)
	}
}
