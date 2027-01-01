package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/peanut-hs/peanut/internal/auth"
	"github.com/peanut-hs/peanut/internal/config"
	"github.com/peanut-hs/peanut/internal/helper"
	"github.com/peanut-hs/peanut/internal/store"
)

type Server struct {
	store *store.Store
	cfg   *config.Config
	// configPath is where the web wizard persists new settings (shell
	// name, admin login, pool) after setup.
	configPath string
	// helperPath is the privileged helper binary (poolctl) for the
	// root-only steps of the wizard.
	helperPath string
	// nudge, when set, broadcasts a backup-nudge frame for one nut
	// over the beacon channel (the same frames the schedule monitor
	// sends). The "start backup" button uses it to make a nut back
	// up NOW instead of waiting for its scheduler.
	nudge func(nut, nonce string)
	// updMu serialises POST /api/update (one update at a time);
	// updateLauncher is the test hook that stands in for the detached
	// updater process.
	updateLauncher func(script string, env []string) error
	updMu          sync.Mutex
	// updCacheMu guards the 5-minute cache of the GitHub answer for
	// GET /api/updates. A finished self-update invalidates it so the
	// panel stops offering an update that already landed.
	updCacheMu    sync.Mutex
	updCachedAt   time.Time
	updCachedBody map[string]any
	start         time.Time
	mux           *http.ServeMux
	// mu guards sessions: login tokens, persisted to sessions.json next
	// to the config so a daemon restart - notably the self-update
	// restart - does not bounce the dashboard back to the login screen
	// mid-update. Each session carries its user's id + role (D8) so
	// requests can be tiered: authAdmin (admin role), authUser (any
	// account), authNut (nut cert/token).
	mu       sync.Mutex
	sessions map[string]userSession

	// caMu guards the lazily loaded Shell CA signer (D9): enroll CSRs
	// and browser pairing sign client certs through it.
	caMu sync.Mutex
	ca   *casigner

	// loginMu guards the per-ip password-failure record (D9 login
	// rate limiting).
	loginMu    sync.Mutex
	loginFails map[string]int
	loginLock  map[string]time.Time
}

// userSession is a logged-in account (D8). The session carries the
// user's id and a role snapshot; a role change re-tags that user's
// sessions in place, an account delete (or password rotation) drops
// them.
type userSession struct {
	userID string
	role   string
	exp    time.Time
}

// loginTimingHash is a throwaway hash for login timing parity (D8): an
// unknown username still costs one PBKDF2 pass, so wrong-username and
// wrong-password responses take the same time — no account enumeration
// by timing. Hashed once at package init.
var loginTimingHash, _ = auth.HashPassword("peanut-login-timing-equalizer")

// mascotPNG is the Peanut mascot thumbnail (256x256). Embedded so the
// web admin UI and client GUIs can pull branding from the Shell itself
// with no extra files on disk.
//
//go:embed mascot.png
var mascotPNG []byte

// webHTML is the web admin UI (login + setup wizard + dashboard).
// Embedded: one binary, no webroot to deploy.
//
//go:embed web/index.html
var webHTML []byte

// SetNudge wires the beacon-channel nudge used by the "start backup"
// button (POST /api/machines/backup with trigger=true). peanutd calls
// it once at startup; a nil nudge makes the endpoint report honestly
// that the button cannot reach the nut right now.
func (s *Server) SetNudge(fn func(nut, nonce string)) { s.nudge = fn }

func New(st *store.Store, cfg *config.Config, configPath, helperPath string) *Server {
	s := &Server{store: st, cfg: cfg, configPath: configPath, helperPath: helperPath,
		start: time.Now(), mux: http.NewServeMux(), sessions: map[string]userSession{},
		loginFails: map[string]int{}, loginLock: map[string]time.Time{}}
	s.loadSessions()
	s.routes()
	s.registerBackupScopeRoutes()
	// D8 upgrade path: a pre-D8 Shell's single config admin becomes
	// the first users-table row, so logins keep working after upgrade.
	s.migrateAdminFromConfig()
	// D9 upgrade path: mint the browser pairing code at startup so an
	// already-configured Shell (whose setup predates pairing) has one
	// to show instead of a chicken-and-egg 428. Fresh setups reuse it.
	s.ensurePairingCode()
	return s
}

type statusPayload struct {
	Version     string     `json:"version"`
	Shell       string     `json:"shell"`
	ShellNumber int        `json:"shell_number"`
	Hostname    string     `json:"hostname"`
	UptimeSecs  int64      `json:"uptime_secs"`
	Setup       bool       `json:"setup"`
	PoolSet     bool       `json:"pool_set"`
	TLS         bool       `json:"tls"`
	StaleDays   int        `json:"stale_days"`
	Store       storeStats `json:"store"`
}

type storeStats struct {
	Objects  int   `json:"objects"`
	Bytes    int64 `json:"bytes"`
	Machines int   `json:"machines"`
	Files    int   `json:"files"`
}

type healthPayload struct {
	OK          bool              `json:"ok"`
	Setup       bool              `json:"setup"`
	StoreBytes  int64             `json:"store_bytes"`
	DiskFree    int64             `json:"disk_free"`
	DiskTotal   int64             `json:"disk_total"`
	PoolUsed    int64             `json:"pool_used_bytes"`
	PoolCap     int64             `json:"pool_capacity_bytes"`
	Drives      []store.DriveStat `json:"drives"`
	HighWater   float64           `json:"high_water_mark"`
	Alerts      []string          `json:"alerts"`
	Warnings    []string          `json:"warnings"`
	StoreFS     string            `json:"store_fs"`
	Mountpoint  string            `json:"store_mountpoint"`
	JournalMode string            `json:"journal_mode"`
	IntegrityOK bool              `json:"integrity_ok"`
}

// humanBytes formats a byte count for alert text (GiB, matching the UI).
func humanBytes(n int64) string {
	const gib = 1073741824
	if n >= gib {
		return fmt.Sprintf("%.1f GB", float64(n)/gib)
	}
	const mib = 1048576
	if n >= mib {
		return fmt.Sprintf("%.0f MB", float64(n)/mib)
	}
	return fmt.Sprintf("%d B", n)
}

var (
	caCert string
	caKey  string
)

// poolDir is where capacity is measured: the storage pool when set,
// the data dir before the wizard runs.
func (s *Server) poolDir() string {
	if s.cfg.PoolSet() {
		return s.cfg.Pool
	}
	return s.cfg.DataDir
}

// sessionFor resolves the request's bearer token to its session.
func (s *Server) sessionFor(r *http.Request) (userSession, bool) {
	tok := r.Header.Get("Authorization")
	tok = strings.TrimPrefix(tok, "Bearer ")
	if tok == "" {
		return userSession{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ses, ok := s.sessions[tok]
	if !ok || time.Now().After(ses.exp) {
		return userSession{}, false
	}
	return ses, true
}

// isAdmin reports whether the request carries a valid ADMIN session
// (D8: a role check, not just token existence).
func (s *Server) isAdmin(r *http.Request) bool {
	ses, ok := s.sessionFor(r)
	return ok && ses.role == store.RoleAdmin
}

// authUser reports whether the request carries a valid session for ANY
// logged-in account (D8 auth tier 2). The fleet list and /api/me are
// gated by it; moderation stays admin-only.
func (s *Server) authUser(r *http.Request) (userSession, bool) {
	return s.sessionFor(r)
}

// dropUserSessions removes every session belonging to an account
// (deleted account or rotated password: stale tokens die immediately).
func (s *Server) dropUserSessions(userID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for t, ses := range s.sessions {
		if ses.userID == userID {
			delete(s.sessions, t)
		}
	}
	s.saveSessionsLocked()
}

// retagUserSessions updates the role carried by an account's sessions
// (a role change takes effect without re-login).
func (s *Server) retagUserSessions(userID, role string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for t, ses := range s.sessions {
		if ses.userID == userID {
			ses.role = role
			s.sessions[t] = ses
		}
	}
	s.saveSessionsLocked()
}

// persistedSession is the on-disk shape of a session; userSession's
// unexported fields do not survive encoding/json.
type persistedSession struct {
	UserID string    `json:"user_id"`
	Role   string    `json:"role"`
	Exp    time.Time `json:"exp"`
}

// sessionsPath keeps the session table next to the config. The
// self-update restarts the daemon; without this the dashboard would
// lose its session exactly while the admin is watching an update run.
func (s *Server) sessionsPath() string { return filepath.Join(s.updateDir(), "sessions.json") }

// saveSessionsLocked writes the session table atomically. Callers
// hold s.mu. A failed write only means sessions do not survive the
// next restart - the old behaviour - so it is not fatal.
func (s *Server) saveSessionsLocked() {
	out := make(map[string]persistedSession, len(s.sessions))
	for t, ses := range s.sessions {
		out[t] = persistedSession{UserID: ses.userID, Role: ses.role, Exp: ses.exp}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return
	}
	tmp := s.sessionsPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		os.Rename(tmp, s.sessionsPath())
	}
}

// loadSessions restores unexpired sessions from a previous run. A
// missing or corrupt file simply starts clean.
func (s *Server) loadSessions() {
	b, err := os.ReadFile(s.sessionsPath())
	if err != nil {
		return
	}
	var out map[string]persistedSession
	if json.Unmarshal(b, &out) != nil {
		return
	}
	now := time.Now()
	for t, ps := range out {
		if now.Before(ps.Exp) {
			s.sessions[t] = userSession{userID: ps.UserID, role: ps.Role, exp: ps.Exp}
		}
	}
}

// migrateAdminFromConfig is the D8 upgrade path: a pre-D8 Shell's
// single config admin becomes the first users-table row, so logins
// keep working after the upgrade. It only runs while the users table
// is still empty — a fresh setup populates it from the wizard instead.
func (s *Server) migrateAdminFromConfig() {
	n, err := s.store.UserCount()
	if err != nil || n > 0 {
		return
	}
	if s.cfg.AdminUser == "" || s.cfg.AdminHash == "" {
		return
	}
	id, err := s.store.CreateUser(s.cfg.AdminUser, s.cfg.AdminHash, store.RoleAdmin)
	if err != nil {
		log.Printf("peanut: admin migration: %v", err)
		return
	}
	log.Printf("peanut: migrated config admin %q into the users table (%s)", s.cfg.AdminUser, id)
}

// authNut authenticates a backup request: an admin session, a nut's
// client certificate (D9 cert-first), or a nut's bearer token (issued
// at enroll; the grace path for pre-cert clients that have not
// re-enrolled yet). Returns the nut's machine id ("" for admin) and
// whether the request is admin.
func (s *Server) authNut(r *http.Request) (machineID string, admin bool, ok bool) {
	if s.isAdmin(r) {
		return "", true, true
	}
	// D9 cert-first: a client cert verified by the TLS layer resolves
	// the nut by fingerprint. A miss falls through to the bearer token:
	// admin-browser certs have no machines row, and pre-cert clients
	// still carry tokens — nothing breaks either way.
	if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
		fp := certFingerprint(r.TLS.PeerCertificates[0].Raw)
		if id, err := s.store.MachineByCertFP(fp); err == nil && id != "" {
			return id, false, true
		}
	}
	tok := r.Header.Get("Authorization")
	tok = strings.TrimPrefix(tok, "Bearer ")
	if tok == "" {
		return "", false, false
	}
	id, err := s.store.MachineByToken(tok)
	if err != nil {
		return "", false, false
	}
	return id, false, true
}

// githubCommitsURL is the upstream head-commit endpoint the update
// check polls. A package variable so tests can point it at a stub.
var githubCommitsURL = "https://api.github.com/repos/PeanutServer/peanut-home-server-2027/commits/main"

type ghCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Committer struct {
			Date string `json:"date"`
		} `json:"committer"`
	} `json:"commit"`
}

// updateAvailable reports whether the build's (short) commit differs
// from the upstream head: a prefix match means the running build IS
// (or is newer than) upstream's head. An unstamped build ("unknown")
// can never claim an update - there is nothing to compare.
func updateAvailable(commit, upstream string) bool {
	if commit == "" || commit == "unknown" || upstream == "" {
		return false
	}
	return !strings.HasPrefix(upstream, commit)
}

func (s *Server) checkForUpdates() map[string]any {
	commit := s.cfg.CommitSHA()
	body := map[string]any{
		"version":      s.cfg.Version(),
		"commit":       commit,
		"build_dir":    s.cfg.BuildDir(),
		"commit_known": commit != "" && commit != "unknown",
		"checked_at":   time.Now().UTC().Format(time.RFC3339),
	}
	sha, date, apiErr := s.githubHead()
	if apiErr == nil {
		body["check"] = "github-api"
		body["latest"] = map[string]any{"commit": sha, "date": date}
		s.setUpdateAvailable(body, commit, sha)
		return body
	}
	// Private-repo fallback: the anonymous GitHub API 404s on a
	// private repo, but the checkout's own git credentials can see
	// it - the same credentials the updater's git pull will use.
	if s2 := lsRemoteHead(s.resolveRepoDir(), "origin"); s2 != "" {
		body["check"] = "git"
		body["latest"] = map[string]any{"commit": s2, "date": ""}
		s.setUpdateAvailable(body, commit, s2)
		return body
	}
	body["error"] = apiErr.Error()
	// contact_failed marks "neither GitHub nor the checkout's git
	// credentials could reach the update server" (DNS down, offline,
	// firewall) so the UI can show "Could not contact update server"
	// instead of raw Go error text.
	body["contact_failed"] = true
	return body
}

// githubHead fetches the upstream head commit from the GitHub API.
func (s *Server) githubHead() (sha, date string, err error) {
	client := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequest(http.MethodGet, githubCommitsURL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("github unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("github returned %s (rate-limited? or a private repo)", resp.Status)
	}
	var gh ghCommit
	if err := json.NewDecoder(resp.Body).Decode(&gh); err != nil {
		return "", "", fmt.Errorf("unreadable github response: %w", err)
	}
	return gh.SHA, gh.Commit.Committer.Date, nil
}

func (s *Server) routes() {
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// The web admin UI (login + setup wizard + dashboard). Public:
		// the wizard must be reachable before anyone can log in.
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(webHTML)
	})

	s.mux.HandleFunc("/api/setup", func(w http.ResponseWriter, r *http.Request) {
		// GET: is the wizard done? POST: finish it. The POST is the
		// one mutating endpoint that is admin-free (no admin exists
		// yet) — it is the wizard.
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, http.StatusOK, map[string]any{
				"complete":     s.cfg.SetupComplete(),
				"admin_set":    s.cfg.AdminHash != "",
				"pool_set":     s.cfg.PoolSet(),
				"shell_name":   s.cfg.ShellName,
				"shell_number": s.cfg.ShellNumber,
				"admin_user":   s.cfg.AdminUser,
				"pool":         s.cfg.Pool,
				"version":      s.cfg.Version(),
				"tls":          s.cfg.TLS != nil && *s.cfg.TLS,
			})
		case http.MethodPost:
			var req struct {
				ShellName   string `json:"shell_name"`
				ShellNumber int    `json:"shell_number"`
				AdminUser   string `json:"admin_user"`
				Password    string `json:"password"`
				Pool        string `json:"pool"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
				return
			}
			if req.ShellName == "" || req.AdminUser == "" || req.Password == "" || req.Pool == "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error": "shell name, admin login, password and storage pool are all required"})
				return
			}
			if err := auth.CheckPasswordPolicy(req.Password); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			if fi, err := os.Stat(req.Pool); err != nil || !fi.IsDir() {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "storage pool is not a directory: " + req.Pool})
				return
			}
			hash, err := auth.HashPassword(req.Password)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			if err := s.store.SetDrives([]store.Drive{{Path: req.Pool}}); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "pool: " + err.Error()})
				return
			}
			s.cfg.ShellName = req.ShellName
			if req.ShellNumber < 1 || req.ShellNumber > 9999 {
				req.ShellNumber = 1
			}
			s.cfg.ShellNumber = req.ShellNumber
			s.cfg.AdminUser = req.AdminUser
			s.cfg.AdminHash = hash
			s.cfg.SetPoolDrives([]config.PoolDrive{{Path: req.Pool}})
			// D8: the wizard's admin is also a users-table account.
			// Re-running setup resets that account's password and
			// ensures the admin role.
			if u, err := s.store.GetUserByUsername(req.AdminUser); err == nil {
				if err := s.store.SetUserPasshash(u.ID, hash); err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "user: " + err.Error()})
					return
				}
				if err := s.store.SetUserRole(u.ID, store.RoleAdmin); err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "user: " + err.Error()})
					return
				}
			} else if _, err := s.store.CreateUser(req.AdminUser, hash, store.RoleAdmin); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "user: " + err.Error()})
				return
			}
			// D9: the setup wizard hands the browser its pairing code —
			// the one time it is shown outside Settings. Re-running setup
			// keeps the existing code (idempotent).
			if s.cfg.PairingCode == "" {
				s.cfg.PairingCode = randomCode(pairingAlphabet, pairingCodeLen)
			}
			if s.configPath != "" {
				if err := config.Save(s.configPath, s.cfg); err != nil {
					log.Printf("setup: config saved, but %v", err)
				}
			}
			writeJSON(w, http.StatusOK, map[string]string{"ok": "done", "pairing_code": s.cfg.PairingCode})
		default:
			http.Error(w, "method", http.StatusMethodNotAllowed)
		}
	})

	s.mux.HandleFunc("/api/pool/mounts", func(w http.ResponseWriter, r *http.Request) {
		// What the helper sees mounted (network/usb shares): the
		// wizard's "already mapped" step.
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if !s.isAdmin(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		res, err := helper.Run(s.helperPath, "mounts")
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": res.OK, "mounts": res.Mounts, "error": res.Error})
	})

	s.mux.HandleFunc("/api/pool/mount", func(w http.ResponseWriter, r *http.Request) {
		// Map a network drive (the wizard step). The password rides
		// here on purpose: it is a LAN, and the helper never stores it
		// (it goes straight to the Samba mount binary, not to a credentials file
		// the daemon can read).
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if !s.isAdmin(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		var req struct {
			Mountpoint string `json:"mountpoint"`
			URI        string `json:"uri"`
			Username   string `json:"username"`
			Password   string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
			req.Mountpoint == "" || req.URI == "" || req.Username == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "mountpoint, share uri and username are required"})
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res, err := helper.ContextRun(ctx, s.helperPath, "mount", req.Mountpoint, req.URI, req.Username, req.Password)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": res.OK, "mounted": res.Mounted, "message": res.Message, "error": res.Error})
	})

	s.mux.HandleFunc("/api/pool/umount", func(w http.ResponseWriter, r *http.Request) {
		// Unmap a network drive (the wizard's change-pool flow).
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if !s.isAdmin(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		var req struct {
			Mountpoint string `json:"mountpoint"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Mountpoint == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "mountpoint required"})
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res, err := helper.ContextRun(ctx, s.helperPath, "umount", req.Mountpoint)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": res.OK, "message": res.Message, "error": res.Error})
	})

	// GET /api/updates: compare the build's git commit against the
	// upstream repository's latest main commit, so the admin can see
	// at a glance whether an update is owed. POST /api/update (in
	// update.go) then runs the update itself - no terminal needed.
	// Admin-gated like settings; the GitHub answer is cached for five
	// minutes so an impatient button-mash cannot burn the
	// unauthenticated API's 60-requests/hour rate limit.
	s.mux.HandleFunc("/api/updates", func(w http.ResponseWriter, r *http.Request) {
		if !s.isAdmin(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		s.updCacheMu.Lock()
		cached, fresh := s.updCachedBody, time.Since(s.updCachedAt) < 5*time.Minute
		s.updCacheMu.Unlock()
		if fresh && cached != nil {
			writeJSON(w, http.StatusOK, cached)
			return
		}
		body := s.checkForUpdates()
		s.updCacheMu.Lock()
		s.updCachedAt, s.updCachedBody = time.Now(), body
		s.updCacheMu.Unlock()
		writeJSON(w, http.StatusOK, body)
	})

	// POST /api/update + GET /api/update/status: the self-update
	// itself (update.go). The panel offers the update; the daemon
	// pulls/reinstalls/restarts and the UI polls the status marker.
	s.mux.HandleFunc("/api/update", s.handleUpdateStart)
	s.mux.HandleFunc("/api/update/status", s.handleUpdateStatus)
	s.mux.HandleFunc("/api/update/log", func(w http.ResponseWriter, r *http.Request) {
		// Tail of update.log: the record of "what just went wrong" that
		// the Updates section at the bottom of Settings shows whenever
		// a check or an update fails. Admin-only, like the updater.
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if !s.isAdmin(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		writeJSON(w, http.StatusOK, updateLogTail(s.updateLogPath(), 80))
	})

	s.mux.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
		// GET: storage-pool + daemon settings. POST: change them
		// (change pool, high water mark, beacon).
		switch r.Method {
		case http.MethodGet:
			if !s.isAdmin(r) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
				return
			}
			fsInfo, journalMode := s.store.FS()
			_, herr := os.Stat(s.helperPath)
			writeJSON(w, http.StatusOK, map[string]any{
				"shell_number":    s.cfg.ShellNumber,
				"pool":            s.cfg.Pool,
				"pool_set":        s.cfg.PoolSet(),
				"pool_fs":         fsInfo.FSType,
				"pool_mount":      fsInfo.Mountpoint,
				"pool_warning":    fsInfo.Warning(),
				"drives":          s.store.DriveStats(),
				"journal_mode":    journalMode,
				"high_water_mark": s.cfg.HighWaterMark,
				"beacon":          s.cfg.Beacon,
				"beacon_port":     s.cfg.BeaconPort,
				"helper_path":     s.helperPath,
				"helper_ok":       herr == nil,
			})
		case http.MethodPost:
			if !s.isAdmin(r) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
				return
			}
			var req struct {
				Pool          *string  `json:"pool"`
				ShellNumber   *int     `json:"shell_number"`
				HighWaterMark *float64 `json:"high_water_mark"`
				Beacon        *bool    `json:"beacon"`
				BeaconPort    *int     `json:"beacon_port"`
				Drives        *[]struct {
					Path    string `json:"path"`
					LimitGB int64  `json:"limit_gb"`
				} `json:"drives"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
				return
			}
			if req.Pool != nil && *req.Pool != "" {
				if fi, err := os.Stat(*req.Pool); err != nil || !fi.IsDir() {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": "pool is not a directory: " + *req.Pool})
					return
				}
				if err := s.store.SetPool(*req.Pool); err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "pool: " + err.Error()})
					return
				}
				s.cfg.Pool = *req.Pool
			}
			// Drives: replace the pool's drive list (Settings drive
			// management). Validated before anything is applied.
			if req.Drives != nil {
				drives := make([]store.Drive, 0, len(*req.Drives))
				seen := map[string]bool{}
				for _, d := range *req.Drives {
					p := strings.TrimSpace(d.Path)
					if p == "" {
						writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a drive has no path"})
						return
					}
					if seen[p] {
						writeJSON(w, http.StatusBadRequest, map[string]string{"error": "duplicate drive: " + p})
						return
					}
					seen[p] = true
					if d.LimitGB < 0 {
						writeJSON(w, http.StatusBadRequest, map[string]string{"error": "drive limit cannot be negative: " + p})
						return
					}
					if fi, err := os.Stat(p); err != nil || !fi.IsDir() {
						writeJSON(w, http.StatusBadRequest, map[string]string{"error": "drive is not a directory: " + p})
						return
					}
					drives = append(drives, store.Drive{Path: p, LimitGB: d.LimitGB})
				}
				if len(drives) == 0 {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": "the pool needs at least one drive"})
					return
				}
				if err := s.store.SetDrives(drives); err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "drives: " + err.Error()})
					return
				}
				cd := make([]config.PoolDrive, len(drives))
				for i, d := range drives {
					cd[i] = config.PoolDrive{Path: d.Path, LimitGB: d.LimitGB}
				}
				s.cfg.SetPoolDrives(cd)
			}
			if req.ShellNumber != nil && *req.ShellNumber >= 1 && *req.ShellNumber <= 9999 {
				s.cfg.ShellNumber = *req.ShellNumber
			}
			if req.HighWaterMark != nil && *req.HighWaterMark > 0.1 && *req.HighWaterMark <= 0.99 {
				s.cfg.HighWaterMark = *req.HighWaterMark
			}
			if req.Beacon != nil {
				s.cfg.Beacon = *req.Beacon
			}
			if req.BeaconPort != nil && *req.BeaconPort > 1 && *req.BeaconPort < 65536 {
				s.cfg.BeaconPort = *req.BeaconPort
			}
			if s.configPath != "" {
				if err := config.Save(s.configPath, s.cfg); err != nil {
					log.Printf("settings: saved, but %v", err)
				}
			}
			writeJSON(w, http.StatusOK, map[string]string{"ok": "saved"})
		default:
			http.Error(w, "method", http.StatusMethodNotAllowed)
		}
	})

	s.mux.HandleFunc("/api/machines/enroll", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Name     string `json:"name"`
			OS       string `json:"os"`
			Schedule string `json:"schedule"`
			Token    string `json:"token"`
			CSR      string `json:"csr"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" {
			http.Error(w, "name required", http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256([]byte(req.Name))
		id := "m-" + hex.EncodeToString(sum[:])[:12]

		// Re-enroll gate (D9 fork 3): the name is not proof of ownership.
		// If this name is already enrolled with a token, re-enrolling
		// requires that token — otherwise a LAN bot that merely knows the
		// name could claim it, rotate the token, and read the backups.
		// A machine that exists with an empty (legacy pre-token) token has
		// nothing to prove against and enrolls freely.
		cur, exists, err := s.store.MachineToken(id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if exists && cur != "" && subtle.ConstantTimeCompare([]byte(req.Token), []byte(cur)) != 1 {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "this nut name is already enrolled: re-enroll requires its " +
					"token (find it in client.toml on that machine, or ask an admin " +
					"to reset it)",
			})
			return
		}

		// D9: a CSR earns this nut a client-auth cert (mTLS identity).
		// The re-enroll gate above already guards issuance for existing
		// names. An empty CSR is fine: pre-D9 clients enroll
		// token-only and keep using the bearer-token grace path.
		certPEM, certFP := "", ""
		if strings.TrimSpace(req.CSR) != "" {
			csrDER, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(req.CSR))
			if derr != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "csr is not base64"})
				return
			}
			ca, cerr := s.signer()
			if cerr != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "shell ca: " + cerr.Error()})
				return
			}
			der, fp, cerr := ca.issueClientCSR(req.Name, csrDER)
			if cerr != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "csr: " + cerr.Error()})
				return
			}
			certPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
			certFP = fp
		}

		tok := make([]byte, 16)
		if _, err := rand.Read(tok); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if exists {
			// Keep the original row (created stamp, last_backup); refresh OS
			// if the client reports one, then rotate the token below.
			if req.OS != "" {
				if err := s.store.SetMachineOS(id, req.OS); err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
			}
		} else if err := s.store.AddMachine(id, req.Name, req.OS); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		tokHex := hex.EncodeToString(tok)
		if err := s.store.SetMachineToken(id, tokHex); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if certFP != "" {
			if err := s.store.SetMachineCertFP(id, certFP); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
		}
		if req.Schedule != "" {
			if err := s.store.SetSchedule(id, req.Schedule); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
		}
		// D8 ownership: a nut enrolled by a logged-in user belongs to
		// that user. Re-enrolling with the token never steals ownership —
		// only an unassigned nut is adopted.
		if u, uok := s.authUser(r); uok {
			if owner, oerr := s.store.MachineOwner(id); oerr == nil && owner == "" {
				if err := s.store.SetMachineOwner(id, u.userID); err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]string{"id": id, "name": req.Name, "token": tokHex, "cert": certPEM})
	})

	// ---- Backup / restore: object + file endpoints (nut or admin) ----

	s.mux.HandleFunc("PUT /api/objects/{sha}", func(w http.ResponseWriter, r *http.Request) {
		sha := strings.ToLower(r.PathValue("sha"))
		if len(sha) != 64 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "sha must be 64 hex chars"})
			return
		}
		_, _, ok := s.authNut(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, store.ObjectSize+1))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "read: " + err.Error()})
			return
		}
		if len(body) == 0 || len(body) > store.ObjectSize {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "object must be 1..4 MiB"})
			return
		}
		sum := store.ID(body)
		if sum != sha {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "content does not match the sha in the URL"})
			return
		}
		if s.store.Has(sha) {
			writeJSON(w, http.StatusOK, map[string]any{"id": sha, "size": len(body), "existed": true})
			return
		}
		id, err := s.store.Put(body)
		if err == store.ErrNoPool {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": store.ErrNoPool.Error()})
			return
		}
		if errors.Is(err, store.ErrPoolFull) {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
			return
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "size": len(body), "existed": false})
	})

	s.mux.HandleFunc("GET /api/objects/{sha}", func(w http.ResponseWriter, r *http.Request) {
		sha := strings.ToLower(r.PathValue("sha"))
		if len(sha) != 64 {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such object"})
			return
		}
		_, _, ok := s.authNut(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		data, err := s.store.Get(sha)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such object"})
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write(data)
	})

	s.mux.HandleFunc("POST /api/files", func(w http.ResponseWriter, r *http.Request) {
		machineID, admin, ok := s.authNut(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		var req struct {
			Path    string   `json:"path"`
			Mtime   int64    `json:"mtime"`
			Size    int64    `json:"size"`
			Objects []string `json:"objects"`
			Machine string   `json:"machine"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
			return
		}
		m := machineID
		if admin {
			m = req.Machine
		}
		if m == "" || req.Path == "" || len(req.Objects) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "machine, path and objects are required"})
			return
		}
		fid := store.FileID(m, req.Path)
		if err := s.store.AddFile(fid, m, req.Path, req.Mtime, req.Size, req.Objects); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"id": fid})
	})

	s.mux.HandleFunc("GET /api/files", func(w http.ResponseWriter, r *http.Request) {
		machineID, admin, ok := s.authNut(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		q := r.URL.Query()
		m := machineID
		if admin {
			m = q.Get("machine")
		}
		path := q.Get("path")
		if m == "" || path == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "machine and path are required"})
			return
		}
		f, err := s.store.FileRecord(m, path)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such file"})
			return
		}
		writeJSON(w, http.StatusOK, f)
	})

	// POST /api/machines/backup has two callers:
	//   - the nut itself, after a real backup, stamps last_backup
	//     (empty body; the machine comes from its own credentials);
	//   - the admin's "start backup" button ({"machine":id,"trigger":
	//     true}) nudges the nut over the beacon channel so it runs a
	//     backup NOW. The Shell does NOT stamp here - the stamp would
	//     claim a backup that has not happened yet; the nut stamps
	//     when its backup completes.
	s.mux.HandleFunc("POST /api/machines/backup", func(w http.ResponseWriter, r *http.Request) {
		machineID, admin, ok := s.authNut(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		var req struct {
			Machine string `json:"machine"`
			Trigger bool   `json:"trigger"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		m := machineID
		if admin {
			m = req.Machine
		}
		if m == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "machine required"})
			return
		}
		if admin && req.Trigger {
			name, _, err := s.store.Machine(m)
			if err != nil || name == "" {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such machine"})
				return
			}
			if s.nudge == nil {
				// Beacon channel unavailable: the nut still backs up
				// on its own schedule; say so instead of pretending.
				writeJSON(w, http.StatusOK, map[string]any{"ok": true, "nudged": false,
					"note": "beacon channel is off - the nut will back up on its own schedule"})
				return
			}
			nonceBytes := make([]byte, 8)
			if _, err := rand.Read(nonceBytes); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			nonce := hex.EncodeToString(nonceBytes)
			s.nudge(name, nonce)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "nudged": true,
				"machine": name, "nonce": nonce})
			return
		}
		ts := time.Now().Unix()
		if err := s.store.SetLastBackup(m, ts); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "last_backup": ts})
	})

	s.mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		objects, _ := s.store.ObjectCount()
		bytes, _ := s.store.ObjectBytes()
		machines, _ := s.store.MachineCount()
		files, _ := s.store.FileCount()
		writeJSON(w, http.StatusOK, statusPayload{
			Version:     s.cfg.Version(),
			Shell:       s.cfg.ShellName,
			ShellNumber: s.cfg.ShellNumber,
			Hostname:    s.cfg.Hostname,
			UptimeSecs:  int64(time.Since(s.start).Seconds()),
			Setup:       s.cfg.SetupComplete(),
			PoolSet:     s.cfg.PoolSet(),
			TLS:         s.cfg.TLS != nil && *s.cfg.TLS,
			StaleDays:   store.StaleDays,
			Store: storeStats{Objects: objects, Bytes: bytes,
				Machines: machines, Files: files},
		})
	})

	s.mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		bytes, _ := s.store.ObjectBytes()
		var usage diskUsage
		// statfs on the storage pool (data dir before the wizard runs)
		st, err := statfs(s.poolDir())
		alerts := []string{}
		warnings := []string{}
		fsInfo, journalMode := s.store.FS()
		if w := fsInfo.Warning(); w != "" {
			warnings = append(warnings, fmt.Sprintf("store on %s (%s): %s", fsInfo.FSType, fsInfo.Mountpoint, w))
		}
		ok := true
		integrity, ierr := s.store.Integrity()
		iok := ierr == nil && integrity == "ok"
		if !iok {
			ok = false
			alerts = append(alerts, "index integrity: "+integrity)
		}
		if !s.cfg.SetupComplete() {
			ok = false
			alerts = append(alerts, "setup not finished - open the web UI to name the Shell and pick a storage pool")
		}
		if err == nil {
			usage.free, usage.total = int64(st.Bavail*st.Bsize), int64(st.Blocks*st.Bsize)
		} else {
			ok = false
			alerts = append(alerts, "statfs: "+err.Error())
		}
		// Pool capacity: per drive, its limit (when set) capped by the
		// physical filesystem size; MAX drives contribute their whole
		// filesystem - that is peanut's budget. dfTotal/dfFree aggregate
		// the drives' REAL filesystem usage: the overview bar shows that
		// (total capacity + percentage used, meaningful with or without
		// limits) and the high-water alert measures the same thing.
		dstats := s.store.DriveStats()
		var poolUsed, poolCap int64
		var dfTotal, dfFree int64
		atLimit := 0
		for _, d := range dstats {
			poolUsed += d.UsedBytes
			cap := d.FSTotal
			if d.LimitGB > 0 && d.LimitGB<<30 < cap {
				cap = d.LimitGB << 30
			}
			poolCap += cap
			if d.FSTotal > 0 {
				dfTotal += d.FSTotal
				dfFree += d.FSFree
			}
			if cap <= 0 {
				continue // offline drive: can't judge it
			}
			if d.UsedBytes >= cap {
				atLimit++
				if d.LimitGB > 0 {
					warnings = append(warnings, fmt.Sprintf("%s: at its %d GB limit", d.Path, d.LimitGB))
				}
			} else if d.LimitGB > 0 && float64(d.UsedBytes) >= s.cfg.HighWaterMark*float64(cap) {
				// peanut nearing its budget on this drive: keep a warning
				// even though the high-water alert below is drive-based.
				warnings = append(warnings, fmt.Sprintf("%s: %.0f%% of its %d GB limit used", d.Path, float64(d.UsedBytes)/float64(cap)*100, d.LimitGB))
			} else if d.FSTotal > 0 && d.FSFree*20 < d.FSTotal {
				warnings = append(warnings, fmt.Sprintf("%s: only %s physically free", d.Path, humanBytes(d.FSFree)))
			}
		}
		if dfTotal > 0 {
			ratio := float64(dfTotal-dfFree) / float64(dfTotal)
			if ratio > s.cfg.HighWaterMark {
				ok = false
				alerts = append(alerts, fmt.Sprintf("capacity high water: %.0f%% of drive space used", ratio*100))
			}
		}
		if len(dstats) > 0 && atLimit == len(dstats) {
			ok = false
			alerts = append(alerts, "storage pool full: every drive is at its limit - raise a limit or add a drive in Settings")
		}
		if len(alerts) == 0 {
			alerts = []string{}
		}
		if len(warnings) == 0 {
			warnings = []string{}
		}
		writeJSON(w, http.StatusOK, healthPayload{
			OK: ok, Setup: s.cfg.SetupComplete(), StoreBytes: bytes,
			DiskFree: usage.free, DiskTotal: usage.total,
			PoolUsed: poolUsed, PoolCap: poolCap, Drives: dstats,
			HighWater: s.cfg.HighWaterMark, Alerts: alerts,
			Warnings: warnings, StoreFS: fsInfo.FSType,
			Mountpoint: fsInfo.Mountpoint, JournalMode: journalMode,
			IntegrityOK: iok,
		})
	})

	s.mux.HandleFunc("/api/machines", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		// D8: gated — no longer public. A logged-in account (any
		// role) or an enrolled nut's own credentials may list the
		// fleet; a random LAN bot gets 401.
		if _, ok := s.authUser(r); !ok {
			if _, _, ok := s.authNut(r); !ok {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
				return
			}
		}
		machines, err := s.store.Machines()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		// D8: owner display names (one users lookup, id -> username).
		userNames := map[string]string{}
		if users, err := s.store.ListUsers(); err == nil {
			for _, u := range users {
				userNames[u.ID] = u.Username
			}
		}
		now := time.Now()
		type m struct {
			ID         string   `json:"id"`
			Name       string   `json:"name"`
			OS         string   `json:"os"`
			Created    int64    `json:"created"`
			LastBackup int64    `json:"last_backup"`
			Schedule   string   `json:"schedule"`
			Stale      bool     `json:"stale"`
			Owner      string   `json:"owner"`
			OwnerName  string   `json:"owner_name"`
			Scope      scopeDoc `json:"scope"`
		}
		out := []m{}
		for _, x := range machines {
			out = append(out, m{ID: x.ID, Name: x.Name, OS: x.OS, Created: x.Created,
				LastBackup: x.LastBackup, Schedule: x.Schedule,
				Stale:     store.IsStale(x.LastBackup, now),
				Owner:     x.Owner,
				OwnerName: userNames[x.Owner],
				Scope:     parseScopeDoc(x.BackupScope)})
		}
		writeJSON(w, http.StatusOK, out)
	})

	// GET /api/me: who am I? (D8, any logged-in session). The web UI
	// uses this after a page reload to restore the role-gated UI.
	s.mux.HandleFunc("/api/me", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		ses, ok := s.authUser(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		u, err := s.store.GetUser(ses.userID)
		if err != nil {
			// The account was deleted mid-session.
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "account no longer exists"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"id": u.ID, "user": u.Username, "role": u.Role})
	})

	// ---- D8 moderation: users (admin only) ----

	s.mux.HandleFunc("/api/users", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			// GET: list accounts (+ how many nuts each one owns).
			if !s.isAdmin(r) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
				return
			}
			users, err := s.store.ListUsers()
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			counts := map[string]int{}
			if machines, err := s.store.Machines(); err == nil {
				for _, m := range machines {
					counts[m.Owner]++
				}
			}
			type uo struct {
				ID       string `json:"id"`
				Username string `json:"username"`
				Role     string `json:"role"`
				Created  int64  `json:"created"`
				Machines int    `json:"machines"`
			}
			out := []uo{}
			for _, u := range users {
				out = append(out, uo{ID: u.ID, Username: u.Username, Role: u.Role,
					Created: u.Created, Machines: counts[u.ID]})
			}
			writeJSON(w, http.StatusOK, out)
		case http.MethodPost:
			// POST: create an account.
			if !s.isAdmin(r) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
				return
			}
			var req struct {
				Username string `json:"username"`
				Password string `json:"password"`
				Role     string `json:"role"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
				return
			}
			if req.Username == "" || req.Password == "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "username and password are required"})
				return
			}
			if err := auth.CheckPasswordPolicy(req.Password); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			if req.Role == "" {
				req.Role = store.RoleUser
			}
			if req.Role != store.RoleAdmin && req.Role != store.RoleUser {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "role must be admin or user"})
				return
			}
			hash, err := auth.HashPassword(req.Password)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			id, err := s.store.CreateUser(req.Username, hash, req.Role)
			switch {
			case errors.Is(err, store.ErrUsernameTaken):
				writeJSON(w, http.StatusConflict, map[string]string{"error": "username already taken"})
			case err != nil:
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			default:
				writeJSON(w, http.StatusOK, map[string]string{"id": id, "username": req.Username, "role": req.Role})
			}
		default:
			http.Error(w, "method", http.StatusMethodNotAllowed)
		}
	})

	s.mux.HandleFunc("/api/users/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		switch r.Method {
		case http.MethodPatch:
			// PATCH: rename / reset password / change role.
			if !s.isAdmin(r) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
				return
			}
			u, err := s.store.GetUser(id)
			if err != nil {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such user"})
				return
			}
			var req struct {
				Username *string `json:"username"`
				Password *string `json:"password"`
				Role     *string `json:"role"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
				return
			}
			if req.Username != nil && *req.Username != "" && *req.Username != u.Username {
				if err := s.store.SetUsername(id, *req.Username); errors.Is(err, store.ErrUsernameTaken) {
					writeJSON(w, http.StatusConflict, map[string]string{"error": "username already taken"})
					return
				} else if err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
					return
				}
			}
			if req.Password != nil && *req.Password != "" {
				if err := auth.CheckPasswordPolicy(*req.Password); err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
					return
				}
				hash, err := auth.HashPassword(*req.Password)
				if err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
					return
				}
				if err := s.store.SetUserPasshash(id, hash); err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
					return
				}
				// A rotated password kills the account's existing
				// sessions: a leaked token must not outlive it.
				s.dropUserSessions(id)
			}
			if req.Role != nil && *req.Role != u.Role {
				if *req.Role != store.RoleAdmin && *req.Role != store.RoleUser {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": "role must be admin or user"})
					return
				}
				if u.Role == store.RoleAdmin && *req.Role != store.RoleAdmin {
					if n, _ := s.store.RoleCount(store.RoleAdmin); n <= 1 {
						writeJSON(w, http.StatusBadRequest, map[string]string{"error": "this is the last admin - promote another first"})
						return
					}
				}
				if err := s.store.SetUserRole(id, *req.Role); err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
					return
				}
				// The account's live sessions pick up the new role now.
				s.retagUserSessions(id, *req.Role)
			}
			u2, _ := s.store.GetUser(id)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": u2.ID, "username": u2.Username, "role": u2.Role})
		case http.MethodDelete:
			// DELETE: cascade (D8) — the user's nuts go, their
			// file-index rows go, then GC frees every object no
			// remaining file references.
			if !s.isAdmin(r) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
				return
			}
			u, err := s.store.GetUser(id)
			if err != nil {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such user"})
				return
			}
			if u.Role == store.RoleAdmin {
				if n, _ := s.store.RoleCount(store.RoleAdmin); n <= 1 {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": "this is the last admin - promote another account to admin first"})
					return
				}
			}
			res, err := s.store.DeleteUser(id)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			s.dropUserSessions(id)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "freed_objects": res.Objects, "freed_bytes": res.Bytes})
		default:
			http.Error(w, "method", http.StatusMethodNotAllowed)
		}
	})

	// ---- D8 moderation: nuts (admin only) ----
	//
	// The literal /api/machines/{enroll,backup,schedule} routes are
	// more specific and win for their own methods; a PATCH/DELETE on
	// one of those names just 404s (no machine has that id).
	s.mux.HandleFunc("/api/machines/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		switch r.Method {
		case http.MethodPatch:
			// PATCH: rename / re-assign owner.
			if !s.isAdmin(r) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
				return
			}
			if _, _, err := s.store.Machine(id); err != nil {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such machine"})
				return
			}
			var req struct {
				Name  *string `json:"name"`
				Owner *string `json:"owner"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
				return
			}
			if req.Name != nil && *req.Name != "" {
				if err := s.store.SetMachineName(id, *req.Name); err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
					return
				}
			}
			if req.Owner != nil {
				if *req.Owner != "" {
					if _, err := s.store.GetUser(*req.Owner); err != nil {
						writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no such user: " + *req.Owner})
						return
					}
				}
				if err := s.store.SetMachineOwner(id, *req.Owner); err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
					return
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
		case http.MethodDelete:
			// DELETE: cascade — the nut's file-index rows go, then GC
			// frees every object no remaining file references. A chunk
			// another nut still references survives.
			if !s.isAdmin(r) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
				return
			}
			if _, _, err := s.store.Machine(id); err != nil {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "no such machine"})
				return
			}
			res, err := s.store.DeleteMachine(id)
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "freed_objects": res.Objects, "freed_bytes": res.Bytes})
		default:
			http.Error(w, "method", http.StatusMethodNotAllowed)
		}
	})

	// POST /api/machines/schedule: a nut tells the Shell its backup
	// schedule (the fallback record, DESIGN D7). The nut's own OS
	// scheduler stays primary; this is the Shell's secondary view.
	s.mux.HandleFunc("POST /api/machines/schedule", func(w http.ResponseWriter, r *http.Request) {
		machineID, _, ok := s.authNut(r)
		if !ok || machineID == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		var req struct {
			Schedule string `json:"schedule"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
			return
		}
		if err := s.store.SetSchedule(machineID, req.Schedule); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"id": machineID, "schedule": req.Schedule})
	})

	s.mux.HandleFunc("/api/login", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		// D8: accounts live in the users table (any role). No users =
		// nobody has finished the wizard yet.
		if n, _ := s.store.UserCount(); n == 0 {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error": "no accounts yet - finish setup in the web UI",
			})
			return
		}
		// D9 cert gate: a login without a client cert is refused — the
		// browser must pair first (POST /api/pairing). Enforced only
		// when this Shell serves TLS: non-TLS dev/test servers have no
		// certs at all.
		if s.tlsEnabled() && (r.TLS == nil || len(r.TLS.PeerCertificates) == 0) {
			// Close the connection: the browser may be riding a TLS connection
			// opened BEFORE its client cert was imported; the next attempt then
			// re-handshakes and presents the new cert instead of the stale one.
			w.Header().Set("Connection", "close")
			writeJSON(w, http.StatusPreconditionRequired, map[string]string{
				"error": "this browser is not paired - pair it first",
				"hint":  "enter the Shell's pairing code to download this browser's client certificate, import it, then sign in again",
			})
			return
		}
		ip := clientIP(r)
		if until, locked := s.loginLocked(ip); locked {
			secs := int(time.Until(until).Seconds()) + 1
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeJSON(w, http.StatusTooManyRequests, map[string]string{
				"error": fmt.Sprintf("too many failed logins - try again in %d minutes", (secs+59)/60),
			})
			return
		}
		var req struct {
			User     string `json:"user"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
			return
		}
		// D8: check the users table. An unknown username still costs
		// one PBKDF2 pass (against a throwaway hash) so a wrong
		// username and a wrong password take the same time.
		u, uerr := s.store.GetUserByUsername(req.User)
		hash := u.PassHash
		if uerr != nil {
			hash = loginTimingHash
		}
		passOK := auth.VerifyPassword(hash, req.Password)
		if uerr != nil || !passOK {
			s.loginFailed(ip)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "wrong login or password"})
			return
		}
		s.loginOK(ip)
		tok := make([]byte, 16)
		if _, err := rand.Read(tok); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		token := hex.EncodeToString(tok)
		now := time.Now()
		s.mu.Lock()
		s.sessions[token] = userSession{userID: u.ID, role: u.Role, exp: now.Add(24 * time.Hour)}
		for t, ses := range s.sessions {
			if now.After(ses.exp) {
				delete(s.sessions, t)
			}
		}
		s.saveSessionsLocked()
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]string{"token": token, "user": u.Username, "role": u.Role})
	})

	// D9 pairing: a browser exchanges the pairing code for a client
	// cert (p12). /code re-shows it and /regen rotates it (admin
	// sessions only); POST /api/pairing itself is gated by the code.
	s.mux.HandleFunc("/api/pairing", s.handlePairing)
	s.mux.HandleFunc("/api/pairing/code", s.handlePairingCode)
	s.mux.HandleFunc("/api/pairing/regen", s.handlePairingRegen)

	s.mux.HandleFunc("/api/ca", func(w http.ResponseWriter, r *http.Request) {
		// The self-signed CA is public: clients pin it at enroll
		// (D4/D7 - no public CA, no internet needed).
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		data, err := os.ReadFile(caCert)
		if err != nil {
			http.Error(w, "CA not generated yet", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/x-pem-file")
		w.Write(data)
	})

	s.mux.HandleFunc("/api/mascot", func(w http.ResponseWriter, r *http.Request) {
		// Mascot thumbnail for the web admin UI and client GUIs.
		// Public: it is branding, and the login screen needs it
		// before anyone has a session token.
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Write(mascotPNG)
	})

	// The /nut/ portal: any machine on the LAN can download this
	// Shell's client from it (public, no login).
	s.registerNutRoutes()

	s.mux.HandleFunc("/api/pool/browse", func(w http.ResponseWriter, r *http.Request) {
		// Folder browser for choosing where the storage pool lives
		// (or adding folders to it) from the web dashboard: list
		// directories with free/total so the admin can see what is
		// actually on each disk before picking.
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		path := r.URL.Query().Get("path")
		if path == "" {
			path = "/"
		}
		path = filepath.Clean(path)
		st, err := os.Stat(path)
		if err != nil || !st.IsDir() {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not a directory: " + path})
			return
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		type dirEntry struct {
			Name    string `json:"name"`
			Path    string `json:"path"`
			Free    int64  `json:"free"`
			Total   int64  `json:"total"`
			ModTime int64  `json:"mod_time"`
		}
		dirs := []dirEntry{}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			full := filepath.Join(path, e.Name())
			info, ierr := e.Info()
			if ierr != nil {
				continue // broken symlink
			}
			var free, total int64
			if fs, ferr := statfs(full); ferr == nil {
				free = int64(fs.Bavail * fs.Bsize)
				total = int64(fs.Blocks * fs.Bsize)
			}
			dirs = append(dirs, dirEntry{Name: e.Name(), Path: full, Free: free, Total: total, ModTime: info.ModTime().Unix()})
			if len(dirs) >= 500 {
				break
			}
		}
		sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
		parent := ""
		if path != "/" {
			parent = filepath.Dir(path)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"path": path, "parent": parent, "dirs": dirs,
		})
	})

	s.mux.HandleFunc("/api/pool/exists", func(w http.ResponseWriter, r *http.Request) {
		// Does a candidate pool path exist, and is it a directory? The
		// wizard offers to create a missing folder, so it must be able
		// to ask first. Public like /api/pool/browse: the wizard runs
		// pre-login, before any admin exists.
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		path := r.URL.Query().Get("path")
		if path == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path required"})
			return
		}
		path = filepath.Clean(path)
		st, err := os.Stat(path)
		writeJSON(w, http.StatusOK, map[string]any{
			"path":   path,
			"exists": err == nil,
			"is_dir": err == nil && st.IsDir(),
		})
	})

	s.mux.HandleFunc("/api/pool/mkdir", func(w http.ResponseWriter, r *http.Request) {
		// Create a pool folder the wizard confirmed ("... does not
		// exist. Create it now?"). The daemon runs as root, so it can
		// create folders anywhere the admin points at. Public like
		// /api/pool/browse: the wizard runs pre-login.
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Path string `json:"path"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Path == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "path required"})
			return
		}
		path := filepath.Clean(req.Path)
		if st, err := os.Stat(path); err == nil && !st.IsDir() {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "not a directory: " + path})
			return
		}
		if err := os.MkdirAll(path, 0o755); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": path})
	})

	s.mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// EnsureCerts generates a self-signed CA + server certificate in the certs
// dir if missing (LAN deployment: no public CA required).
func EnsureCerts(cfg *config.Config) (certFile, keyFile string, err error) {
	dir := cfg.CertsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	certFile = filepath.Join(dir, "server.crt")
	keyFile = filepath.Join(dir, "server.key")
	caCert = filepath.Join(dir, "ca.crt")
	caKey = filepath.Join(dir, "ca.key")
	if fileExists(certFile) && fileExists(keyFile) && fileExists(caCert) {
		return certFile, keyFile, nil
	}

	// CA
	caKeyPub, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: "Peanut Home Server CA", Organization: []string{"Peanut"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKeyPub.PublicKey, caKeyPub)
	if err != nil {
		return "", "", err
	}

	// Server cert signed by the CA
	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", "", err
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano() + 1),
		Subject:      pkix.Name{CommonName: cfg.Hostname, Organization: []string{"Peanut"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{cfg.Hostname, "localhost"},
		// 127.0.0.1 + every LAN IPv4: clients reach the Shell by
		// whatever address they know (IP or name). If the machine's
		// IP changes, the certs dir is the documented refresh point.
		IPAddresses: append([]net.IP{net.ParseIP("127.0.0.1")}, lanIPs()...),
	}
	caPub, err := x509.ParseCertificate(caDER)
	if err != nil {
		return "", "", err
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caPub, &srvKey.PublicKey, caKeyPub)
	if err != nil {
		return "", "", err
	}
	if err := writePEM(caCert, "CERTIFICATE", caDER, 0o644); err != nil {
		return "", "", err
	}
	if err := writePEM(caKey, "EC PRIVATE KEY", mustECKeyDER(caKeyPub), 0o600); err != nil {
		return "", "", err
	}
	if err := writePEM(certFile, "CERTIFICATE", srvDER, 0o644); err != nil {
		return "", "", err
	}
	if err := writePEM(keyFile, "EC PRIVATE KEY", mustECKeyDER(srvKey), 0o600); err != nil {
		return "", "", err
	}
	log.Printf("generated self-signed certs in %s", dir)
	return certFile, keyFile, nil
}

func (s *Server) Serve() error {
	addr := s.cfg.Listen
	if s.cfg.TLS != nil && *s.cfg.TLS {
		certFile, keyFile, tlsCfg, err := s.tlsConfig()
		if err != nil {
			return err
		}
		srv := &http.Server{
			Addr:              addr,
			Handler:           s.mux,
			ReadHeaderTimeout: 10 * time.Second,
			TLSConfig:         tlsCfg,
		}
		log.Printf("peanutd listening on https://%s", displayAddr(addr))
		return srv.ListenAndServeTLS(certFile, keyFile)
	}
	// HTTP mode (the v0.5.0 default): the plain-HTTP address IS the
	// dashboard - serve the same mux on redirect_addr too (the friendly
	// :80 entry point). Best effort: a bind failure there is logged,
	// never fatal.
	if s.cfg.RedirectAddr != "" {
		go func() {
			ln, err := net.Listen("tcp", s.cfg.RedirectAddr)
			if err != nil {
				log.Printf("http: %s unavailable (%v) - dashboard stays on http://%s", s.cfg.RedirectAddr, err, displayAddr(addr))
				return
			}
			log.Printf("http: serving %s as well (same dashboard)", s.cfg.RedirectAddr)
			_ = (&http.Server{Handler: s.mux, ReadHeaderTimeout: 10 * time.Second}).Serve(ln)
		}()
	}
	srv := &http.Server{Addr: addr, Handler: s.mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("peanutd listening on http://%s", displayAddr(addr))
	return srv.ListenAndServe()
}

func displayAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	// A catch-all bind (":9465", "0.0.0.0:9465", "[::]:9465") answers on every
	// interface, so printing "localhost" reads as wrong to anyone setting the
	// box up from another machine. Show the address a person on the network
	// would actually type instead.
	if host == "" || host == "0.0.0.0" || host == "::" || host == "*" {
		return net.JoinHostPort(primaryIPv4(), port)
	}
	return addr
}

// primaryIPv4 returns the IPv4 a peer on the LAN would use to reach this
// machine: the source address of the default route (the same answer as
// "ip -4 route get 1.1.1.1", which install.sh's banner uses), else the first
// non-loopback LAN IPv4, else "localhost" as a last resort.
func primaryIPv4() string {
	if c, err := net.Dial("udp", "1.1.1.1:80"); err == nil {
		ua, ok := c.LocalAddr().(*net.UDPAddr)
		c.Close()
		if ok {
			if ip := ua.IP.To4(); ip != nil && !ip.IsLoopback() {
				return ip.String()
			}
		}
	}
	if ips := lanIPs(); len(ips) > 0 {
		return ips[0].String()
	}
	return "localhost"
}

// lanIPs returns the machine's non-loopback IPv4 addresses.
func lanIPs() []net.IP {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []net.IP
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			cn, isNet := a.(*net.IPNet)
			if !isNet {
				continue
			}
			v4 := cn.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
				continue
			}
			out = append(out, v4)
		}
	}
	return out
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func writePEM(path, blockType string, der []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	defer f.Close()
	return pem.Encode(f, &pem.Block{Type: blockType, Bytes: der})
}

func mustECKeyDER(k *ecdsa.PrivateKey) []byte {
	der, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		panic(err)
	}
	return der
}

// diskUsage is a resolved statfs result.
type diskUsage struct {
	free  int64
	total int64
}

type fsStat struct {
	Bsize  uint64
	Blocks uint64
	Bavail uint64
}

func statfs(path string) (fsStat, error) {
	var st fsStat
	err := statfsCall(path, &st)
	return st, err
}

var _ = strconv.Itoa
