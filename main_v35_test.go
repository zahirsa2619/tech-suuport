package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// v35TestStores wires a fresh technician store against a temp dir with a stable
// ADMIN_PIN so the login/session tests authorise cleanly.
func v35TestStores(t *testing.T) *technicianStore {
	t.Helper()
	t.Setenv("AUTO_SEED_ADMIN", "0")
	t.Setenv("ADMIN_PIN", "test-admin-pin")
	return newTechnicianStore(filepath.Join(t.TempDir(), "technicians.json"))
}

func TestV35DefaultAdminSeeding(t *testing.T) {
	// Leave AUTO_SEED_ADMIN unset so the default seeding behaviour triggers on a
	// fresh, empty store, and use a distinctive ADMIN_PIN to prove it flows into
	// the seeded admin's password.
	t.Setenv("ADMIN_PIN", "9876")
	ts := newTechnicianStore(filepath.Join(t.TempDir(), "technicians.json"))

	admin, ok := ts.findByUsername("admin")
	if !ok {
		t.Fatal("seeded admin not found by username 'admin'")
	}
	if admin.Role != "admin" {
		t.Fatalf("seeded admin role = %q, want admin", admin.Role)
	}
	if admin.ExpertiseLevel != "Admin" {
		t.Fatalf("seeded admin expertise_level = %q, want Admin", admin.ExpertiseLevel)
	}
	if admin.PasswordHash == "" {
		t.Fatal("seeded admin missing password_hash")
	}
	if !verifyPassword("9876", admin.PasswordHash) {
		t.Fatal("seeded admin password hash does not verify against ADMIN_PIN")
	}
	if verifyPassword("wrong", admin.PasswordHash) {
		t.Fatal("seeded admin password hash verifies against an incorrect password")
	}
}

func TestV35LegacyMigrationDerivesUsernameAndPassword(t *testing.T) {
	// Simulate a legacy record (no username / password_hash) and confirm the
	// migration derives a username and seeds a usable password on load.
	dir := t.TempDir()
	p := filepath.Join(dir, "technicians.json")
	data, _ := json.Marshal([]Technician{{
		ID: "tech-legacy", Name: "Zahir Shah", Badge: "T-0001", Role: "technician", Active: true,
	}})
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatalf("write legacy: %v", err)
	}
	t.Setenv("ADMIN_PIN", "5544")
	ts := newTechnicianStore(p)
	tech, ok := ts.get("tech-legacy")
	if !ok {
		t.Fatal("legacy technician not loaded")
	}
	if tech.Username == "" {
		t.Fatal("legacy record did not derive a username")
	}
	if tech.PasswordHash == "" {
		t.Fatal("legacy record did not seed a password hash")
	}
	if !verifyPassword("5544", tech.PasswordHash) {
		t.Fatal("migrated password does not verify against ADMIN_PIN")
	}
	if tech.ExpertiseLevel == "" {
		t.Fatal("legacy record did not derive an expertise_level")
	}
}

func TestV35AdminRegistersTechniciansWithCredentialsLevels(t *testing.T) {
	ts := v35TestStores(t)
	// The default ADMIN_PIN authorises the admin gate for the test request.
	adminPIN := adminPIN()

	cases := []struct {
		username    string
		name        string
		role        string
		level       string
		specialties []string
	}{
		{"alice.l1", "Alice L1", "technician", "L1", []string{"Windows"}},
		{"bob.l2", "Bob L2", "technician", "L2", []string{"Networking", "WiFi"}},
		{"carol.l3", "Carol L3", "technician", "L3", []string{"Cloud"}},
	}
	for _, c := range cases {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/technicians", jsonBody(map[string]interface{}{
			"name": c.name, "badge": "T-" + strings.ToUpper(strings.Split(c.username, ".")[0]),
			"username": c.username, "password": "pw-" + c.username,
			"role": c.role, "expertise_level": c.level, "specialties": c.specialties,
		}))
		r.Header.Set("X-Admin-PIN", adminPIN)
		handleUpsertTechnician(ts)(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("register %s status = %d, body=%q", c.username, w.Code, w.Body.String())
		}
		var resp struct {
			OK         bool `json:"ok"`
			Technician struct {
				ID             string   `json:"id"`
				Username       string   `json:"username"`
				PasswordHash   string   `json:"password_hash"`
				ExpertiseLevel string   `json:"expertise_level"`
				Specialties    []string `json:"specialties"`
				Role           string   `json:"role"`
			} `json:"technician"`
		}
		decodeJSON(t, w, &resp)
		if !resp.OK {
			t.Fatalf("register %s ok=false", c.username)
		}
		if resp.Technician.Username != c.username {
			t.Fatalf("%s username = %q", c.username, resp.Technician.Username)
		}
		if resp.Technician.PasswordHash != "" {
			t.Fatalf("%s response leaked password_hash %q", c.username, resp.Technician.PasswordHash)
		}
		if resp.Technician.ExpertiseLevel != c.level {
			t.Fatalf("%s level = %q, want %q", c.username, resp.Technician.ExpertiseLevel, c.level)
		}
		if len(resp.Technician.Specialties) != len(c.specialties) {
			t.Fatalf("%s specialties = %v", c.username, resp.Technician.Specialties)
		}
		// The stored record must actually hold a verified password.
		got, _ := ts.get(resp.Technician.ID)
		if !verifyPassword("pw-"+c.username, got.PasswordHash) {
			t.Fatalf("%s stored password does not verify", c.username)
		}
	}
	if n := len(ts.list()); n != 3 {
		t.Fatalf("registered technician count = %d, want 3", n)
	}
}

func TestV35LoginSuccessWrongPasswordInactiveMeLogout(t *testing.T) {
	ts := v35TestStores(t)
	adminPIN := adminPIN()

	// Register an active technician via the admin gate.
	reg := httptest.NewRecorder()
	rr := httptest.NewRequest(http.MethodPost, "/api/technicians", jsonBody(map[string]interface{}{
		"name": "Dana Active", "badge": "T-5001", "username": "dana", "password": "correct-pw",
		"role": "technician", "expertise_level": "L2",
	}))
	rr.Header.Set("X-Admin-PIN", adminPIN)
	handleUpsertTechnician(ts)(reg, rr)
	if reg.Code != http.StatusOK {
		t.Fatalf("register: %d %s", reg.Code, reg.Body.String())
	}
	var regResp struct {
		OK         bool   `json:"ok"`
		ID         string `json:"-"`
		Technician struct {
			ID string `json:"id"`
		} `json:"technician"`
	}
	decodeJSON(t, reg, &regResp)

	// Register an inactive technician.
	regI := httptest.NewRecorder()
	ri := httptest.NewRequest(http.MethodPost, "/api/technicians", jsonBody(map[string]interface{}{
		"name": "Idle Inactive", "badge": "T-5002", "username": "idle", "password": "idle-pw",
		"role": "technician", "expertise_level": "L1", "active": false,
	}))
	ri.Header.Set("X-Admin-PIN", adminPIN)
	handleUpsertTechnician(ts)(regI, ri)

	// Wrong password → 401.
	bad := loginReq(t, ts, "dana", "wrong-pw", "192.0.2.21:1000")
	if bad.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password status = %d, want 401", bad.Code)
	}

	// Inactive user → 403.
	inact := loginReq(t, ts, "idle", "idle-pw", "192.0.2.22:1000")
	if inact.Code != http.StatusForbidden {
		t.Fatalf("inactive status = %d, want 403", inact.Code)
	}

	// Successful login → token + user.
	baseline := len(audit.list(0))
	good := loginReq(t, ts, "dana", "correct-pw", "192.0.2.23:1000")
	if good.Code != http.StatusOK {
		t.Fatalf("login status = %d, body=%q", good.Code, good.Body.String())
	}
	var login struct {
		OK    bool   `json:"ok"`
		Token string `json:"token"`
		User  struct {
			ID             string `json:"id"`
			Username       string `json:"username"`
			Role           string `json:"role"`
			ExpertiseLevel string `json:"expertise_level"`
		} `json:"user"`
	}
	decodeJSON(t, good, &login)
	if !login.OK || login.Token == "" {
		t.Fatalf("login ok=%v token=%q", login.OK, login.Token)
	}
	if login.User.Username != "dana" || login.User.Role != "technician" || login.User.ExpertiseLevel != "L2" {
		t.Fatalf("login user = %+v", login.User)
	}
	// Audit success entry.
	if entry, ok := lastAuditWith(t, "tech_login_success", baseline); !ok {
		t.Fatal("no tech_login_success audit entry")
	} else if !strings.Contains(entry.Detail, "ip=192.0.2.23") {
		t.Fatalf("login success detail missing ip: %q", entry.Detail)
	}

	// GET /api/auth/me with the session token.
	me := httptest.NewRecorder()
	mr := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	mr.Header.Set("X-Session-Token", login.Token)
	handleMe(ts)(me, mr)
	if me.Code != http.StatusOK {
		t.Fatalf("me status = %d, body=%q", me.Code, me.Body.String())
	}
	var meResp struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	decodeJSON(t, me, &meResp)
	if meResp.User.ID != login.User.ID {
		t.Fatalf("me user id = %q, want %q", meResp.User.ID, login.User.ID)
	}

	// /api/auth/me with an expired/missing token → 401.
	meBad := httptest.NewRecorder()
	mbr := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	handleMe(ts)(meBad, mbr)
	if meBad.Code != http.StatusUnauthorized {
		t.Fatalf("me missing token status = %d, want 401", meBad.Code)
	}

	// Logout invalidates the token and records tech_signout.
	baseline2 := len(audit.list(0))
	lo := httptest.NewRecorder()
	lr := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	lr.Header.Set("X-Session-Token", login.Token)
	lr.RemoteAddr = "192.0.2.24:1000"
	handleLogout(ts)(lo, lr)
	if lo.Code != http.StatusOK {
		t.Fatalf("logout status = %d", lo.Code)
	}
	if entry, ok := lastAuditWith(t, "tech_signout", baseline2); !ok {
		t.Fatal("no tech_signout audit entry after logout")
	} else if !strings.Contains(entry.Detail, "192.0.2.24") {
		t.Fatalf("signout detail missing ip: %q", entry.Detail)
	}
	// The token must now be invalidated.
	if _, ok := validSession(login.Token); ok {
		t.Fatal("session token still valid after logout")
	}
	meAfter := httptest.NewRecorder()
	mar := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	mar.Header.Set("X-Session-Token", login.Token)
	handleMe(ts)(meAfter, mar)
	if meAfter.Code != http.StatusUnauthorized {
		t.Fatalf("me after logout status = %d, want 401", meAfter.Code)
	}
}

func loginReq(t *testing.T, ts *technicianStore, user, pw, remote string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login", jsonBody(map[string]interface{}{
		"username": user, "password": pw,
	}))
	r.RemoteAddr = remote
	handleLogin(ts)(w, r)
	return w
}

func TestV35TechniciansNeverLeakPasswordHash(t *testing.T) {
	ts := v35TestStores(t)
	adminPIN := adminPIN()
	if _, err := ts.upsert(Technician{
		Name: "Never Leak", Badge: "T-7777", Username: "leak", Role: "technician",
		ExpertiseLevel: "L2", Specialties: []string{"Cloud"}, Active: true,
	}, "1234"); err != nil {
		t.Fatalf("seed via upsert: %v", err)
	}

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/technicians", nil)
	r.Header.Set("X-Admin-PIN", adminPIN)
	handleListTechnicians(ts)(w, r)
	if body := w.Body.String(); strings.Contains(body, "password_hash") || strings.Contains(body, "pin_hash") {
		t.Fatalf("GET /api/technicians leaked credential field:\n%s", body)
	}
	var resp struct {
		Technicians []Technician `json:"technicians"`
	}
	decodeJSON(t, w, &resp)
	for _, tech := range resp.Technicians {
		if tech.PasswordHash != "" || tech.PINHash != "" {
			t.Fatalf("sanitised technician leaked hash: %+v", tech)
		}
	}
}

func TestV35LoginGateAndNoLiteralBackticks(t *testing.T) {
	if !strings.Contains(htmlUI, "id=\"login-screen\"") {
		t.Fatal("htmlUI missing #login-screen login gate")
	}
	if !strings.Contains(htmlUI, "ZAHIR IT Support Centre") {
		t.Fatal("htmlUI missing brand heading on login gate")
	}
	if !strings.Contains(htmlUI, "TS @by Zahir Shah") {
		t.Fatal("htmlUI missing TS @by Zahir Shah footer")
	}
	if !strings.Contains(htmlUI, "function doLogin") {
		t.Fatal("htmlUI missing doLogin handler")
	}
	// The requirement fixes: never use a literal backtick inside the htmlUI raw
	// string literal; template literals must be built with String.fromCharCode(96).
	if strings.Contains(htmlUI, "TS template `") {
		t.Fatal("htmlUI contains a literal backtick")
	}
	// Verify no raw backtick appears between the htmlUI open and close delimiters.
	start := strings.Index(htmlUI, "<!DOCTYPE html>")
	end := strings.LastIndex(htmlUI, "</html>")
	if start < 0 || end < 0 {
		t.Fatal("cannot locate htmlUI bounds")
	}
	if strings.Contains(htmlUI[start:end], "`") {
		t.Fatal("htmlUI body contains a literal backtick (must use String.fromCharCode(96))")
	}
	if !strings.Contains(htmlUI, "String.fromCharCode(96)") {
		t.Skip("String.fromCharCode(96) not found; no template-literal rollout in this build")
	}
}

func TestV35SessionGatedProtectedRoutes(t *testing.T) {
	// The reconciliation / reports / audit handlers are wrapped with requireSession
	// in the mux. Verify the helper rejects a missing token and accepts a real one.
	// A live session authorises the gate.
	tok := grantSession(Technician{ID: "tech-admin", Role: "admin"})
	h := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/reconciliation", nil)
	r.Header.Set("X-Session-Token", tok)
	if !requireSession(h, r) {
		t.Fatal("requireSession rejected a valid session token")
	}

	// A missing/invalid token must be rejected.
	h2 := httptest.NewRecorder()
	r2 := httptest.NewRequest(http.MethodGet, "/api/reconciliation", nil)
	if requireSession(h2, r2) {
		t.Fatal("requireSession accepted a request with no token")
	}
	if h2.Code != http.StatusUnauthorized {
		t.Fatalf("missing-token status = %d, want 401", h2.Code)
	}
}
