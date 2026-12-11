package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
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
	// Share session -> 200 with no targets and an explicit error: the
	// edge runtime is not set up in this test app, so the ISP selection
	// cannot run and the handler must not silently fall back to the
	// master (which would measure the wrong node).
	shareRec := callTargets(&http.Cookie{Name: shareSessionCookie, Value: shareCookie})
	if shareRec.Code != http.StatusOK {
		t.Fatalf("share session: got %d, want 200 (body=%s)", shareRec.Code, shareRec.Body.String())
	}
	var body struct {
		Targets []struct {
			NodeID   int64 `json:"node_id"`
			IsMaster bool  `json:"is_master"`
		} `json:"targets"`
		BlockedReason string `json:"blocked_reason"`
	}
	if err := json.Unmarshal(shareRec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode direct-targets: %v", err)
	}
	if len(body.Targets) != 0 {
		t.Fatalf("expected no targets when the edge runtime is unavailable, got %+v", body.Targets)
	}
	if body.BlockedReason == "" {
		t.Fatalf("expected a blocked_reason when the edge runtime is unavailable")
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

// A share user must get an explicit error (empty targets + a reason)
// when the edge runtime is unavailable, instead of silently falling back
// to the master node. An administrator is unaffected and still sees the
// master.
func TestSpeedtestDirectTargetsShareEdgesNil(t *testing.T) {
	app := newTestApp(t)
	if _, err := app.db.CreateInitialUser("admin", "correct horse battery staple"); err != nil {
		t.Fatalf("CreateInitialUser: %v", err)
	}
	adminToken, err := generateToken(1, "admin")
	if err != nil {
		t.Fatalf("generateToken: %v", err)
	}
	res, err := app.db.db.Exec(`INSERT INTO share_users(username, password_hash) VALUES('edges-nil-viewer', 'fixture')`)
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
	var body struct {
		Targets []struct {
			NodeID   int64 `json:"node_id"`
			IsMaster bool  `json:"is_master"`
		} `json:"targets"`
		BlockedReason string `json:"blocked_reason"`
	}
	decode := func(rec *httptest.ResponseRecorder) {
		t.Helper()
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode direct-targets: %v", err)
		}
	}

	// Share session: empty targets + an explicit reason.
	shareRec := callTargets(&http.Cookie{Name: shareSessionCookie, Value: shareCookie})
	if shareRec.Code != http.StatusOK {
		t.Fatalf("share session: got %d, want 200 (body=%s)", shareRec.Code, shareRec.Body.String())
	}
	decode(shareRec)
	if len(body.Targets) != 0 {
		t.Fatalf("share: expected no targets when edges is nil, got %+v", body.Targets)
	}
	if body.BlockedReason == "" {
		t.Fatalf("share: expected a blocked_reason when edges is nil")
	}

	// Admin session: unaffected, still sees the master.
	adminRec := callTargets(&http.Cookie{Name: sessionCookieName, Value: adminToken})
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin session: got %d, want 200 (body=%s)", adminRec.Code, adminRec.Body.String())
	}
	decode(adminRec)
	if len(body.Targets) != 1 || !body.Targets[0].IsMaster || body.Targets[0].NodeID != 0 {
		t.Fatalf("admin: expected only the master target, got %+v", body.Targets)
	}
}

// A share user only sees the single node the ISP routing logic would pick
// for them (selectNodeForSessionDispatch), while an administrator still
// sees every node. The synthetic ip2region maps 1.2.3.x to 电信 (ct) and
// 5.6.7.x to 联通 (cu).
func TestSpeedtestDirectTargetsShareGetsSelectedNode(t *testing.T) {
	app, rt := setupEdgeRoutingTestApp(t)
	if _, err := app.db.CreateInitialUser("admin", "correct horse battery staple"); err != nil {
		t.Fatalf("CreateInitialUser: %v", err)
	}
	adminToken, err := generateToken(1, "admin")
	if err != nil {
		t.Fatalf("generateToken: %v", err)
	}
	ctNode, _ := insertTestEdgeNode(t, rt, "CT-Node", "203.0.113.10", 19090)
	cuNode, _ := insertTestEdgeNode(t, rt, "CU-Node", "203.0.113.20", 19090)
	// Priority rules: ct -> CT node first, cu -> CU node first, master fallback.
	for _, item := range []struct {
		group string
		first int64
	}{
		{"ct", ctNode},
		{"cu", cuNode},
	} {
		body := fmt.Sprintf(
			`{"group":%q,"strategy":"priority","nodes":[{"node_id":%d,"enabled":true,"max_balance_streams":2},{"node_id":0,"enabled":true,"max_balance_streams":2}]}`,
			item.group, item.first,
		)
		rec := httptest.NewRecorder()
		app.handleISPRoutes(rec, httptest.NewRequest(http.MethodPut, "/api/isp-routes", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT isp-routes %s status=%d body=%s", item.group, rec.Code, rec.Body.String())
		}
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
	// The handler reads the client IP from X-Real-IP only when the peer is
	// a trusted proxy; make loopback trusted and present the test IP.
	_, loopbackCIDR, _ := net.ParseCIDR("127.0.0.1/32")
	app.trustedProxies = []*net.IPNet{loopbackCIDR}

	directTargets := app.shareOrAdminMiddleware(app.handleSpeedtestDirectTargets)
	callTargets := func(cookie *http.Cookie, realIP string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/speedtest/direct-targets", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		if realIP != "" {
			req.Header.Set("X-Real-IP", realIP)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		directTargets(rec, req)
		return rec
	}
	type targetsBody struct {
		Targets []struct {
			NodeID   int64  `json:"node_id"`
			IsMaster bool   `json:"is_master"`
			Name     string `json:"name"`
		} `json:"targets"`
		ISPGroup string `json:"isp_group"`
		ISPLabel string `json:"isp_label"`
	}
	decode := func(rec *httptest.ResponseRecorder) targetsBody {
		t.Helper()
		var body targetsBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode direct-targets: %v", err)
		}
		return body
	}

	// No session -> 401.
	if rec := callTargets(nil, "1.2.3.4"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no session: got %d, want 401", rec.Code)
	}
	// Share user from a 电信 IP -> only the CT node, isp_group ct.
	shareCT := callTargets(&http.Cookie{Name: shareSessionCookie, Value: shareCookie}, "1.2.3.4")
	if shareCT.Code != http.StatusOK {
		t.Fatalf("share ct: got %d, want 200 (body=%s)", shareCT.Code, shareCT.Body.String())
	}
	bodyCT := decode(shareCT)
	if len(bodyCT.Targets) != 1 || bodyCT.Targets[0].NodeID != ctNode {
		t.Fatalf("share ct: expected only node %d, got %+v", ctNode, bodyCT.Targets)
	}
	if bodyCT.ISPGroup != "ct" {
		t.Fatalf("share ct: isp_group=%q, want ct", bodyCT.ISPGroup)
	}
	// Share user from a 联通 IP -> only the CU node, isp_group cu.
	shareCU := callTargets(&http.Cookie{Name: shareSessionCookie, Value: shareCookie}, "5.6.7.8")
	if shareCU.Code != http.StatusOK {
		t.Fatalf("share cu: got %d, want 200 (body=%s)", shareCU.Code, shareCU.Body.String())
	}
	bodyCU := decode(shareCU)
	if len(bodyCU.Targets) != 1 || bodyCU.Targets[0].NodeID != cuNode {
		t.Fatalf("share cu: expected only node %d, got %+v", cuNode, bodyCU.Targets)
	}
	if bodyCU.ISPGroup != "cu" {
		t.Fatalf("share cu: isp_group=%q, want cu", bodyCU.ISPGroup)
	}
	// Admin still sees every node (master + both edges).
	adminRec := callTargets(&http.Cookie{Name: sessionCookieName, Value: adminToken}, "1.2.3.4")
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin: got %d, want 200 (body=%s)", adminRec.Code, adminRec.Body.String())
	}
	bodyAdmin := decode(adminRec)
	if len(bodyAdmin.Targets) != 3 {
		t.Fatalf("admin: expected 3 targets, got %+v", bodyAdmin.Targets)
	}
}
