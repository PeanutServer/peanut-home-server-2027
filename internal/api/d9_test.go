package api

// D9 layer-1 tests: enroll-issued client certs (d9-issue-cert), the
// cert-first authNut lookup (d9-authnut), the login cert gate +
// per-IP rate limit (d9-login), and the browser pairing flow
// (d9-pairing). The mTLS handshake itself (d9-mtls) lives in Serve and
// is verified live in d9-deploy; here the client-cert side is faked by
// setting req.TLS on the request, exactly as crypto/tls would populate
// it after a successful handshake.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/peanut-hs/peanut/internal/config"
	"github.com/peanut-hs/peanut/internal/store"
)

// d9TestServer is newTestServer with a temp DataDir: D9 flows make the
// Shell issue certs (EnsureCerts writes <DataDir>/certs), and that must
// not touch the real /var/lib/peanut on a dev box.
func d9TestServer(t *testing.T) (*Server, *config.Config, *store.Store) {
	t.Helper()
	cfg := config.Default()
	cfg.TLS = boolPtr(false)
	cfg.DataDir = t.TempDir()
	st, err := store.OpenWith(t.TempDir(), t.TempDir(), "")
	if err != nil {
		t.Fatalf("OpenWith: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	s := New(st, cfg, t.TempDir()+"/peanut.toml", t.TempDir()+"/poolctl")
	return s, cfg, st
}

// d9Setup completes the wizard so the login/enroll paths are live.
func d9Setup(t *testing.T, s *Server, pool string) string {
	t.Helper()
	code, body := postJSON(t, s, "/api/setup",
		`{"shell_name":"S","admin_user":"a","password":"Longenough1x","pool":"`+pool+`"}`, "")
	if code != http.StatusOK {
		t.Fatalf("setup: %d %s", code, body)
	}
	return loginToken(t, s, "a", "Longenough1x")
}

// testCSR generates a P-256 key + CSR with CN=cn and returns the base64
// DER (the wire form of the enroll "csr" field).
func testCSR(t *testing.T, cn string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: cn},
	}, key)
	if err != nil {
		t.Fatalf("csr: %v", err)
	}
	return base64.StdEncoding.EncodeToString(der)
}

// testSelfSigned is an unrelated client cert: it satisfies the login
// cert gate's "a cert was presented" check but chains to nothing.
func testSelfSigned(t *testing.T) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "stranger"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatalf("self-sign: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return cert
}

func parseCertPEM(t *testing.T, s string) *x509.Certificate {
	t.Helper()
	blk, _ := pem.Decode([]byte(s))
	if blk == nil {
		t.Fatalf("no PEM block in %q", s)
	}
	cert, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	return cert
}

func fpOf(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

// TestEnrollIssuesCert covers d9-issue-cert: an enroll carrying a CSR
// earns a Shell-CA client-auth cert (CN == nut name), the fingerprint
// lands in machines.cert_fp, and the re-enroll gate guards re-issuance.
func TestEnrollIssuesCert(t *testing.T) {
	pool := t.TempDir()
	s, _, st := d9TestServer(t)
	admin := d9Setup(t, s, pool)

	body := `{"name":"Cert Nut","os":"linux","csr":` + quote(testCSR(t, "Cert Nut")) + `}`
	code, resp := postJSON(t, s, "/api/machines/enroll", body, admin)
	if code != http.StatusOK {
		t.Fatalf("enroll with csr: %d %s", code, resp)
	}
	var en map[string]string
	if err := json.Unmarshal([]byte(resp), &en); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if en["cert"] == "" {
		t.Fatal("enroll response carries no cert")
	}
	cert := parseCertPEM(t, en["cert"])
	if cert.Subject.CommonName != "Cert Nut" {
		t.Fatalf("cert CN = %q, want %q", cert.Subject.CommonName, "Cert Nut")
	}
	if len(cert.ExtKeyUsage) != 1 || cert.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth {
		t.Fatalf("cert EKU = %v, want [ClientAuth]", cert.ExtKeyUsage)
	}
	if cert.IsCA {
		t.Fatal("client cert must not be a CA")
	}
	// The fingerprint is stored and resolves back to this nut.
	id, err := st.MachineByCertFP(fpOf(cert))
	if err != nil || id == "" {
		t.Fatalf("cert_fp not stored: id=%q err=%v", id, err)
	}

	// Re-enroll with the token + a fresh CSR: the gate passes and a NEW
	// cert (different serial -> different fingerprint) replaces the old.
	tok := en["token"]
	body2 := `{"name":"Cert Nut","os":"linux","token":` + quote(tok) + `,"csr":` + quote(testCSR(t, "Cert Nut")) + `}`
	code, resp = postJSON(t, s, "/api/machines/enroll", body2, admin)
	if code != http.StatusOK {
		t.Fatalf("re-enroll with csr: %d %s", code, resp)
	}
	json.Unmarshal([]byte(resp), &en)
	cert2 := parseCertPEM(t, en["cert"])
	if fpOf(cert2) == fpOf(cert) {
		t.Fatal("re-enroll reused the same cert")
	}
	if id2, _ := st.MachineByCertFP(fpOf(cert2)); id2 == "" {
		t.Fatal("new cert_fp not stored")
	}

	// A CSR whose CN does not match the nut name is rejected.
	code, resp = postJSON(t, s, "/api/machines/enroll",
		`{"name":"Other Nut","os":"linux","csr":`+quote(testCSR(t, "Impostor"))+`}`, admin)
	if code != http.StatusBadRequest || !strings.Contains(resp, "does not match") {
		t.Fatalf("CN mismatch: want 400, got %d %s", code, resp)
	}
	// Garbage base64 is rejected, not panicked on.
	code, _ = postJSON(t, s, "/api/machines/enroll",
		`{"name":"Bad CSR","os":"linux","csr":"!!!not base64!!!"}`, admin)
	if code != http.StatusBadRequest {
		t.Fatalf("bad csr b64: want 400, got %d", code)
	}
}

// TestAuthNutCertFirst covers d9-authnut: a client cert presented at
// the TLS layer authenticates the nut by fingerprint — no bearer token
// needed — while a cert with no machines row falls through to the token
// path (and 401s without one).
func TestAuthNutCertFirst(t *testing.T) {
	pool := t.TempDir()
	s, _, st := d9TestServer(t)
	admin := d9Setup(t, s, pool)

	body := `{"name":"MTLS Nut","os":"linux","csr":` + quote(testCSR(t, "MTLS Nut")) + `}`
	code, resp := postJSON(t, s, "/api/machines/enroll", body, admin)
	if code != http.StatusOK {
		t.Fatalf("enroll: %d %s", code, resp)
	}
	var en map[string]string
	json.Unmarshal([]byte(resp), &en)
	cert := parseCertPEM(t, en["cert"])

	// Present the nut's cert, NO bearer token -> the object endpoints
	// accept it (cert-first resolved the machine).
	data := []byte("cert-first object")
	sha := store.ID(data)
	req := httptest.NewRequest("PUT", "/api/objects/"+sha, strings.NewReader(string(data)))
	req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT with cert only: want 200, got %d %s", w.Code, w.Body.String())
	}

	// The cert resolves to the RIGHT nut: its schedule endpoint updates
	// that machine and only that machine.
	code, resp = postCert(t, s, "POST", "/api/machines/schedule", `{"schedule":"09:30"}`, cert)
	if code != http.StatusOK {
		t.Fatalf("schedule with cert: %d %s", code, resp)
	}
	machines, err := st.Machines()
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, m := range machines {
		if m.Name == "MTLS Nut" && m.Schedule == "09:30" {
			found = true
		}
	}
	if !found {
		t.Fatalf("schedule did not land on the cert's machine: %+v", machines)
	}

	// An unrelated (self-signed) cert has no machines row: it falls
	// through to the token path and 401s without a token.
	req2 := httptest.NewRequest("PUT", "/api/objects/"+sha, strings.NewReader(string(data)))
	req2.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{testSelfSigned(t)}}
	w2 := httptest.NewRecorder()
	s.mux.ServeHTTP(w2, req2)
	if w2.Code != http.StatusUnauthorized {
		t.Fatalf("unknown cert without token: want 401, got %d", w2.Code)
	}
}

// postCert posts with a faked client cert instead of a bearer token.
func postCert(t *testing.T, s *Server, method, path, body string, cert *x509.Certificate) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	b, _ := io.ReadAll(w.Result().Body)
	return w.Code, string(b)
}

// TestLoginCertGate covers d9-login: on a TLS-enabled Shell, a login
// without a client cert is refused with 428 + a pairing hint; with one
// it proceeds to the password check. Non-TLS servers (every other test)
// skip the gate entirely.
func TestLoginCertGate(t *testing.T) {
	pool := t.TempDir()
	s, cfg, _ := d9TestServer(t)
	d9Setup(t, s, pool)
	cfg.TLS = boolPtr(true) // flip this Shell to TLS mode

	// No cert -> 428 with the pairing hint.
	code, body := postJSON(t, s, "/api/login", `{"user":"a","password":"Longenough1x"}`, "")
	if code != http.StatusPreconditionRequired {
		t.Fatalf("login without cert: want 428, got %d %s", code, body)
	}
	if !strings.Contains(body, "pair") {
		t.Fatalf("428 body should hint at pairing: %s", body)
	}
	// The 428 must also CLOSE the connection: a browser whose TLS
	// connection predates the cert import would otherwise keep riding the
	// stale cert-less connection and never present its new certificate.
	// (Go's HTTP/2 server honors Connection: close too - probe-verified.)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/login",
		strings.NewReader(`{"user":"a","password":"Longenough1x"}`)))
	if got := w.Result().Header.Get("Connection"); got != "close" {
		t.Fatalf("428 should close the stale connection: Connection=%q", got)
	}
	// The 428 is not a failed password: the rate-limit counter stays 0,
	// so a cert'd browser can log in immediately after.
	code, body = postCert(t, s, "POST", "/api/login", `{"user":"a","password":"Longenough1x"}`, testSelfSigned(t))
	if code != http.StatusOK {
		t.Fatalf("login with cert: want 200, got %d %s", code, body)
	}
	// Wrong password WITH a cert -> 401 (the gate passed, password failed).
	code, _ = postCert(t, s, "POST", "/api/login", `{"user":"a","password":"nope"}`, testSelfSigned(t))
	if code != http.StatusUnauthorized {
		t.Fatalf("login w/ cert wrong password: want 401, got %d", code)
	}
}

// TestLoginRateLimit covers the per-IP lockout: loginMaxFails wrong
// passwords lock the IP out (429 + Retry-After) until the window
// expires; a successful login resets the counter.
func TestLoginRateLimit(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := d9TestServer(t)
	d9Setup(t, s, pool)

	origMax, origLock := loginMaxFails, loginLockout
	loginMaxFails, loginLockout = 3, 150*time.Millisecond
	t.Cleanup(func() { loginMaxFails, loginLockout = origMax, origLock })

	for i := 1; i <= loginMaxFails; i++ {
		code, _ := postJSON(t, s, "/api/login", `{"user":"a","password":"wrong"}`, "")
		if code != http.StatusUnauthorized {
			t.Fatalf("failure %d: want 401, got %d", i, code)
		}
	}
	// Locked out now.
	code, body := postJSON(t, s, "/api/login", `{"user":"a","password":"wrong"}`, "")
	if code != http.StatusTooManyRequests {
		t.Fatalf("after lockout: want 429, got %d %s", code, body)
	}
	if ra := retryAfter(t, s); ra == "" {
		t.Fatal("429 without Retry-After")
	}
	// Even the CORRECT password is refused while locked.
	if code, _ = postJSON(t, s, "/api/login", `{"user":"a","password":"Longenough1x"}`, ""); code != http.StatusTooManyRequests {
		t.Fatalf("locked correct-password login: want 429, got %d", code)
	}
	// Window expires -> the lock clears and a success resets the count.
	time.Sleep(200 * time.Millisecond)
	if code, body := postJSON(t, s, "/api/login", `{"user":"a","password":"Longenough1x"}`, ""); code != http.StatusOK {
		t.Fatalf("after lockout expiry: want 200, got %d %s", code, body)
	}
	// And the counter is clean: 3 more failures lock again, not 1.
	for i := 0; i < loginMaxFails-1; i++ {
		postJSON(t, s, "/api/login", `{"user":"a","password":"wrong"}`, "")
	}
	if code, _ = postJSON(t, s, "/api/login", `{"user":"a","password":"wrong"}`, ""); code != http.StatusUnauthorized {
		t.Fatalf("reset counter off-by-one: want 401 on fail %d, got %d", loginMaxFails, code)
	}
}

// retryAfter re-sends a login request against the locked-out server and
// returns the Retry-After header it gets.
func retryAfter(t *testing.T, s *Server) string {
	t.Helper()
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"user":"a","password":"x"}`)))
	return w.Header().Get("Retry-After")
}

// TestPairingFlow covers d9-pairing: the setup POST hands out the code
// (and GET /api/setup does NOT), POST /api/pairing trades the code for
// a p12 blob, and the admin-session endpoints re-show / rotate it.
func TestPairingFlow(t *testing.T) {
	pool := t.TempDir()
	s, cfg, _ := d9TestServer(t)

	// The setup POST returns the pairing code once.
	code, body := postJSON(t, s, "/api/setup",
		`{"shell_name":"S","admin_user":"a","password":"Longenough1x","pool":"`+pool+`"}`, "")
	if code != http.StatusOK {
		t.Fatalf("setup: %d %s", code, body)
	}
	var setupOut struct {
		PairingCode string `json:"pairing_code"`
	}
	json.Unmarshal([]byte(body), &setupOut)
	if len(setupOut.PairingCode) != pairingCodeLen {
		t.Fatalf("setup response pairing_code = %q", setupOut.PairingCode)
	}
	if cfg.PairingCode != setupOut.PairingCode {
		t.Fatalf("config code %q != response code %q", cfg.PairingCode, setupOut.PairingCode)
	}
	// GET /api/setup must NOT leak it (any LAN bot can read that).
	code, body = do(t, s, "GET", "/api/setup", "", "")
	if code != http.StatusOK {
		t.Fatalf("setup GET: %d", code)
	}
	if strings.Contains(body, setupOut.PairingCode) {
		t.Fatal("GET /api/setup leaks the pairing code")
	}

	admin := loginToken(t, s, "a", "Longenough1x")

	// Wrong code (compare is case-insensitive, but wrong is wrong).
	code, _ = postJSON(t, s, "/api/pairing", `{"code":"ZZZZZZZZ"}`, "")
	if code != http.StatusForbidden {
		t.Fatalf("pairing wrong code: want 403, got %d", code)
	}
	// The right code (lowercase on purpose) mints the p12.
	code, body = postJSON(t, s, "/api/pairing",
		`{"code":"`+strings.ToLower(setupOut.PairingCode)+`"}`, "")
	if code != http.StatusOK {
		t.Fatalf("pairing: %d %s", code, body)
	}
	var pair struct {
		P12      string `json:"p12"`
		Password string `json:"password"`
		Filename string `json:"filename"`
	}
	if err := json.Unmarshal([]byte(body), &pair); err != nil {
		t.Fatalf("pairing response: %v", err)
	}
	blob, err := base64.StdEncoding.DecodeString(pair.P12)
	if err != nil || len(blob) < 200 {
		t.Fatalf("p12 blob: err=%v len=%d", err, len(blob))
	}
	if pair.Password == "" || len(pair.Password) != p12PasswordLen {
		t.Fatalf("p12 password = %q", pair.Password)
	}
	if pair.Filename != "peanut-admin.p12" {
		t.Fatalf("filename = %q", pair.Filename)
	}

	// Admin-session endpoints: re-show and rotate.
	code, body = do(t, s, "GET", "/api/pairing/code", "", "")
	if code != http.StatusUnauthorized {
		t.Fatalf("pairing code without session: want 401, got %d", code)
	}
	code, body = do(t, s, "GET", "/api/pairing/code", "", admin)
	if code != http.StatusOK || !strings.Contains(body, cfg.PairingCode) {
		t.Fatalf("pairing code re-show: %d %s", code, body)
	}
	code, body = postJSON(t, s, "/api/pairing/regen", `{}`, admin)
	if code != http.StatusOK {
		t.Fatalf("regen: %d %s", code, body)
	}
	var regen struct {
		Code string `json:"code"`
	}
	json.Unmarshal([]byte(body), &regen)
	if regen.Code == "" || regen.Code == setupOut.PairingCode {
		t.Fatalf("regen did not rotate the code: %q -> %q", setupOut.PairingCode, regen.Code)
	}
	if cfg.PairingCode != regen.Code {
		t.Fatalf("rotated code not persisted: cfg=%q resp=%q", cfg.PairingCode, regen.Code)
	}
	// The OLD code no longer pairs; the new one does.
	if code, _ = postJSON(t, s, "/api/pairing", `{"code":"`+setupOut.PairingCode+`"}`, ""); code != http.StatusForbidden {
		t.Fatalf("old code after regen: want 403, got %d", code)
	}
	if code, _ = postJSON(t, s, "/api/pairing", `{"code":"`+regen.Code+`"}`, ""); code != http.StatusOK {
		t.Fatalf("new code after regen: want 200, got %d", code)
	}
}

// quote is a JSON string encoder for building test bodies (the codes
// and tokens are alphanumeric, so this is all the escaping they need).
func quote(s string) string {
	return `"` + s + `"`
}
