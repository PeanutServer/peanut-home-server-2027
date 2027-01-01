package main

import (
	"strings"
	"testing"
)

// TestScopeForExplicitDir: a directory argument always wins and needs
// no Shell round-trip (the client is never touched).
func TestScopeForExplicitDir(t *testing.T) {
	sc := scopeFor(nil, "", "", "/home/you/docs")
	if sc.Mode != "paths" || len(sc.Paths) != 1 || !strings.HasSuffix(sc.Paths[0], "home/you/docs") {
		t.Fatalf("explicit dir: %+v", sc)
	}
}

// TestSkipWholeDir: the whole-system walk prunes virtual filesystems,
// temp space, caches, the Shell's own data, and named excludes — but
// keeps real data directories.
func TestSkipWholeDir(t *testing.T) {
	skip := []string{"proc", "sys", "dev", "run", "tmp", "media", "mnt", "snap",
		"var/tmp", "var/cache", "var/lib/peanut"}
	for _, d := range skip {
		if !skipWholeDir("/", d, nil) {
			t.Errorf("skipWholeDir(%q) = false, want true", d)
		}
	}
	keep := []string{".", "home", "etc", "usr", "opt", "root", "srv", "var/log", "var/lib", "home/you/docs"}
	for _, d := range keep {
		if skipWholeDir("/", d, nil) {
			t.Errorf("skipWholeDir(%q) = true, want false", d)
		}
	}
	// Excludes: the Shell's own pool (wherever it lives) is never
	// backed into itself; a sibling with a shared prefix is kept.
	if !skipWholeDir("/", "srv/backup", []string{"/srv/backup"}) {
		t.Error("exclude exact: want skip")
	}
	if !skipWholeDir("/", "srv/backup/nested", []string{"/srv/backup"}) {
		t.Error("exclude nested: want skip")
	}
	if skipWholeDir("/", "srv/backup2", []string{"/srv/backup"}) {
		t.Error("shared prefix: want keep")
	}
	if skipWholeDir("/", "home", []string{"/srv/backup"}) {
		t.Error("unrelated exclude: want keep")
	}
	// Case-insensitive top-level names (Windows keys are lowercase).
	if !skipWholeDir("/", "Proc", nil) && !skipWholeDir("/", "PROC", nil) {
		t.Error("case-insensitive skip: want skip")
	}
}

// TestScopeLabel: human-readable console text for each scope.
func TestScopeLabel(t *testing.T) {
	if got := scopeLabel(backupScope{Mode: "whole"}); got != "the whole system" {
		t.Errorf("whole label: %q", got)
	}
	if got := scopeLabel(backupScope{Mode: "paths", Paths: []string{"/x"}}); !strings.Contains(got, "/x") {
		t.Errorf("one path label: %q", got)
	}
	if got := scopeLabel(backupScope{Mode: "paths", Paths: []string{"/x", "/y"}}); !strings.HasPrefix(got, "2 ") {
		t.Errorf("multi path label: %q", got)
	}
}
