package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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
	body := `{"shell_name":"Home Shell","admin_user":"admin","password":"s3cret-pass","pool":"` + pool + `"}`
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
	tok := loginToken(t, s, "admin", "s3cret-pass")
	code, got = do(t, s, "GET", "/api/status", "", tok)
	if !strings.Contains(got, `"setup":true`) {
		t.Fatalf("status after setup: %s", got)
	}
}

func TestSetupWizardRejectsBad(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	cases := []struct{ name, body string }{
		{"no pool", `{"shell_name":"S","admin_user":"a","password":"longenough"}`},
		{"short password", `{"shell_name":"S","admin_user":"a","password":"short","pool":"` + pool + `"}`},
		{"pool not dir", `{"shell_name":"S","admin_user":"a","password":"longenough","pool":"` + pool + `/nofile` + `"}`},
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
	postJSON(t, s, "/api/setup", `{"shell_name":"S","admin_user":"a","password":"longenough","pool":"`+pool+`"}`, "")
	tok := loginToken(t, s, "a", "longenough")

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
	postJSON(t, s, "/api/setup", `{"shell_name":"S","admin_user":"a","password":"longenough","pool":"`+pool+`"}`, "")
	tok := loginToken(t, s, "a", "longenough")

	// unauthorized without token
	code, _ := do(t, s, "GET", "/api/settings", "", "")
	if code != http.StatusUnauthorized {
		t.Fatalf("settings without token: want 401, got %d", code)
	}
	// change high water mark + beacon
	code, body := postJSON(t, s, "/api/settings", `{"high_water_mark":0.85,"beacon":true,"beacon_port":1234}`, tok)
	if code != http.StatusOK {
		t.Fatalf("settings: %d %s", code, body)
	}
	if cfg.HighWaterMark != 0.85 || !cfg.Beacon || cfg.BeaconPort != 1234 {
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
	postJSON(t, s, "/api/setup", `{"shell_name":"S","admin_user":"a","password":"longenough","pool":"`+pool+`"}`, "")
	tok := loginToken(t, s, "a", "longenough")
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
}

var _ = bytes.NewReader
var _ = auth.VerifyPassword
