package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Self-update: the admin panel's "Check for updates" no longer just
// reports an owed "git pull && sudo bash install.sh" - it offers to run
// the update itself, and the daemon does. The daemon runs as root (or at
// least as the user owning the config dir), so it can pull the tree and
// re-run install.sh with no terminal anywhere near the admin.
//
// Flow: POST /api/update writes a result marker and spawns update.sh
// DETACHED (setsid: the updater must survive the daemon restart
// install.sh performs). The UI polls GET /api/update/status until the
// marker flips to done, then reloads. Everything the updater touches
// (script, log, marker) lives in the config dir - the daemon always has
// write access there, under every service manager.
//
// Update source, in order:
//  1. the repo_dir marker install.sh writes next to the binary. This is
//     the reliable one: the buildDir stamped into the binary lies for
//     dist/ prebuilts (they are built on the release machine, so the
//     stamp names /workspace/... on a random server);
//  2. the stamped buildDir, if it still holds install.sh;
//  3. neither (zip install, tree deleted): download the main-branch
//     tarball from GitHub and install from that - no git needed.
const updateScript = `#!/bin/bash
# Peanut self-update - spawned detached by the daemon (POST /api/update).
# install.sh runs with PEANUT_SKIP_RESTART=1 so this script can write
# its result marker BEFORE the restart kills this cgroup (under systemd
# a restart would otherwise take the marker write with it).
set -u
RES="${PEANUT_RESULT:?}"
REPO="${PEANUT_REPO_DIR:-}"
FROM="${PEANUT_FROM:-unknown}"
exec >>"${PEANUT_LOG:-/tmp/peanut-update.log}" 2>&1
log(){ echo "[peanut-update $(date -u +%FT%TZ)] $*"; }
marker(){ printf '{"phase":"done","ok":%s,"commit":"%s","error":"%s","at":"%s"}\n' "$1" "$2" "$3" "$(date -u +%FT%TZ)" > "$RES"; }
fail(){ log "FAILED: $1"; marker false "" "$1"; exit 1; }
run_install(){ # $1 = source tree. Stock installs run the daemon as root;
               # fall back to passwordless sudo when it runs as someone else.
  if [ "$(id -u)" = 0 ]; then
    PEANUT_SKIP_RESTART=1 bash "$1/install.sh" </dev/null
  else
    sudo -n PEANUT_SKIP_RESTART=1 bash "$1/install.sh" </dev/null
  fi
}
log "update started (running ${FROM})"
if [ -n "$REPO" ] && [ -f "$REPO/install.sh" ] && [ -d "$REPO/.git" ]; then
  log "pulling origin/main in $REPO"
  git -c safe.directory="$REPO" -C "$REPO" pull --ff-only origin main || {
    # A failed pull is either the server being unreachable (DNS, offline)
    # or local commits blocking the fast-forward. Probe the remote with
    # the same credentials to tell the admin which happened.
    if git -c safe.directory="$REPO" -C "$REPO" ls-remote origin refs/heads/main >/dev/null 2>&1; then
      fail "git pull failed - the tree has local commits; see this log"
    else
      fail "could not contact the update server (DNS or offline?); see this log"
    fi
  }
  log "running install.sh from $REPO"
  run_install "$REPO" || fail "install.sh failed - see this log"
  NEW=$(git -c safe.directory="$REPO" -C "$REPO" rev-parse --short HEAD 2>/dev/null || echo unknown)
else
  T=$(mktemp -d) || fail "mktemp failed"
  log "downloading main tarball from GitHub"
  curl -fsSL "https://codeload.github.com/PeanutServer/peanut-home-server-2027/tar.gz/refs/heads/main" | tar -xz -C "$T" || fail "could not contact the update server (DNS or offline?); tarball download failed"
  D=$(find "$T" -maxdepth 1 -mindepth 1 -type d | head -1)
  [ -n "$D" ] && [ -f "$D/install.sh" ] || fail "tarball did not contain install.sh"
  log "running install.sh from the downloaded tree"
  run_install "$D" || fail "install.sh failed - see this log"
  rm -rf "$T"
  NEW=unknown
fi
marker true "$NEW" ""
log "update complete (now ${NEW}); restarting the daemon"
# Restart the daemon ourselves. Mirror install.sh's service detection.
if [ -d /run/systemd/system ]; then
  systemctl restart peanutd
elif [ -x /command/s6-svc ] && [ -d /run/service/peanut ]; then
  /command/s6-svc -r /run/service/peanut || { p=$(pgrep -x peanutd | head -1); [ -n "$p" ] && kill "$p"; }
else
  p=$(pgrep -x peanutd | head -1)
  [ -n "$p" ] && kill "$p" 2>/dev/null
  sleep 1
  pgrep -x peanutd >/dev/null || { setsid nohup /opt/peanut/peanutd --config /etc/peanut/peanut.toml </dev/null >>/var/log/peanutd.log 2>&1 & }
fi
`

// updateMarker is the JSON file the updater (and the start handler)
// keeps in the config dir. The UI polls it through /api/update/status.
type updateMarker struct {
	Phase     string `json:"phase"`
	OK        *bool  `json:"ok,omitempty"`
	Commit    string `json:"commit,omitempty"`
	Error     string `json:"error,omitempty"`
	From      string `json:"from,omitempty"`
	Repo      string `json:"repo_dir,omitempty"`
	StartedAt string `json:"started_at,omitempty"`
	At        string `json:"at,omitempty"`
}

func (s *Server) updateDir() string        { return filepath.Dir(s.configPath) }
func (s *Server) updateMarkerPath() string { return filepath.Join(s.updateDir(), "update-result.json") }
func (s *Server) updateLogPath() string    { return filepath.Join(s.updateDir(), "update.log") }

func (s *Server) readUpdateMarker() (updateMarker, bool) {
	b, err := os.ReadFile(s.updateMarkerPath())
	if err != nil {
		return updateMarker{}, false
	}
	var m updateMarker
	if err := json.Unmarshal(b, &m); err != nil {
		return updateMarker{}, false
	}
	return m, true
}

func (s *Server) writeUpdateMarker(m updateMarker) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return os.WriteFile(s.updateMarkerPath(), b, 0o644)
}

// updateLogTail returns the tail of the update log for the Settings UI:
// the last n lines, capped at 32 KiB so a multi-MB log from a failing
// update loop does not travel to the browser whole. A missing or empty
// log is not an error - the UI says so itself.
func updateLogTail(path string, n int) map[string]any {
	out := map[string]any{"path": path, "log": ""}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	const maxBytes = 32 << 10
	if len(data) > maxBytes {
		data = data[len(data)-maxBytes:]
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out["log"] = strings.Join(lines, "\n")
	return out
}

// validRepoDir: a directory is a usable update source only if it still
// holds install.sh.
func validRepoDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	fi, err := os.Stat(filepath.Join(dir, "install.sh"))
	if err != nil || fi.IsDir() {
		return ""
	}
	return dir
}

// repoDirFromMarker reads the repo_dir marker install.sh writes next to
// the binary; empty when absent or the tree it names is gone.
func repoDirFromMarker(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return validRepoDir(string(b))
}

// lsRemoteHead returns the SHA that remote/main points at in the repo
// at dir, using the checkout's own git credentials - which is what
// makes the update check work on a PRIVATE repo, where the anonymous
// GitHub API 404s. These are the same credentials the updater's
// git pull will use, so a check that succeeds here means the update
// itself can succeed. Empty string when unavailable.
func lsRemoteHead(dir, remote string) string {
	if dir == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-c", "safe.directory="+dir, "-C", dir, "ls-remote", remote, "refs/heads/main")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	if f := strings.Fields(string(out)); len(f) > 0 {
		return f[0]
	}
	return ""
}

// setUpdateAvailable fills update_available, downgrading it to false when
// the local checkout already contains everything upstream has: a tree
// with unpushed local commits is AHEAD of upstream, not behind, and
// "update" would re-pull the same tree forever. local_ahead records
// that case so the UI can explain it instead of crying wolf.
func (s *Server) setUpdateAvailable(body map[string]any, commit, upstream string) {
	avail := updateAvailable(commit, upstream)
	if avail && localAheadOf(s.resolveRepoDir(), upstream, commit) {
		avail = false
		body["local_ahead"] = true
	}
	body["update_available"] = avail
}

// localAheadOf reports whether upstream is an ancestor of the build's
// commit, using the local checkout's git - with the same safe.directory
// trick lsRemoteHead uses, so a root-run daemon can read a user-owned
// tree. When it cannot be told (no repo, object not fetched, git
// errors) it returns false: the caller keeps the conservative
// "update available" answer.
func localAheadOf(repoDir, upstream, commit string) bool {
	if repoDir == "" || upstream == "" || commit == "" || commit == "unknown" {
		return false
	}
	git := func(args ...string) bool {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		full := append([]string{"-c", "safe.directory=" + repoDir, "-C", repoDir}, args...)
		cmd := exec.CommandContext(ctx, "git", full...)
		return cmd.Run() == nil
	}
	if !git("cat-file", "-e", upstream+"^{commit}") {
		return false
	}
	return git("merge-base", "--is-ancestor", upstream, commit)
}

// resolveRepoDir finds the source tree to update from: the repo_dir
// marker next to the running binary first, the stamped buildDir second,
// empty (tarball fallback) when neither is usable.
func (s *Server) resolveRepoDir() string {
	if exe, err := os.Executable(); err == nil {
		if d := repoDirFromMarker(filepath.Join(filepath.Dir(exe), "repo_dir")); d != "" {
			return d
		}
	}
	return validRepoDir(s.cfg.BuildDir())
}

// spawnUpdater writes update.sh and runs it detached. The injected
// updateLauncher hook lets tests exercise the handler without git or
// install.sh.
func (s *Server) spawnUpdater(repoDir string) error {
	script := filepath.Join(s.updateDir(), "update.sh")
	if err := os.WriteFile(script, []byte(updateScript), 0o755); err != nil {
		return err
	}
	env := append(os.Environ(),
		"PEANUT_REPO_DIR="+repoDir,
		"PEANUT_FROM="+s.cfg.CommitSHA(),
		"PEANUT_RESULT="+s.updateMarkerPath(),
		"PEANUT_LOG="+s.updateLogPath(),
	)
	if s.updateLauncher != nil {
		return s.updateLauncher(script, env)
	}
	cmd := exec.Command("/bin/bash", script)
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	lf, err := os.OpenFile(s.updateLogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer lf.Close()
	cmd.Stdout, cmd.Stderr = lf, lf
	return cmd.Start()
}

// handleUpdateStart - POST /api/update. Admin-gated; one update at a
// time (a fresh "running" marker refuses a second, a stale one - the
// updater died with an earlier daemon - allows a retry).
func (s *Server) handleUpdateStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	if !s.isAdmin(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
		return
	}
	s.updMu.Lock()
	defer s.updMu.Unlock()
	if m, ok := s.readUpdateMarker(); ok && m.Phase == "running" {
		// A running marker newer than 10 minutes means an updater is
		// (or was very recently) in flight; an older or unparseable
		// one means the updater died with an earlier daemon - allow a
		// retry.
		if t, err := time.Parse(time.RFC3339, m.StartedAt); err == nil && time.Since(t) < 10*time.Minute {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "an update is already running"})
			return
		}
	}
	repoDir := s.resolveRepoDir()
	if err := s.writeUpdateMarker(updateMarker{
		Phase: "running", StartedAt: time.Now().UTC().Format(time.RFC3339), From: s.cfg.CommitSHA(), Repo: repoDir,
	}); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if err := s.spawnUpdater(repoDir); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not start the updater: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "update started"})
}

// handleUpdateStatus - GET /api/update/status. Admin-gated; serves the
// marker file so the UI can poll an in-flight update across the daemon
// restart it causes.
func (s *Server) handleUpdateStatus(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
		return
	}
	m, ok := s.readUpdateMarker()
	if !ok {
		writeJSON(w, http.StatusOK, map[string]string{"phase": "none"})
		return
	}
	// A finished update invalidates the /api/updates cache so the
	// panel stops offering an update that already landed (that cache
	// lives 5 minutes to protect GitHub's rate limit).
	if m.Phase == "done" || m.Phase == "failed" {
		s.updCacheMu.Lock()
		s.updCachedAt = time.Time{}
		s.updCacheMu.Unlock()
	}
	writeJSON(w, http.StatusOK, m)
}
