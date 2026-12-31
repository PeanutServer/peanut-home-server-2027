package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The update check: a pure comparison plus the admin-gated endpoint
// against a stubbed GitHub head-commit response.

func TestUpdateAvailable(t *testing.T) {
	if updateAvailable("abc1234", "abc1234def5678") {
		t.Error("same commit reported as an update")
	}
	if !updateAvailable("abc1234", "def5678abc1234") {
		t.Error("a different upstream head should report an update")
	}
	if updateAvailable("unknown", "def5678abc") {
		t.Error("an unstamped build cannot claim an update")
	}
	if updateAvailable("", "def5678abc") {
		t.Error("an empty stamp cannot claim an update")
	}
}

func TestUpdatesEndpoint(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"sha":"deadbeefdeadbeefdeadbeefdeadbeefdeadbeef","commit":{"committer":{"date":"2026-12-31T00:00:00Z"}}}`))
	}))
	defer gh.Close()
	orig := githubCommitsURL
	githubCommitsURL = gh.URL
	t.Cleanup(func() { githubCommitsURL = orig })

	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	admin := setupShell(t, s, pool)

	// Unauthenticated: gated like settings.
	if code, _ := do(t, s, "GET", "/api/updates", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("anon: %d", code)
	}
	// The test build has no stamped commit: the endpoint reports the
	// build state and the upstream head without claiming an update.
	code, body := do(t, s, "GET", "/api/updates", "", admin)
	if code != http.StatusOK {
		t.Fatalf("updates: %d %s", code, body)
	}
	if !strings.Contains(body, `"commit_known":false`) {
		t.Fatalf("expected an unstamped build: %s", body)
	}
	if strings.Contains(body, `"update_available":true`) {
		t.Fatalf("unstamped build should not claim an update: %s", body)
	}
	if !strings.Contains(body, "deadbeef") {
		t.Fatalf("latest commit missing: %s", body)
	}
}
