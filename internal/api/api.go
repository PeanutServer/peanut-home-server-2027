package api

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	_ "embed"

	"github.com/peanut-hs/peanut/internal/auth"
	"github.com/peanut-hs/peanut/internal/config"
	"github.com/peanut-hs/peanut/internal/store"
)

type Server struct {
	store *store.Store
	cfg   *config.Config
	start time.Time
	mux   *http.ServeMux
	// mu guards sessions: admin login tokens (in-memory, dropped on
	// restart — the dashboard re-logs in, which is fine on a LAN).
	mu       sync.Mutex
	sessions map[string]time.Time
}

// mascotPNG is the Peanut mascot thumbnail (256x256). Embedded so the
// web admin UI and client GUIs can pull branding from the Shell itself
// with no extra files on disk.
//
//go:embed mascot.png
var mascotPNG []byte

func New(st *store.Store, cfg *config.Config) *Server {
	s := &Server{store: st, cfg: cfg, start: time.Now(), mux: http.NewServeMux(),
		sessions: map[string]time.Time{}}
	s.routes()
	return s
}

type statusPayload struct {
	Version    string     `json:"version"`
	Shell      string     `json:"shell"`
	Hostname   string     `json:"hostname"`
	UptimeSecs int64      `json:"uptime_secs"`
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

func (s *Server) routes() {
	s.mux.HandleFunc("/api/machines/enroll", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Name string `json:"name"`
			OS   string `json:"os"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" {
			http.Error(w, "name required", http.StatusBadRequest)
			return
		}
		sum := sha256.Sum256([]byte(req.Name))
		id := "m-" + hex.EncodeToString(sum[:])[:12]
		tok := make([]byte, 16)
		if _, err := rand.Read(tok); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		if err := s.store.AddMachine(id, req.Name, req.OS); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"id": id, "name": req.Name, "token": hex.EncodeToString(tok)})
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
		// statfs on the data dir
		st, err := statfs(s.cfg.DataDir)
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
			OK: ok, StoreBytes: bytes,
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
		type m struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			OS      string `json:"os"`
			Created int64  `json:"created"`
		}
		out := []m{}
		for _, x := range machines {
			out = append(out, m{ID: x.ID, Name: x.Name, OS: x.OS, Created: x.Created})
		}
		writeJSON(w, http.StatusOK, out)
	})
	s.mux.HandleFunc("/api/login", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if s.cfg.AdminUser == "" || s.cfg.AdminHash == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error": "admin not configured (answer the admin login/password questions at install)",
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
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "wrong login or password"})
			return
		}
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
	s.mux.HandleFunc("/api/ca", func(w http.ResponseWriter, r *http.Request) {
		// The self-signed CA is public: clients pin it at enroll
		// (D4/D7 — no public CA, no internet needed).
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
		certFile, keyFile, err := EnsureCerts(s.cfg)
		if err != nil {
			return err
		}
		srv := &http.Server{
			Addr:              addr,
			Handler:           s.mux,
			ReadHeaderTimeout: 10 * time.Second,
			TLSConfig: &tls.Config{
				MinVersion: tls.VersionTLS12,
			},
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
