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
	start      time.Time
	mux        *http.ServeMux
	// mu guards sessions: admin login tokens (in-memory, dropped on
	// restart — the dashboard re-logs in, which is fine on a LAN).
	mu       sync.Mutex
	sessions map[string]time.Time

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

func New(st *store.Store, cfg *config.Config, configPath, helperPath string) *Server {
	s := &Server{store: st, cfg: cfg, configPath: configPath, helperPath: helperPath,
		start: time.Now(), mux: http.NewServeMux(), sessions: map[string]time.Time{},
		loginFails: map[string]int{}, loginLock: map[string]time.Time{}}
	s.routes()
	// D9 upgrade path: mint the browser pairing code at startup so an
	// already-configured Shell (whose setup predates pairing) has one
	// to show instead of a chicken-and-egg 428. Fresh setups reuse it.
	s.ensurePairingCode()
	return s
}

type statusPayload struct {
	Version    string     `json:"version"`
	Shell      string     `json:"shell"`
	Hostname   string     `json:"hostname"`
	UptimeSecs int64      `json:"uptime_secs"`
	Setup      bool       `json:"setup"`
	PoolSet    bool       `json:"pool_set"`
	StaleDays  int        `json:"stale_days"`
	Store      storeStats `json:"store"`
}

type storeStats struct {
	Objects  int   `json:"objects"`
	Bytes    int64 `json:"bytes"`
	Machines int   `json:"machines"`
	Files    int   `json:"files"`
}

type healthPayload struct {
	OK          bool     `json:"ok"`
	Setup       bool     `json:"setup"`
	StoreBytes  int64    `json:"store_bytes"`
	DiskFree    int64    `json:"disk_free"`
	DiskTotal   int64    `json:"disk_total"`
	HighWater   float64  `json:"high_water_mark"`
	Alerts      []string `json:"alerts"`
	Warnings    []string `json:"warnings"`
	StoreFS     string   `json:"store_fs"`
	Mountpoint  string   `json:"store_mountpoint"`
	JournalMode string   `json:"journal_mode"`
	IntegrityOK bool     `json:"integrity_ok"`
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

// isAdmin reports whether the request carries a valid session token.
func (s *Server) isAdmin(r *http.Request) bool {
	tok := r.Header.Get("Authorization")
	tok = strings.TrimPrefix(tok, "Bearer ")
	if tok == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	exp, ok := s.sessions[tok]
	if !ok || time.Now().After(exp) {
		return false
	}
	return true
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
				"complete":   s.cfg.SetupComplete(),
				"admin_set":  s.cfg.AdminHash != "",
				"pool_set":   s.cfg.PoolSet(),
				"shell_name": s.cfg.ShellName,
				"admin_user": s.cfg.AdminUser,
				"pool":       s.cfg.Pool,
			})
		case http.MethodPost:
			var req struct {
				ShellName string `json:"shell_name"`
				AdminUser string `json:"admin_user"`
				Password  string `json:"password"`
				Pool      string `json:"pool"`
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
			if len(req.Password) < 8 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "password must be at least 8 characters"})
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
			if err := s.store.SetPool(req.Pool); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "pool: " + err.Error()})
				return
			}
			s.cfg.ShellName = req.ShellName
			s.cfg.AdminUser = req.AdminUser
			s.cfg.AdminHash = hash
			s.cfg.Pool = req.Pool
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
				"pool":            s.cfg.Pool,
				"pool_set":        s.cfg.PoolSet(),
				"pool_fs":         fsInfo.FSType,
				"pool_mount":      fsInfo.Mountpoint,
				"pool_warning":    fsInfo.Warning(),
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
				HighWaterMark *float64 `json:"high_water_mark"`
				Beacon        *bool    `json:"beacon"`
				BeaconPort    *int     `json:"beacon_port"`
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

	s.mux.HandleFunc("POST /api/machines/backup", func(w http.ResponseWriter, r *http.Request) {
		machineID, admin, ok := s.authNut(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		var req struct {
			Machine string `json:"machine"`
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
			Version:    s.cfg.Version(),
			Shell:      s.cfg.ShellName,
			Hostname:   s.cfg.Hostname,
			UptimeSecs: int64(time.Since(s.start).Seconds()),
			Setup:      s.cfg.SetupComplete(),
			PoolSet:    s.cfg.PoolSet(),
			StaleDays:  store.StaleDays,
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
			free := int64(st.Bavail * st.Bsize)
			total := int64(st.Blocks * st.Bsize)
			usage.free, usage.total = free, total
			if total > 0 {
				ratio := float64(total-free) / float64(total)
				if ratio > s.cfg.HighWaterMark {
					ok = false
					alerts = append(alerts, fmt.Sprintf("capacity high water: %.0f%% used", ratio*100))
				}
			}
		} else {
			ok = false
			alerts = append(alerts, "statfs: "+err.Error())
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
		machines, err := s.store.Machines()
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		now := time.Now()
		type m struct {
			ID         string `json:"id"`
			Name       string `json:"name"`
			OS         string `json:"os"`
			Created    int64  `json:"created"`
			LastBackup int64  `json:"last_backup"`
			Schedule   string `json:"schedule"`
			Stale      bool   `json:"stale"`
		}
		out := []m{}
		for _, x := range machines {
			out = append(out, m{ID: x.ID, Name: x.Name, OS: x.OS, Created: x.Created,
				LastBackup: x.LastBackup, Schedule: x.Schedule,
				Stale: store.IsStale(x.LastBackup, now)})
		}
		writeJSON(w, http.StatusOK, out)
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
		if s.cfg.AdminUser == "" || s.cfg.AdminHash == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error": "admin not configured yet - finish setup in the web UI",
			})
			return
		}
		// D9 cert gate: a login without a client cert is refused — the
		// browser must pair first (POST /api/pairing). Enforced only
		// when this Shell serves TLS: non-TLS dev/test servers have no
		// certs at all.
		if s.tlsEnabled() && (r.TLS == nil || len(r.TLS.PeerCertificates) == 0) {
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
		userOK := subtle.ConstantTimeCompare([]byte(req.User), []byte(s.cfg.AdminUser)) == 1
		passOK := auth.VerifyPassword(s.cfg.AdminHash, req.Password)
		if !userOK || !passOK {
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
		s.sessions[token] = now.Add(24 * time.Hour)
		for t, exp := range s.sessions {
			if now.After(exp) {
				delete(s.sessions, t)
			}
		}
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]string{"token": token, "user": s.cfg.AdminUser})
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
	srv := &http.Server{Addr: addr, Handler: s.mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("peanutd listening on http://%s", displayAddr(addr))
	return srv.ListenAndServe()
}

func displayAddr(addr string) string {
	if addr == ":9465" {
		return "localhost:9465"
	}
	return addr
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
