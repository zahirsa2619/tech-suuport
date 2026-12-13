package main

import (
	"strings"
	"testing"
)

// v32.1 polished the v32.0 light-first UI redesign: a collapsible left
// navigation sidebar, an extensible UI Templates studio at #/themes, and a
// dependency-free pure-SVG chart kit, with Daylight Clean promoted to the
// first-load default template and the fixed left rail no longer clipping the
// top bar or content. These tests assert the required markers exist in the
// embedded htmlUI and that the version bump landed, without touching the live
// DOM or any store state.

func TestVersionV32(t *testing.T) {
	if APP_VERSION != "v32.1" {
		t.Fatalf("APP_VERSION = %q, want %q", APP_VERSION, "v32.1")
	}
	if !strings.Contains(htmlUI, "APP_VERSION") {
		t.Errorf("htmlUI must keep the APP_VERSION placeholder for serve-time substitution")
	}
}

// TestHTMLUIV32Templates verifies the built-in template registry (all four
// Light/Operation templates) is embedded with the persistence plumbing and the
// data-template attribute that the theme IIFE toggles at runtime.
func TestHTMLUIV32Templates(t *testing.T) {
	for _, id := range []string{
		"daylight-clean",
		"midnight-noc",
		"compact-ops",
		"high-contrast",
	} {
		if !strings.Contains(htmlUI, id) {
			t.Errorf("htmlUI missing UI template id %q", id)
		}
	}
	for _, marker := range []string{
		"const UI_TEMPLATES",
		"its_ui_template",
		`setAttribute('data-template'`,
		`data-template="daylight-clean"`,
		"--tp-canvas",
		"--tp-accent",
		"--tp-radius",
	} {
		if !strings.Contains(htmlUI, marker) {
			t.Errorf("htmlUI missing template-system marker %q", marker)
		}
	}
}

// TestHTMLUIV32ThemesRoute verifies the #/themes route, its render function and
// sidebar/top-bar entries, plus the router mapping that lights up the sidebar.
func TestHTMLUIV32ThemesRoute(t *testing.T) {
	for _, marker := range []string{
		"themes:'themes'",
		"#/themes",
		"renderThemesTab",
		"theme-card",
		"themes-wrap",
		"navigate(['themes'])",
		"UI Templates",
	} {
		if !strings.Contains(htmlUI, marker) {
			t.Errorf("htmlUI missing #/themes marker %q", marker)
		}
	}
}

// TestHTMLUIV32SVGHelpers verifies the pure-SVG chart/widget kit shipped for the
// redesigned dashboards stays present and dependency-free.
func TestHTMLUIV32SVGHelpers(t *testing.T) {
	for _, fn := range []string{
		"window.svgDonutChart",
		"window.svgBarTrendChart",
		"window.svgSparkline",
		"window.svgProgressList",
	} {
		if !strings.Contains(htmlUI, fn) {
			t.Errorf("htmlUI missing pure-SVG chart helper %q", fn)
		}
	}
	for _, marker := range []string{
		"svgDonutChart = function",
		"stroke-dasharray",
		"spark-wrap",
		"svgProgressList",
	} {
		if !strings.Contains(htmlUI, marker) {
			t.Errorf("htmlUI missing chart implementation marker %q", marker)
		}
	}
}

// TestHTMLUIV32Sidebar verifies the collapsible left navigation sidebar groups,
// the #tab-* id construction that lets showTab() highlight rows, the live count
// badges, and the mobile/desktop toggle wiring.
func TestHTMLUIV32Sidebar(t *testing.T) {
	for _, marker := range []string{
		`<nav id="sidebar">`,
		"SIDEBAR_GROUPS",
		"OPERATIONS",
		"SUPPORT & FIELD",
		"DIAGNOSTICS & TOOLS",
		"REPORTS & ADMIN",
		"'themes', 'UI Templates'",
		"'audit', 'Monthly Reports & Audit'",
		"id=\"tab-' + key",
		"'cat-count'",
		"'jobs-pill-count'",
		"window.toggleNav",
		"nav-collapsed",
		"brand-hamb",
		"nav-overlay",
	} {
		if !strings.Contains(htmlUI, marker) {
			t.Errorf("htmlUI missing sidebar marker %q", marker)
		}
	}
}

// TestHTMLUIV32CopyrightFooter asserts the hardcoded copyright footer survives
// the redesign unchanged.
func TestHTMLUIV32CopyrightFooter(t *testing.T) {
	if !strings.Contains(htmlUI, "TS @by Zahir Shah") {
		t.Errorf("htmlUI missing hardcoded copyright footer %q", "TS @by Zahir Shah")
	}
}
