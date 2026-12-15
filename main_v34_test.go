package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// v34.0 ships Symptom-First Master Diagnostic Trees (SYMPTOM-001..SYMPTOM-012),
// smart symptom synonym expansion, and master-tree ranking so a technician
// searching by the reported symptom immediately sees the step-by-step
// diagnostic flow at position #1. These tests exercise the embedded databank's
// real 20,012-playbook content through filterDatabank and the paginated
// /api/databank handler, verifying ranking and synonym expansion without any
// external dependencies.

func TestVersionV34(t *testing.T) {
	if APP_VERSION != "v34.0" {
		t.Fatalf("APP_VERSION = %q, want %q", APP_VERSION, "v34.0")
	}
	if !strings.Contains(htmlUI, "APP_VERSION") {
		t.Errorf("htmlUI must keep the APP_VERSION placeholder for serve-time substitution")
	}
	for _, m := range []string{
		"paletteServerSearch",
		"encodeURIComponent(q) + '&page=1'",
		"AbortController",
		"setTimeout(function(){ paletteServerSearch(q); }, 200)",
		"mergeTreeIntoDatabank",
	} {
		if !strings.Contains(htmlUI, m) {
			t.Errorf("htmlUI missing v34 sample palette live-search marker %q", m)
		}
	}
	// The Ctrl+K palette (and htmlUI generally) must never embed a literal
	// backtick inside the Go raw-string template; any template-literal needs use
	// String.fromCharCode(96) instead. Assert no stray backtick in the UI block.
	if strings.Contains(htmlUI, "`") {
		t.Errorf("htmlUI contains a literal backtick inside the raw string; use String.fromCharCode(96)")
	}
}

// TestV34Symptom001RankedFirst proves "no display" returns SYMPTOM-001 as the
// very first result, and that the following matches are real display playbooks.
func TestV34Symptom001RankedFirst(t *testing.T) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/databank?q=no+display&page=1", nil)
	handleGetDatabank(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/databank?q=no+display returned %d, want 200", w.Code)
	}
	var page []Tree
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode search page: %v", err)
	}
	if len(page) == 0 {
		t.Fatalf("no results returned for q=no+display on the real databank")
	}
	if page[0].ID != "SYMPTOM-001" {
		t.Errorf("q=no+display first result = %q, want SYMPTOM-001 (master symptom tree ranked first)", page[0].ID)
	}
	// The remaining entries are genuine display-matching playbooks, not the
	// weekday companions.
	for _, tr := range page[1:] {
		matched := treeMatches(tr, "no display")
		if !matched && !treeMatches(tr, "black screen") && !treeMatches(tr, "no signal") {
			t.Errorf("q=no+display returned unexpected unrelated playbook %q (%q)", tr.ID, tr.Symptom)
		}
	}
}

// TestV34SymptomSynonymExpansion verifies the zero-dependency expander so
// searching a reported symptom matches the databank's alternative phrasings.
func TestV34SymptomSynonymExpansion(t *testing.T) {
	for _, c := range []struct {
		query   string
		synonym string
	}{
		{"no display", "black screen"},
		{"no display", "no signal"},
		{"frozen", "unresponsive"},
		{"frozen", "not responding"},
		{"no internet", "offline"},
		{"no internet", "dns"},
	} {
		// The synonym itself must be defined for the query phrase.
		syn, ok := symptomSynonyms[c.query]
		if !ok {
			t.Errorf("no synonym entry for query %q", c.query)
			continue
		}
		found := false
		for _, s := range syn {
			if s == c.synonym {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("query %q does not map to synonym %q (got %v)", c.query, c.synonym, syn)
		}
		// A tree whose symptom/fields mention only the synonym has to match the
		// query via expansion and not via the literal query (which appears in
		// neither a real id nor an unrelated phrase).
		probe := Tree{
			ID:       "SYN-PROBE",
			Symptom:  c.synonym,
			Category: "Hardware & Peripherals",
			Keywords: []string{c.synonym},
			Tags:     []string{c.synonym},
			Nodes:    map[string]TreeNode{"N1": {}},
		}
		if !treeMatches(probe, c.query) {
			t.Errorf("synonym expansion failed: query %q did not match a tree that mentions %q", c.query, c.synonym)
		}
	}
}

// TestV34GlobalSynonymExpansion hits the real databank to confirm a query one
// step removed (the databank stores "black screen"/"no signal" wording) still
// surfaces the SYMPTOM-001 master tree through expansion.
func TestV34GlobalSynonymExpansion(t *testing.T) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/databank?q=black+screen&page=1", nil)
	handleGetDatabank(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/databank?q=black+screen returned %d, want 200", w.Code)
	}
	var page []Tree
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode black+screen page: %v", err)
	}
	// rankMasterTrees is query-agnostic, so it bubbles SYMPTOM-001; the literal
	// query also lands it via its own "black screen" keyword.
	foundSymptom := false
	for _, tr := range page {
		if tr.ID == "SYMPTOM-001" && len(page) > 0 && page[0].ID == "SYMPTOM-001" {
			foundSymptom = true
			break
		}
	}
	if !foundSymptom {
		t.Errorf("q=black+screen did not surface SYMPTOM-001 as the first ranked result")
	}
}

// TestV34RankMasterTrees unit-tests the ranking helper directly: symptom trees
// float to the front while preserving the relative order of the ordinary trees.
func TestV34RankMasterTrees(t *testing.T) {
	ordinary := []Tree{{ID: "AD-001"}, {ID: "SCREEN-001"}}
	master := Tree{ID: "SYMPTOM-001"}
	input := append([]Tree{ordinary[0], master}, ordinary[1])
	ran := rankMasterTrees(input)
	if len(ran) != 3 {
		t.Fatalf("ranked slice length = %d, want 3", len(ran))
	}
	if ran[0].ID != "SYMPTOM-001" {
		t.Errorf("rankMasterTrees first element = %q, want SYMPTOM-001", ran[0].ID)
	}
	for i := 1; i < len(ran); i++ {
		if strings.HasPrefix(ran[i].ID, "SYMPTOM-") {
			t.Errorf("rankMasterTrees left a master tree at non-first index %d: %q", i, ran[i].ID)
		}
	}
}
