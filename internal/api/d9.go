package api

import (
	"crypto/rand"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/peanut-hs/peanut/internal/config"
	"github.com/peanut-hs/peanut/internal/p12"
)

// D9: browser pairing + login hardening.
//
// A browser that has never seen this Shell pairs with it exactly once.
// An admin shows the Shell's pairing code (the setup wizard prints it
// once; Settings can re-show or rotate it); the browser posts that code
// here and gets back a password-protected PKCS#12 blob holding a fresh
// P-256 client cert signed by the Shell CA. Importing it lets the
// browser log in with a client cert (the login cert gate) and keeps it
// off the password brute-force path entirely.
//
// Nuts do NOT pair through this flow: their client certs are issued at
// enroll (CSR on POST /api/machines/enroll, certs.go).

const (
	// pairingAlphabet has no I/L/O/0/1: the code gets read aloud and
	// retyped by hand.
	pairingAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	// pairingCodeLen is the code length: 31^8 combinations dwarf the
	// 10-failure lockout budget, so guessing is a dead end.
	pairingCodeLen = 8
	// p12PasswordAlphabet protects the downloaded p12 blob; it is shown
	// next to the download and never stored.
	p12PasswordAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZabcdefghjkmnpqrstuvwxyz23456789"
	p12PasswordLen      = 16
)

// randomCode returns n chars drawn from alphabet (crypto/rand).
func randomCode(alphabet string, n int) string {
	b := make([]byte, n)
	for {
		if _, err := rand.Read(b); err == nil {
			break
		}
	}
	out := make([]byte, n)
	for i := range b {
		out[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(out)
}

// ensurePairingCode mints the pairing code if this config predates D9
// (or the wizard somehow skipped it) and persists it.
func (s *Server) ensurePairingCode() string {
	if s.cfg.PairingCode == "" {
		s.cfg.PairingCode = randomCode(pairingAlphabet, pairingCodeLen)
		s.saveCfg()
		log.Printf("peanut: browser pairing code: %s (re-show or rotate it in Settings after logging in)", s.cfg.PairingCode)
	}
	return s.cfg.PairingCode
}

// saveCfg persists the config (no-op when the Server has no path —
// tests construct Servers without one).
func (s *Server) saveCfg() {
	if s.configPath == "" {
		return
	}
	if err := config.Save(s.configPath, s.cfg); err != nil {
		log.Printf("peanut: save config: %v", err)
	}
}

// handlePairing is POST /api/pairing: the browser-side half of D9. The
// code check is the gate — a wrong code mints nothing. The response is
// the p12 blob (base64), its import password, and a filename.
func (s *Server) handlePairing(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json"})
		return
	}
	want := strings.ToUpper(s.ensurePairingCode())
	got := strings.ToUpper(strings.TrimSpace(req.Code))
	if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error": "wrong pairing code - ask an admin to re-show it (Settings)",
		})
		return
	}
	ca, err := s.signer()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "shell ca: " + err.Error()})
		return
	}
	key, cert, err := ca.issueClientCert("peanut-admin")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	pw := randomCode(p12PasswordAlphabet, p12PasswordLen)
	blob, err := p12.Encode(key, cert, pw, p12.Options{
		Chain:        []*x509.Certificate{ca.cert},
		FriendlyName: "peanut-admin",
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "pkcs12: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"p12":      base64.StdEncoding.EncodeToString(blob),
		"password": pw,
		"filename": "peanut-admin.p12",
	})
}

// handlePairingCode is GET /api/pairing/code: re-show the code to a
// signed-in admin (Settings).
func (s *Server) handlePairingCode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if !s.isAdmin(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"code": s.ensurePairingCode()})
}

// handlePairingRegen is POST /api/pairing/regen: rotate the code
// (Settings). Browsers already paired keep their certs — the code only
// gates NEW pairings.
func (s *Server) handlePairingRegen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method", http.StatusMethodNotAllowed)
		return
	}
	if !s.isAdmin(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
		return
	}
	s.cfg.PairingCode = randomCode(pairingAlphabet, pairingCodeLen)
	s.saveCfg()
	writeJSON(w, http.StatusOK, map[string]string{"code": s.cfg.PairingCode})
}

// D9 login rate limiting: password failures are counted per ip; after
// loginMaxFails the ip is locked out for loginLockout. Only PASSWORD
// failures count — the 428 "pair this browser" reply is not a failed
// password, and cert-paired browsers never hit the password path at
// all. The vars exist so tests can shorten the window.
var (
	loginMaxFails = 10
	loginLockout  = 15 * time.Minute
)

// tlsEnabled reports whether this Shell serves TLS. The D9 login cert
// gate is enforced only then: non-TLS dev/test servers have no client
// certs at all (newTestServer sets TLS=false, so existing tests keep
// their password-only logins).
func (s *Server) tlsEnabled() bool { return s.cfg.TLS != nil && *s.cfg.TLS }

// clientIP is the bare host of r.RemoteAddr — the rate-limit key.
func clientIP(r *http.Request) string {
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

// loginLocked reports whether ip is inside a lockout window, and when
// the window ends. An expired window is cleaned up here.
func (s *Server) loginLocked(ip string) (time.Time, bool) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	until, ok := s.loginLock[ip]
	if !ok {
		return time.Time{}, false
	}
	if !time.Now().Before(until) {
		delete(s.loginLock, ip)
		delete(s.loginFails, ip)
		return time.Time{}, false
	}
	return until, true
}

// loginFailed records one password failure; the ip locks out after
// loginMaxFails of them.
func (s *Server) loginFailed(ip string) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	s.loginFails[ip]++
	if s.loginFails[ip] >= loginMaxFails {
		s.loginLock[ip] = time.Now().Add(loginLockout)
	}
}

// loginOK clears ip's failure record (a success resets the counter).
func (s *Server) loginOK(ip string) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	delete(s.loginFails, ip)
	delete(s.loginLock, ip)
}
