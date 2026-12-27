package api

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/peanut-hs/peanut/internal/auth"
	"github.com/peanut-hs/peanut/internal/config"
	"github.com/peanut-hs/peanut/internal/store"
)

func newTestServer(t *testing.T, adminUser, adminPass string) *Server {
	t.Helper()
	st, err := store.OpenWith(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.ShellName = "TestShell"
	if adminUser != "" {
		cfg.AdminUser = adminUser
		cfg.AdminHash, _ = auth.HashPassword(adminPass)
	}
	return New(st, cfg)
}

func TestStatusReportsShellName(t *testing.T) {
	s := newTestServer(t, "admin", "pw")
	req := httptest.NewRequest("GET", "/api/status", nil)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	var p struct {
		Shell string `json:"shell"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if p.Shell != "TestShell" {
		t.Errorf("shell = %q, want TestShell", p.Shell)
	}
}

func TestMascot(t *testing.T) {
	s := newTestServer(t, "admin", "pw")
	req := httptest.NewRequest("GET", "/api/mascot", nil)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != "image/png" {
		t.Errorf("content-type = %q, want image/png", ct)
	}
	body := w.Body.Bytes()
	if len(body) < 1000 {
		t.Fatalf("mascot too small: %d bytes", len(body))
	}
	// PNG signature
	sig := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	if !strings.HasPrefix(string(body), string(sig)) {
		t.Errorf("body does not start with PNG signature: % x", body[:8])
	}
}

func TestLogin(t *testing.T) {
	s := newTestServer(t, "admin", "s3cret")
	do := func(user, pass string) int {
		b, _ := json.Marshal(map[string]string{"user": user, "password": pass})
		req := httptest.NewRequest("POST", "/api/login", strings.NewReader(string(b)))
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, req)
		return w.Code
	}
	if c := do("admin", "s3cret"); c != 200 {
		t.Errorf("correct login = %d, want 200", c)
	}
	if c := do("admin", "nope"); c != 401 {
		t.Errorf("wrong password = %d, want 401", c)
	}
	if c := do("root", "s3cret"); c != 401 {
		t.Errorf("wrong user = %d, want 401", c)
	}
}

func TestLoginNotConfigured(t *testing.T) {
	s := newTestServer(t, "", "")
	b, _ := json.Marshal(map[string]string{"user": "admin", "password": "x"})
	req := httptest.NewRequest("POST", "/api/login", strings.NewReader(string(b)))
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != 503 {
		t.Errorf("unconfigured login = %d, want 503", w.Code)
	}
}

func TestPoolBrowse(t *testing.T) {
	s := newTestServer(t, "admin", "pw")
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "backup"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/pool/browse?path="+dir, nil)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("browse = %d: %s", w.Code, w.Body.String())
	}
	var p struct {
		Path   string `json:"path"`
		Parent string `json:"parent"`
		Dirs   []struct {
			Name  string `json:"name"`
			Path  string `json:"path"`
			Free  int64  `json:"free"`
			Total int64  `json:"total"`
		} `json:"dirs"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Dirs) != 1 || p.Dirs[0].Name != "backup" {
		t.Errorf("dirs = %+v, want exactly [backup]", p.Dirs)
	}
	if p.Path != dir {
		t.Errorf("path = %q, want %q", p.Path, dir)
	}
}

func TestPoolBrowseNotADir(t *testing.T) {
	s := newTestServer(t, "admin", "pw")
	req := httptest.NewRequest("GET", "/api/pool/browse?path=/no/such/dir", nil)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != 404 {
		t.Errorf("missing dir = %d, want 404", w.Code)
	}
}
