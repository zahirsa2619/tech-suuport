package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

/* ================= v26.0: remoteStore ================= */

func TestRemoteStoreLifecycle(t *testing.T) {
	rs := newRemoteStore()

	s := rs.create()
	if s.Code == "" {
		t.Fatal("create() returned a session without a code")
	}
	if !strings.HasPrefix(s.Code, "IT-") {
		t.Fatalf("expected code prefix IT-, got %q", s.Code)
	}
	if s.Status != "ready" {
		t.Fatalf("new session status = %q, want ready", s.Status)
	}

	if got, ok := rs.get(s.Code); !ok || got.Code != s.Code {
		t.Fatalf("get(%q) missing or wrong code", s.Code)
	}
	if len(rs.list()) != 1 {
		t.Fatalf("list() len = %d, want 1", len(rs.list()))
	}

	// agent check-in flips ready -> connected
	if !rs.agentCheckin(s.Code) {
		t.Fatal("agentCheckin returned false for known session")
	}
	if got, _ := rs.get(s.Code); got.Status != "connected" {
		t.Fatalf("after checkin status = %q, want connected", got.Status)
	}
	if got, _ := rs.get(s.Code); got.LastSeen == "" {
		t.Fatal("agentCheckin did not stamp last_seen")
	}

	if rs.agentCheckin("IT-0000") {
		t.Fatal("agentCheckin returned true for unknown session")
	}

	rs.end(s.Code)
	if len(rs.list()) != 0 {
		t.Fatal("end() did not remove the session")
	}
}

func TestRemoteStoreQueueAndCommands(t *testing.T) {
	rs := newRemoteStore()
	s := rs.create()

	if _, ok := rs.queueTask(s.Code, "t", nil); ok {
		t.Fatal("queueTask accepted empty commands")
	}
	// queueTask guards against empty commands
	if _, ok := rs.queueTask(s.Code, "t", []string{}); ok {
		t.Fatal("queueTask accepted empty commands slice")
	}

	task, ok := rs.queueTask(s.Code, "Diagnose", []string{"# gather info", "ping 8.8.8.8"})
	if !ok {
		t.Fatal("queueTask failed for known session")
	}
	if task.Status != "queued" {
		t.Fatalf("task status = %q, want queued", task.Status)
	}
	if len(task.Queue) != 2 {
		t.Fatalf("expected 2 queued commands, got %d", len(task.Queue))
	}
	if task.Queue[0].Kind != "info" || task.Queue[1].Kind != "command" {
		t.Fatalf("kinds not inferred: %q, %q", task.Queue[0].Kind, task.Queue[1].Kind)
	}

	if _, ok := rs.queueTask("IT-9999", "t", []string{"cmd"}); ok {
		t.Fatal("queueTask succeeded for unknown session")
	}

	// poll picks commands in order and marks them running
	first := rs.nextCommandFor(s.Code)
	if first == nil || first.Kind != "info" {
		t.Fatalf("first command = %+v, want info", first)
	}
	if first.Status != "running" {
		t.Fatalf("first command status = %q, want running", first.Status)
	}

	second := rs.nextCommandFor(s.Code)
	if second == nil || second.Kind != "command" {
		t.Fatalf("second command = %+v, want command", second)
	}

	if rs.nextCommandFor(s.Code) != nil {
		t.Fatal("nextCommandFor returned a command after queue drained")
	}

	// completing the second command finishes the task only when all are done
	rs.completeCommand(s.Code, second.ID, "output", "done")
	got, _ := rs.get(s.Code)
	if got.Tasks[0].Status == "done" {
		t.Fatal("task marked done before all commands completed")
	}
	rs.completeCommand(s.Code, first.ID, "info done", "done")
	got, _ = rs.get(s.Code)
	if got.Tasks[0].Status != "done" {
		t.Fatalf("task status = %q, want done", got.Tasks[0].Status)
	}

	// deny marks refused without executing
	dtask, _ := rs.queueTask(s.Code, "Deny", []string{"rm -rf /tmp/x"})
	dc := rs.nextCommandFor(s.Code)
	if dc == nil {
		t.Fatal("expected a command for deny test")
	}
	rs.denyCommand(s.Code, dc.ID, "user refused")
	got, _ = rs.get(s.Code)
	denied := got.Tasks[len(got.Tasks)-1]
	_ = dtask
	if denied.Status != "denied" {
		t.Fatalf("denied task status = %q, want denied", denied.Status)
	}
}

/* ================= v26.0: bookingStore ================= */

func TestBookingStoreCRUDAndAlarms(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bookings.json")
	bs := newBookingStore(path)

	// in the future so the alarm is not due yet
	start := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	b, err := bs.upsert(booking{Title: "Printer repair", Start: start, End: start, AlarmMin: 30})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if b.ID == "" {
		t.Fatal("upsert did not assign an ID")
	}

	if len(bs.all()) != 1 {
		t.Fatalf("all() len = %d, want 1", len(bs.all()))
	}

	// upsert with an existing ID updates in place
	updated, err := bs.upsert(booking{ID: b.ID, Title: "Printer repair (updated)", Start: start, End: start})
	if err != nil {
		t.Fatalf("upsert update: %v", err)
	}
	if updated.Title != "Printer repair (updated)" {
		t.Fatalf("updated title = %q", updated.Title)
	}
	if len(bs.all()) != 1 {
		t.Fatalf("update created a duplicate: len = %d", len(bs.all()))
	}

	if got := bs.dueAlarms(); len(got) != 0 {
		t.Fatalf("dueAlarms fired prematurely: %+v", got)
	}

	// a booking whose start has already passed its alarm window should fire now
	past := time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339)
	_, _ = bs.upsert(booking{Title: "Imminent", Start: past, End: past, AlarmMin: 1})

	due := bs.dueAlarms()
	if len(due) != 1 {
		t.Fatalf("dueAlarms len = %d, want 1 (imminent booking)", len(due))
	}
	if due[0].Title != "Imminent" {
		t.Fatalf("due alarm title = %q", due[0].Title)
	}
	if again := bs.dueAlarms(); len(again) != 0 {
		t.Fatalf("dueAlarms fired the same alarm twice: %+v", again)
	}

	if err := bs.delete(b.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if len(bs.all()) != 1 {
		t.Fatalf("delete removed wrong count: len = %d", len(bs.all()))
	}
}

func TestBookingStorePersistsToDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bookings.json")
	bs := newBookingStore(path)
	start := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	if _, err := bs.upsert(booking{Title: "Persisted", Start: start, End: start}); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	reloaded := newBookingStore(path)
	if len(reloaded.all()) != 1 || reloaded.all()[0].Title != "Persisted" {
		t.Fatalf("reload from disk failed: %+v", reloaded.all())
	}
}

/* ================= v26.0: chatBuffer ================= */

func TestChatBufferAddRecentSubscribe(t *testing.T) {
	cb := newChatBuffer()
	cb.add(chatMessage{Text: "one", Operator: "alice"})
	cb.add(chatMessage{Text: "two", Operator: "bob"})

	rec := cb.recent(10)
	if len(rec) != 2 {
		t.Fatalf("recent len = %d, want 2", len(rec))
	}
	if rec[1].Text != "two" {
		t.Fatalf("recent order: got %q last", rec[1].Text)
	}

	// subscription delivers live messages
	ch, cancel := cb.subscribe()
	defer cancel()
	cb.add(chatMessage{Text: "live"})
	select {
	case m := <-ch:
		if m.Text != "live" {
			t.Fatalf("subscribed message text = %q", m.Text)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for subscribed message")
	}

	// cancel stops delivery without panic on a later add
	cancel()
	cb.add(chatMessage{Text: "after-cancel"})

	// recent is capped
	small := newChatBuffer()
	for i := 0; i < 300; i++ {
		small.add(chatMessage{Text: "x"})
	}
	if got := len(small.recent(1000)); got != 200 {
		t.Fatalf("recent after cap = %d, want 200", got)
	}
}

/* ================= v26.0: effectivePublicURL / token guard ================= */

func TestEffectivePublicURL(t *testing.T) {
	old := serverCfg.publicURL
	t.Cleanup(func() { serverCfg.publicURL = old })

	serverCfg.publicURL = ""
	req := httptest.NewRequest("GET", "http://lan-local:8080/api/x", nil)
	if got := effectivePublicURL(req); got != "http://lan-local:8080" {
		t.Fatalf("fallback url = %q", got)
	}

	serverCfg.publicURL = "https://it.example.com/"
	if got := effectivePublicURL(req); got != "https://it.example.com" {
		t.Fatalf("public URL trim = %q", got)
	}
	// a nil request still resolves to the configured public URL
	if got := effectivePublicURL(nil); got != "https://it.example.com" {
		t.Fatalf("nil request with public URL = %q", got)
	}

	// with both empty and no request it resolves to "" (cannot build a URL)
	serverCfg.publicURL = ""
	if got := effectivePublicURL(nil); got != "" {
		t.Fatalf("nil request with no public URL = %q, want empty", got)
	}
}

func TestConstantTimeEqual(t *testing.T) {
	if !constantTimeEqual("abc", "abc") {
		t.Fatal("equal strings reported unequal")
	}
	if constantTimeEqual("abc", "abd") {
		t.Fatal("different strings reported equal")
	}
	if constantTimeEqual("abc", "ab") {
		t.Fatal("different-length strings reported equal")
	}
}

func TestNewRootHandlerTokenGuard(t *testing.T) {
	oldToken := serverCfg.clientToken
	oldEnv, envSet := os.LookupEnv("REQUIRE_CLIENT_TOKEN")
	t.Cleanup(func() {
		serverCfg.clientToken = oldToken
		if envSet {
			_ = os.Setenv("REQUIRE_CLIENT_TOKEN", oldEnv)
		} else {
			_ = os.Unsetenv("REQUIRE_CLIENT_TOKEN")
		}
	})
	_ = os.Setenv("REQUIRE_CLIENT_TOKEN", "1")
	serverCfg.clientToken = "sekret-token"

	mux := http.NewServeMux()
	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("pong"))
	})
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	// guarded mode: no token -> 403
	root := newRootHandler(mux, true)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/ping", nil)
	root.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("no-token status = %d, want 403", rr.Code)
	}

	// guarded mode: correct token -> 200
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/ping", nil)
	req.Header.Set("X-Client-Token", "sekret-token")
	root.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("correct-token status = %d, want 200", rr.Code)
	}

	// health is exempt
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/health", nil)
	root.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("health status = %d, want 200", rr.Code)
	}

	// unguarded mode passes everything through
	open := newRootHandler(mux, false)
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/ping", nil)
	open.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("open-mode status = %d, want 200", rr.Code)
	}
}

func TestTokenLockedAllowsWhenTokenBlank(t *testing.T) {
	oldToken := serverCfg.clientToken
	oldEnv, envSet := os.LookupEnv("REQUIRE_CLIENT_TOKEN")
	t.Cleanup(func() {
		serverCfg.clientToken = oldToken
		if envSet {
			_ = os.Setenv("REQUIRE_CLIENT_TOKEN", oldEnv)
		} else {
			_ = os.Unsetenv("REQUIRE_CLIENT_TOKEN")
		}
	})
	_ = os.Setenv("REQUIRE_CLIENT_TOKEN", "1")
	serverCfg.clientToken = "" // blank token must not lock everyone out

	req := httptest.NewRequest("GET", "/api/x", nil)
	if tokenLocked(req) {
		t.Fatal("tokenLocked true with blank CLIENT_TOKEN")
	}
}

/* ================= v26.0: handler integration ================= */

func TestRemoteHandlersFlow(t *testing.T) {
	old := serverCfg.publicURL
	t.Cleanup(func() { serverCfg.publicURL = old })
	serverCfg.publicURL = "https://it.example.com"

	rs := newRemoteStore()

	// create session
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/remote/session", nil)
	req.Host = "it.example.com"
	handleRemoteSession(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("create session status = %d, body=%s", rr.Code, rr.Body.String())
	}
	var created map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	code, _ := created["code"].(string)
	if code == "" {
		t.Fatal("create response missing code")
	}
	pubURL, _ := created["public_url"].(string)
	if !strings.HasPrefix(pubURL, "https://it.example.com") {
		t.Fatalf("public_url = %q", pubURL)
	}

	// queue a task
	taskBody := map[string]interface{}{"session": code, "title": "Diag", "commands": []string{"cmd1", "cmd2"}}
	bb, _ := json.Marshal(taskBody)
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/remote/task", strings.NewReader(string(bb)))
	handleRemoteTask(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("queue task status = %d, body=%s", rr.Code, rr.Body.String())
	}

	// checkin + poll picks first command
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/remote/checkin?code="+code, nil)
	handleRemoteCheckin(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("checkin status = %d", rr.Code)
	}

	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/remote/poll?code="+code, nil)
	handleRemotePoll(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("poll status = %d, body=%s", rr.Code, rr.Body.String())
	}
	var polled map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &polled); err != nil {
		t.Fatalf("decode poll: %v", err)
	}
	cid, _ := polled["command_id"].(string)
	if cid == "" {
		t.Fatalf("poll returned no command_id: %v", polled)
	}

	// report the result
	resBody, _ := json.Marshal(map[string]string{"code": code, "command_id": cid, "result": "ok", "status": "done"})
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/remote/result", strings.NewReader(string(resBody)))
	handleRemoteResult(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("result status = %d, body=%s", rr.Code, rr.Body.String())
	}

	// status lists the session (admin gate via X-Admin-PIN)
	oldPin, pinSet := os.LookupEnv("ADMIN_PIN")
	t.Cleanup(func() {
		if pinSet {
			_ = os.Setenv("ADMIN_PIN", oldPin)
		} else {
			_ = os.Unsetenv("ADMIN_PIN")
		}
	})
	_ = os.Setenv("ADMIN_PIN", "7777")
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/remote/status", nil)
	handleRemoteStatus(rs)(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status without admin PIN = %d, want 401", rr.Code)
	}
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/remote/status", nil)
	req.Header.Set("X-Admin-PIN", "7777")
	handleRemoteStatus(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status with admin PIN = %d, body=%s", rr.Code, rr.Body.String())
	}
	var statusResp struct {
		Sessions []remoteSession `json:"sessions"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &statusResp); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if len(statusResp.Sessions) != 1 {
		t.Fatalf("status sessions len = %d, want 1", len(statusResp.Sessions))
	}

	// agent script serves for a known session
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/remote/agent.ps1?code="+code, nil)
	handleRemoteAgentScript(rs)(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), code) {
		t.Fatalf("agent.ps1 status=%d body missing code", rr.Code)
	}
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/remote/agent.sh?code="+code, nil)
	handleRemoteAgentScript(rs)(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), code) {
		t.Fatalf("agent.sh status=%d body missing code", rr.Code)
	}

	// NOTE: DELETE /api/remote/session/{code} is wired in main() to rs.end; the
	// store-level termination is covered by TestRemoteStoreLifecycle above.
}

func TestBookingsHandlers(t *testing.T) {
	bs := newBookingStore(filepath.Join(t.TempDir(), "bookings.json"))

	// GET returns an empty list initially
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/bookings", nil)
	handleBookings(bs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET bookings status = %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), `"bookings"`) {
		t.Fatalf("GET bookings missing key: %s", rr.Body.String())
	}

	// POST creates a booking
	start := time.Now().Add(3 * time.Hour).UTC().Format(time.RFC3339)
	body, _ := json.Marshal(booking{Title: "Onsite call", Start: start, End: start, Location: "HQ", AlarmMin: 15})
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/bookings", strings.NewReader(string(body)))
	handleBookings(bs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST bookings status = %d, body=%s", rr.Code, rr.Body.String())
	}

	// DELETE via handleBookings DELETE branch
	if len(bs.all()) != 1 {
		t.Fatalf("bookings after POST len = %d", len(bs.all()))
	}
	id := bs.all()[0].ID
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("DELETE", "/api/bookings?id="+id, nil)
	handleBookings(bs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("DELETE bookings status = %d", rr.Code)
	}
	if len(bs.all()) != 0 {
		t.Fatalf("bookings after DELETE len = %d", len(bs.all()))
	}
}

func TestChatHandlers(t *testing.T) {
	cb := newChatBuffer()

	// empty text without voice is rejected
	bad, _ := json.Marshal(chatMessage{Text: "   "})
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/chat/send", strings.NewReader(string(bad)))
	handleChatSend(cb)(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("blank text status = %d, want 400", rr.Code)
	}

	// valid send
	msg, _ := json.Marshal(chatMessage{Text: "Hello", Operator: "operator"})
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/chat/send", strings.NewReader(string(msg)))
	handleChatSend(cb)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("chat send status = %d", rr.Code)
	}

	// recent returns the message
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/chat/recent", nil)
	handleChatRecent(cb)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("chat recent status = %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "Hello") {
		t.Fatalf("chat recent missing message: %s", rr.Body.String())
	}
}

func TestChatStreamSSE(t *testing.T) {
	cb := newChatBuffer()

	baseReq := httptest.NewRequest("GET", "/api/chat/stream", nil)
	ctx, cancel := context.WithCancel(baseReq.Context())
	defer cancel()
	req := baseReq.WithContext(ctx)

	rec := &lockedRecorder{header: make(http.Header)}

	done := make(chan struct{})
	go func() {
		handleChatStream(cb)(rec, req)
		close(done)
	}()

	// wait until the handler has started streaming (wrote the initial retry
	// line), which means it has subscribed to the buffer, then add a message
	var started bool
	for i := 0; i < 50; i++ {
		if strings.Contains(rec.String(), "retry: 3000") {
			started = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !started {
		t.Fatalf("SSE stream never started; body=%q", rec.String())
	}
	cb.add(chatMessage{Text: "seed"})
	var got bool
	for i := 0; i < 50; i++ {
		if strings.Contains(rec.String(), "seed") {
			got = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	<-done

	if !got {
		t.Fatalf("SSE stream did not deliver message; body=%q", rec.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("SSE content-type = %q", ct)
	}
}

func TestVoiceSignalHandlers(t *testing.T) {
	// signal store must be a clean map
	handler := handleVoiceSignal()
	sig, _ := json.Marshal(map[string]string{"session": "S1", "sdp": "dGVzdA==", "kind": "offer"})

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/voice/signal", strings.NewReader(string(sig)))
	handler(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("voice signal status = %d", rr.Code)
	}

	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/voice/poll?session=S1", nil)
	handleVoiceSignalGet()(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("voice poll status = %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "dGVzdA==") {
		t.Fatalf("voice poll missing sdp: %s", rr.Body.String())
	}

	// unknown session returns empty sdp
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/voice/poll?session=MISSING", nil)
	handleVoiceSignalGet()(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"sdp":""`) {
		t.Fatalf("voice poll unknown session status=%d body=%s", rr.Code, rr.Body.String())
	}
}

// lockedRecorder is a goroutine-safe http.ResponseWriter for streaming-handler
// tests: the SSE handler writes from one goroutine while the test polls the
// accumulated body from another, so a plain httptest.ResponseRecorder would be
// a data race under -race.
type lockedRecorder struct {
	mu     sync.Mutex
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *lockedRecorder) Header() http.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.header
}

func (w *lockedRecorder) WriteHeader(status int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.status == 0 {
		w.status = status
	}
}

func (w *lockedRecorder) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.Write(p)
}

func (w *lockedRecorder) Flush() {
	// no-op: the body buffer is flushed lazily via String() in this test.
}

func (w *lockedRecorder) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.String()
}
