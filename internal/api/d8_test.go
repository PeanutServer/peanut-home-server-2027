package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// D8: accounts in the users table, role-gated API, ownership,
// cascades, and the moderation endpoints.

// setupShell runs the wizard and returns the admin session token.
func setupShell(t *testing.T, s *Server, pool string) string {
	t.Helper()
	postJSON(t, s, "/api/setup", `{"shell_name":"S","admin_user":"admin","password":"Longenough1x","pool":"`+pool+`"}`, "")
	return loginToken(t, s, "admin", "Longenough1x")
}

func TestLoginRoleAndMe(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	admin := setupShell(t, s, pool)

	// The wizard's account is an admin; /api/me reflects it.
	code, body := do(t, s, "GET", "/api/me", "", admin)
	if code != http.StatusOK {
		t.Fatalf("me: %d %s", code, body)
	}
	var me map[string]string
	json.Unmarshal([]byte(body), &me)
	if me["user"] != "admin" || me["role"] != "admin" || me["id"] == "" {
		t.Fatalf("me = %v", me)
	}

	// No token -> 401.
	if code, _ = do(t, s, "GET", "/api/me", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("me without token: want 401, got %d", code)
	}

	// A nut's token is not a user session -> 401.
	_, body = postJSON(t, s, "/api/machines/enroll", `{"name":"Me Nut","os":"linux"}`, admin)
	var en map[string]string
	json.Unmarshal([]byte(body), &en)
	if code, _ = do(t, s, "GET", "/api/me", "", en["token"]); code != http.StatusUnauthorized {
		t.Fatalf("me with nut token: want 401, got %d", code)
	}
}

func TestMachinesEndpointGated(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	admin := setupShell(t, s, pool)

	// Anonymous LAN bot: 401 (D8 closed the public fleet list).
	if code, _ := do(t, s, "GET", "/api/machines", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("machines anonymous: want 401, got %d", code)
	}
	// Any logged-in account: 200.
	if code, _ := do(t, s, "GET", "/api/machines", "", admin); code != http.StatusOK {
		t.Fatalf("machines admin: want 200, got %d", code)
	}
	// An enrolled nut's own token: 200.
	_, body := postJSON(t, s, "/api/machines/enroll", `{"name":"Gate Nut","os":"linux"}`, admin)
	var en map[string]string
	json.Unmarshal([]byte(body), &en)
	if code, _ := do(t, s, "GET", "/api/machines", "", en["token"]); code != http.StatusOK {
		t.Fatalf("machines nut token: want 200, got %d", code)
	}
}

func TestUserAdminFlow(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	admin := setupShell(t, s, pool)

	// Create an account.
	code, body := postJSON(t, s, "/api/users", `{"username":"bob","password":"BobsPassword1"}`, admin)
	if code != http.StatusOK {
		t.Fatalf("create user: %d %s", code, body)
	}
	var u map[string]string
	json.Unmarshal([]byte(body), &u)
	bobID := u["id"]
	if bobID == "" || u["role"] != "user" {
		t.Fatalf("created user = %v", u)
	}

	// Duplicate -> 409. Short password -> 400. Bad role -> 400.
	if code, _ = postJSON(t, s, "/api/users", `{"username":"bob","password":"AnotherPass1x"}`, admin); code != http.StatusConflict {
		t.Fatalf("duplicate: want 409, got %d", code)
	}
	if code, _ = postJSON(t, s, "/api/users", `{"username":"x","password":"short"}`, admin); code != http.StatusBadRequest {
		t.Fatalf("short password: want 400, got %d", code)
	}
	if code, _ = postJSON(t, s, "/api/users", `{"username":"x","password":"Longenough1xy","role":"wizard"}`, admin); code != http.StatusBadRequest {
		t.Fatalf("bad role: want 400, got %d", code)
	}

	// The new account can log in and carries role "user".
	tok := loginToken(t, s, "bob", "BobsPassword1")
	code, body = do(t, s, "GET", "/api/me", "", tok)
	if code != http.StatusOK || !strings.Contains(body, `"role":"user"`) {
		t.Fatalf("bob me: %d %s", code, body)
	}

	// User list is admin-only, and shows machine ownership counts.
	if code, _ = do(t, s, "GET", "/api/users", "", tok); code != http.StatusUnauthorized {
		t.Fatalf("users list as user: want 401, got %d", code)
	}
	code, body = do(t, s, "GET", "/api/users", "", admin)
	if code != http.StatusOK {
		t.Fatalf("users list: %d %s", code, body)
	}
	if !strings.Contains(body, `"username":"bob"`) || !strings.Contains(body, `"machines":0`) {
		t.Fatalf("users list missing bob/machines: %s", body)
	}

	// Rename via PATCH.
	req := httptest.NewRequest("PATCH", "/api/users/"+bobID, strings.NewReader(`{"username":"robert"}`))
	req.Header.Set("Authorization", "Bearer "+admin)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("rename: %d %s", w.Code, w.Body.String())
	}
	tok2 := loginToken(t, s, "robert", "BobsPassword1")
	if code, body = do(t, s, "GET", "/api/me", "", tok2); code != http.StatusOK || !strings.Contains(body, `"user":"robert"`) {
		t.Fatalf("me after rename: %d %s", code, body)
	}
}

func TestRolePromotionRetagsLiveSessions(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	admin := setupShell(t, s, pool)

	postJSON(t, s, "/api/users", `{"username":"bob","password":"BobsPassword1"}`, admin)
	bob := loginToken(t, s, "bob", "BobsPassword1")

	// Bob cannot moderate.
	if code, _ := do(t, s, "GET", "/api/users", "", bob); code != http.StatusUnauthorized {
		t.Fatalf("bob users before promotion: want 401, got %d", code)
	}

	// Find bob's id, promote him.
	_, body := do(t, s, "GET", "/api/users", "", admin)
	var users []map[string]any
	json.Unmarshal([]byte(body), &users)
	bobID := ""
	for _, u := range users {
		if u["username"] == "bob" {
			bobID = u["id"].(string)
		}
	}
	if bobID == "" {
		t.Fatal("bob not found in users list")
	}
	req := httptest.NewRequest("PATCH", "/api/users/"+bobID, strings.NewReader(`{"role":"admin"}`))
	req.Header.Set("Authorization", "Bearer "+admin)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("promote: %d %s", w.Code, w.Body.String())
	}

	// Bob's EXISTING session picks up the admin role immediately.
	if code, body := do(t, s, "GET", "/api/users", "", bob); code != http.StatusOK {
		t.Fatalf("bob users after promotion: want 200, got %d %s", code, body)
	}
}

func TestLastAdminGuards(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	admin := setupShell(t, s, pool)

	// The wizard's account is the only admin: demoting or deleting
	// it is refused while it is the last one.
	_, body := do(t, s, "GET", "/api/users", "", admin)
	var users []map[string]any
	json.Unmarshal([]byte(body), &users)
	adminID := users[0]["id"].(string)

	req := httptest.NewRequest("PATCH", "/api/users/"+adminID, strings.NewReader(`{"role":"user"}`))
	req.Header.Set("Authorization", "Bearer "+admin)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "last admin") {
		t.Fatalf("demote last admin: want 400, got %d %s", w.Code, w.Body.String())
	}

	req = httptest.NewRequest("DELETE", "/api/users/"+adminID, nil)
	req.Header.Set("Authorization", "Bearer "+admin)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "last admin") {
		t.Fatalf("delete last admin: want 400, got %d %s", w.Code, w.Body.String())
	}

	// Promote a second admin first; then the original demotes fine.
	postJSON(t, s, "/api/users", `{"username":"root2","password":"Root2Password1","role":"admin"}`, admin)
	req = httptest.NewRequest("PATCH", "/api/users/"+adminID, strings.NewReader(`{"role":"user"}`))
	req.Header.Set("Authorization", "Bearer "+admin)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("demote with second admin: want 200, got %d %s", w.Code, w.Body.String())
	}
}

func TestPasswordRotationKillsSessions(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	admin := setupShell(t, s, pool)

	postJSON(t, s, "/api/users", `{"username":"bob","password":"BobsPassword1"}`, admin)
	bob := loginToken(t, s, "bob", "BobsPassword1")
	if code, _ := do(t, s, "GET", "/api/me", "", bob); code != http.StatusOK {
		t.Fatalf("bob me: %d", code)
	}

	// Admin rotates bob's password.
	_, body := do(t, s, "GET", "/api/users", "", admin)
	var users []map[string]any
	json.Unmarshal([]byte(body), &users)
	bobID := ""
	for _, u := range users {
		if u["username"] == "bob" {
			bobID = u["id"].(string)
		}
	}
	req := httptest.NewRequest("PATCH", "/api/users/"+bobID, strings.NewReader(`{"password":"NewBobPass12x"}`))
	req.Header.Set("Authorization", "Bearer "+admin)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("rotate: %d %s", w.Code, w.Body.String())
	}

	// The leaked old token is dead; the new password works.
	if code, _ := do(t, s, "GET", "/api/me", "", bob); code != http.StatusUnauthorized {
		t.Fatalf("old session after rotation: want 401, got %d", code)
	}
	if code, _ := do(t, s, "GET", "/api/me", "", loginToken(t, s, "bob", "NewBobPass12x")); code != http.StatusOK {
		t.Fatalf("new password: want 200, got %d", code)
	}
}

func TestUserDeleteCascadeAPI(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	admin := setupShell(t, s, pool)

	postJSON(t, s, "/api/users", `{"username":"bob","password":"BobsPassword1"}`, admin)
	bob := loginToken(t, s, "bob", "BobsPassword1")

	// Bob enrolls his own nut while logged in: owner-on-enroll.
	code, body := postJSON(t, s, "/api/machines/enroll", `{"name":"Bob Nut","os":"linux"}`, bob)
	if code != http.StatusOK {
		t.Fatalf("bob enroll: %d %s", code, body)
	}
	var en map[string]string
	json.Unmarshal([]byte(body), &en)
	nutID := en["id"]

	// The fleet list shows the ownership.
	_, body = do(t, s, "GET", "/api/machines", "", admin)
	var machines []map[string]any
	json.Unmarshal([]byte(body), &machines)
	found := false
	for _, m := range machines {
		if m["id"] == nutID {
			found = true
			if m["owner_name"] != "bob" {
				t.Fatalf("owner_name = %v, want bob", m["owner_name"])
			}
		}
	}
	if !found {
		t.Fatal("bob's nut missing from fleet list")
	}

	// Admin deletes bob: cascade takes the nut with him.
	_, body = do(t, s, "GET", "/api/users", "", admin)
	var users2 []map[string]any
	json.Unmarshal([]byte(body), &users2)
	bobID := ""
	for _, u := range users2 {
		if u["username"] == "bob" {
			bobID = u["id"].(string)
		}
	}
	req := httptest.NewRequest("DELETE", "/api/users/"+bobID, nil)
	req.Header.Set("Authorization", "Bearer "+admin)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("delete user: %d %s", w.Code, w.Body.String())
	}

	// Bob's session is dead.
	if code, _ = do(t, s, "GET", "/api/me", "", bob); code != http.StatusUnauthorized {
		t.Fatalf("bob session after delete: want 401, got %d", code)
	}
	// His nut is gone from the fleet.
	_, body = do(t, s, "GET", "/api/machines", "", admin)
	if strings.Contains(body, nutID) {
		t.Fatalf("nut survived user delete: %s", body)
	}
}

func TestMachineModerationAPI(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	admin := setupShell(t, s, pool)

	_, body := postJSON(t, s, "/api/machines/enroll", `{"name":"Temp Nut","os":"linux"}`, admin)
	var en map[string]string
	json.Unmarshal([]byte(body), &en)
	nutID := en["id"]

	// Non-admin cannot moderate.
	req := httptest.NewRequest("PATCH", "/api/machines/"+nutID, strings.NewReader(`{"name":"Hijack"}`))
	req.Header.Set("Authorization", "Bearer "+en["token"])
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("nut rename: want 401, got %d", w.Code)
	}

	// Admin renames.
	req = httptest.NewRequest("PATCH", "/api/machines/"+nutID, strings.NewReader(`{"name":"Renamed Nut"}`))
	req.Header.Set("Authorization", "Bearer "+admin)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("admin rename: %d %s", w.Code, w.Body.String())
	}
	_, body = do(t, s, "GET", "/api/machines", "", admin)
	if !strings.Contains(body, "Renamed Nut") {
		t.Fatalf("rename not reflected: %s", body)
	}

	// Re-assign owner to a bogus user -> 400; to a real user -> 200.
	postJSON(t, s, "/api/users", `{"username":"carol","password":"CarolPassword1"}`, admin)
	_, body = do(t, s, "GET", "/api/users", "", admin)
	var users []map[string]any
	json.Unmarshal([]byte(body), &users)
	carolID := ""
	for _, u := range users {
		if u["username"] == "carol" {
			carolID = u["id"].(string)
		}
	}
	req = httptest.NewRequest("PATCH", "/api/machines/"+nutID, strings.NewReader(`{"owner":"nope"}`))
	req.Header.Set("Authorization", "Bearer "+admin)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bogus owner: want 400, got %d", w.Code)
	}
	req = httptest.NewRequest("PATCH", "/api/machines/"+nutID, strings.NewReader(`{"owner":"`+carolID+`"}`))
	req.Header.Set("Authorization", "Bearer "+admin)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("reassign owner: %d %s", w.Code, w.Body.String())
	}
	_, body = do(t, s, "GET", "/api/machines", "", admin)
	if !strings.Contains(body, `"owner_name":"carol"`) {
		t.Fatalf("owner not reflected: %s", body)
	}

	// Admin deletes the nut.
	req = httptest.NewRequest("DELETE", "/api/machines/"+nutID, nil)
	req.Header.Set("Authorization", "Bearer "+admin)
	w = httptest.NewRecorder()
	s.mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("delete nut: %d %s", w.Code, w.Body.String())
	}
	_, body = do(t, s, "GET", "/api/machines", "", admin)
	if strings.Contains(body, nutID) {
		t.Fatalf("nut survived delete: %s", body)
	}
}

// The 2026-12-31 policy change: mixed case is no longer required. A
// 12+ char password with at least one letter and one digit is valid
// regardless of case; a password with no digit is still rejected.
func TestRelaxedPasswordPolicyAPI(t *testing.T) {
	pool := t.TempDir()
	s, _, _ := newTestServer(t, pool)
	admin := setupShell(t, s, pool)

	// Create with an all-lowercase password: accepted.
	code, body := postJSON(t, s, "/api/users",
		`{"username":"lowcase","password":"alllowercase1234","role":"user"}`, admin)
	if code != http.StatusOK {
		t.Fatalf("create lowcase user: want 200, got %d %s", code, body)
	}
	var created struct {
		ID string `json:"id"`
	}
	json.Unmarshal([]byte(body), &created)
	if created.ID == "" {
		t.Fatalf("create response carries no id: %s", body)
	}
	// That password logs in.
	loginToken(t, s, "lowcase", "alllowercase1234")

	// A password with no digit is still rejected (and says so).
	code, body = postJSON(t, s, "/api/users",
		`{"username":"nodigit","password":"onlylettershere","role":"user"}`, admin)
	if code != http.StatusBadRequest || !strings.Contains(body, "number") {
		t.Fatalf("no-digit password: want 400 about a number, got %d %s", code, body)
	}

	// Resetting to another all-lowercase password via PATCH works.
	code, body = do(t, s, "PATCH", "/api/users/"+created.ID,
		`{"password":"lowercasepass9"}`, admin)
	if code != http.StatusOK {
		t.Fatalf("reset to lowercase password: want 200, got %d %s", code, body)
	}
	loginToken(t, s, "lowcase", "lowercasepass9")
}
