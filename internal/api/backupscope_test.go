package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestBackupScopeEndpoints covers the v0.5.13 backup-scope flow:
// an unconfigured nut defaults to the whole system, an admin can
// narrow it to specific folders/files, and the nut's own config
// endpoint serves that choice (plus the Shell's pool excludes).
func TestBackupScopeEndpoints(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	postJSON(t, s, "/api/setup", `{"shell_name":"S","admin_user":"a","password":"Longenough1x","pool":"`+pool+`"}`, "")
	admin := loginToken(t, s, "a", "Longenough1x")

	code, body := postJSON(t, s, "/api/machines/enroll", `{"name":"Scope Nut","os":"linux"}`, admin)
	if code != http.StatusOK {
		t.Fatalf("enroll: %d %s", code, body)
	}
	var en map[string]string
	json.Unmarshal([]byte(body), &en)
	tok, id := en["token"], en["id"]
	if tok == "" || id == "" {
		t.Fatalf("enroll response missing id/token: %s", body)
	}

	// 1. Default: the nut backs up the whole system.
	code, body = do(t, s, "GET", "/api/machines/config", "", tok)
	if code != http.StatusOK {
		t.Fatalf("nut config: %d %s", code, body)
	}
	var cfg map[string]any
	json.Unmarshal([]byte(body), &cfg)
	if cfg["mode"] != "whole" || cfg["configured"] != false || cfg["machine"] != id {
		t.Fatalf("default scope: want whole/unconfigured for %s, got %s", id, body)
	}
	if _, ok := cfg["excludes"].([]any); !ok {
		t.Fatalf("nut config missing excludes list: %s", body)
	}

	// 2. The nut endpoint is nut-only: an admin session gets 401.
	if code, _ = do(t, s, "GET", "/api/machines/config", "", admin); code != http.StatusUnauthorized {
		t.Fatalf("admin on nut endpoint: want 401, got %d", code)
	}

	// 3. Admin narrows the nut to specific folders/files.
	r := httptestPut(t, s, "PUT", "/api/machines/"+id+"/scope",
		`{"mode":"paths","paths":[" /home/you/docs ","","/home/you/docs","/etc/peanut.conf"]}`, admin)
	if r.code != http.StatusOK || !r.ok {
		t.Fatalf("PUT scope: %d %s", r.code, r.body)
	}
	// Normalisation: trimmed, deduped, empties dropped.
	var put struct {
		Mode  string   `json:"mode"`
		Paths []string `json:"paths"`
	}
	json.Unmarshal([]byte(r.body), &put)
	if put.Mode != "paths" || len(put.Paths) != 2 || put.Paths[0] != "/home/you/docs" || put.Paths[1] != "/etc/peanut.conf" {
		t.Fatalf("scope not normalised: %s", r.body)
	}

	// 4. The nut now sees the configured scope.
	code, body = do(t, s, "GET", "/api/machines/config", "", tok)
	if code != http.StatusOK {
		t.Fatalf("nut config after scope: %d %s", code, body)
	}
	json.Unmarshal([]byte(body), &cfg)
	if cfg["mode"] != "paths" || cfg["configured"] != true {
		t.Fatalf("nut config after scope: %s", body)
	}
	paths, _ := cfg["paths"].([]any)
	if len(paths) != 2 {
		t.Fatalf("nut config paths: %s", body)
	}

	// 5. The admin view agrees.
	code, body = do(t, s, "GET", "/api/machines/"+id+"/scope", "", admin)
	if code != http.StatusOK || !strings.Contains(body, `"configured":true`) {
		t.Fatalf("admin scope view: %d %s", code, body)
	}

	// 6. The machines list carries the scope (the dashboard reads it).
	code, body = do(t, s, "GET", "/api/machines", "", admin)
	if code != http.StatusOK {
		t.Fatalf("machines: %d %s", code, body)
	}
	var list []struct {
		ID    string `json:"id"`
		Scope struct {
			Mode  string   `json:"mode"`
			Paths []string `json:"paths"`
		} `json:"scope"`
	}
	json.Unmarshal([]byte(body), &list)
	if len(list) != 1 || list[0].Scope.Mode != "paths" || len(list[0].Scope.Paths) != 2 {
		t.Fatalf("machines list scope: %s", body)
	}

	// 7. Bad input is rejected, not stored.
	for _, bad := range []string{
		`{"mode":"bogus"}`,
		`{"mode":"paths","paths":[]}`,
		`{"mode":"paths","paths":["","  "]}`,
		`{"mode":"paths","paths":["` + strings.Repeat("x", scopeMaxPathLen+1) + `"]}`,
	} {
		if r := httptestPut(t, s, "PUT", "/api/machines/"+id+"/scope", bad, admin); r.code != http.StatusBadRequest {
			t.Fatalf("bad scope %s: want 400, got %d %s", bad[:40], r.code, r.body)
		}
	}

	// 8. Back to whole system: paths clear, nut sees the default.
	r = httptestPut(t, s, "PUT", "/api/machines/"+id+"/scope", `{"mode":"whole"}`, admin)
	if r.code != http.StatusOK {
		t.Fatalf("PUT whole: %d %s", r.code, r.body)
	}
	code, body = do(t, s, "GET", "/api/machines/config", "", tok)
	json.Unmarshal([]byte(body), &cfg)
	if cfg["mode"] != "whole" || cfg["paths"] != nil {
		t.Fatalf("after whole: %s", body)
	}

	// 9. Unknown machine -> 404.
	if r := httptestPut(t, s, "PUT", "/api/machines/nope/scope", `{"mode":"whole"}`, admin); r.code != http.StatusNotFound {
		t.Fatalf("unknown machine: want 404, got %d", r.code)
	}
}

// TestScopeDocParsing covers the stored-JSON decode path: "" and
// garbage fall back to the whole-system default.
func TestScopeDocParsing(t *testing.T) {
	for _, stored := range []string{"", "  ", "not json", `{"mode":"weird"}`, `{"mode":"paths","paths":"notalistanymore"}`} {
		d := parseScopeDoc(stored)
		if d.Mode != scopeModeWhole || d.Paths != nil {
			t.Errorf("parseScopeDoc(%q) = %+v, want whole", stored, d)
		}
	}
	d := parseScopeDoc(`{"mode":"paths","paths":["/home"]}`)
	if d.Mode != scopeModePaths || len(d.Paths) != 1 || d.Paths[0] != "/home" {
		t.Errorf("parseScopeDoc paths = %+v", d)
	}
	// whole mode drops any stale paths.
	d = parseScopeDoc(`{"mode":"whole","paths":["/home"]}`)
	if d.Mode != scopeModeWhole || d.Paths != nil {
		t.Errorf("parseScopeDoc whole = %+v", d)
	}
}

// TestValidateScopeLimits bounds the list.
func TestValidateScopeLimits(t *testing.T) {
	many := make([]string, scopeMaxPaths+1)
	for i := range many {
		many[i] = "/p" + string(rune('a'+i%26)) + strings.Repeat("x", i%7)
	}
	// ensure uniqueness for the count test
	seen := map[string]bool{}
	uniq := many[:0]
	for _, p := range many {
		if !seen[p] {
			seen[p] = true
			uniq = append(uniq, p)
		}
	}
	for len(uniq) <= scopeMaxPaths {
		uniq = append(uniq, "/more/"+strings.Repeat("q", len(uniq)))
	}
	if _, err := validateScopeDoc("paths", uniq); err == nil {
		t.Error("want error for > max paths")
	}
	if d, err := validateScopeDoc(" PATHS ", []string{"/a", "/a", "/b"}); err != nil || d.Mode != scopeModePaths || len(d.Paths) != 2 {
		t.Errorf("normalisation: %+v %v", d, err)
	}
	if _, err := validateScopeDoc("whole", []string{"/a"}); err != nil {
		t.Errorf("whole with stray paths should be fine: %v", err)
	}
}

type putResult struct {
	code int
	body string
	ok   bool
}

func httptestPut(t *testing.T, s *Server, method, path, body, token string) putResult {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	b, _ := io.ReadAll(w.Result().Body)
	res := putResult{code: w.Code, body: string(b)}
	var m map[string]any
	if json.Unmarshal(b, &m) == nil {
		res.ok, _ = m["ok"].(bool)
	}
	return res
}
