package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

/* ================= v27.0: remote desktop control store ================= */

func TestRemoteFrameLifecycle(t *testing.T) {
	rs := newRemoteStore()
	s := rs.create()

	jpeg := []byte("\xFF\xD8fake-jpeg-data")
	if !rs.storeFrame(s.Code, jpeg, 1280, 720) {
		t.Fatal("storeFrame failed for known session")
	}
	data, w, h, rev, ok := rs.frame(s.Code)
	if !ok {
		t.Fatal("frame() reports not ok after store")
	}
	if !bytes.Equal(data, jpeg) {
		t.Fatal("frame() data differs from stored")
	}
	if w != 1280 || h != 720 {
		t.Fatalf("frame resolution = %dx%d, want 1280x720", w, h)
	}
	if rev <= 0 {
		t.Fatalf("frame rev = %d, want >0", rev)
	}

	// unknown session has no frame
	if _, _, _, _, ok := rs.frame("IT-0000"); ok {
		t.Fatal("frame() ok for unknown session")
	}
	// a session with no frame stored reports not ok
	other := rs.create()
	if _, _, _, _, ok := rs.frame(other.Code); ok {
		t.Fatal("frame() ok for session with no stored frame")
	}
	// empty frame (len 0) is treated as absent
	rs.storeFrame(other.Code, []byte(""), 10, 10)
	if _, _, _, _, ok := rs.frame(other.Code); ok {
		t.Fatal("frame() ok for empty frame")
	}
	// storeFrame on unknown session fails
	if rs.storeFrame("IT-0000", []byte("x"), 1, 1) {
		t.Fatal("storeFrame succeeded for unknown session")
	}
}

func TestRemoteInputQueueAndDrain(t *testing.T) {
	rs := newRemoteStore()
	s := rs.create()

	// control not on yet => queueInput rejected
	if rs.queueInput(s.Code, remoteInput{Type: "move", X: 10, Y: 20}) {
		t.Fatal("queueInput accepted before control enabled")
	}
	rs.setControlOn(s.Code, true)
	if !rs.queueInput(s.Code, remoteInput{Type: "move", X: 10, Y: 20}) {
		t.Fatal("queueInput rejected after control enabled")
	}
	rs.queueInput(s.Code, remoteInput{Type: "click", X: 30, Y: 40})
	rs.queueInput(s.Code, remoteInput{Type: "text", Text: "hello"})

	// drain returns FIFO in order
	evts := rs.drainInput(s.Code)
	if len(evts) != 3 {
		t.Fatalf("drain len = %d, want 3", len(evts))
	}
	if evts[0].Type != "move" || evts[2].Type != "text" || evts[2].Text != "hello" {
		t.Fatalf("drain order wrong: %+v", evts)
	}

	// drain on empty queue returns nil
	if got := rs.drainInput(s.Code); got != nil {
		t.Fatalf("drain on empty = %+v, want nil", got)
	}

	// unknown session: queue rejected, drain nil
	if rs.queueInput("IT-0000", remoteInput{Type: "key"}) {
		t.Fatal("queueInput accepted for unknown session")
	}
	if got := rs.drainInput("IT-0000"); got != nil {
		t.Fatalf("drain unknown session = %+v, want nil", got)
	}
}

func TestRemoteQueueDropsOldestWhenFull(t *testing.T) {
	rs := newRemoteStore()
	s := rs.create()
	rs.setControlOn(s.Code, true)

	// fill to cap and one beyond; queueInput drops the oldest
	for i := 0; i < maxRemoteInputQueue+5; i++ {
		rs.queueInput(s.Code, remoteInput{Type: "move", X: i})
	}
	evts := rs.drainInput(s.Code)
	if len(evts) != maxRemoteInputQueue {
		t.Fatalf("drain len = %d, want cap %d", len(evts), maxRemoteInputQueue)
	}
	// newest (highest X) survived, oldest dropped
	if evts[len(evts)-1].X != maxRemoteInputQueue+4 {
		t.Fatalf("newest event X = %d, want %d (oldest should be dropped)", evts[len(evts)-1].X, maxRemoteInputQueue+4)
	}
	if evts[0].X != 5 {
		t.Fatalf("first remaining event X = %d, want 5 (oldest dropped)", evts[0].X)
	}
}

func TestRemoteFileAddListDownload(t *testing.T) {
	rs := newRemoteStore()
	s := rs.create()

	f, ok := rs.addFile(s.Code, remoteFile{Name: "patch.sh", Type: "text/x-sh", Data: []byte("echo hi")})
	if !ok || f.ID == "" {
		t.Fatalf("addFile failed: ok=%v f=%+v", ok, f)
	}
	if f.FromAgent {
		t.Fatal("operator-pushed file marked FromAgent")
	}

	af, ok := rs.addFile(s.Code, remoteFile{Name: "screenshot.png", Data: []byte("png"), FromAgent: true})
	if !ok || !af.FromAgent {
		t.Fatalf("agent upload addFile failed: ok=%v", ok)
	}

	if got := len(rs.listFiles(s.Code)); got != 2 {
		t.Fatalf("listFiles len = %d, want 2", got)
	}

	// download by id works for both directions
	got, ok := rs.file(s.Code, f.ID)
	if !ok || string(got.Data) != "echo hi" {
		t.Fatalf("file(id) by operator id failed: ok=%v data=%q", ok, got.Data)
	}
	got, ok = rs.file(s.Code, af.ID)
	if !ok || string(got.Data) != "png" {
		t.Fatalf("file(id) by agent id failed: ok=%v data=%q", ok, got.Data)
	}

	if _, ok := rs.file(s.Code, "bogus"); ok {
		t.Fatal("file(id) found bogus id")
	}
	if _, ok := rs.file("IT-0000", f.ID); ok {
		t.Fatal("file(id) succeeded for unknown session")
	}

	// per-file cap is enforced
	over := bytes.Repeat([]byte("x"), maxRemoteFileBytes+1)
	if _, ok := rs.addFile(s.Code, remoteFile{Name: "big", Data: over}); ok {
		t.Fatal("addFile accepted a file over maxRemoteFileBytes")
	}

	// push 25 MB files until the 80 MB session budget is exhausted
	big := bytes.Repeat([]byte("y"), maxRemoteFileBytes)
	for i := 0; i < 3; i++ {
		if _, ok := rs.addFile(s.Code, remoteFile{Name: "big-ok", Data: big}); !ok {
			t.Fatalf("addFile rejected a 25 MB file while under the session budget (push %d)", i)
		}
	}
	// a fourth 25 MB file exceeds 80 MB and must be rejected
	if _, ok := rs.addFile(s.Code, remoteFile{Name: "big-exceed", Data: big}); ok {
		t.Fatal("addFile accepted a file over the session budget")
	}
}

func TestRemoteControlFlags(t *testing.T) {
	rs := newRemoteStore()
	s := rs.create()

	if !rs.setControl(s.Code, true) {
		t.Fatal("setControl failed")
	}
	if rs.setControl("IT-0000", true) {
		t.Fatal("setControl succeeded for unknown session")
	}
	got, _ := rs.get(s.Code)
	if !got.ControlAllowed {
		t.Fatal("ControlAllowed not set")
	}
	if !rs.setControlOn(s.Code, true) {
		t.Fatal("setControlOn failed")
	}
	got, _ = rs.get(s.Code)
	if !got.InputControlOn {
		t.Fatal("InputControlOn not set")
	}
	if rs.setControlOn("IT-0000", true) {
		t.Fatal("setControlOn succeeded for unknown session")
	}
}

/* ================= v27.0: handler integration ================= */

func TestRemoteFrameHandlers(t *testing.T) {
	rs := newRemoteStore()
	s := rs.create()

	// GET before any frame => 404
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/remote/frame?code="+s.Code, nil)
	handleRemoteFrame(rs)(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("GET frame before upload status = %d, want 404", rr.Code)
	}

	// POST upload
	frameBody := bytes.Repeat([]byte{0xFF, 0xD8}, 100)
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/remote/frame?code="+s.Code+"&width=1920&height=1080", bytes.NewReader(frameBody))
	handleRemoteFrame(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST frame status = %d", rr.Code)
	}

	// GET now returns the frame + headers
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/remote/frame?code="+s.Code, nil)
	handleRemoteFrame(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET frame status = %d, want 200", rr.Code)
	}
	if !bytes.Equal(rr.Body.Bytes(), frameBody) {
		t.Fatal("GET frame body differs from uploaded")
	}
	if ct := rr.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("frame content-type = %q, want image/jpeg", ct)
	}
	if cc := rr.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("frame cache-control = %q, want no-store", cc)
	}
	if rr.Header().Get("X-Frame-Width") != "1920" || rr.Header().Get("X-Frame-Height") != "1080" {
		t.Fatalf("frame size headers = %sx%s", rr.Header().Get("X-Frame-Width"), rr.Header().Get("X-Frame-Height"))
	}
	if rr.Header().Get("X-Frame-Rev") == "" {
		t.Fatal("frame missing X-Frame-Rev header")
	}

	// POST frame too large => 413
	big := make([]byte, maxRemoteFrameBytes+1000)
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/remote/frame?code="+s.Code, bytes.NewReader(big))
	handleRemoteFrame(rs)(rr, req)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized frame status = %d, want 413", rr.Code)
	}

	// unknown session => 404 for both methods
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/remote/frame?code=IT-0000", nil)
	handleRemoteFrame(rs)(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown-session GET frame status = %d", rr.Code)
	}
}

func TestRemoteControlHandlers(t *testing.T) {
	rs := newRemoteStore()
	s := rs.create()

	// agent reports consent
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/remote/control?code="+s.Code+"&allowed=1", nil)
	handleRemoteControl(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST allowed status = %d", rr.Code)
	}

	// operator turns control on
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/remote/control?code="+s.Code+"&on=1", nil)
	handleRemoteControl(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST on status = %d", rr.Code)
	}

	// GET reflects flags
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/remote/control?code="+s.Code, nil)
	handleRemoteControl(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET control status = %d", rr.Code)
	}
	var ctrl map[string]interface{}
	_ = json.Unmarshal(rr.Body.Bytes(), &ctrl)
	if ctrl["allowed"] != true || ctrl["control_on"] != true || ctrl["input_control_on"] != true {
		t.Fatalf("control GET = %v, want allowed+on true", ctrl)
	}

	// unknown session => 404
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/remote/control?code=IT-0000", nil)
	handleRemoteControl(rs)(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown-session control GET status = %d", rr.Code)
	}
}

func TestRemoteInputHandlers(t *testing.T) {
	rs := newRemoteStore()
	s := rs.create()

	// control off => events rejected
	post := func(evts []remoteInput) (accepted, rejected int) {
		body, _ := json.Marshal(map[string]interface{}{"events": evts})
		rr := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/api/remote/input?code="+s.Code, bytes.NewReader(body))
		handleRemoteInput(rs)(rr, req)
		var res map[string]interface{}
		_ = json.Unmarshal(rr.Body.Bytes(), &res)
		if acceptedF, ok := res["accepted"].(float64); ok {
			accepted = int(acceptedF)
		}
		if rejectedF, ok := res["rejected"].(float64); ok {
			rejected = int(rejectedF)
		}
		return accepted, rejected
	}

	// build body with control on first
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/remote/control?code="+s.Code+"&on=1", nil)
	handleRemoteControl(rs)(rr, req)
	_ = rr

	acc, rej := post([]remoteInput{{Type: "move", X: 1, Y: 2}, {Type: "text", Text: "hi"}})
	if acc != 2 || rej != 0 {
		t.Fatalf("accepted=%d rejected=%d, want 2/0", acc, rej)
	}

	// unknown type is rejected
	acc, rej = post([]remoteInput{{Type: "bad-type"}})
	if acc != 0 || rej != 1 {
		t.Fatalf("bad type accepted=%d rejected=%d, want 0/1", acc, rej)
	}

	// agent drains
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/remote/input?code="+s.Code, nil)
	handleRemoteInput(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET input status = %d", rr.Code)
	}
	var drained struct {
		Events []remoteInput `json:"events"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &drained)
	if len(drained.Events) != 2 || drained.Events[0].Type != "move" || drained.Events[1].Type != "text" {
		t.Fatalf("drained events = %+v, want 2 FIFO events", drained.Events)
	}
}

func TestRemoteFileHandlers(t *testing.T) {
	rs := newRemoteStore()
	s := rs.create()

	// operator pushes a multipart file
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "fix.sh")
	_, _ = fw.Write([]byte("#!/bin/sh\necho fixed"))
	mw.Close()

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/remote/file?code="+s.Code, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	handleRemoteFile(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("push file status = %d, body=%s", rr.Code, rr.Body.String())
	}
	var pushed map[string]interface{}
	_ = json.Unmarshal(rr.Body.Bytes(), &pushed)
	id, _ := pushed["file"].(map[string]interface{})["id"].(string)
	if id == "" {
		t.Fatalf("push response missing file id: %s", rr.Body.String())
	}

	// list shows the file metadata (no Data in list)
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/remote/file?code="+s.Code, nil)
	handleRemoteFile(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("list file status = %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "fix.sh") {
		t.Fatalf("list files missing name: %s", rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "#!/bin/sh") {
		t.Fatal("list files leaked Data payload")
	}

	// download by id returns content + disposition
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/remote/file?code="+s.Code+"&id="+id, nil)
	handleRemoteFile(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("download file status = %d", rr.Code)
	}
	if !bytes.Contains(rr.Body.Bytes(), []byte("echo fixed")) {
		t.Fatal("download body missing content")
	}
	if !strings.Contains(rr.Header().Get("Content-Disposition"), "fix.sh") {
		t.Fatalf("download disposition = %q", rr.Header().Get("Content-Disposition"))
	}

	// agent upload via raw body
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/remote/file?code="+s.Code+"&from=agent&name=log.txt", strings.NewReader("log data"))
	handleRemoteFile(rs)(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("agent upload status = %d, body=%s", rr.Code, rr.Body.String())
	}

	// unknown session => 404
	rr = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/remote/file?code=IT-0000", nil)
	handleRemoteFile(rs)(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown-session file list status = %d", rr.Code)
	}
}

func TestSanitizeFilename(t *testing.T) {
	if got := sanitizeFilename("../evil/patch.sh"); got != ".._evil_patch.sh" {
		t.Fatalf("sanitizeFilename(%q) = %q", "../evil/patch.sh", got)
	}
	if got := sanitizeFilename("/etc/passwd"); got != "_etc_passwd" {
		t.Fatalf("sanitizeFilename(%q) = %q", "/etc/passwd", got)
	}
	if got := sanitizeFilename(""); got != "file.bin" {
		t.Fatalf("sanitizeFilename empty = %q", got)
	}
	if got := sanitizeFilename("a\tb"); got != "a_b" {
		t.Fatalf("sanitizeFilename tab = %q", got)
	}
}

/* ================= v27.0: agent script generation ================= */

func TestAgentScriptsContainV27Markers(t *testing.T) {
	code := "IT-ABC123"
	base := "https://it.example.com"

	ps1 := agentPS1(code, base)
	for _, want := range []string{
		code, base,
		"ControlAllowed", "KillSwitch", "PollInput", "ReplayInput",
		"UploadFrame", "/api/remote/frame", "/api/remote/input", "/api/remote/control",
		"screen", "consent",
	} {
		if !strings.Contains(ps1, want) {
			t.Errorf("agentPS1 missing %q", want)
		}
	}

	sh := agentSH(code, base)
	for _, want := range []string{
		code, base,
		"upload_frame", "poll_input", "replay_event", "detect_tools",
		"/api/remote/frame", "/api/remote/input", "/api/remote/control",
		"scrot", "xdotool", "osascript", "consent", "INT TERM",
	} {
		if !strings.Contains(sh, want) {
			t.Errorf("agentSH missing %q", want)
		}
	}

	// the extracted bash agent must at least parse with bash -n when bash exists
	if _, err := exec.LookPath("bash"); err == nil {
		dir := t.TempDir()
		path := dir + "/agent.sh"
		if werr := os.WriteFile(path, []byte(sh), 0o755); werr != nil {
			t.Fatalf("write agent.sh: %v", werr)
		}
		out, err := exec.Command("bash", "-n", path).CombinedOutput()
		if err != nil {
			t.Fatalf("agent.sh failed bash -n: %v\n%s", err, string(out))
		}
	}
}
