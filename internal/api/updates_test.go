package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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

// TestUpdatesPrivateRepoFallback: on a PRIVATE repo the anonymous
// GitHub API 404s; the check must fall back to the checkout's own git
// credentials (git ls-remote) - the same credentials the updater's
// pull will use. A local bare repo stands in for GitHub: no network.
func TestUpdatesPrivateRepoFallback(t *testing.T) {
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	}))
	defer gh.Close()
	orig := githubCommitsURL
	githubCommitsURL = gh.URL
	t.Cleanup(func() { githubCommitsURL = orig })

	dir := t.TempDir()
	git := func(args ...string) string {
		out, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	bare := dir + "/remote.git"
	git("init", "--bare", "-b", "main", bare)
	work := dir + "/work"
	git("clone", bare, work)
	// validRepoDir requires an install.sh in the tree.
	if err := os.WriteFile(work+"/install.sh", []byte("#!/bin/bash\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(work+"/f", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("-C", work, "add", "-A")
	git("-C", work, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-m", "x")
	git("-C", work, "push", "origin", "HEAD:refs/heads/main")
	head := strings.TrimSpace(git("-C", work, "rev-parse", "HEAD"))

	// resolveRepoDir prefers the repo_dir marker next to the binary;
	// the test binary lives in a temp dir, so plant the marker there.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(filepath.Dir(exe), "repo_dir")
	if err := os.WriteFile(marker, []byte(work), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(marker) })

	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	admin := setupShell(t, s, pool)
	code, body := do(t, s, "GET", "/api/updates", "", admin)
	if code != http.StatusOK {
		t.Fatalf("updates: %d %s", code, body)
	}
	if !strings.Contains(body, `"check":"git"`) {
		t.Fatalf("expected the git fallback: %s", body)
	}
	if !strings.Contains(body, head) {
		t.Fatalf("latest commit %s missing from: %s", head, body)
	}
}

// TestUpdatesContactFailed: when the update server cannot be reached
// at all (DNS down, offline, firewall), the check must say so -
// contact_failed in the API, which the UI renders as "Could not
// contact update server" - instead of a bare error or a false
// "up to date".
func TestUpdatesContactFailed(t *testing.T) {
	orig := githubCommitsURL
	// Connection refused on port 1: nothing listening, the same shape
	// of failure a dead DNS lookup produces - no server to reach.
	githubCommitsURL = "http://127.0.0.1:1/commits"
	t.Cleanup(func() { githubCommitsURL = orig })

	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	admin := setupShell(t, s, pool)
	// No repo_dir marker and no stamped build: the git fallback has
	// nothing to talk to either, so both paths fail.
	code, body := do(t, s, "GET", "/api/updates", "", admin)
	if code != http.StatusOK {
		t.Fatalf("updates: %d %s", code, body)
	}
	if !strings.Contains(body, `"contact_failed":true`) {
		t.Fatalf("expected contact_failed: %s", body)
	}
	if !strings.Contains(body, `"error":`) {
		t.Fatalf("expected the raw error alongside the flag: %s", body)
	}
	if strings.Contains(body, `"update_available":true`) {
		t.Fatalf("an unreachable server must not claim an update: %s", body)
	}
}

func TestLsRemoteHeadEdges(t *testing.T) {
	if got := lsRemoteHead("", "origin"); got != "" {
		t.Fatalf("empty dir: %q", got)
	}
	if got := lsRemoteHead(t.TempDir(), "origin"); got != "" {
		t.Fatalf("non-repo dir: %q", got)
	}
}

// TestLocalAheadOf: a build whose commit CONTAINS the upstream head is
// ahead of upstream (unpushed local commits), not behind it - the check
// must not claim an update forever.
func TestLocalAheadOf(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-c", "safe.directory=" + dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-c", "safe.directory=" + dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("-C", dir, "init", "-b", "main", ".")
	run("-C", dir, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "--allow-empty", "-m", "first")
	first := git("-C", dir, "rev-parse", "HEAD")
	run("-C", dir, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "--allow-empty", "-m", "second")
	second := git("-C", dir, "rev-parse", "HEAD")

	if !localAheadOf(dir, first, second) {
		t.Error("a build containing the upstream head should count as ahead")
	}
	if localAheadOf(dir, second, first) {
		t.Error("a build behind upstream should not count as ahead")
	}
	if localAheadOf("", first, second) {
		t.Error("no repo dir: cannot be ahead")
	}
	if localAheadOf(dir, "deadbeefdeadbeef", second) {
		t.Error("an unfetched upstream object: cannot be ahead")
	}
	if localAheadOf(dir, first, "unknown") {
		t.Error("an unstamped build: cannot be ahead")
	}
}

// TestUpdateLogEndpoint: the Updates section shows the tail of
// update.log whenever a check or an update fails. The endpoint is
// admin-gated; a missing log is an empty tail, not an error.
func TestUpdateLogEndpoint(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	admin := setupShell(t, s, pool)

	if code, _ := do(t, s, "GET", "/api/update/log", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("anon: %d", code)
	}
	code, body := do(t, s, "GET", "/api/update/log", "", admin)
	if code != http.StatusOK {
		t.Fatalf("log: %d %s", code, body)
	}
	if !strings.Contains(body, `"log":""`) {
		t.Fatalf("expected an empty log tail: %s", body)
	}
	if err := os.WriteFile(s.updateLogPath(), []byte("line one\nupdate complete (now abc1234)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, body = do(t, s, "GET", "/api/update/log", "", admin)
	if code != http.StatusOK || !strings.Contains(body, "update complete") {
		t.Fatalf("log tail missing: %d %s", code, body)
	}
}
