package main

import (
	"net/http"
	"regexp"
	"strings"
	"testing"
)

// seedReportFixture populates independent in-memory stores with controlled
// timestamps across two calendar months (2026-10 and 2026-11) so the monthly
// report endpoint can be asserted without depending on the global audit/ticket
// state or on the "now" clock used by the add/upsert helpers.
//
// Attribute every record to a single technician (tech-1) so JobsDone,
// Successful and SuccessPct roll up into exactly one row we can assert on.
func seedReportFixture(t *testing.T) (*ticketStore, *bookingStore, *remoteStore, *technicianStore) {
	t.Helper()
	tickets, bookings, remote, ts := v29TestStores(t)

	if _, err := ts.upsert(Technician{
		ID: "tech-1", Name: "Zed Technician", Badge: "T-99",
		Role: "technician", Active: true,
	}, ""); err != nil {
		t.Fatalf("seed technician: %v", err)
	}

	tickets.tickets = []Ticket{
		// 2026-11: two resolved, one open escalated.
		{ID: "t1", Timestamp: "2026-11-05T10:00:00Z", TreeID: "net-troubleshoot", AssignedTo: "tech-1", Resolution: "Fixed"},
		{ID: "t2", Timestamp: "2026-11-10T11:00:00Z", TreeID: "net-troubleshoot", AssignedTo: "tech-1", Resolution: "Fixed"},
		{ID: "t3", Timestamp: "2026-11-15T12:00:00Z", TreeID: "wifi-issue", AssignedTo: "tech-1", Status: "open", Escalated: true},
		// 2026-10: two resolved (previous period baseline).
		{ID: "t4", Timestamp: "2026-10-05T10:00:00Z", TreeID: "net-troubleshoot", AssignedTo: "tech-1", Resolution: "Fixed"},
		{ID: "t5", Timestamp: "2026-10-06T10:00:00Z", TreeID: "wifi-issue", AssignedTo: "tech-1", Resolution: "Fixed"},
	}

	bookings.bookings = []booking{
		{ID: "b1", Start: "2026-11-12T09:00:00Z", Status: "done", AssignedTo: "tech-1"},
	}

	remote.sessions = map[string]*remoteSession{
		"IT-1234": {Code: "IT-1234", CreatedAt: "2026-11-13T10:00:00Z", Status: "finished", AssignedTo: "tech-1"},
	}
	// A session in the previous month must not leak into the 2026-11 report.
	remote.sessions["IT-9999"] = &remoteSession{Code: "IT-9999", CreatedAt: "2026-10-20T10:00:00Z", Status: "finished", AssignedTo: "tech-1"}

	return tickets, bookings, remote, ts
}

func TestReportsEndpointMonth(t *testing.T) {
	tickets, bookings, remote, ts := seedReportFixture(t)

	w := adminReq(http.MethodGet, "/api/reports?month=2026-11", nil, handleReports(tickets, bookings, remote, ts))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%q", w.Code, w.Body.String())
	}

	var rep monthReport
	decodeJSON(t, w, &rep)

	if rep.Month != "2026-11" {
		t.Errorf("month = %q, want 2026-11", rep.Month)
	}
	if !rep.OK {
		t.Error("ok not set")
	}

	s := rep.Summary
	if s.TicketsTotal != 3 {
		t.Errorf("tickets_total = %d, want 3", s.TicketsTotal)
	}
	if s.Resolved != 2 {
		t.Errorf("resolved = %d, want 2", s.Resolved)
	}
	if s.Unresolved != 1 {
		t.Errorf("unresolved = %d, want 1", s.Unresolved)
	}
	if s.RemoteSessions != 1 {
		t.Errorf("remote_sessions = %d, want 1", s.RemoteSessions)
	}
	if s.OnSiteVisits != 1 {
		t.Errorf("on_site_visits = %d, want 1", s.OnSiteVisits)
	}
	if s.Escalations != 1 {
		t.Errorf("escalations = %d, want 1", s.Escalations)
	}
	if s.SuccessPct != 66.7 {
		t.Errorf("success_pct = %.1f, want 66.7", s.SuccessPct)
	}

	if rep.Previous == nil {
		t.Fatal("previous summary is nil, want the 2026-10 period")
	}
	if rep.Previous.TicketsTotal != 2 {
		t.Errorf("previous.tickets_total = %d, want 2", rep.Previous.TicketsTotal)
	}
	if rep.Previous.Resolved != 2 {
		t.Errorf("previous.resolved = %d, want 2", rep.Previous.Resolved)
	}

	// Workflow breakdown for the current month.
	counts := map[string]int{}
	resolved := map[string]int{}
	for _, wf := range rep.Workflows {
		counts[wf.TreeID] = wf.Count
		resolved[wf.TreeID] = wf.Resolved
	}
	if counts["net-troubleshoot"] != 2 {
		t.Errorf("net-troubleshoot count = %d, want 2", counts["net-troubleshoot"])
	}
	if counts["wifi-issue"] != 1 {
		t.Errorf("wifi-issue count = %d, want 1", counts["wifi-issue"])
	}
	if resolved["net-troubleshoot"] != 2 {
		t.Errorf("net-troubleshoot resolved = %d, want 2", resolved["net-troubleshoot"])
	}
	if resolved["wifi-issue"] != 0 {
		t.Errorf("wifi-issue resolved = %d, want 0", resolved["wifi-issue"])
	}

	if len(rep.Technicians) != 1 {
		t.Fatalf("technicians rows = %d, want 1", len(rep.Technicians))
	}
	trow := rep.Technicians[0]
	if trow.ID != "tech-1" {
		t.Errorf("tech id = %q, want tech-1", trow.ID)
	}
	if trow.Name != "Zed Technician" {
		t.Errorf("tech name = %q, want Zed Technician", trow.Name)
	}
	if trow.JobsDone != 4 {
		t.Errorf("jobs_done = %d, want 4 (2 tickets + 1 booking + 1 remote)", trow.JobsDone)
	}
	if trow.Successful != 2 {
		t.Errorf("successful = %d, want 2", trow.Successful)
	}
	if trow.SuccessPct != 66.7 {
		t.Errorf("success_pct = %.1f, want 66.7", trow.SuccessPct)
	}
	if trow.Tickets != 3 {
		t.Errorf("tickets = %d, want 3", trow.Tickets)
	}
	if trow.RemoteJobs != 1 {
		t.Errorf("remote_jobs = %d, want 1", trow.RemoteJobs)
	}
	if trow.OnSiteJobs != 1 {
		t.Errorf("on_site_jobs = %d, want 1", trow.OnSiteJobs)
	}
	if trow.Escalations != 1 {
		t.Errorf("escalations = %d, want 1", trow.Escalations)
	}
}

func TestReportsEndpointAll(t *testing.T) {
	tickets, bookings, remote, ts := seedReportFixture(t)

	w := adminReq(http.MethodGet, "/api/reports?month=all", nil, handleReports(tickets, bookings, remote, ts))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%q", w.Code, w.Body.String())
	}

	var rep monthReport
	decodeJSON(t, w, &rep)

	if rep.Summary.TicketsTotal != 5 {
		t.Errorf("tickets_total = %d, want 5 (all seeded tickets)", rep.Summary.TicketsTotal)
	}
	if rep.Summary.RemoteSessions != 2 {
		t.Errorf("remote_sessions = %d, want 2 (both months)", rep.Summary.RemoteSessions)
	}
	if rep.Previous != nil {
		t.Errorf("previous = %+v, want nil for all-time report", rep.Previous)
	}
}

func TestReportsFrontendHelpersPresent(t *testing.T) {
	for _, fn := range []string{"buildReportHTML", "exportReportCSV", "sortAuditTech", "monthOptions", "reportDelta", "fmtNum"} {
		if !regexp.MustCompile(`function\s+` + fn + `\s*\(`).MatchString(htmlUI) {
			t.Errorf("embedded JS is missing %q helper", fn)
		}
	}
	// The report card must be wired into the audit render, and the month filter
	// must drive a re-fetch so changing periods refreshes the KPIs.
	if !strings.Contains(htmlUI, "buildReportHTML(auditReport)") {
		t.Error("audit view does not render buildReportHTML(auditReport)")
	}
	if !strings.Contains(htmlUI, "/api/reports?month=") {
		t.Error("audit view is missing the /api/reports?month= fetch")
	}
}
