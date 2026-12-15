package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// v33.1 ships admin-protected Delete Playbook (DELETE /api/databank/{id}), a
// one-click Discard Parked Job (✕) in the Command Palette and Active Jobs
// drawer, and the frozen-screen databank dedupe. These tests exercise the
// delete endpoint (auth, missing id, success + audit + cache refresh + token
// auth) and assert the UI edit/delete/discard handlers are present and, when
// node is on PATH, syntactically valid.

// writeTempDatabank chdirs into a fresh temp dir and writes a minimal
// databank.json there so the package-level databankFile const ("databank.json")
// resolves inside the sandbox and the real repo databank is never touched.
func writeTempDatabank(t *testing.T, trees []Tree) {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("ADMIN_PIN", "test-admin-pin")
	data, err := json.MarshalIndent(trees, "", "  ")
	if err != nil {
		t.Fatalf("marshal temp databank: %v", err)
	}
	if err := os.WriteFile("databank.json", data, 0o644); err != nil {
		t.Fatalf("write temp databank: %v", err)
	}
}

func TestVersionV331(t *testing.T) {
	if APP_VERSION != "v36.2" {
		t.Fatalf("APP_VERSION = %q, want %q", APP_VERSION, "v36.2")
	}
	if !strings.Contains(htmlUI, "APP_VERSION") {
		t.Errorf("htmlUI must keep the APP_VERSION placeholder for serve-time substitution")
	}
	for _, m := range []string{
		"Delete Playbook",
		"deleteTree",
		"discardPalJob",
		"discardJob",
		"event.stopPropagation()",
		"✕",
	} {
		if !strings.Contains(htmlUI, m) {
			t.Errorf("htmlUI missing v33.1 marker %q", m)
		}
	}
}

// refreshCacheAndDelete closes over the shared databank cache the same way the
// real server does; the helper chdir + write already put a fresh databank.json
// in the sandbox, so invalidate() forces a rebuild from that file.
func TestDeleteDatabankUnauthorized(t *testing.T) {
	writeTempDatabank(t, []Tree{{ID: "SCREEN-001", Symptom: "frozen"}})
	databankCache.invalidate()

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/api/databank/SCREEN-001", nil)
	handleDeleteDatabank(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized delete returned %d, want %d", w.Code, http.StatusUnauthorized)
	}
}

func TestDeleteDatabankMissingIDAndNotFound(t *testing.T) {
	writeTempDatabank(t, []Tree{{ID: "SCREEN-001", Symptom: "frozen"}})
	databankCache.invalidate()

	// Missing id on the trailing-slash route -> 400.
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/api/databank/", nil)
	r.Header.Set("X-Admin-PIN", "test-admin-pin")
	handleDeleteDatabank(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("missing id returned %d, want %d", w.Code, http.StatusBadRequest)
	}

	// Unknown id -> 404.
	w2 := httptest.NewRecorder()
	r2 := httptest.NewRequest(http.MethodDelete, "/api/databank/DOES-NOT-EXIST", nil)
	r2.Header.Set("X-Admin-PIN", "test-admin-pin")
	handleDeleteDatabank(w2, r2)
	if w2.Code != http.StatusNotFound {
		t.Fatalf("unknown id returned %d, want %d", w2.Code, http.StatusNotFound)
	}
}

func TestDeleteDatabankAuthorized(t *testing.T) {
	writeTempDatabank(t, []Tree{{ID: "SCREEN-001", Symptom: "frozen crt"}, {ID: "SCREEN-002", Symptom: "no signal"}})
	databankCache.invalidate()

	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/api/databank/SCREEN-001", nil)
	r.Header.Set("X-Admin-PIN", "test-admin-pin")
	handleDeleteDatabank(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("authorized delete returned %d, want %d (body %s)", w.Code, http.StatusOK, w.Body.String())
	}
	var resp struct {
		Ok      bool   `json:"ok"`
		Removed string `json:"removed"`
		Count   int    `json:"count"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.Ok || resp.Removed != "SCREEN-001" || resp.Count != 1 {
		t.Fatalf("unexpected delete response: %+v", resp)
	}

	// The on-disk databank no longer holds the removed tree.
	remaining, err := loadDatabank()
	if err != nil {
		t.Fatalf("reload databank: %v", err)
	}
	for _, tr := range remaining {
		if tr.ID == "SCREEN-001" {
			t.Fatalf("deleted playbook SCREEN-001 still present in databank")
		}
	}
	if len(remaining) != 1 {
		t.Errorf("databank has %d trees after delete, want 1", len(remaining))
	}

	// Cache refresh: a freshly built snapshot must exclude the deleted id.
	snap := databankCache.build()
	if snap.ok {
		for _, tr := range snap.trees {
			if tr.ID == "SCREEN-001" {
				t.Errorf("databankCache still serves deleted playbook after invalidation")
			}
		}
	}

	// Audit trail gained a playbook_deleted entry for the target.
	foundAudit := false
	for _, e := range audit.list(maxAuditEntries) {
		if e.Action == "playbook_deleted" && e.Target == "SCREEN-001" {
			foundAudit = true
			break
		}
	}
	if !foundAudit {
		t.Errorf("no playbook_deleted audit entry recorded for SCREEN-001")
	}
}

// TestDeleteDatabankUsingAdminToken verifies the X-Admin-Token path passes
// requireAdmin, so the resolve-double-render guard holds for token admins too.
func TestDeleteDatabankUsingAdminToken(t *testing.T) {
	writeTempDatabank(t, []Tree{{ID: "SCREEN-001", Symptom: "frozen"}, {ID: "SCREEN-002", Symptom: "ok"}})
	databankCache.invalidate()

	tok := grantAdminToken()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/api/databank/SCREEN-002", nil)
	r.Header.Set("X-Admin-Token", tok)
	handleDeleteDatabank(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("token-authenticated delete returned %d, want %d (body %s)", w.Code, http.StatusOK, w.Body.String())
	}
}

// TestDeleteAndDiscardHandlersNodeCheck runs node --check on the inline scripts
// to prove the Delete Playbook and Discard handlers are syntactically valid.
// Skips cleanly when node is not on PATH.
func TestDeleteAndDiscardHandlersNodeCheck(t *testing.T) {
	var js strings.Builder
	for _, b := range scriptBlockRE.FindAllStringSubmatch(htmlUI, -1) {
		js.WriteString(b[1])
		js.WriteString("\n")
	}
	if strings.TrimSpace(js.String()) == "" {
		t.Fatal("no inline <script> blocks extracted from htmlUI for node check")
	}
	for _, m := range []string{"function deleteTree", "window.discardJob", "window.discardPalJob"} {
		if !strings.Contains(js.String(), m) {
			t.Errorf("inline JS missing marker %q", m)
		}
	}
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH, skipping inline JS syntax check: %v", err)
	}
	path := filepath.Join(t.TempDir(), "inline.js")
	if err := os.WriteFile(path, []byte(js.String()), 0o600); err != nil {
		t.Fatalf("write inline.js: %v", err)
	}
	out, cerr := exec.Command(nodePath, "--check", path).CombinedOutput()
	if cerr != nil {
		t.Fatalf("inline JS failed node --check: %v\n%s", cerr, string(out))
	}
}
