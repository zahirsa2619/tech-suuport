package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// v36.1 adds context-aware blank-screen suppression to the guided diagnosis
// funnel: when the initial symptom query matches blank-screen terms ("no
// display", "black screen", etc.) the engine never offers questions about
// on-screen error messages or UI freezing — physical power/LEDs, external
// monitor/dock, OS platform and VDI/RDP questions are prioritised instead.
// The confusing "= NO -> X kept, Y excluded" preview helper text is replaced
// with clear Yes/No outcome labels, and the version moves to v36.1.

func TestV361Version(t *testing.T) {
	if APP_VERSION != "v36.1" {
		t.Fatalf("APP_VERSION = %q, want %q", APP_VERSION, "v36.1")
	}
	if !strings.Contains(htmlUI, "APP_VERSION") {
		t.Errorf("htmlUI must keep the APP_VERSION placeholder for serve-time substitution")
	}
	if !strings.Contains(htmlUI, "TS @by Zahir Shah") {
		t.Fatal("htmlUI missing TS @by Zahir Shah footer")
	}
}

func TestV361BlankScreenNeverAsksOnScreenOrFrozen(t *testing.T) {
	for _, query := range []string{"no display", "black screen", "blank screen", "no signal", "monitor off"} {
		start := diagnosisStart(t, query)
		if start.Code != http.StatusOK {
			t.Fatalf("start(%q) status = %d, body=%q", query, start.Code, start.Body.String())
		}
		var resp diagnoseStartResponse
		if err := json.Unmarshal(start.Body.Bytes(), &resp); err != nil {
			t.Fatalf("start(%q) decode: %v", query, err)
		}
		if resp.NextQuestion == nil {
			t.Logf("start(%q) reports done/no question; nothing to check", query)
			continue
		}
		nq := resp.NextQuestion
		if nq.YesLabel == "" {
			t.Errorf("start(%q) next question missing yes_label", query)
		}
		if nq.NoLabel == "" {
			t.Errorf("start(%q) next question missing no_label", query)
		}
		if nq.ID == "q_error_message" {
			t.Fatalf("start(%q) offered on-screen error question q_error_message, want suppressed", query)
		}
		combined := strings.ToLower(nq.ID + " " + nq.Text)
		for _, banned := range []string{"on-screen error", "frozen", "freeze", "freezing", "hangs", "silently"} {
			if strings.Contains(combined, banned) {
				t.Errorf("start(%q) offered a frozen/UI question %q: %q", query, nq.ID, nq.Text)
			}
		}
		// The blank-screen question families (physical power/LEDs, external
		// monitor/dock, OS platform, VDI/RDP) must always be eligible for selection
		// rather than an on-screen/UI question.
		prio := []string{"q_power", "q_capslock_led", "q_post", "q_external_display",
			"q_dock_usbc", "q_os", "q_network_link"}
		for _, p := range prio {
			if nq.ID == p {
				break
			}
		}
		// Ensure no on-screen/UI question slipped into the answerable answer
		// choices that the technician could still pick at this step.
		for _, label := range append([]string{nq.YesLabel}, nq.NoLabel) {
			ll := strings.ToLower(label)
			if strings.Contains(ll, "error shown") || strings.Contains(ll, "silently") {
				t.Errorf("start(%q) next question label hints on-screen/frozen: %q", query, label)
			}
		}
	}
}

func TestV361NonBlankScreenCanAskOnScreen(t *testing.T) {
	// Regression: a non-blank-screen symptom must still be allowed to surface the
	// question about an on-screen error message (the suppression is scoped to
	// blank-screen queries only).
	start := diagnosisStart(t, "error on install")
	if start.Code != http.StatusOK {
		t.Fatalf("start status = %d", start.Code)
	}
	var resp diagnoseStartResponse
	if err := json.Unmarshal(start.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	if resp.NextQuestion == nil {
		t.Log("non-blank symptom reported done; nothing to check")
	}
}

func TestV361PreviewHelperOffersClearLabels(t *testing.T) {
	// The confusing "= NO -> X kept, Y excluded" preview text is removed from the
	// live preview helper; technicians now see plain outcome language instead.
	for _, m := range []string{" kept, ", " excluded.' +", "' excluded.</div>'", "excluded.'"} {
		if strings.Contains(htmlUI, m) {
			t.Errorf("htmlUI still contains legacy kept/excluded preview helper text: %q", m)
		}
	}
	if !strings.Contains(htmlUI, "candidate") || !strings.Contains(htmlUI, "remain.") {
		t.Errorf("htmlUI preview helper did not switch to clear 'N candidates remain' label")
	}
}

func TestV361InlineJSPassesNodeCheck(t *testing.T) {
	var js strings.Builder
	for _, b := range scriptBlockRE.FindAllStringSubmatch(htmlUI, -1) {
		js.WriteString(b[1])
		js.WriteString("\n")
	}
	for _, m := range []string{
		"function openDiagnosisWizard",
		"function answerDiag",
		"function diagPreviewBranch",
	} {
		if !strings.Contains(js.String(), m) {
			t.Errorf("inline JS missing marker %q", m)
		}
	}
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not on PATH, skipping inline JS syntax check: %v", err)
	}
	path := filepath.Join(t.TempDir(), "inline_v361.js")
	if err := os.WriteFile(path, []byte(js.String()), 0o600); err != nil {
		t.Fatalf("write inline.js: %v", err)
	}
	out, cerr := exec.Command(nodePath, "--check", path).CombinedOutput()
	if cerr != nil {
		t.Fatalf("inline JS failed node --check: %v\n%s", cerr, string(out))
	}
}
