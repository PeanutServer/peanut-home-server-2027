package api

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/peanut-hs/peanut/internal/config"
	"github.com/peanut-hs/peanut/internal/store"
)

type Server struct {
	store  *store.Store
	cfg    *config.Config
	start  time.Time
	mux    *http.ServeMux
}

func New(st *store.Store, cfg *config.Config) *Server {
	s := &Server{store: st, cfg: cfg, start: time.Now(), mux: http.NewServeMux()}
	s.routes()
	return s
}

type statusPayload struct {
	Version    string            `json:"version"`
	Hostname   string            `json:"hostname"`
	UptimeSecs int64             `json:"uptime_secs"`
	Store      storeStats        `json:"store"`
}

type storeStats struct {
	Objects   int   `json:"objects"`
	Bytes     int64 `json:"bytes"`
	Machines  int   `json:"machines"`
	Files     int   `json:"files"`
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
		writeJSON(w, map[string]string{"id": id, "name": req.Name, "token": hex.EncodeToString(tok)})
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
		writeJSON(w, statusPayload{
			Version:    s.cfg.Version(),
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
		writeJSON(w, healthPayload{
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
		writeJSON(w, out)
	})
	s.mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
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
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "Peanut Home Server CA", Organization: []string{"Peanut"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		IsCA:         true,
		KeyUsage:     x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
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
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	caPub, err := x509.ParseCertificate(caDER)
	if err != nil {
		return "", "", err
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caPub, &srvKey.PublicKey, caKeyPub)
	if err != nil {
		return "", "", err
	}
	if err := writePEM(caCert, "CERTIFICATE", caDER); err != nil {
		return "", "", err
	}
	if err := writePEM(caKey, "EC PRIVATE KEY", mustECKeyDER(caKeyPub)); err != nil {
		return "", "", err
	}
	if err := writePEM(certFile, "CERTIFICATE", srvDER); err != nil {
		return "", "", err
	}
	if err := writePEM(keyFile, "EC PRIVATE KEY", mustECKeyDER(srvKey)); err != nil {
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

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func writePEM(path, blockType string, der []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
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
