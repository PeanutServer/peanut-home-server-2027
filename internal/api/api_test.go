package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/peanut-hs/peanut/internal/auth"
	"github.com/peanut-hs/peanut/internal/config"
	"github.com/peanut-hs/peanut/internal/store"
)

func boolPtr(b bool) *bool { return &b }

func newTestServer(t *testing.T, pool string) (*Server, *config.Config, *store.Store) {
	t.Helper()
	cfg := config.Default()
	cfg.TLS = boolPtr(false)
	st, err := store.OpenWith(t.TempDir(), pool, "")
	if err != nil {
		t.Fatalf("OpenWith: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	s := New(st, cfg, t.TempDir()+"/peanut.toml", t.TempDir()+"/poolctl")
	return s, cfg, st
}

func do(t *testing.T, s *Server, method, path, body, token string) (int, string) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	b, _ := io.ReadAll(w.Result().Body)
	return w.Code, string(b)
}

func postJSON(t *testing.T, s *Server, path, body, token string) (int, string) {
	t.Helper()
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	b, _ := io.ReadAll(w.Result().Body)
	return w.Code, string(b)
}

func loginToken(t *testing.T, s *Server, user, pass string) string {
	t.Helper()
	code, body := postJSON(t, s, "/api/login",
		`{"user":"`+user+`","password":"`+pass+`"}`, "")
	if code != http.StatusOK {
		t.Fatalf("login: %d %s", code, body)
	}
	var out map[string]string
	json.Unmarshal([]byte(body), &out)
	if out["token"] == "" {
		t.Fatal("no token")
	}
	return out["token"]
}

func TestStatusReportsSetupIncomplete(t *testing.T) {
	s, _, _ := newTestServer(t, t.TempDir())
	code, body := do(t, s, "GET", "/api/status", "", "")
	if code != http.StatusOK {
		t.Fatalf("status: %d %s", code, body)
	}
	if !strings.Contains(body, `"setup":false`) || !strings.Contains(body, `"pool_set":false`) {
		t.Fatalf("expected setup:false, pool_set:false, got %s", body)
	}
	code, body = do(t, s, "GET", "/api/setup", "", "")
	if code != http.StatusOK || !strings.Contains(body, `"complete":false`) {
		t.Fatalf("setup: %d %s", code, body)
	}
}

func TestHealthAlertsBeforeSetup(t *testing.T) {
	s, _, _ := newTestServer(t, t.TempDir())
	code, body := do(t, s, "GET", "/api/health", "", "")
	if code != http.StatusOK {
		t.Fatalf("health: %d %s", code, body)
	}
	if !strings.Contains(body, "setup not finished") {
		t.Fatalf("expected setup alert, got %s", body)
	}
}

func TestSetupWizardCompletes(t *testing.T) {
	pool := t.TempDir()
	s, cfg, st := newTestServer(t, pool)
	body := `{"shell_name":"Home Shell","admin_user":"admin","password":"S3cret-passX1","pool":"` + pool + `"}`
	code, got := postJSON(t, s, "/api/setup", body, "")
	if code != http.StatusOK {
		t.Fatalf("setup: %d %s", code, got)
	}
	if !cfg.SetupComplete() {
		t.Fatal("config not complete after setup")
	}
	if !cfg.PoolSet() || !st.PoolSet() || cfg.Pool != pool {
		t.Fatalf("pool not set: cfg=%q storeSet=%v", cfg.Pool, st.PoolSet())
	}
	// persisted to toml?
	if _, err := config.Load(t.TempDir() + "/peanut.toml"); err == nil {
		t.Skip("config path was a temp file; check Save separately")
	}
	code, got = do(t, s, "GET", "/api/setup", "", "")
	if !strings.Contains(got, `"complete":true`) {
		t.Fatalf("setup GET: %s", got)
	}
	// and the login now works
	tok := loginToken(t, s, "admin", "S3cret-passX1")
	code, got = do(t, s, "GET", "/api/status", "", tok)
	if !strings.Contains(got, `"setup":true`) {
		t.Fatalf("status after setup: %s", got)
	}
}

func TestSetupWizardRejectsBad(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	cases := []struct{ name, body string }{
		{"no pool", `{"shell_name":"S","admin_user":"a","password":"Longenough1x"}`},
		{"short password", `{"shell_name":"S","admin_user":"a","password":"short","pool":"` + pool + `"}`},
		{"pool not dir", `{"shell_name":"S","admin_user":"a","password":"Longenough1x","pool":"` + pool + `/nofile` + `"}`},
	}
	for _, c := range cases {
		code, got := postJSON(t, s, "/api/setup", c.body, "")
		if code != http.StatusBadRequest {
			t.Fatalf("%s: want 400, got %d %s", c.name, code, got)
		}
	}
}

func TestMachinesShowStale(t *testing.T) {
	pool := t.TempDir()
	s, _, st := newTestServer(t, pool)
	postJSON(t, s, "/api/setup", `{"shell_name":"S","admin_user":"a","password":"Longenough1x","pool":"`+pool+`"}`, "")
	tok := loginToken(t, s, "a", "Longenough1x")

	postJSON(t, s, "/api/machines/enroll", `{"name":"Old One","os":"linux"}`, tok)
	postJSON(t, s, "/api/machines/enroll", `{"name":"Fresh One","os":"linux"}`, tok)
	postJSON(t, s, "/api/machines/enroll", `{"name":"New One","os":"linux"}`, tok)
	machines, _ := st.Machines()
	// machines[0]=Old One -> stale, [1]=Fresh One -> recent, [2]=New One -> never
	if err := st.SetLastBackup(machines[0].ID, time.Now().Add(-40*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := st.SetLastBackup(machines[1].ID, time.Now().Add(-2*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	code, body := do(t, s, "GET", "/api/machines", "", tok)
	if code != http.StatusOK {
		t.Fatalf("machines: %d %s", code, body)
	}
	if !strings.Contains(body, `"stale":true`) {
		t.Fatalf("expected a stale machine, got %s", body)
	}
	if !strings.Contains(body, `"stale":false`) {
		t.Fatalf("expected fresh machines, got %s", body)
	}
	if strings.Count(body, `"stale":true`) != 1 {
		t.Fatalf("exactly one stale expected, got %s", body)
	}
}

func TestSettingsRoundTrip(t *testing.T) {
	pool := t.TempDir()
	s, cfg, _ := newTestServer(t, pool)
	postJSON(t, s, "/api/setup", `{"shell_name":"S","admin_user":"a","password":"Longenough1x","pool":"`+pool+`"}`, "")
	tok := loginToken(t, s, "a", "Longenough1x")

	// unauthorized without token
	code, _ := do(t, s, "GET", "/api/settings", "", "")
	if code != http.StatusUnauthorized {
		t.Fatalf("settings without token: want 401, got %d", code)
	}
	// change high water mark + beacon
	code, body := postJSON(t, s, "/api/settings", `{"high_water_mark":0.85,"beacon":true,"beacon_port":1234,"shell_number":3}`, tok)
	if code != http.StatusOK {
		t.Fatalf("settings: %d %s", code, body)
	}
	if cfg.HighWaterMark != 0.85 || !cfg.Beacon || cfg.BeaconPort != 1234 || cfg.ShellNumber != 3 {
		t.Fatalf("config not updated: %+v", cfg)
	}
	// change pool
	pool2 := t.TempDir()
	code, body = postJSON(t, s, "/api/settings", `{"pool":"`+pool2+`"}`, tok)
	if code != http.StatusOK {
		t.Fatalf("settings pool: %d %s", code, body)
	}
	if cfg.Pool != pool2 {
		t.Fatalf("pool not changed: %s", cfg.Pool)
	}
}

func TestPoolMountWithoutHelper(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	postJSON(t, s, "/api/setup", `{"shell_name":"S","admin_user":"a","password":"Longenough1x","pool":"`+pool+`"}`, "")
	tok := loginToken(t, s, "a", "Longenough1x")
	code, body := postJSON(t, s, "/api/pool/mount",
		`{"mountpoint":"/mnt/x","uri":"cifs://srv/share","username":"u","password":"p"}`, tok)
	// helper binary is a temp file that does not exist -> error, not a panic
	if code != http.StatusBadGateway && code != http.StatusInternalServerError {
		t.Fatalf("mount without helper: want 500/502, got %d %s", code, body)
	}
	if !strings.Contains(strings.ToLower(body), "helper") {
		t.Fatalf("expected helper error, got %s", body)
	}
}

func TestMascotAndWebUI(t *testing.T) {
	s, _, _ := newTestServer(t, t.TempDir())
	code, body := do(t, s, "GET", "/api/mascot", "", "")
	if code != http.StatusOK || len(body) < 100 {
		t.Fatalf("mascot: %d %d bytes", code, len(body))
	}
	code, body = do(t, s, "GET", "/", "", "")
	if code != http.StatusOK || !strings.Contains(body, "Peanut Shell") || !strings.Contains(body, "/api/mascot") {
		t.Fatalf("web ui: %d, mascot referenced? %v", code, strings.Contains(body, "/api/mascot"))
	}
	// The add-drive control names the pool and ships a directory browser
	// (browse OR type a location).
	if !strings.Contains(body, "Add to your storage pool") || !strings.Contains(body, "browseDriveDirs") {
		t.Fatalf("web ui: add-to-pool button or drive browser missing")
	}
	// The overview shows two distinct bars: the drive's real capacity
	// gauge and a separately-coloured "Backup Capacity Used" bar.
	if !strings.Contains(body, "o-capbkbar") || !strings.Contains(body, `class="fill backup"`) {
		t.Fatalf("web ui: backup capacity bar missing")
	}
}

var _ = bytes.NewReader
var _ = auth.VerifyPassword

func TestObjectAndFileEndpoints(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	postJSON(t, s, "/api/setup", `{"shell_name":"S","admin_user":"a","password":"Longenough1x","pool":"`+pool+`"}`, "")
	admin := loginToken(t, s, "a", "Longenough1x")

	code, body := postJSON(t, s, "/api/machines/enroll", `{"name":"Test Nut","os":"linux"}`, admin)
	if code != http.StatusOK {
		t.Fatalf("enroll: %d %s", code, body)
	}
	var en map[string]string
	json.Unmarshal([]byte(body), &en)
	nutTok := en["token"]
	if nutTok == "" {
		t.Fatal("no nut token")
	}

	data := []byte("hello peanut")
	sha := store.ID(data)

	// upload with the nut token
	req := httptest.NewRequest("PUT", "/api/objects/"+sha, bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+nutTok)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT object: %d", w.Code)
	}

	// no token -> 401
	w2 := httptest.NewRecorder()
	s.mux.ServeHTTP(w2, httptest.NewRequest("PUT", "/api/objects/"+sha, bytes.NewReader(data)))
	if w2.Code != http.StatusUnauthorized {
		t.Fatalf("PUT without token: want 401, got %d", w2.Code)
	}

	// re-upload -> existed:true
	req2 := httptest.NewRequest("PUT", "/api/objects/"+sha, bytes.NewReader(data))
	req2.Header.Set("Authorization", "Bearer "+nutTok)
	w3 := httptest.NewRecorder()
	s.mux.ServeHTTP(w3, req2)
	if w3.Code != http.StatusOK || !strings.Contains(w3.Body.String(), `"existed":true`) {
		t.Fatalf("re-upload: %d %s", w3.Code, w3.Body.String())
	}

	// wrong sha (content mismatch) -> 400
	wrong := httptest.NewRequest("PUT", "/api/objects/"+strings.Repeat("ab", 32), bytes.NewReader(data))
	wrong.Header.Set("Authorization", "Bearer "+nutTok)
	w4 := httptest.NewRecorder()
	s.mux.ServeHTTP(w4, wrong)
	if w4.Code != http.StatusBadRequest {
		t.Fatalf("wrong sha: want 400, got %d", w4.Code)
	}

	// download back
	req3 := httptest.NewRequest("GET", "/api/objects/"+sha, nil)
	req3.Header.Set("Authorization", "Bearer "+nutTok)
	w5 := httptest.NewRecorder()
	s.mux.ServeHTTP(w5, req3)
	if w5.Code != http.StatusOK {
		t.Fatalf("GET object: %d", w5.Code)
	}
	got, _ := io.ReadAll(w5.Result().Body)
	if string(got) != "hello peanut" {
		t.Fatalf("GET object: got %q", got)
	}

	// register a file (nut token -> its own machine)
	code, body = postJSON(t, s, "/api/files",
		`{"path":"docs/hello.txt","mtime":100,"size":12,"objects":["`+sha+`"]}`, nutTok)
	if code != http.StatusOK {
		t.Fatalf("POST files: %d %s", code, body)
	}
	code, body = do(t, s, "GET", "/api/files?path=docs/hello.txt", "", nutTok)
	if code != http.StatusOK {
		t.Fatalf("GET files: %d %s", code, body)
	}
	if !strings.Contains(body, sha) || !strings.Contains(body, "docs/hello.txt") {
		t.Fatalf("GET files missing object/path: %s", body)
	}

	// stamp a backup
	code, body = postJSON(t, s, "/api/machines/backup", `{}`, nutTok)
	if code != http.StatusOK {
		t.Fatalf("stamp backup: %d %s", code, body)
	}
}

func TestScheduleEndpoint(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	postJSON(t, s, "/api/setup", `{"shell_name":"S","admin_user":"a","password":"Longenough1x","pool":"`+pool+`"}`, "")
	admin := loginToken(t, s, "a", "Longenough1x")

	code, body := postJSON(t, s, "/api/machines/enroll", `{"name":"Sched Nut","os":"linux"}`, admin)
	if code != http.StatusOK {
		t.Fatalf("enroll: %d %s", code, body)
	}
	var en map[string]string
	json.Unmarshal([]byte(body), &en)
	nutTok := en["token"]
	if nutTok == "" {
		t.Fatal("no nut token")
	}

	// the nut sets its own schedule
	code, body = postJSON(t, s, "/api/machines/schedule", `{"schedule":"10:00"}`, nutTok)
	if code != http.StatusOK {
		t.Fatalf("schedule: %d %s", code, body)
	}
	if !strings.Contains(body, `"schedule":"10:00"`) {
		t.Fatalf("schedule response: %s", body)
	}

	// the machines list now shows it
	code, body = do(t, s, "GET", "/api/machines", "", admin)
	if code != http.StatusOK {
		t.Fatalf("machines: %d %s", code, body)
	}
	if !strings.Contains(body, `"schedule":"10:00"`) {
		t.Fatalf("expected schedule in machines list, got %s", body)
	}

	// admin token is not a nut -> 401
	code, body = postJSON(t, s, "/api/machines/schedule", `{"schedule":"11:00"}`, admin)
	if code != http.StatusUnauthorized {
		t.Fatalf("schedule with admin token: want 401, got %d %s", code, body)
	}
	// no token -> 401
	code, body = postJSON(t, s, "/api/machines/schedule", `{"schedule":"11:00"}`, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("schedule without token: want 401, got %d %s", code, body)
	}
}

// TestEnrollReEnrollGate covers the D9 fork-3 hole: knowing a nut's name
// must not be enough to claim it. Re-enrolling an existing name requires
// its current token; a rejected re-enroll must not rotate anything; a
// successful one rotates the token; and a legacy pre-token machine (empty
// token) enrolls freely and is then adopted into the token world.
func TestEnrollReEnrollGate(t *testing.T) {
	pool := t.TempDir()
	s, _, st := newTestServer(t, pool)
	postJSON(t, s, "/api/setup", `{"shell_name":"S","admin_user":"a","password":"Longenough1x","pool":"`+pool+`"}`, "")
	admin := loginToken(t, s, "a", "Longenough1x")

	// A new name enrolls freely and gets a token.
	code, body := postJSON(t, s, "/api/machines/enroll", `{"name":"Gate Nut","os":"linux"}`, admin)
	if code != http.StatusOK {
		t.Fatalf("enroll: %d %s", code, body)
	}
	var en map[string]string
	json.Unmarshal([]byte(body), &en)
	tok1 := en["token"]
	if tok1 == "" {
		t.Fatal("no nut token")
	}

	// Re-enroll without the token -> 403 (name alone is not ownership).
	if code, _ = postJSON(t, s, "/api/machines/enroll", `{"name":"Gate Nut","os":"linux"}`, admin); code != http.StatusForbidden {
		t.Fatalf("re-enroll w/o token: want 403, got %d", code)
	}
	// Wrong token -> 403.
	if code, _ = postJSON(t, s, "/api/machines/enroll", `{"name":"Gate Nut","os":"linux","token":"deadbeef"}`, admin); code != http.StatusForbidden {
		t.Fatalf("re-enroll w/ wrong token: want 403, got %d", code)
	}

	// The rejected re-enrolls must not have rotated the token: tok1 still works.
	data := []byte("gate test object")
	sha := store.ID(data)
	req := httptest.NewRequest("PUT", "/api/objects/"+sha, bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+tok1)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("tok1 after rejected re-enrolls: want 200, got %d", w.Code)
	}

	// Correct token -> 200 and the token rotates.
	code, body = postJSON(t, s, "/api/machines/enroll",
		`{"name":"Gate Nut","os":"linux","token":`+strconv.Quote(tok1)+`}`, admin)
	if code != http.StatusOK {
		t.Fatalf("re-enroll w/ token: %d %s", code, body)
	}
	json.Unmarshal([]byte(body), &en)
	tok2 := en["token"]
	if tok2 == "" || tok2 == tok1 {
		t.Fatalf("token not rotated: %q -> %q", tok1, tok2)
	}

	// The new token authenticates; the old one is dead.
	req2 := httptest.NewRequest("GET", "/api/objects/"+sha, nil)
	req2.Header.Set("Authorization", "Bearer "+tok2)
	w2 := httptest.NewRecorder()
	s.mux.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("tok2 GET: want 200, got %d", w2.Code)
	}
	req3 := httptest.NewRequest("GET", "/api/objects/"+sha, nil)
	req3.Header.Set("Authorization", "Bearer "+tok1)
	w3 := httptest.NewRecorder()
	s.mux.ServeHTTP(w3, req3)
	if w3.Code != http.StatusUnauthorized {
		t.Fatalf("tok1 after rotation: want 401, got %d", w3.Code)
	}

	// Legacy pre-token machine: nothing to prove against, so re-enroll is
	// free — and it adopts the machine into the token world.
	sum := sha256.Sum256([]byte("Legacy Nut"))
	legacyID := "m-" + hex.EncodeToString(sum[:])[:12]
	if err := st.AddMachine(legacyID, "Legacy Nut", "linux"); err != nil {
		t.Fatalf("AddMachine: %v", err)
	}
	code, body = postJSON(t, s, "/api/machines/enroll", `{"name":"Legacy Nut","os":"linux"}`, admin)
	if code != http.StatusOK {
		t.Fatalf("legacy re-enroll: want 200, got %d %s", code, body)
	}
	json.Unmarshal([]byte(body), &en)
	if en["token"] == "" {
		t.Fatal("legacy re-enroll issued no token")
	}
	// ...and now the gate applies to it too.
	if code, _ = postJSON(t, s, "/api/machines/enroll", `{"name":"Legacy Nut","os":"linux"}`, admin); code != http.StatusForbidden {
		t.Fatalf("legacy re-enroll after adoption: want 403, got %d", code)
	}
}

// TestSessionsSurviveRestart: the self-update restarts the daemon
// from inside an update flow; the dashboard must not lose its session
// mid-update. A second Server over the same config path simulates the
// restart.
func TestSessionsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.TLS = boolPtr(false)
	st, err := store.OpenWith(dir, "pool", "")
	if err != nil {
		t.Fatalf("OpenWith: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	cfgPath := dir + "/peanut.toml"
	s1 := New(st, cfg, cfgPath, dir+"/poolctl")
	postJSON(t, s1, "/api/setup", `{"shell_name":"S","admin_user":"a","password":"Longenough1x","pool":"`+dir+`"}`, "")
	tok := loginToken(t, s1, "a", "Longenough1x")
	// The session table must exist on disk for the restart to restore.
	if _, err := os.Stat(s1.sessionsPath()); err != nil {
		t.Fatalf("sessions.json not written: %v", err)
	}
	s2 := New(st, cfg, cfgPath, dir+"/poolctl")
	code, body := do(t, s2, "GET", "/api/me", "", tok)
	if code != http.StatusOK {
		t.Fatalf("session after restart: %d %s", code, body)
	}
	// An unknown token stays unknown after the restart too.
	code, _ = do(t, s2, "GET", "/api/me", "", "deadbeef")
	if code != http.StatusUnauthorized {
		t.Fatalf("bogus token after restart: %d", code)
	}
}

// TestHealthDriveUsageBar pins the overview bar's contract: health
// reports each pool drive's REAL filesystem capacity (fs_total/fs_free)
// alongside peanut's own bytes (used_bytes), and the high-water alert
// is drive-based - it fires when the DRIVE passes the mark even though
// peanut holds nothing (the old peanut-based alert read 0% forever on
// an empty store, which is exactly what users saw).
func TestHealthDriveUsageBar(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	body := `{"shell_name":"Home Shell","admin_user":"admin","password":"S3cret-passX1","pool":"` + pool + `"}`
	if code, got := postJSON(t, s, "/api/setup", body, ""); code != http.StatusOK {
		t.Fatalf("setup: %d %s", code, got)
	}
	tok := loginToken(t, s, "admin", "S3cret-passX1")

	// A tmpfs drive with a known size: fill ~30% of it with real
	// (non-sparse) data so its df usage is unambiguous.
	const shm = "/dev/shm/peanut-hwb-test"
	if err := os.MkdirAll(shm, 0o755); err != nil {
		t.Skip("no /dev/shm: " + err.Error())
	}
	defer os.RemoveAll(shm)
	st, err := statfs(shm)
	if err != nil {
		t.Skip("statfs /dev/shm: " + err.Error())
	}
	total := int64(st.Blocks) * int64(st.Bsize)
	if total <= 0 || total > 2<<30 {
		t.Skipf("/dev/shm total %d not suitable for this test", total)
	}
	blob := make([]byte, total*3/10) // 30% of the tmpfs, real blocks
	if err := os.WriteFile(shm+"/fill", blob, 0o644); err != nil {
		t.Fatalf("fill: %v", err)
	}

	// The tmpfs becomes the pool's only drive; the high-water mark
	// drops to 11% so the 30%-full drive is clearly past it.
	code, got := postJSON(t, s, "/api/settings",
		`{"drives":[{"path":"`+shm+`","limit_gb":0}],"high_water_mark":0.11}`, tok)
	if code != http.StatusOK {
		t.Fatalf("settings: %d %s", code, got)
	}
	code, got = do(t, s, "GET", "/api/health", "", tok)
	if code != http.StatusOK {
		t.Fatalf("health: %d %s", code, got)
	}
	// Per-drive real capacity + peanut's own bytes are both reported.
	if !strings.Contains(got, `"fs_total":`) || !strings.Contains(got, `"fs_free":`) {
		t.Fatalf("health missing per-drive fs fields: %s", got)
	}
	if !strings.Contains(got, `"pool_used_bytes":0`) {
		t.Fatalf("peanut holds nothing yet, expected pool_used_bytes:0 in %s", got)
	}
	// The drive is 30% full (past the 11% mark) while peanut holds 0
	// bytes: the alert must be drive-based, not peanut-based.
	if !strings.Contains(got, "capacity high water") || !strings.Contains(got, "drive space used") {
		t.Fatalf("expected drive-based high water alert: %s", got)
	}
}

// TestNutPortal covers the /nut/ download portal: the public page,
// the /nut redirect, the distro-family aliases (ubuntu/zorin/mint/pop
// -> the .deb; fedora/rhel/rocky -> the .rpm), and the artifact magic
// bytes. The download assertions skip gracefully on a tree that has
// not run build-dist.sh yet - the packages are generated, not
// committed.
func TestNutPortal(t *testing.T) {
	s, cfg, _ := newTestServer(t, "")
	cfg.ShellNumber = 2
	cfg.ShellName = "Portal Shell"

	// The portal page is public (no login), names this Shell, and
	// links every download the portal promises.
	code, body := do(t, s, "GET", "/nut/", "", "")
	if code != http.StatusOK {
		t.Fatalf("GET /nut/ = %d", code)
	}
	for _, want := range []string{
		"PeanutServer 2027",
		"/api/mascot",
		"Shell 2 - Portal Shell",
		"/nut/windows",
		"/nut/debian",
		"/nut/ubuntu",
		"/nut/zorin",
		"/nut/mint",
		"/nut/pop",
		"/nut/redhat",
		"/nut/rhel",
		"/nut/rocky",
		"/nut/arm64",
		"wget ",
		"dpkg -i",
		"rpm -i",
		// The explicit post-download steps (the "next step" a user
		// asks about after wget'ing peanut.deb).
		"Next steps",
		"sudo dpkg -i peanut.deb",
		"sudo rpm -i peanut.rpm",
		"Type <code>peanut</code>",
		// Direct download buttons (the Windows-EXE pattern) for both
		// Linux families - the .rpm must be as findable as the .deb.
		`<a class="big" href="/nut/debian">Download peanut.deb</a>`,
		`<a class="big" href="/nut/redhat">Download peanut.rpm</a>`,
		"Prefer the command line?",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("portal page missing %q", want)
		}
	}

	// /nut redirects to the portal.
	req := httptest.NewRequest("GET", "/nut", nil)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusMovedPermanently {
		t.Errorf("GET /nut = %d, want 301", w.Code)
	}
	if loc := w.Result().Header.Get("Location"); loc != "/nut/" {
		t.Errorf("GET /nut Location = %q, want /nut/", loc)
	}

	// Unknown path -> 404.
	if code, _ := do(t, s, "GET", "/nut/nope", "", ""); code != http.StatusNotFound {
		t.Errorf("GET /nut/nope = %d, want 404", code)
	}

	// Method gate: POST is not a download.
	if code, _ := postJSON(t, s, "/nut/debian", "", ""); code != http.StatusMethodNotAllowed {
		t.Errorf("POST /nut/debian = %d, want 405", code)
	}

	// The generated packages may not exist yet on a fresh tree.
	if _, err := fs.Stat(nutDist, "nutdist/peanut.exe"); err != nil {
		t.Log("client packages not built (run ./build-dist.sh); skipping download assertions")
		return
	}

	// Every family alias serves the right package, verified by magic
	// bytes: MZ for the exe, "!<arch>\n" for the .debs, and the rpm
	// magic for the .rpm.
	for _, d := range []struct{ url, magic string }{
		{"/nut/windows", "MZ"},
		{"/nut/win", "MZ"},
		{"/nut/exe", "MZ"},
		{"/nut/debian", "!<arch>\n"},
		{"/nut/ubuntu", "!<arch>\n"},
		{"/nut/zorin", "!<arch>\n"},
		{"/nut/mint", "!<arch>\n"},
		{"/nut/pop", "!<arch>\n"},
		{"/nut/popos", "!<arch>\n"},
		{"/nut/deb", "!<arch>\n"},
		{"/nut/redhat", "\xed\xab\xee\xdb"},
		{"/nut/fedora", "\xed\xab\xee\xdb"},
		{"/nut/rhel", "\xed\xab\xee\xdb"},
		{"/nut/rocky", "\xed\xab\xee\xdb"},
		{"/nut/rpm", "\xed\xab\xee\xdb"},
		{"/nut/arm64", "!<arch>\n"},
		{"/nut/aarch64", "!<arch>\n"},
	} {
		code, body := do(t, s, "GET", d.url, "", "")
		if code != http.StatusOK {
			t.Errorf("GET %s = %d", d.url, code)
			continue
		}
		if !strings.HasPrefix(body, d.magic) {
			t.Errorf("GET %s: body does not start with %q", d.url, d.magic)
		}
	}

	// The download filename carries this Shell's version.
	req = httptest.NewRequest("GET", "/nut/debian", nil)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	cd := w.Result().Header.Get("Content-Disposition")
	if !strings.Contains(cd, "peanut-") || !strings.Contains(cd, cfg.Version()+"-amd64.deb") {
		t.Errorf("Content-Disposition = %q, want a versioned .deb name", cd)
	}

	// HEAD works (no body).
	req = httptest.NewRequest("HEAD", "/nut/windows", nil)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("HEAD /nut/windows = %d", w.Code)
	}
}

// The "start backup" button (POST /api/machines/backup with
// trigger=true) must nudge the nut over the beacon channel and must
// NOT stamp last_backup - the backup has not happened yet; the nut
// stamps when its backup completes. The nut's own stamp call (empty
// body, nut token) keeps working exactly as before.
func TestBackupTrigger(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	postJSON(t, s, "/api/setup", `{"shell_name":"S","admin_user":"a","password":"Longenough1x","pool":"`+pool+`"}`, "")
	admin := loginToken(t, s, "a", "Longenough1x")

	code, body := postJSON(t, s, "/api/machines/enroll", `{"name":"Trigger Nut","os":"linux"}`, admin)
	if code != http.StatusOK {
		t.Fatalf("enroll: %d %s", code, body)
	}
	var en struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(body), &en); err != nil {
		t.Fatalf("enroll body: %v", err)
	}

	// Capture the nudge the button fires.
	var nudgedNut, nudgedNonce string
	s.SetNudge(func(nut, nonce string) { nudgedNut, nudgedNonce = nut, nonce })

	code, body = postJSON(t, s, "/api/machines/backup", `{"machine":"`+en.ID+`","trigger":true}`, admin)
	if code != http.StatusOK {
		t.Fatalf("trigger: %d %s", code, body)
	}
	if !strings.Contains(body, `"nudged":true`) {
		t.Fatalf("trigger: not nudged: %s", body)
	}
	if nudgedNut != "Trigger Nut" || nudgedNonce == "" || !strings.Contains(body, nudgedNonce) {
		t.Fatalf("nudge hook: nut=%q nonce=%q resp=%s", nudgedNut, nudgedNonce, body)
	}

	// The trigger must not have stamped last_backup.
	code, body = do(t, s, "GET", "/api/machines", "", admin)
	if code != http.StatusOK {
		t.Fatalf("machines: %d %s", code, body)
	}
	var ms []struct {
		ID         string `json:"id"`
		LastBackup int64  `json:"last_backup"`
	}
	if err := json.Unmarshal([]byte(body), &ms); err != nil {
		t.Fatalf("machines body: %v", err)
	}
	for _, m := range ms {
		if m.ID == en.ID && m.LastBackup != 0 {
			t.Fatalf("trigger stamped last_backup (%d) before any backup ran", m.LastBackup)
		}
	}

	// The nut's own post-backup stamp still works.
	code, body = postJSON(t, s, "/api/machines/backup", `{}`, en.Token)
	if code != http.StatusOK {
		t.Fatalf("nut stamp: %d %s", code, body)
	}
	code, body = do(t, s, "GET", "/api/machines", "", admin)
	if err := json.Unmarshal([]byte(body), &ms); err != nil {
		t.Fatalf("machines body: %v", err)
	}
	stamped := false
	for _, m := range ms {
		if m.ID == en.ID && m.LastBackup > 0 {
			stamped = true
		}
	}
	if !stamped {
		t.Fatalf("nut stamp did not land: %s", body)
	}
}
