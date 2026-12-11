package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The direct (browser-to-node) speedtest endpoints accept either an
// administrator session or a share-user self-service session, so share users
// can measure their own connection to a node from the /me page. The
// server-side node speedtest stays administrator-only: a share session must
// not reach it.
func TestSpeedtestDirectAcceptsShareSession(t *testing.T) {
	app := newTestApp(t)
	if _, err := app.db.CreateInitialUser("admin", "correct horse battery staple"); err != nil {
		t.Fatalf("CreateInitialUser: %v", err)
	}
	adminToken, err := generateToken(1, "admin")
	if err != nil {
		t.Fatalf("generateToken: %v", err)
	}
	res, err := app.db.db.Exec(`INSERT INTO share_users(username, password_hash) VALUES('speedtest-viewer', 'fixture')`)
	if err != nil {
		t.Fatalf("insert share user: %v", err)
	}
	shareID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("share user id: %v", err)
	}
	shareCookie := signShareSession(shareID, "fixture", time.Now())

	directTargets := app.shareOrAdminMiddleware(app.handleSpeedtestDirectTargets)
	callTargets := func(cookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/speedtest/direct-targets", nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		directTargets(rec, req)
		return rec
	}

	// No session -> 401.
	if rec := callTargets(nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no session: got %d, want 401", rec.Code)
	}
	// Admin session -> 200 with the master target.
	adminRec := callTargets(&http.Cookie{Name: sessionCookieName, Value: adminToken})
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin session: got %d, want 200 (body=%s)", adminRec.Code, adminRec.Body.String())
	}
	// Share session -> 200 with the master target.
	shareRec := callTargets(&http.Cookie{Name: shareSessionCookie, Value: shareCookie})
	if shareRec.Code != http.StatusOK {
		t.Fatalf("share session: got %d, want 200 (body=%s)", shareRec.Code, shareRec.Body.String())
	}
	var body struct {
		Targets []struct {
			NodeID   int64 `json:"node_id"`
			IsMaster bool  `json:"is_master"`
		} `json:"targets"`
	}
	if err := json.Unmarshal(shareRec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode direct-targets: %v", err)
	}
	if len(body.Targets) != 1 || !body.Targets[0].IsMaster || body.Targets[0].NodeID != 0 {
		t.Fatalf("expected only the master target, got %+v", body.Targets)
	}

	// Share session can also download the master test stream (1 MB).
	directStream := app.shareOrAdminMiddleware(app.handleSpeedtestDirectStream)
	streamReq := httptest.NewRequest(http.MethodGet, "/api/speedtest/direct-stream?bytes=1048576", nil)
	streamReq.AddCookie(&http.Cookie{Name: shareSessionCookie, Value: shareCookie})
	streamRec := httptest.NewRecorder()
	directStream(streamRec, streamReq)
	if streamRec.Code != http.StatusOK {
		t.Fatalf("share session on direct-stream: got %d, want 200", streamRec.Code)
	}
	if got := streamRec.Header().Get("Content-Length"); got != "1048576" {
		t.Fatalf("direct-stream Content-Length=%q, want 1048576", got)
	}
	n, err := io.Copy(io.Discard, streamRec.Result().Body)
	if err != nil {
		t.Fatalf("read direct-stream: %v", err)
	}
	if n != 1048576 {
		t.Fatalf("direct-stream bytes=%d, want 1048576", n)
	}

	// Share session must NOT reach the server-side node speedtest.
	adminOnly := app.authMiddleware(app.handleSpeedtestTargets)
	req := httptest.NewRequest(http.MethodGet, "/api/speedtest/targets", nil)
	req.AddCookie(&http.Cookie{Name: shareSessionCookie, Value: shareCookie})
	rec := httptest.NewRecorder()
	adminOnly(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("share session on node speedtest: got %d, want 401", rec.Code)
	}
}
