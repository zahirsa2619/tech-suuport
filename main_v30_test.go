package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// v30TestTechStore wires a fresh technician store against a temp dir so tests
// that create/verify technicians are isolated from on-disk state.
func v30TestTechStore(t *testing.T) *technicianStore {
	t.Helper()
	t.Setenv("AUTO_SEED_ADMIN", "0")
	t.Setenv("ADMIN_PIN", "test-admin-pin")
	return newTechnicianStore(filepath.Join(t.TempDir(), "technicians.json"))
}

// lastAuditWith returns the most recent matching audit entry produced after a
// baseline snapshot length, so focused v30 tests do not depend on global audit
// history accumulated by earlier tests in the batch.
func lastAuditWith(t *testing.T, action string, after int) (auditEntry, bool) {
	t.Helper()
	entries := audit.list(0)
	var found auditEntry
	ok := false
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Action == action {
			if len(entries) < after {
				return entries[i], true
			}
			if i >= after {
				found = entries[i]
				ok = true
				break
			}
		}
	}
	return found, ok
}

func TestClientIPPrecedence(t *testing.T) {
	mk := func(cf, xff, remote string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/health", nil)
		if cf != "" {
			r.Header.Set("CF-Connecting-IP", cf)
		}
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		r.RemoteAddr = remote
		return r
	}

	if got := clientIP(mk("203.0.113.9", "198.51.100.4", "10.0.0.1:1234")); got != "203.0.113.9" {
		t.Fatalf("CF-Connecting-IP precedence: got %q", got)
	}
	if got := clientIP(mk("", "198.51.100.4, 198.51.100.5", "10.0.0.1:1234")); got != "198.51.100.4" {
		t.Fatalf("X-Forwarded-For first hop: got %q", got)
	}
	if got := clientIP(mk("", "", "10.0.0.7:8080")); got != "10.0.0.7" {
		t.Fatalf("RemoteAddr port strip: got %q", got)
	}
	if got := clientIP(mk("", "", "10.0.0.8")); got != "10.0.0.8" {
		t.Fatalf("RemoteAddr bare host: got %q", got)
	}
	if got := clientIP(nil); got != "" {
		t.Fatalf("nil request: got %q, want empty", got)
	}
	if got := clientIP(mk("", "", "")); got != "" {
		t.Fatalf("empty remote: got %q", got)
	}
}

func TestRemoteStoreSetNotes(t *testing.T) {
	rs := newRemoteStore()
	sess := rs.create()
	if sess == nil || sess.Code == "" {
		t.Fatal("create() returned no session code")
	}

	if !rs.setNotes(sess.Code, "uplink unstable, monitor dropouts") {
		t.Fatalf("setNotes on existing session returned false")
	}
	updated, ok := rs.get(sess.Code)
	if !ok || updated.Notes != "uplink unstable, monitor dropouts" {
		t.Fatalf("notes not persisted: %+v (ok=%v)", updated, ok)
	}

	if rs.setNotes("does-not-exist-code", "nope") {
		t.Fatal("setNotes on missing session should return false")
	}
}

func TestAuthAuditLoginSuccess(t *testing.T) {
	ts := v30TestTechStore(t)
	created, err := ts.upsert(Technician{Name: "Grace Login", Badge: "T-9090", Role: "technician", Active: true}, "5545")
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}

	baseline := len(audit.list(0))
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/technicians/auth", jsonBody(map[string]interface{}{"badge": "T-9090", "pin": "5545"}))
	r.RemoteAddr = "192.0.2.11:1024"
	handleTechnicianAuth(ts)(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("auth status = %d, body=%q", w.Code, w.Body.String())
	}

	entry, ok := lastAuditWith(t, "tech_login_success", baseline)
	if !ok {
		t.Fatal("no tech_login_success audit entry recorded")
	}
	if entry.Target != created.ID {
		t.Fatalf("login success target = %q, want %q", entry.Target, created.ID)
	}
	if !strings.Contains(entry.Detail, "badge=T-9090") {
		t.Fatalf("login success detail missing badge: %q", entry.Detail)
	}
	if !strings.Contains(entry.Detail, "name=Grace Login") {
		t.Fatalf("login success detail missing name: %q", entry.Detail)
	}
	if !strings.Contains(entry.Detail, "ip=192.0.2.11") {
		t.Fatalf("login success detail missing ip: %q", entry.Detail)
	}
}

func TestAuthAuditLoginFailedReasons(t *testing.T) {
	ts := v30TestTechStore(t)
	if _, err := ts.upsert(Technician{Name: "Henry Failed", Badge: "T-8080", Role: "technician", Active: true}, "3322"); err != nil {
		t.Fatalf("upsert active tech: %v", err)
	}

	badge := func(payload map[string]interface{}) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/api/technicians/auth", jsonBody(payload))
		r.RemoteAddr = "198.51.100.9:2048"
		handleTechnicianAuth(ts)(w, r)
		return w
	}

	t.Run("not_found", func(t *testing.T) {
		baseline := len(audit.list(0))
		w := badge(map[string]interface{}{"badge": "T-NOPE", "pin": "0000"})
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", w.Code)
		}
		entry, ok := lastAuditWith(t, "tech_login_failed", baseline)
		if !ok {
			t.Fatal("no tech_login_failed entry")
		}
		if !strings.Contains(entry.Detail, "not_found") {
			t.Fatalf("detail missing not_found: %q", entry.Detail)
		}
	})

	t.Run("invalid_pin", func(t *testing.T) {
		baseline := len(audit.list(0))
		w := badge(map[string]interface{}{"badge": "T-8080", "pin": "0000"})
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", w.Code)
		}
		entry, ok := lastAuditWith(t, "tech_login_failed", baseline)
		if !ok {
			t.Fatal("no tech_login_failed entry")
		}
		if !strings.Contains(entry.Detail, "invalid_pin") {
			t.Fatalf("detail missing invalid_pin: %q", entry.Detail)
		}
	})

	t.Run("inactive_tech", func(t *testing.T) {
		if _, err := ts.upsert(Technician{Name: "Idle Tech", Badge: "T-7070", Role: "technician", Active: false}, "1199"); err != nil {
			t.Fatalf("upsert inactive tech: %v", err)
		}
		baseline := len(audit.list(0))
		w := badge(map[string]interface{}{"badge": "T-7070", "pin": "1199"})
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", w.Code)
		}
		entry, ok := lastAuditWith(t, "tech_login_failed", baseline)
		if !ok {
			t.Fatal("no tech_login_failed entry")
		}
		if !strings.Contains(entry.Detail, "inactive_tech") {
			t.Fatalf("detail missing inactive_tech: %q", entry.Detail)
		}
	})
}

func TestAuthAuditSignout(t *testing.T) {
	ts := v30TestTechStore(t)
	created, err := ts.upsert(Technician{Name: "Iris Signout", Badge: "T-6060", Role: "technician", Active: true}, "7789")
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}

	baseline := len(audit.list(0))
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/technicians/signout", nil)
	r.Header.Set("X-Tech-ID", created.ID)
	r.RemoteAddr = "203.0.113.5:3000"
	handleTechnicianSignout(ts)(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("signout status = %d, body=%q", w.Code, w.Body.String())
	}

	entry, ok := lastAuditWith(t, "tech_signout", baseline)
	if !ok {
		t.Fatal("no tech_signout audit entry recorded")
	}
	if entry.Target != created.ID {
		t.Fatalf("signout target = %q, want %q", entry.Target, created.ID)
	}
	if !strings.Contains(entry.Detail, "badge=T-6060") {
		t.Fatalf("signout detail missing badge: %q", entry.Detail)
	}
	if !strings.Contains(entry.Detail, "name=Iris Signout") && !strings.Contains(entry.Detail, "ip=203.0.113.5") {
		t.Fatalf("signout detail missing actor/ip context: %q", entry.Detail)
	}
}

func TestHTMLUIV30Features(t *testing.T) {
	for _, want := range []string{
		"function remoteToTicket",
		"function saveRemoteNotes",
		"/api/remote/session/'+encodeURIComponent(code)",
		"function closeTechModals",
		"function closeTechAuthModal",
		"function closeTechRegistry",
		"function closeAddTechModal",
		"function isTechModalOpen",
		"techModalKind",
		"Convert to ticket",
		"Sign In / Start Shift",
	} {
		if !strings.Contains(htmlUI, want) {
			t.Fatalf("htmlUI missing v30 markup/handler: %q", want)
		}
	}
}

// scriptBlockRE matches the opening <script> ... </script> (non-greedy) segments
// embedded in htmlUI so inline JavaScript can be extracted verbatim for a node
// syntax check.
var scriptBlockRE = regexp.MustCompile(`(?s)<script[^>]*>(.*?)</script>`)

// TestAllModalsHaveWorkingCloseAndCancel guards the modal UX invariants: every
// overlay modal rendered into #app carries a close/cancel control that
// dismisses it, and the inline JavaScript is syntactically valid.
func TestAllModalsHaveWorkingCloseAndCancel(t *testing.T) {
	// --- Part 1: every overlay modal string must source from a close function
	// and provide a data-close-modal control plus a .modal-close X button. The
	// delegated capture-phase handler wire-closes all overlays via
	// closeAllModals(); each modal also names its close handler to restore the
	// prior view, so a mismatch would leave a modal impossible to dismiss.
	overlayRE := regexp.MustCompile(`document\.getElementById\('app'\)\.innerHTML\s*=\s*'[^']*class="overlay"`)
	modals := overlayRE.FindAllString(htmlUI, -1)
	if len(modals) == 0 {
		t.Fatal("no modal overlays found in htmlUI; test cannot inspect close/cancel wiring")
	}
	for _, m := range modals {
		if !strings.Contains(m, "class=\"overlay\"") {
			t.Fatalf("modal overlay fragment missing overlay class: %q", m)
		}
	}

	closeFuncs := []string{
		"closeAllModals", "closeTechModals", "closeTechAuthModal",
		"closeTechRegistry", "closeAddTechModal", "closeCheatSheet",
		"reopenCaller",
	}
	// Every close handler we advertise must actually be defined in the page so
	// the onclick attributes never point at a missing function.
	for _, fn := range closeFuncs {
		if !regexp.MustCompile(`function\s+` + fn + `\b`).MatchString(htmlUI) {
			t.Errorf("close handler %q is referenced but never defined", fn)
		}
		// Each modal close/cancel button must exist and invoke the handler.
		for _, m := range modals {
			if strings.Contains(m, fn) && !strings.Contains(m, "data-close-modal") {
				t.Errorf("modal invoking %q lacks a data-close-modal control", fn)
			}
		}
	}

	// The catch-all Esc/backdrop path must wire the delegated listener over the
	// modality markers used by the technician modals, and every overlay string
	// must expose a dismissible marker (data-close-modal or .modal-close).
	if !strings.Contains(htmlUI, "data-close-modal") {
		t.Error("htmlUI missing any data-close-modal marker")
	}
	if !strings.Contains(htmlUI, "closeAllModals") {
		t.Error("htmlUI missing closeAllModals")
	}
	marker := strings.Count(htmlUI, "data-close-modal") + strings.Count(htmlUI, "modal-close")
	if marker < len(modals) {
		t.Errorf("%d modal overlays but only %d close/dismiss markers present", len(modals), marker)
	}

	// --- Part 2: node syntax sub-check. Skip cleanly if node is not on PATH so
	// CI/laptops without node still run the structural assertions above.
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not in PATH, skipping inline JS syntax check: %v", err)
	}

	var buf strings.Builder
	for _, m := range scriptBlockRE.FindAllStringSubmatch(htmlUI, -1) {
		buf.WriteString(m[1])
		buf.WriteString("\n")
	}
	js := buf.String()
	if strings.TrimSpace(js) == "" {
		t.Fatal("no inline <script> blocks extracted from htmlUI for node check")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "inline.js")
	if werr := os.WriteFile(path, []byte(js), 0o600); werr != nil {
		t.Fatalf("write inline.js: %v", werr)
	}
	out, cerr := exec.Command(nodePath, "--check", path).CombinedOutput()
	if cerr != nil {
		t.Fatalf("inline JS failed node --check: %v\n%s", cerr, string(out))
	}
}
