package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"
)

// mockTrees builds n synthetic playbook trees with unique IDs and a fixed
// number of domains. It mirrors the shape of the real databank so the
// pagination helpers can be exercised without touching databank.json.
func mockTrees(n int) []Tree {
	trees := make([]Tree, 0, n)
	for i := 0; i < n; i++ {
		trees = append(trees, Tree{
			ID:       fmt.Sprintf("MOCK-%05d", i),
			Category: fmt.Sprintf("domain-%02d", i%127),
			Symptom:  fmt.Sprintf("mock symptom %d", i),
		})
	}
	return trees
}

// decodeTrees decodes an HTTP response body into a slice of Tree and fails the
// test if decoding fails.
func decodeTrees(t *testing.T, body []byte) []Tree {
	t.Helper()
	var trees []Tree
	if err := json.Unmarshal(body, &trees); err != nil {
		t.Fatalf("response body is not a JSON array of trees: %v", err)
	}
	return trees
}

// seedDatabankCache builds a fresh snapshot from the databank and swaps it into
// the package-global databankCache. This lets HTTP fast-path and handler tests
// reuse the cached parsed slice instead of re-reading the 84 MB payload. It
// prefers the on-disk databank.json (matching the runtime fast path) and falls
// back to the embedded databank.json.gz when no disk file is present (fresh
// checkout / CI). It t.Fatals if neither source produces a cacheable snapshot.
func seedDatabankCache(t *testing.T) snapshot {
	t.Helper()
	// Reuse an already-fresh global cache so multiple tests don't each re-read
	// and re-gzip the databank. load() only rebuilds when the file mtime
	// changed or the cache is empty.
	if s := databankCache.load(); s.ok {
		return s
	}
	s := databankCache.build()
	if !s.ok {
		s = databankCache.buildEmbedded()
	}
	if !s.ok {
		t.Fatalf("databank did not produce a cacheable snapshot (missing on disk and embedded copy unusable?)")
	}
	databankCache.swap(s)
	return s
}

// TestDatabankPage covers the page parameter parser: only well-formed positive
// integers yield a page; empty, malformed, zero and negative values are ignored
// without panicking.
func TestDatabankPage(t *testing.T) {
	cases := []struct {
		name     string
		query    string
		wantPage int
		wantOK   bool
	}{
		{name: "no page param", query: "", wantPage: 0, wantOK: false},
		{name: "page 1", query: "1", wantPage: 1, wantOK: true},
		{name: "page 84", query: "84", wantPage: 84, wantOK: true},
		{name: "page zero is invalid", query: "0", wantPage: 0, wantOK: false},
		{name: "negative page is invalid", query: "-1", wantPage: 0, wantOK: false},
		{name: "non-numeric page is invalid", query: "abc", wantPage: 0, wantOK: false},
		{name: "fractional page is invalid", query: "1.5", wantPage: 0, wantOK: false},
		{name: "empty page value is invalid", query: "", wantPage: 0, wantOK: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/databank?page="+tc.query, nil)
			page, ok := databankPage(req)
			if ok != tc.wantOK {
				t.Fatalf("databankPage(%q) ok = %v, want %v", tc.query, ok, tc.wantOK)
			}
			if page != tc.wantPage {
				t.Fatalf("databankPage(%q) page = %d, want %d", tc.query, page, tc.wantPage)
			}
		})
	}
}

// TestPageTreePayloadMock verifies the pagination helper against a synthetic
// 5,000-item dataset: full pages, the partial final page, and out-of-range
// pages that must yield an empty array (never null).
func TestPageTreePayloadMock(t *testing.T) {
	trees := mockTrees(5000)

	cases := []struct {
		name      string
		page      int
		wantCount int
		wantEmpty bool
	}{
		{name: "first page", page: 1, wantCount: 60},
		{name: "final page", page: 84, wantCount: 20},
		{name: "just past final page", page: 85, wantEmpty: true},
		{name: "far out of range", page: 100, wantEmpty: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			pageTreePayload(rec, trees, tc.page)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
			}
			if tc.wantEmpty {
				if got := rec.Body.String(); got != "[]" {
					t.Fatalf("out-of-range page body = %q, want exactly []", got)
				}
				if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
					t.Fatalf("content-type = %q, want application/json", ct)
				}
				return
			}
			got := decodeTrees(t, rec.Body.Bytes())
			if len(got) != tc.wantCount {
				t.Fatalf("page=%d returned %d items, want %d", tc.page, len(got), tc.wantCount)
			}
		})
	}
}

// TestPageTreePayloadOverflowGuard verifies the pre-existing integer-overflow
// guard in pageTreePayload: huge untrusted page values must return an empty
// array without panicking, and the (page-1)*PAGE_SIZE product must never wrap.
func TestPageTreePayloadOverflowGuard(t *testing.T) {
	trees := mockTrees(5000)
	for _, page := range []int{0, -1, -1000000, 9223372036854775807, 1000000000000000000} {
		rec := httptest.NewRecorder()
		pageTreePayload(rec, trees, page) // must not panic
		if rec.Code != http.StatusOK {
			t.Fatalf("page=%d status = %d, want 200", page, rec.Code)
		}
		if got := rec.Body.String(); got != "[]" {
			t.Fatalf("page=%d body = %q, want exactly []", page, got)
		}
	}
}

// TestDatabankJSONInvariant is the dedicated invariant check on the bundled
// databank: it decompresses the embedded databank.json.gz via
// getEmbeddedDatabank(), normalizes nothing, and asserts the expected shape.
// HTTP tests below derive totals dynamically from this same data instead of
// hardcoding the playbook count, so the page counts track whatever the
// embedded databank actually holds.
func TestDatabankJSONInvariant(t *testing.T) {
	data, err := getEmbeddedDatabank()
	if err != nil {
		t.Fatalf("embedded databank does not decompress: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("embedded databank decompressed to an empty payload")
	}
	var all []Tree
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatalf("embedded databank does not parse: %v", err)
	}
	if len(all) == 0 {
		t.Fatal("embedded databank is empty")
	}
	// v34 release target: exactly 20,012 playbooks in the bundled databank
	// (20,000 v33 baseline + 12 curated Master Symptom-First playbooks).
	const wantPlaybooks = 20012
	if len(all) != wantPlaybooks {
		t.Errorf("embedded databank has %d playbooks, want %d", len(all), wantPlaybooks)
	}
	wantPages := (wantPlaybooks + PAGE_SIZE - 1) / PAGE_SIZE
	if wantPages < 2 {
		t.Fatalf("expected playbook count %d must span multiple pages at PAGE_SIZE=%d", wantPlaybooks, PAGE_SIZE)
	}
	// At PAGE_SIZE=60, 20,012 playbooks span exactly 334 pages: 333 full pages
	// plus a 32-item final page (334*60 - 20,012 = 28 items on the last page).
	if wantPages != 334 {
		t.Errorf("expected %d pages at PAGE_SIZE=%d, want 334", wantPages, PAGE_SIZE)
	}
	if PAGE_SIZE == 60 && len(all)%PAGE_SIZE != 32 {
		t.Errorf("embedded databank page remainder at PAGE_SIZE=60 should be 32, got %d", len(all)%PAGE_SIZE)
	}
	ids := make(map[string]struct{}, len(all))
	categories := make(map[string]struct{})
	for _, tree := range all {
		if tree.ID == "" {
			t.Errorf("playbook %q has empty id", tree.Symptom)
		}
		ids[tree.ID] = struct{}{}
		if tree.Category != "" {
			categories[tree.Category] = struct{}{}
		}
		// Every playbook must be a structurally valid decision tree so the
		// tree viewer navigates it correctly.
		if errs := validateTree(tree); len(errs) > 0 {
			t.Errorf("playbook %q is invalid: %v", tree.ID, errs)
		}
	}
	if len(ids) != len(all) {
		t.Errorf("embedded databank ids are not unique: %d unique ids for %d playbooks", len(ids), len(all))
	}
	if len(categories) != 152 {
		t.Errorf("embedded databank has %d categories, want 152", len(categories))
	}
	// The curated Screen/Display/Graphics pack must carry all 40 consecutive
	// playbooks (SCREEN-001..SCREEN-040), each a structurally valid tree.
	for i := 1; i <= 40; i++ {
		id := fmt.Sprintf("SCREEN-%03d", i)
		if _, ok := ids[id]; !ok {
			t.Errorf("embedded databank is missing curated screen playbook %s", id)
		}
	}
	// The curated v34 Master Symptom-First pack must carry all 12 consecutive
	// playbooks (SYMPTOM-001..SYMPTOM-012), each a structurally valid tree.
	for i := 1; i <= 12; i++ {
		id := fmt.Sprintf("SYMPTOM-%03d", i)
		if _, ok := ids[id]; !ok {
			t.Errorf("embedded databank is missing curated symptom playbook %s", id)
		}
	}
}

// TestLoadCacheFreshnessRegression pins the cache-freshness fix in load():
// a disk-derived snapshot (non-zero modTime) must NOT be served when it no
// longer matches databank.json on disk (or the file is gone), so the server
// fails over to the embedded databank instead of serving stale disk data. It
// uses a synthetic non-zero modTime guaranteed to differ from any real file.
func TestLoadCacheFreshnessRegression(t *testing.T) {
	fakeDiskMod := time.Unix(0, 0).UTC()

	restore := func() {
		databankCache.mu.Lock()
		databankCache.raw = nil
		databankCache.modTime = time.Time{}
		databankCache.trees = nil
		databankCache.gzip = nil
		databankCache.etag = ""
		databankCache.total = 0
		databankCache.mu.Unlock()
	}
	defer restore()

	// Swap in a disk-derived-style snapshot with a non-zero modTime. Because
	// this modTime can never match the real databank.json (nor a fresh install's
	// absent file), load() must fall through and NOT return this fake snapshot.
	diskStyle := snapshotFromTrees(mockTrees(3), fakeDiskMod)
	diskStyle.ok = true
	databankCache.swap(diskStyle)

	if got := databankCache.load(); got.ok && got.modTime.Equal(fakeDiskMod) {
		t.Errorf("load() served a stale disk-derived snapshot (modTime %v) with no matching disk file; want rebuild/embedded fallback", got.modTime)
	}
}

// TestGetDatabankExercisesHTTP drives the real GET /api/databank handler
// (seeded with the loaded databank so it reuses the cached parsed slice) across
// the no-page default, authenticated pagination, overflow protection, and the
// server-side filters, deriving expected totals from the loaded databank.
func TestGetDatabankExercisesHTTP(t *testing.T) {
	seedDatabankCache(t)
	s := databankCache.load()
	if !s.ok {
		t.Fatal("failed to load seeded cache")
	}
	nTotal := len(s.trees)
	nPages := (nTotal + PAGE_SIZE - 1) / PAGE_SIZE
	lastPageItems := nTotal - (nPages-1)*PAGE_SIZE
	if lastPageItems == 0 {
		lastPageItems = PAGE_SIZE
	}

	doGet := func(query string) (*httptest.ResponseRecorder, []Tree) {
		req := httptest.NewRequest(http.MethodGet, "/api/databank"+query, nil)
		rec := httptest.NewRecorder()
		handleGetDatabank(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s returned status %d, want 200", query, rec.Code)
		}
		return rec, decodeTrees(t, rec.Body.Bytes())
	}

	t.Run("no page returns full databank", func(t *testing.T) {
		_, got := doGet("")
		if len(got) != nTotal {
			t.Fatalf("no page returned %d items, want %d", len(got), nTotal)
		}
	})

	t.Run("page 1 returns PAGE_SIZE items", func(t *testing.T) {
		_, got := doGet("?page=1")
		if len(got) != PAGE_SIZE {
			t.Fatalf("page=1 returned %d items, want %d", len(got), PAGE_SIZE)
		}
	})

	t.Run("final page returns remaining items", func(t *testing.T) {
		_, got := doGet(fmt.Sprintf("?page=%d", nPages))
		if len(got) != lastPageItems {
			t.Fatalf("page=%d returned %d items, want %d", nPages, len(got), lastPageItems)
		}
	})

	// Out-of-range positive pages must yield an empty JSON array, never null.
	for _, sub := range []struct {
		query string
		name  string
	}{
		{query: fmt.Sprintf("?page=%d", nPages+1), name: "just past final page is empty"},
		{query: fmt.Sprintf("?page=%d", nPages+100), name: "far past final page is empty"},
	} {
		t.Run(sub.name, func(t *testing.T) {
			rec, _ := doGet(sub.query)
			if body := rec.Body.String(); body != "[]" {
				t.Fatalf("%s body = %q, want exactly []", sub.query, body)
			}
		})
	}

	// Huge page values must not overflow (page-1)*PAGE_SIZE and panic.
	t.Run("huge page returns empty without panic", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/databank?page=9223372036854775807", nil)
		rec := httptest.NewRecorder()
		handleGetDatabank(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if body := rec.Body.String(); body != "[]" {
			t.Fatalf("huge page body = %q, want exactly []", body)
		}
	})

	// Invalid page values (zero, negative, non-numeric) are treated as "no page"
	// by the handler and fall through to the full databank without panicking.
	for _, sub := range []struct {
		query string
		name  string
	}{
		{query: "?page=0", name: "page 0 falls back to full databank"},
		{query: "?page=-1", name: "negative page falls back to full databank"},
		{query: "?page=abc", name: "non-numeric page falls back to full databank"},
	} {
		t.Run(sub.name, func(t *testing.T) {
			_, got := doGet(sub.query)
			if len(got) != nTotal {
				t.Fatalf("%s returned %d items, want full %d", sub.query, len(got), nTotal)
			}
		})
	}
}

// TestDatabankFilters verifies server-side filtering across ?category= and ?q=
// and combined with pagination headers. Expected totals are derived from the
// loaded databank rather than hardcoded.
func TestDatabankFilters(t *testing.T) {
	seedDatabankCache(t)
	s := databankCache.load()
	if !s.ok {
		t.Fatal("failed to load seeded cache")
	}
	all := s.trees
	// Pick a real category present in the databank.
	var wantCat string
	if len(all) > 0 {
		wantCat = all[0].Category
	}
	if wantCat == "" {
		t.Fatal("databank has no categories to filter on")
	}

	t.Run("filter by category", func(t *testing.T) {
		var want []Tree
		for _, tr := range all {
			if strings.EqualFold(tr.Category, wantCat) {
				want = append(want, tr)
			}
		}
		req := httptest.NewRequest(http.MethodGet, "/api/databank?category="+url.QueryEscape(wantCat), nil)
		rec := httptest.NewRecorder()
		handleGetDatabank(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		got := decodeTrees(t, rec.Body.Bytes())
		if len(got) != len(want) {
			t.Fatalf("category filter returned %d items, want %d", len(got), len(want))
		}
		if total := rec.Header().Get("X-Total-Count"); total != fmt.Sprintf("%d", len(want)) {
			t.Fatalf("X-Total-Count = %q, want %d", total, len(want))
		}
		wantPages := (len(want) + PAGE_SIZE - 1) / PAGE_SIZE
		if tp := rec.Header().Get("X-Total-Pages"); tp != fmt.Sprintf("%d", wantPages) {
			t.Fatalf("X-Total-Pages = %q, want %d", tp, wantPages)
		}
	})

	t.Run("filter by severity prefix", func(t *testing.T) {
		var want []Tree
		for _, tr := range all {
			if strings.HasPrefix(strings.ToLower(tr.Severity), "p1") {
				want = append(want, tr)
			}
		}
		if len(want) == 0 {
			t.Fatal("no P1 trees to filter on")
		}
		req := httptest.NewRequest(http.MethodGet, "/api/databank?severity=p1", nil)
		rec := httptest.NewRecorder()
		handleGetDatabank(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		got := decodeTrees(t, rec.Body.Bytes())
		if len(got) != len(want) {
			t.Fatalf("severity filter returned %d items, want %d", len(got), len(want))
		}
		if total := rec.Header().Get("X-Total-Count"); total != fmt.Sprintf("%d", len(want)) {
			t.Fatalf("X-Total-Count = %q, want %d", total, len(want))
		}
		wantPages := (len(want) + PAGE_SIZE - 1) / PAGE_SIZE
		if tp := rec.Header().Get("X-Total-Pages"); tp != fmt.Sprintf("%d", wantPages) {
			t.Fatalf("X-Total-Pages = %q, want %d", tp, wantPages)
		}
	})

	t.Run("filter by os_family substring", func(t *testing.T) {
		var want []Tree
		for _, tr := range all {
			if strings.Contains(strings.ToLower(tr.OSFamily), "windows") {
				want = append(want, tr)
			}
		}
		if len(want) == 0 {
			t.Fatal("no windows trees to filter on")
		}
		req := httptest.NewRequest(http.MethodGet, "/api/databank?os=windows", nil)
		rec := httptest.NewRecorder()
		handleGetDatabank(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		got := decodeTrees(t, rec.Body.Bytes())
		if len(got) != len(want) {
			t.Fatalf("os filter returned %d items, want %d", len(got), len(want))
		}
		if total := rec.Header().Get("X-Total-Count"); total != fmt.Sprintf("%d", len(want)) {
			t.Fatalf("X-Total-Count = %q, want %d", total, len(want))
		}
	})

	t.Run("severity+os+category combined with pagination", func(t *testing.T) {
		var want []Tree
		for _, tr := range all {
			if strings.HasPrefix(strings.ToLower(tr.Severity), "p2") &&
				strings.Contains(strings.ToLower(tr.OSFamily), "linux") &&
				strings.EqualFold(tr.Category, wantCat) {
				want = append(want, tr)
			}
		}
		req := httptest.NewRequest(http.MethodGet,
			"/api/databank?severity=p2&os=linux&category="+url.QueryEscape(wantCat), nil)
		rec := httptest.NewRecorder()
		handleGetDatabank(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		got := decodeTrees(t, rec.Body.Bytes())
		if len(got) != len(want) {
			t.Fatalf("combined filter returned %d items, want %d", len(got), len(want))
		}
		for _, tr := range got {
			if !strings.HasPrefix(strings.ToLower(tr.Severity), "p2") {
				t.Errorf("unexpected severity %q in combined filter result", tr.Severity)
			}
			if !strings.Contains(strings.ToLower(tr.OSFamily), "linux") {
				t.Errorf("unexpected os_family %q in combined filter result", tr.OSFamily)
			}
		}
	})

	t.Run("filter by q matches symptom text", func(t *testing.T) {
		// Build a synthetic matching tree set through the helper, then verify
		// treeMatches directly plus the handler path using a known substring.
		alpha := Tree{ID: "A1", Category: "filters", Symptom: "laptop will not boot past bios screen"}
		beta := Tree{ID: "B2", Category: "filters", Symptom: "battery drains quickly on standby"}
		if !treeMatches(alpha, "bios") {
			t.Fatal("treeMatches should match 'bios' in symptom")
		}
		if treeMatches(alpha, "bios-screen-not-here") {
			t.Fatal("treeMatches should not match a phony substring")
		}
		// Combined category+q via the pure filter helper with pagination headers.
		req := httptest.NewRequest(http.MethodGet, "/api/databank?category=filters&q=bios", nil)
		rows := filterDatabank([]Tree{alpha, beta}, req)
		if len(rows) != 1 || rows[0].ID != "A1" {
			t.Fatalf("combined category+q filter got %+v, want only alpha", rows)
		}
		rec := httptest.NewRecorder()
		pageTreePayload(rec, rows, 1)
		if rec.Code != http.StatusOK {
			t.Fatalf("paginated filtered status = %d, want 200", rec.Code)
		}
		got := decodeTrees(t, rec.Body.Bytes())
		if len(got) != 1 {
			t.Fatalf("paginated filtered returned %d items, want 1", len(got))
		}
	})

	t.Run("q matches keywords and tags", func(t *testing.T) {
		tr := Tree{ID: "K", Category: "cat", Keywords: []string{"thermal", "fan"}, Tags: []string{"hardware"}}
		if !treeMatches(tr, "thermal") {
			t.Error("q should match keyword thermal")
		}
		if !treeMatches(tr, "hardware") {
			t.Error("q should match tag hardware")
		}
		if treeMatches(tr, "notpresent") {
			t.Error("q should not match absent term")
		}
	})
}

// TestDatabankCacheFastPath exercises the fast path: an unfiltered
// GET /api/databank short-circuits in apiMiddleware and serves straight from the
// cache, exposing X-Total-Count, X-Total-Pages, ETag, and honoring 304 and gzip.
// Totals are derived dynamically from the loaded databank.
func TestDatabankCacheFastPath(t *testing.T) {
	seedDatabankCache(t)
	s := databankCache.load()
	if !s.ok {
		t.Fatal("failed to load seeded cache")
	}
	nTotal := len(s.trees)
	nPages := (nTotal + PAGE_SIZE - 1) / PAGE_SIZE

	mux := http.NewServeMux()
	reachedInner := false
	mux.HandleFunc("/api/databank", func(w http.ResponseWriter, r *http.Request) {
		reachedInner = true
		http.Error(w, "inner handler should not run on fast path", http.StatusInternalServerError)
	})
	root := newRootHandler(mux, false)

	t.Run("serves cached full body with count, pages, etag", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/databank", nil)
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, req)
		if reachedInner {
			t.Fatal("fast path fired the inner databank handler")
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if rec.Header().Get("ETag") != s.etag {
			t.Fatalf("ETag = %q, want %q", rec.Header().Get("ETag"), s.etag)
		}
		if got := rec.Header().Get("X-Total-Count"); got != fmt.Sprintf("%d", nTotal) {
			t.Fatalf("X-Total-Count = %q, want %d", got, nTotal)
		}
		if got := rec.Header().Get("X-Total-Pages"); got != fmt.Sprintf("%d", nPages) {
			t.Fatalf("X-Total-Pages = %q, want %d", got, nPages)
		}
		got := decodeTrees(t, rec.Body.Bytes())
		if len(got) != nTotal {
			t.Fatalf("fast path returned %d items, want %d", len(got), nTotal)
		}
	})

	t.Run("returns 304 for matching If-None-Match", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/databank", nil)
		req.Header.Set("If-None-Match", s.etag)
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified {
			t.Fatalf("conditional status = %d, want 304", rec.Code)
		}
	})

	t.Run("serves gzip body and decompresses correctly", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/databank", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if enc := rec.Header().Get("Content-Encoding"); enc != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", enc)
		}
		gzr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Fatalf("gzip read error: %v", err)
		}
		defer gzr.Close()
		decompressed, err := io.ReadAll(gzr)
		if err != nil {
			t.Fatalf("gzip decompress error: %v", err)
		}
		got := decodeTrees(t, decompressed)
		if len(got) != nTotal {
			t.Fatalf("decompressed fast path returned %d items, want %d", len(got), nTotal)
		}
		// ETag must be present on the gzip response too.
		if rec.Header().Get("ETag") != s.etag {
			t.Fatalf("ETag = %q, want %q", rec.Header().Get("ETag"), s.etag)
		}
	})
}

// TestRootHandlerAPIMiddleware covers the non-cache middleware paths: QR
// responses preserve their own Cache-Control (no-store) instead of being
// clobbered to no-cache, filtered databank requests go through the buffered
// ETag/gzip path on an isolated mux, and non-2xx responses pass through
// un-gzipped and without an ETag.
func TestRootHandlerAPIMiddleware(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("ui"))
	})
	mux.HandleFunc("/api/databank", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"1"}]`))
	})
	mux.HandleFunc("/api/qr", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte("<svg/>"))
	})
	mux.HandleFunc("/api/boom", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	})
	mux.HandleFunc("/api/download/windows-exe", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", "3")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("MZ\000"))
	})
	root := newRootHandler(mux, false)

	t.Run("qr preserves Cache-Control no-store", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/qr?data=http://x", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		// The middleware must NOT override the inner handler's Cache-Control.
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store (must not be overridden to no-cache)", cc)
		}
		// 2xx responses are still gzip-encoded on request; decompress to verify.
		var gotBody []byte
		if enc := rec.Header().Get("Content-Encoding"); enc == "gzip" {
			gzr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
			if err != nil {
				t.Fatalf("gzip read error: %v", err)
			}
			defer gzr.Close()
			gotBody, err = io.ReadAll(gzr)
			if err != nil {
				t.Fatalf("gzip decompress error: %v", err)
			}
		} else {
			gotBody = rec.Body.Bytes()
		}
		if string(gotBody) != "<svg/>" {
			t.Fatalf("qr body = %q, want <svg/>", gotBody)
		}
	})

	t.Run("non-2xx passes through un-gzipped and without etag", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/boom", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		if enc := rec.Header().Get("Content-Encoding"); enc != "" {
			t.Fatalf("Content-Encoding = %q, want empty (no gzip on error)", enc)
		}
		if rec.Header().Get("ETag") != "" {
			t.Fatal("non-2xx response must not carry an ETag")
		}
		if got := rec.Body.String(); got != `{"error":"boom"}` {
			t.Fatalf("error body = %q, want raw error body", got)
		}
	})

	t.Run("api path is ETagged by middleware", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/databank?q=x", nil)
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if etag := rec.Header().Get("ETag"); etag == "" {
			t.Fatal("api route did not receive an ETag from apiMiddleware")
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
			t.Fatalf("Cache-Control = %q, want no-cache", cc)
		}
	})

	t.Run("api path honors If-None-Match", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/databank?q=x", nil)
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, req)
		etag := rec.Header().Get("ETag")

		req2 := httptest.NewRequest(http.MethodGet, "/api/databank?q=x", nil)
		req2.Header.Set("If-None-Match", etag)
		rec2 := httptest.NewRecorder()
		root.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusNotModified {
			t.Fatalf("conditional status = %d, want 304", rec2.Code)
		}
	})

	t.Run("api path gzips for Accept-Encoding gzip", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/databank?q=x", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, req)
		if enc := rec.Header().Get("Content-Encoding"); enc != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", enc)
		}
		gzr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Fatalf("gzip read error: %v", err)
		}
		defer gzr.Close()
		got, err := io.ReadAll(gzr)
		if err != nil {
			t.Fatalf("gzip decompress error: %v", err)
		}
		if string(got) != `[{"id":"1"}]` {
			t.Fatalf("decompressed body = %q, want [{\"id\":\"1\"}]", got)
		}
	})

	t.Run("download path bypasses middleware and streams verbatim", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/download/windows-exe", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := rec.Body.String(); got != "MZ\000" {
			t.Fatalf("download body = %q, want unmodified payload", got)
		}
		if enc := rec.Header().Get("Content-Encoding"); enc != "" {
			t.Fatalf("download Content-Encoding = %q, want empty (no gzip corrupting binary)", enc)
		}
		if rec.Header().Get("ETag") != "" {
			t.Fatal("download route should not be ETagged by apiMiddleware")
		}
		if cl := rec.Header().Get("Content-Length"); cl != "3" {
			t.Fatalf("download Content-Length = %q, want preserved 3", cl)
		}
	})

	t.Run("index path bypasses middleware", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if rec.Body.String() != "ui" {
			t.Fatalf("body = %q, want ui", rec.Body.String())
		}
		if rec.Header().Get("ETag") != "" {
			t.Fatal("index route should not be ETagged by apiMiddleware")
		}
	})
}

// TestGetDomains verifies GET /api/domains returns the distinct, sorted
// categories with their counts, derived from the loaded databank.
func TestGetDomains(t *testing.T) {
	seedDatabankCache(t)
	req := httptest.NewRequest(http.MethodGet, "/api/domains", nil)
	rec := httptest.NewRecorder()
	handleDomains(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var stats []domainStat
	if err := json.Unmarshal(rec.Body.Bytes(), &stats); err != nil {
		t.Fatalf("response is not a JSON domain list: %v", err)
	}
	if len(stats) == 0 {
		t.Fatal("domains list is empty")
	}
	if !sort.SliceIsSorted(stats, func(i, j int) bool { return stats[i].Name < stats[j].Name }) {
		t.Fatal("domains are not sorted by name")
	}
	// Verify counts match the loaded databank.
	all := databankCache.load().trees
	want := make(map[string]int)
	for _, tr := range all {
		if tr.Category != "" {
			want[tr.Category]++
		}
	}
	if len(stats) != len(want) {
		t.Fatalf("domains list has %d entries, want %d distinct categories", len(stats), len(want))
	}
	total := 0
	for _, st := range stats {
		if want[st.Name] != st.Count {
			t.Fatalf("domain %q count = %d, want %d", st.Name, st.Count, want[st.Name])
		}
		total += st.Count
	}
	var wantTotal int
	for _, c := range want {
		wantTotal += c
	}
	if total != wantTotal {
		t.Fatalf("sum of domain counts = %d, want %d", total, wantTotal)
	}
}

// TestBodyRecorderOverflow verifies the 413 overflow boundary using a small,
// synthetic capacity and payload so no full-size fixture is needed.
func TestBodyRecorderOverflow(t *testing.T) {
	t.Run("stays under capacity", func(t *testing.T) {
		br := &bodyRecorder{capacity: 10}
		_, _ = br.Write([]byte("12345"))
		if br.overflow {
			t.Fatal("overflow set prematurely")
		}
		if br.body.Len() != 5 {
			t.Fatalf("buffered %d bytes, want 5", br.body.Len())
		}
	})

	t.Run("flags overflow at the boundary", func(t *testing.T) {
		br := &bodyRecorder{capacity: 8}
		_, _ = br.Write([]byte("01234567")) // exactly capacity
		if br.overflow {
			t.Fatal("overflow should not trigger at exactly capacity")
		}
		_, _ = br.Write([]byte("X")) // exceeds capacity
		if !br.overflow {
			t.Fatal("overflow must be flagged when writing past capacity")
		}
	})

	t.Run("overflowing write len survives", func(t *testing.T) {
		br := &bodyRecorder{capacity: 4, header: make(http.Header)}
		br.WriteHeader(http.StatusOK)
		n, err := br.Write([]byte("abcdefg"))
		if err != nil {
			t.Fatalf("write error: %v", err)
		}
		if n != len("abcdefg") {
			t.Fatalf("reported %d bytes written, want %d", n, len("abcdefg"))
		}
		if !br.overflow {
			t.Fatal("overflow not flagged")
		}
	})
}

// TestDatabankCacheServeFields verifies the databank cache fast-path writer
// serves a given snapshot under the middleware contract (ETag, Cache-Control
// no-cache, 304 on If-None-Match, gzip) without touching the cache lock or
// disk.
func TestDatabankCacheServeFields(t *testing.T) {
	raw := []byte(`[{"id":"1"}]`)
	sum := sha256.Sum256(raw)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`

	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write(raw)
	_ = zw.Close()

	s := snapshot{
		raw:   raw,
		gzip:  gz.Bytes(),
		etag:  etag,
		total: 1,
		ok:    true,
	}
	cache := &databankRespCache{}

	t.Run("serves raw body without gzip", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/databank", nil)
		rec := httptest.NewRecorder()
		if !cache.serveFields(s, rec, req) {
			t.Fatal("serveFields reported it did not handle the request")
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if rec.Body.String() != string(raw) {
			t.Fatalf("body = %q, want %q", rec.Body.String(), raw)
		}
		if rec.Header().Get("ETag") != etag {
			t.Fatalf("ETag = %q, want %q", rec.Header().Get("ETag"), etag)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
			t.Fatalf("Cache-Control = %q, want no-cache", cc)
		}
		if got := rec.Header().Get("X-Total-Count"); got != "1" {
			t.Fatalf("X-Total-Count = %q, want 1", got)
		}
	})

	t.Run("serves gzip body when requested", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/databank", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		if !cache.serveFields(s, rec, req) {
			t.Fatal("serveFields reported it did not handle the request")
		}
		if rec.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", rec.Header().Get("Content-Encoding"))
		}
		if !bytes.Equal(rec.Body.Bytes(), gz.Bytes()) {
			t.Fatal("gzip response body does not match cached gzip bytes")
		}
	})

	t.Run("returns 304 for matching If-None-Match", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/databank", nil)
		req.Header.Set("If-None-Match", etag)
		rec := httptest.NewRecorder()
		if !cache.serveFields(s, rec, req) {
			t.Fatal("serveFields reported it did not handle the request")
		}
		if rec.Code != http.StatusNotModified {
			t.Fatalf("status = %d, want 304", rec.Code)
		}
	})

	t.Run("reports unhandled when snapshot has no body", func(t *testing.T) {
		empty := snapshot{}
		req := httptest.NewRequest(http.MethodGet, "/api/databank", nil)
		rec := httptest.NewRecorder()
		if emptyOk := cache.serveFields(empty, rec, req); emptyOk {
			t.Fatal("empty snapshot must not claim to handle the request")
		}
	})
}
