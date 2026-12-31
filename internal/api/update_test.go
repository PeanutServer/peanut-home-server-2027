package api

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Self-update (update.go): repo-dir resolution and the marker
// lifecycle. The updater process itself is injected, so these tests
// never run git or install.sh.

func TestResolveRepoDir(t *testing.T) {
	s, _, _ := newTestServer(t, t.TempDir())

	// No marker next to the test binary and no usable buildDir:
	// empty - the updater falls back to the tarball.
	if got := s.resolveRepoDir(); got != "" {
		t.Fatalf("expected empty repo dir, got %q", got)
	}

	// validRepoDir only accepts a tree that still holds install.sh.
	dir := t.TempDir()
	if got := validRepoDir(dir); got != "" {
		t.Fatalf("tree without install.sh accepted: %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "install.sh"), []byte("#!/bin/bash\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := validRepoDir(dir); got != dir {
		t.Fatalf("valid tree rejected: %q", got)
	}
	if got := validRepoDir("  " + dir + " "); got != dir {
		t.Fatalf("whitespace not trimmed: %q", got)
	}

	// The marker file is what install.sh writes next to the binary.
	marker := filepath.Join(t.TempDir(), "repo_dir")
	if got := repoDirFromMarker(marker); got != "" {
		t.Fatalf("missing marker returned %q", got)
	}
	if err := os.WriteFile(marker, []byte(dir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := repoDirFromMarker(marker); got != dir {
		t.Fatalf("marker not honoured: %q", got)
	}
	// A marker naming a deleted tree falls back (empty here).
	if err := os.WriteFile(marker, []byte(filepath.Join(dir, "gone")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := repoDirFromMarker(marker); got != "" {
		t.Fatalf("stale marker returned %q", got)
	}
}

func TestSelfUpdateEndpoint(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	admin := setupShell(t, s, pool)

	// Before anything: phase none.
	code, body := do(t, s, "GET", "/api/update/status", "", admin)
	if code != http.StatusOK || !strings.Contains(body, `"phase":"none"`) {
		t.Fatalf("status before update: %d %s", code, body)
	}
	// Admin-gated like the rest of the admin API.
	if code, _ := do(t, s, "GET", "/api/update/status", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("anon status: %d", code)
	}
	if code, _ := do(t, s, "POST", "/api/update", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("anon start: %d", code)
	}

	// Injected updater: records the launch, leaves the marker running.
	var launches int
	var lastScript, lastResult string
	s.updateLauncher = func(script string, env []string) error {
		launches++
		lastScript = script
		for _, e := range env {
			if strings.HasPrefix(e, "PEANUT_RESULT=") {
				lastResult = strings.TrimPrefix(e, "PEANUT_RESULT=")
			}
		}
		if _, err := os.Stat(script); err != nil {
			t.Errorf("update script not written: %v", err)
		}
		return nil
	}

	code, body = do(t, s, "POST", "/api/update", "", admin)
	if code != http.StatusOK {
		t.Fatalf("POST /api/update: %d %s", code, body)
	}
	if launches != 1 {
		t.Fatalf("updater launched %d times, want 1", launches)
	}
	if lastScript == "" || !strings.HasSuffix(lastScript, ".sh") {
		t.Fatalf("updater script path odd: %q", lastScript)
	}
	if lastResult == "" || lastResult != s.updateMarkerPath() {
		t.Fatalf("updater result path not passed: %q", lastResult)
	}

	// While running: the status endpoint reports it, and a second
	// POST is refused (one update at a time).
	code, body = do(t, s, "GET", "/api/update/status", "", admin)
	if code != http.StatusOK || !strings.Contains(body, `"phase":"running"`) {
		t.Fatalf("status while running: %d %s", code, body)
	}
	if code, _ := do(t, s, "POST", "/api/update", "", admin); code != http.StatusConflict {
		t.Fatalf("second POST while running: %d", code)
	}

	// Seed a stale /api/updates cache answer; reading the done marker
	// below must invalidate it so the panel stops offering the update.
	s.updCacheMu.Lock()
	s.updCachedAt = time.Now()
	s.updCachedBody = map[string]any{"stale": true}
	s.updCacheMu.Unlock()

	// The updater finishes and flips the marker to done.
	if err := os.WriteFile(s.updateMarkerPath(),
		[]byte(`{"phase":"done","ok":true,"commit":"deadbeef","at":"2026-12-31T00:00:00Z"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, body = do(t, s, "GET", "/api/update/status", "", admin)
	if code != http.StatusOK || !strings.Contains(body, `"phase":"done"`) || !strings.Contains(body, "deadbeef") {
		t.Fatalf("status after done: %d %s", code, body)
	}
	s.updCacheMu.Lock()
	invalidated := s.updCachedAt.IsZero()
	s.updCacheMu.Unlock()
	if !invalidated {
		t.Fatal("update cache not invalidated by a finished update")
	}

	// After done: a new update is allowed again.
	if code, _ := do(t, s, "POST", "/api/update", "", admin); code != http.StatusOK {
		t.Fatalf("POST after done: %d", code)
	}
	if launches != 2 {
		t.Fatalf("launcher calls: %d, want 2", launches)
	}
}
