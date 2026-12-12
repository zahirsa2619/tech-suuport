package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func v29TestStores(t *testing.T) (*ticketStore, *bookingStore, *remoteStore, *technicianStore) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("AUTO_SEED_ADMIN", "0")
	t.Setenv("ADMIN_PIN", "test-admin-pin")
	tickets := newTicketStore(filepath.Join(dir, "tickets.json"))
	bookings := newBookingStore(filepath.Join(dir, "bookings.json"))
	remote := newRemoteStore()
	techs := newTechnicianStore(filepath.Join(dir, "technicians.json"))
	return tickets, bookings, remote, techs
}

func adminReq(method, target string, body interface{}, out http.HandlerFunc) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, target, jsonBody(body))
	r.Header.Set("X-Admin-PIN", "test-admin-pin")
	out(w, r)
	return w
}

func jsonBody(v interface{}) io.Reader {
	if v == nil {
		return nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return bytes.NewReader(data)
}

func decodeJSON(t *testing.T, w *httptest.ResponseRecorder, v interface{}) {
	t.Helper()
	if strings.TrimSpace(w.Body.String()) == "" {
		t.Fatalf("empty body (status %d)", w.Code)
	}
	if err := json.NewDecoder(w.Body).Decode(v); err != nil {
		t.Fatalf("decode error: %v (body=%q)", err, w.Body.String())
	}
}

func TestTechnicianCRUDAndPINAuth(t *testing.T) {
	_, _, _, ts := v29TestStores(t)

	createBody := map[string]interface{}{
		"name":   "Alice Technician",
		"badge":  "T-0101",
		"role":   "technician",
		"skills": []string{"networking", "wifi"},
		"pin":    "7788",
	}
	w := adminReq(http.MethodPost, "/api/technicians", createBody, handleTechnicians(ts))
	if w.Code != http.StatusOK {
		t.Fatalf("create status = %d, body=%q", w.Code, w.Body.String())
	}
	var created struct {
		OK         bool        `json:"ok"`
		Technician *Technician `json:"technician"`
	}
	decodeJSON(t, w, &created)
	if !created.OK || created.Technician == nil {
		t.Fatalf("create resp = %+v", created)
	}
	tech := created.Technician
	if tech.ID == "" {
		t.Fatal("created technician missing id")
	}
	if tech.PINHash != "" {
		t.Fatalf("created technician leaked pin_hash: %q", tech.PINHash)
	}

	list := adminReq(http.MethodGet, "/api/technicians", nil, handleTechnicians(ts))
	if list.Code != http.StatusOK {
		t.Fatalf("list status = %d", list.Code)
	}
	var listed struct {
		Technicians []Technician `json:"technicians"`
		Count       int          `json:"count"`
	}
	decodeJSON(t, list, &listed)
	if listed.Count != 1 || len(listed.Technicians) != 1 {
		t.Fatalf("list count = %d/%d, want 1", listed.Count, len(listed.Technicians))
	}
	if listed.Technicians[0].PINHash != "" {
		t.Fatalf("GET /technicians leaked pin_hash: %q", listed.Technicians[0].PINHash)
	}

	badAuth := httptest.NewRecorder()
	badReq := httptest.NewRequest(http.MethodPost, "/api/technicians/auth", jsonBody(map[string]interface{}{"id": tech.ID, "pin": "0000"}))
	handleTechnicianAuth(ts)(badAuth, badReq)
	if badAuth.Code != http.StatusUnauthorized {
		t.Fatalf("bad PIN auth status = %d, want 401", badAuth.Code)
	}

	goodAuth := httptest.NewRecorder()
	goodReq := httptest.NewRequest(http.MethodPost, "/api/technicians/auth", jsonBody(map[string]interface{}{"id": tech.ID, "pin": "7788"}))
	handleTechnicianAuth(ts)(goodAuth, goodReq)
	if goodAuth.Code != http.StatusOK {
		t.Fatalf("good PIN auth status = %d, body=%q", goodAuth.Code, goodAuth.Body.String())
	}
	var authResp struct {
		OK         bool        `json:"ok"`
		SignedIn   bool        `json:"signed_in"`
		Technician *Technician `json:"technician"`
	}
	decodeJSON(t, goodAuth, &authResp)
	if !authResp.OK || !authResp.SignedIn {
		t.Fatalf("auth resp unexpected: %+v", authResp)
	}
	if authResp.Technician == nil || authResp.Technician.PINHash != "" {
		t.Fatal("auth response must sanitise pin_hash")
	}

	del := adminReq(http.MethodDelete, "/api/technicians/"+tech.ID, nil, handleDeleteTechnician(ts))
	if del.Code != http.StatusOK {
		t.Fatalf("delete status = %d, body=%q", del.Code, del.Body.String())
	}
	if _, ok := ts.get(tech.ID); ok {
		t.Fatal("technician still present after delete")
	}
}

func TestTechnicianAuthByBadge(t *testing.T) {
	_, _, _, ts := v29TestStores(t)
	w := adminReq(http.MethodPost, "/api/technicians", map[string]interface{}{
		"name": "Bob Lead", "badge": "T-0202", "role": "lead", "pin": "3131",
	}, handleTechnicians(ts))
	var created struct {
		OK bool `json:"ok"`
	}
	decodeJSON(t, w, &created)
	if !created.OK {
		t.Fatalf("create failed: %s", w.Body.String())
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/technicians/auth", jsonBody(map[string]interface{}{"badge": "T-0202", "pin": "3131"}))
	handleTechnicianAuth(ts)(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("badge auth status = %d, body=%q", rec.Code, rec.Body.String())
	}
	var auth struct {
		Technician *Technician `json:"technician"`
	}
	decodeJSON(t, rec, &auth)
	if auth.Technician == nil || auth.Technician.Badge != "T-0202" {
		t.Fatalf("badge auth resolved wrong technician: %+v", auth)
	}
}

func TestTechnicianShiftLifecycle(t *testing.T) {
	_, _, _, ts := v29TestStores(t)
	w := adminReq(http.MethodPost, "/api/technicians", map[string]interface{}{
		"name": "Carl Shift", "role": "technician", "pin": "9191",
	}, handleTechnicians(ts))
	var created struct {
		OK bool `json:"ok"`
	}
	decodeJSON(t, w, &created)
	if !created.OK {
		t.Fatalf("create failed: %s", w.Body.String())
	}
	techID := ts.list()[0].ID

	start := httptest.NewRecorder()
	startReq := httptest.NewRequest(http.MethodPost, "/api/technicians/shift", jsonBody(map[string]interface{}{"id": techID, "state": "start"}))
	handleTechnicianShift(ts)(start, startReq)
	if start.Code != http.StatusOK {
		t.Fatalf("shift start status = %d, body=%q", start.Code, start.Body.String())
	}
	got, ok := ts.get(techID)
	if !ok || !got.OnShift {
		t.Fatalf("technician not on shift after start: %+v", got)
	}

	end := httptest.NewRecorder()
	endReq := httptest.NewRequest(http.MethodPost, "/api/technicians/shift", jsonBody(map[string]interface{}{"id": techID, "state": "end"}))
	handleTechnicianShift(ts)(end, endReq)
	if end.Code != http.StatusOK {
		t.Fatalf("shift end status = %d", end.Code)
	}
	got, _ = ts.get(techID)
	if got.OnShift {
		t.Fatal("technician still on shift after end")
	}
}

func TestTicketReassignAndEscalate(t *testing.T) {
	tickets, _, _, ts := v29TestStores(t)
	tech, err := ts.upsert(Technician{Name: "Dana Field", Role: "technician", Active: true}, "4242")
	if err != nil {
		t.Fatalf("upsert tech: %v", err)
	}
	tkt, err := tickets.add(Ticket{Symptom: "monitor no signal"})
	if err != nil {
		t.Fatalf("add ticket: %v", err)
	}

	w := adminReq(http.MethodPost, "/api/tickets/reassign", map[string]interface{}{
		"id": tkt.ID, "tech_id": tech.ID, "notes": "please follow up",
	}, handleTicketReassign(tickets, ts))
	if w.Code != http.StatusOK {
		t.Fatalf("reassign status = %d, body=%q", w.Code, w.Body.String())
	}
	allTickets := tickets.all()
	found := false
	for _, tk := range allTickets {
		if tk.ID == tkt.ID {
			found = true
			if tk.AssignedTo != tech.ID {
				t.Fatalf("ticket assigned to %q, want %q", tk.AssignedTo, tech.ID)
			}
			if tk.Escalated {
				t.Fatal("ticket unexpectedly escalated")
			}
			if len(tk.AuditTrail) == 0 {
				t.Fatal("ticket reassign did not append audit trail")
			}
		}
	}
	if !found {
		t.Fatalf("ticket %s not found after reassign", tkt.ID)
	}

	esc := adminReq(http.MethodPost, "/api/tickets/reassign", map[string]interface{}{
		"id": tkt.ID, "tech_id": tech.ID, "escalate": true,
	}, handleTicketReassign(tickets, ts))
	if esc.Code != http.StatusOK {
		t.Fatalf("escalate status = %d, body=%q", esc.Code, esc.Body.String())
	}
	for _, tk := range tickets.all() {
		if tk.ID == tkt.ID && !tk.Escalated {
			t.Fatal("ticket not flagged escalated")
		}
	}
}

func TestReassignRejectsUnknownTechnician(t *testing.T) {
	tickets, _, _, ts := v29TestStores(t)
	tkt, err := tickets.add(Ticket{Symptom: "x"})
	if err != nil {
		t.Fatalf("add ticket: %v", err)
	}
	w := adminReq(http.MethodPost, "/api/tickets/reassign", map[string]interface{}{
		"id": tkt.ID, "tech_id": "does-not-exist",
	}, handleTicketReassign(tickets, ts))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("unknown-tech status = %d, want 400 (body=%q)", w.Code, w.Body.String())
	}
}

func TestReconciliationTotals(t *testing.T) {
	tickets, bookings, remote, ts := v29TestStores(t)
	tech, err := ts.upsert(Technician{Name: "Eve Recon", Role: "technician", Active: true}, "1234")
	if err != nil {
		t.Fatalf("upsert tech: %v", err)
	}
	_ = ts.startShift(tech.ID)

	_, _ = tickets.add(Ticket{Symptom: "open assigned", AssignedTo: tech.ID})
	_, _ = tickets.add(Ticket{Symptom: "open unassigned"})
	_, _ = tickets.add(Ticket{Symptom: "resolved", Resolution: "done", AssignedTo: tech.ID, Escalated: true})

	_, _ = bookings.upsert(booking{AssignedTo: tech.ID})

	rs := remote.create()
	rs.AssignedTo = tech.ID

	resp := computeReconciliation(tickets, bookings, remote, ts)
	if resp.Totals.Technicians != 1 {
		t.Fatalf("technicians = %d, want 1", resp.Totals.Technicians)
	}
	if resp.Totals.OnShift != 1 {
		t.Fatalf("on_shift = %d, want 1", resp.Totals.OnShift)
	}
	if resp.Totals.Tickets != 3 {
		t.Fatalf("tickets = %d, want 3", resp.Totals.Tickets)
	}
	if resp.Totals.Escalated < 1 {
		t.Fatalf("escalated = %d, want >=1", resp.Totals.Escalated)
	}
	if len(resp.ByTechnician) != 1 {
		t.Fatalf("by_technician len = %d, want 1", len(resp.ByTechnician))
	}
	row := resp.ByTechnician[0]
	if row.Tickets < 2 {
		t.Fatalf("tech tickets = %d, want >=2", row.Tickets)
	}
}

func TestAuditStoreBounded(t *testing.T) {
	dir := t.TempDir()
	store := newAuditStore(filepath.Join(dir, "audit.json"))
	for i := 0; i < maxAuditEntries+50; i++ {
		store.add(auditEntry{Action: "signin", Actor: "t"})
	}
	got := store.list(maxAuditEntries)
	if len(got) != maxAuditEntries {
		t.Fatalf("audit entries = %d, want cap %d", len(got), maxAuditEntries)
	}
}

func TestMetricsOutput(t *testing.T) {
	tickets, bookings, remote, ts := v29TestStores(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	handleMetrics(tickets, bookings, remote, ts, nil)(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("metrics status = %d", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		"its_requests_total ",
		"its_playbooks 20000",
		"its_domains 152",
		"its_tickets_total ",
		"its_technicians_total 0",
		"its_technicians_on_shift 0",
		"go_goroutines ",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics body missing %q:\n%s", want, body)
		}
	}
}

func TestAuditEndpointCSV(t *testing.T) {
	audit.add(auditEntry{Action: "signin", Actor: "t-1"})
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/audit?format=csv", nil)
	handleAudit()(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("audit csv status = %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "text/csv") {
		t.Fatalf("audit csv content-type = %q", ct)
	}
	body := w.Body.String()
	if !strings.Contains(body, "ts,action,actor,target,detail") {
		t.Fatalf("audit csv missing header: %q", body)
	}
}
