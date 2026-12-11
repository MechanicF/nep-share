package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Audit Fix #1: edge_full auto-handoff preserves the local Yundu session on
// transient target login failures (returning 503 and recovering once healthy),
// and never falls back to Master IP if the bound old edge goes offline.
func TestV191EdgeFullAutoHandoffFailurePreservesSessionAndPreventsMasterIPLeak(t *testing.T) {
	origCooldown := shareHandoffCooldown
	shareHandoffCooldown = 20 * time.Millisecond
	t.Cleanup(func() { shareHandoffCooldown = origCooldown })

	dbPath := filepath.Join(t.TempDir(), "handoff191.db")
	db, err := openDB(dbPath)
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	ipDir := filepath.Join(t.TempDir(), "ip2region")
	if err := os.MkdirAll(ipDir, 0o700); err != nil {
		t.Fatalf("mkdir ip2region: %v", err)
	}
	v4Raw := buildSyntheticXDB(t, xdbIPv4VersionNo, []testXDBSegment{
		{start: netip.MustParseAddr("2.2.2.0"), end: netip.MustParseAddr("2.2.2.255"), region: "中国|上海市|上海市|移动|CN"},
		{start: netip.MustParseAddr("3.3.3.0"), end: netip.MustParseAddr("3.3.3.255"), region: "中国|广东省|广州市|电信|CN"},
	})
	if err := os.WriteFile(filepath.Join(ipDir, "ip2region_v4.xdb"), v4Raw, 0o600); err != nil {
		t.Fatalf("write v4 xdb: %v", err)
	}
	ipMgr := newIP2RegionManager(ipDir, nil)
	defer ipMgr.Close()

	var (
		mu             sync.Mutex
		tokenSeq       int
		failEdge2Login atomic.Bool
		masterLogouts  atomic.Int32
	)

	sourceSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		via := r.Header.Get("X-Test-Edge")
		if via == "" {
			via = "master"
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			if via == "edge-2" && failEdge2Login.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"upstream temporarily unavailable"}`))
				return
			}
			mu.Lock()
			tokenSeq++
			tok := "tok-v191-" + strconv.Itoa(tokenSeq)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"` + tok + `","User":{"Id":"uid-v191-1"}}`))
		case strings.HasSuffix(r.URL.Path, "/Sessions/Logout"):
			if via == "master" {
				masterLogouts.Add(1)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("X-Seen-Via", via)
			w.Header().Set("X-Seen-Token", r.Header.Get("X-Emby-Token"))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"Items":[]}`))
		}
	}))
	defer sourceSrv.Close()

	startTestEdgeAgent := func(nodeID int64, token, tag string) *httptest.Server {
		agent := newEdgeAgent(edgeAgentConfig{
			MasterURL: "http://127.0.0.1:19999",
			NodeID:    nodeID,
			Token:     token,
			Port:      19090,
		})
		stamp := func(base http.RoundTripper) http.RoundTripper {
			return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				cloned := req.Clone(req.Context())
				cloned.Header.Set("X-Test-Edge", tag)
				return base.RoundTrip(cloned)
			})
		}
		agent.upstreamClient.Transport = stamp(agent.upstreamClient.Transport)
		agent.egressClient.Transport = stamp(agent.egressClient.Transport)
		baseHandler := agent.handler()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.Header.Set("X-Test-Edge", tag)
			baseHandler.ServeHTTP(w, r)
		}))
	}

	pm := NewProxyManager(db, bytes.Repeat([]byte{0x66}, 32))
	_, loopbackCIDR, _ := net.ParseCIDR("127.0.0.1/32")
	pm.SetTrustedProxies([]*net.IPNet{loopbackCIDR})
	edgeRT := newEdgeNodeRuntime(db, pm, ipMgr)
	pm.SetEdgeRuntime(edgeRT)
	app := &App{db: db, dbPath: dbPath, pm: pm, ip2region: ipMgr, trustedProxies: []*net.IPNet{loopbackCIDR}}

	createEdge := func(name, tag string) (int64, *httptest.Server) {
		rec := httptest.NewRecorder()
		app.handleEdgeNodes(rec, httptest.NewRequest(http.MethodPost, "/api/edge-nodes", strings.NewReader(`{"name":"`+name+`","public_port":19090,"public_ip":"127.0.0.1","tls_mode":"http"}`)))
		if rec.Code != http.StatusCreated {
			t.Fatalf("createEdge %s status=%d body=%s", name, rec.Code, rec.Body.String())
		}
		var n EdgeNode
		_ = json.Unmarshal(rec.Body.Bytes(), &n)
		edgeRT.mu.RLock()
		tok := edgeRT.nodes[n.ID].tokenPlain
		edgeRT.mu.RUnlock()
		srv := startTestEdgeAgent(n.ID, tok, tag)
		u, _ := url.Parse(srv.URL)
		port, _ := strconv.Atoi(u.Port())
		_, _ = db.db.Exec(`UPDATE edge_nodes SET public_ip=?, public_port=?, public_host='', tls_mode=? WHERE id=?`, u.Hostname(), port, edgeNodeTLSModeHTTP, n.ID)
		_ = edgeRT.reload()
		edgeRT.mu.Lock()
		edgeRT.nodes[n.ID].lastSeen = time.Now()
		edgeRT.nodes[n.ID].agentVersion = appVersion
		edgeRT.nodes[n.ID].supportsEgress = true
		edgeRT.mu.Unlock()
		return n.ID, srv
	}

	edge1ID, edge1Srv := createEdge("Edge-1", "edge-1")
	defer edge1Srv.Close()
	edge2ID, edge2Srv := createEdge("Edge-2", "edge-2")
	defer edge2Srv.Close()

	setRoute := func(group string, nodeIDs ...int64) {
		var nodesJSON []string
		for _, id := range nodeIDs {
			nodesJSON = append(nodesJSON, fmt.Sprintf(`{"node_id":%d,"enabled":true}`, id))
		}
		body := fmt.Sprintf(`{"group":%q,"strategy":%q,"nodes":[%s]}`, group, ispStrategyPriority, strings.Join(nodesJSON, ","))
		rec := httptest.NewRecorder()
		app.handleISPRoutes(rec, httptest.NewRequest(http.MethodPut, "/api/isp-routes", strings.NewReader(body)))
		if rec.Code != http.StatusOK {
			t.Fatalf("setRoute %s status=%d body=%s", group, rec.Code, rec.Body.String())
		}
	}
	setRoute("cm", edge1ID, edge2ID, 0)
	setRoute("ct", edge2ID, edge1ID, 0)

	site, err := db.CreateSiteRecord(Site{
		Name:            "AutoHandoffV191",
		IngressMode:     ingressModePath,
		ListenPort:      -61,
		PathPrefix:      "/ah191",
		TargetURL:       sourceSrv.URL,
		Enabled:         true,
		UAMode:          passthroughUAMode,
		EdgeRoutingMode: edgeRoutingModeEdgeFull,
	}, SiteAccountInput{
		AccountName: "main",
		Username:    "src-u",
		Password:    "src-p",
	})
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	if err := pm.StartSite(*site); err != nil {
		t.Fatalf("start site: %v", err)
	}
	defer pm.StopSite(site.ID)

	shareRec := httptest.NewRecorder()
	app.handleShareUsers(shareRec, httptest.NewRequest(http.MethodPost, "/api/share-users",
		strings.NewReader(fmt.Sprintf(`{"username":"alice191","password":"alice-password-191","enabled":true,"sites":[{"site_id":%d,"site_account_id":0}]}`, site.ID))))
	if shareRec.Code != http.StatusCreated {
		t.Fatalf("create share user status=%d body=%s", shareRec.Code, shareRec.Body.String())
	}

	siteHandler, _ := pm.SiteHandler(site.ID)
	masterSrv := httptest.NewServer(siteHandler)
	defer masterSrv.Close()

	// 1. Login from CM (2.2.2.2) -> lands on Edge-1.
	loginReq, _ := http.NewRequest(http.MethodPost, masterSrv.URL+"/Users/AuthenticateByName", strings.NewReader(`{"Username":"alice191","Pw":"alice-password-191"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("X-Real-IP", "2.2.2.2")
	loginReq.Header.Set("X-Emby-Authorization", `MediaBrowser Client="SenPlayer", Device="Pad", DeviceId="dev-ah-1", Version="1.0.0"`)
	loginResp, err := http.DefaultClient.Do(loginReq)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	var loginPayload struct {
		AccessToken string `json:"AccessToken"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&loginPayload)
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK || loginPayload.AccessToken == "" {
		t.Fatalf("login status=%d token=%q", loginResp.StatusCode, loginPayload.AccessToken)
	}
	clientToken := loginPayload.AccessToken

	callItems := func(ip string) (int, string, string) {
		req, _ := http.NewRequest(http.MethodGet, masterSrv.URL+"/Items", nil)
		req.Header.Set("X-Real-IP", ip)
		req.Header.Set("X-Emby-Token", clientToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("call items: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("X-Seen-Via"), resp.Header.Get("X-Seen-Token")
	}

	code, via, _ := callItems("2.2.2.2")
	if code != http.StatusOK || via != "edge-1" {
		t.Fatalf("initial request got status=%d via=%q, want 200 edge-1", code, via)
	}

	// 2. Switch network to CT (3.3.3.3) while edge-2 upstream login fails transiently with 503.
	failEdge2Login.Store(true)
	time.Sleep(30 * time.Millisecond)
	code, _, _ = callItems("3.3.3.3")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("transient auto-handoff failure status=%d, want 503 (must preserve session, not 401)", code)
	}
	hash := shareTokenHash(clientToken)
	if _, exists := pm.shares.sessionEgressNodeID(hash); !exists {
		t.Fatalf("local session was unexpectedly dropped on transient auto-handoff failure")
	}
	var recovery int
	if err := db.db.QueryRow(`SELECT edge_order_recovery FROM share_user_sessions WHERE token_hash=?`, hash).Scan(&recovery); err != nil {
		t.Fatalf("query edge_order_recovery: %v", err)
	}
	if recovery != edgeOrderOldLoggedOut {
		t.Fatalf("edge_order_recovery=%d, want %d", recovery, edgeOrderOldLoggedOut)
	}

	// 3. Upstream recovers -> same original clientToken completes handoff onto edge-2 without re-login!
	failEdge2Login.Store(false)
	time.Sleep(30 * time.Millisecond)
	code, via, tok := callItems("3.3.3.3")
	if code != http.StatusOK || via != "edge-2" || tok == "" || tok == clientToken {
		t.Fatalf("recovered auto-handoff got status=%d via=%q tok=%q, want 200 edge-2 with new upstream token", code, via, tok)
	}
	if err := db.db.QueryRow(`SELECT edge_order_recovery FROM share_user_sessions WHERE token_hash=?`, hash).Scan(&recovery); err != nil {
		t.Fatalf("query recovery after commit: %v", err)
	}
	if recovery != 0 {
		t.Fatalf("edge_order_recovery after recovery commit=%d, want 0", recovery)
	}

	// 4. Mark current bound edge-2 offline -> failover back to edge-1 MUST NOT leak logout via Master IP!
	edgeRT.mu.Lock()
	edgeRT.nodes[edge2ID].lastSeen = time.Now().Add(-5 * time.Minute)
	edgeRT.mu.Unlock()
	time.Sleep(30 * time.Millisecond)
	code, via, _ = callItems("3.3.3.3")
	if code != http.StatusOK || via != "edge-1" {
		t.Fatalf("failover to edge-1 got status=%d via=%q, want 200 edge-1", code, via)
	}
	if got := masterLogouts.Load(); got != 0 {
		t.Fatalf("edge-bound logout leaked %d time(s) via Master IP", got)
	}
}

// Audit Fix #2: Oversized (>1MiB) or unparseable 200 OK upstream login responses
// must fail closed with 502 instead of passing through unmanaged tokens.
func TestV191ShareLoginFailClosedOnOversizedOrInvalid200(t *testing.T) {
	var (
		mu           sync.Mutex
		mode         string
		loggedOutTok []string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			mu.Lock()
			curMode := mode
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			switch curMode {
			case "oversized":
				prefix := `{"AccessToken":"tok-oversized-leak-1","User":{"Id":"uid-over"},"Pad":"`
				_, _ = w.Write([]byte(prefix))
				_, _ = w.Write([]byte(strings.Repeat("A", shareLoginResponseLimit+4096)))
				_, _ = w.Write([]byte(`"}`))
			case "malformed":
				_, _ = w.Write([]byte(`{"AccessToken":"tok-malformed-leak-2", invalid-json`))
			case "missing-token":
				_, _ = w.Write([]byte(`{"User":{"Id":"uid-notok"}}`))
			}
		case strings.HasSuffix(r.URL.Path, "/Sessions/Logout"):
			mu.Lock()
			loggedOutTok = append(loggedOutTok, r.Header.Get("X-Emby-Token"))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:        "LoginFailClosedV191",
		IngressMode: ingressModePath,
		ListenPort:  -62,
		PathPrefix:  "/lfc191",
		TargetURL:   upstream.URL,
		UAMode:      passthroughUAMode,
	}, SiteAccountInput{
		AccountName: "main",
		Username:    "u",
		Password:    "p",
	})
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("start site: %v", err)
	}
	defer app.pm.StopSite(site.ID)

	uIn, err := app.normalizeShareUserInput(ShareUserInput{
		Username: "bob191",
		Password: "bob-password-191",
		Sites:    []ShareUserSiteInput{{SiteID: site.ID}},
	}, 0, true)
	if err != nil {
		t.Fatalf("normalize user: %v", err)
	}
	if _, err := app.saveShareUser(0, uIn); err != nil {
		t.Fatalf("save user: %v", err)
	}
	app.reloadShareUsers()

	app.pm.mu.RLock()
	inst := app.pm.proxies[site.ID]
	app.pm.mu.RUnlock()

	doLogin := func(m string) *httptest.ResponseRecorder {
		mu.Lock()
		mode = m
		mu.Unlock()
		req := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", strings.NewReader(`{"Username":"bob191","Pw":"bob-password-191"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		inst.handler.ServeHTTP(rec, req)
		return rec
	}

	for _, tc := range []struct {
		mode       string
		wantLogout string
	}{
		{mode: "oversized", wantLogout: "tok-oversized-leak-1"},
		{mode: "malformed", wantLogout: "tok-malformed-leak-2"},
		{mode: "missing-token", wantLogout: ""},
	} {
		rec := doLogin(tc.mode)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("mode=%s status=%d body=%s, want 502", tc.mode, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "tok-") {
			t.Fatalf("mode=%s leaked upstream token to client body", tc.mode)
		}
		if tc.wantLogout != "" {
			deadline := time.Now().Add(2 * time.Second)
			found := false
			for time.Now().Before(deadline) {
				mu.Lock()
				for _, tok := range loggedOutTok {
					if tok == tc.wantLogout {
						found = true
						break
					}
				}
				mu.Unlock()
				if found {
					break
				}
				time.Sleep(15 * time.Millisecond)
			}
			if !found {
				t.Fatalf("mode=%s did not clean up extracted token %q", tc.mode, tc.wantLogout)
			}
		}
	}
}

// Audit Fix #3: Normal Emby direct 302 cache requires a single unambiguous token;
// conflicting multi-token requests bypass the cache.
func TestV191Direct302CacheRequiresSingleUnambiguousToken(t *testing.T) {
	single := httptest.NewRequest(http.MethodGet, "https://proxy.example/emby/Videos/9/stream?Static=true&api_key=tok-same", nil)
	single.Header.Set("X-Emby-Token", "tok-same")
	if k := directRedirectCacheKey(1, "", "1.2.3.4", single); k == "" {
		t.Fatalf("expected non-empty cache key for single unambiguous token")
	}

	conflict1 := httptest.NewRequest(http.MethodGet, "https://proxy.example/emby/Videos/9/stream?Static=true&api_key=tok-B", nil)
	conflict1.Header.Set("X-Emby-Token", "tok-A")
	if k := directRedirectCacheKey(1, "", "1.2.3.4", conflict1); k != "" {
		t.Fatalf("expected empty cache key for conflicting multi-token request, got %q", k)
	}
	conflict2 := httptest.NewRequest(http.MethodGet, "https://proxy.example/emby/Videos/9/stream?Static=true&api_key=tok-A", nil)
	conflict2.Header.Set("X-Emby-Token", "tok-B")
	if k := directRedirectCacheKey(1, "", "1.2.3.4", conflict2); k != "" {
		t.Fatalf("expected empty cache key for swapped multi-token request, got %q", k)
	}
}

// Audit Fix #4 (P0-1 light registration, 2026-12-10): session persistence is
// best effort. When it fails, the upstream login still succeeds (200) and no
// upstream logout is issued at all -- so a reused already-active token is
// never logged out, and neither is a brand-new token. (Supersedes the old
// fail-closed 503 + rollback-logout behavior.)
func TestV191LoginRollbackPreservesReusedActiveToken(t *testing.T) {
	var (
		mu           sync.Mutex
		nextToken    = "tok-reused-active-1"
		loggedOutTok []string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			mu.Lock()
			tok := nextToken
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"` + tok + `","User":{"Id":"uid-reuse-1"}}`))
		case strings.HasSuffix(r.URL.Path, "/Sessions/Logout"):
			mu.Lock()
			loggedOutTok = append(loggedOutTok, r.Header.Get("X-Emby-Token"))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:        "ReuseRollbackV191",
		IngressMode: ingressModePath,
		ListenPort:  -63,
		PathPrefix:  "/rr191",
		TargetURL:   upstream.URL,
		UAMode:      passthroughUAMode,
	}, SiteAccountInput{
		AccountName: "main",
		Username:    "u",
		Password:    "p",
	})
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("start site: %v", err)
	}
	defer app.pm.StopSite(site.ID)

	uIn, err := app.normalizeShareUserInput(ShareUserInput{
		Username: "carol191",
		Password: "carol-password-191",
		Sites:    []ShareUserSiteInput{{SiteID: site.ID}},
	}, 0, true)
	if err != nil {
		t.Fatalf("normalize user: %v", err)
	}
	if _, err := app.saveShareUser(0, uIn); err != nil {
		t.Fatalf("save user: %v", err)
	}
	app.reloadShareUsers()

	app.pm.mu.RLock()
	inst := app.pm.proxies[site.ID]
	app.pm.mu.RUnlock()

	doLogin := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", strings.NewReader(`{"Username":"carol191","Pw":"carol-password-191"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Emby-Authorization", `MediaBrowser Client="SenPlayer", Device="Phone", DeviceId="dev-carol-1", Version="1.0.0"`)
		rec := httptest.NewRecorder()
		inst.handler.ServeHTTP(rec, req)
		return rec
	}

	if rec := doLogin(); rec.Code != http.StatusOK {
		t.Fatalf("initial login status=%d body=%s", rec.Code, rec.Body.String())
	}

	if _, err := app.db.db.Exec(`CREATE TRIGGER block_session_writes_v191 BEFORE INSERT ON share_user_sessions BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	defer app.db.db.Exec(`DROP TRIGGER IF EXISTS block_session_writes_v191`)

	// Re-login where upstream reuses tok-reused-active-1: best effort, login
	// still succeeds with 200 and MUST NOT log out tok-reused-active-1!
	if rec := doLogin(); rec.Code != http.StatusOK {
		t.Fatalf("reused-token write failure status=%d, want 200 (best effort)", rec.Code)
	}
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	for _, tok := range loggedOutTok {
		if tok == "tok-reused-active-1" {
			mu.Unlock()
			t.Fatalf("rollback erroneously logged out already-active reused token %q", tok)
		}
	}
	nextToken = "tok-brandnew-orphan-2"
	mu.Unlock()

	// Re-login where upstream mints a brand-new token: best effort again, login
	// still succeeds with 200 and no rollback logout is issued for the new
	// token either (persist failure never logs the user out upstream).
	if rec := doLogin(); rec.Code != http.StatusOK {
		t.Fatalf("new-token write failure status=%d, want 200 (best effort)", rec.Code)
	}
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	for _, tok := range loggedOutTok {
		if tok == "tok-brandnew-orphan-2" {
			t.Fatalf("best-effort persist failure must not log out brand-new token %q", tok)
		}
	}
}

// Audit Fix #5: Progress heartbeats without an explicit IsPaused/EventName inherit
// existing paused state (no inconsistent admit-without-occupying); explicit resume
// atomically checks admission and occupies the concurrency slot.
func TestV191ProgressWithoutPauseFieldInheritsPausedStateAtomically(t *testing.T) {
	app := newTestApp(t)
	rt := app.pm.shares
	site := Site{ID: 71, Name: "PauseAtomicSite", MaxConcurrentStreams: 1, MainVideoStreamMode: mainVideoStreamModeDirect}

	rt.mu.Lock()
	rt.users[1] = &shareUserState{id: 1, username: "u1", enabled: true, maxConcurrentStreams: 1, sites: map[int64]int64{71: 0}}
	rt.users[2] = &shareUserState{id: 2, username: "u2", enabled: true, maxConcurrentStreams: 1, sites: map[int64]int64{71: 0}}
	rt.users[3] = &shareUserState{id: 3, username: "u3", enabled: true, maxConcurrentStreams: 1, sites: map[int64]int64{71: 0}}
	rt.sessions["h1"] = shareSessionEntry{userID: 1, siteID: 71, upstreamToken: "t1"}
	rt.sessions["h2"] = shareSessionEntry{userID: 2, siteID: 71, upstreamToken: "t2"}
	rt.sessions["h3"] = shareSessionEntry{userID: 3, siteID: 71, upstreamToken: "t3"}
	rt.mu.Unlock()

	makeProgress := func(body string, at time.Time) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "http://proxy.test/emby/Sessions/Playing/Progress", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if rep, ok := readPlaybackTitleReport(r); ok {
			rep.at = at
			r = r.WithContext(context.WithValue(r.Context(), playbackTitleReportKey{}, rep))
		}
		return r
	}

	t0 := time.Now()
	start1 := httptest.NewRequest(http.MethodPost, "http://proxy.test/emby/Sessions/Playing", strings.NewReader(`{"ItemId":"m1","PlaySessionId":"ps1"}`))
	if _, blocked, _, _ := rt.acquireRequestActivityForSite(1, "h1", site, start1, t0, true); blocked {
		t.Fatalf("h1 start should succeed")
	}
	if _, blocked, _, _ := rt.acquireRequestActivityForSite(1, "h1", site, makeProgress(`{"ItemId":"m1","PlaySessionId":"ps1","IsPaused":true}`, t0.Add(time.Second)), t0.Add(time.Second), true); blocked {
		t.Fatalf("h1 pause should succeed")
	}
	tAfterGrace := t0.Add(sharePausedConcurrencyGrace + 10*time.Second)

	start2 := httptest.NewRequest(http.MethodPost, "http://proxy.test/emby/Sessions/Playing", strings.NewReader(`{"ItemId":"m2","PlaySessionId":"ps2"}`))
	if _, blocked, _, _ := rt.acquireRequestActivityForSite(2, "h2", site, start2, tAfterGrace, true); blocked {
		t.Fatalf("h2 should acquire slot released by paused h1")
	}

	ambiguous := makeProgress(`{"ItemId":"m1","PlaySessionId":"ps1","PositionTicks":10000000}`, tAfterGrace.Add(time.Second))
	if _, blocked, _, _ := rt.acquireRequestActivityForSite(1, "h1", site, ambiguous, tAfterGrace.Add(time.Second), true); blocked {
		t.Fatalf("ambiguous progress heartbeat on paused session should inherit paused state and not be rejected")
	}
	rt.mu.RLock()
	stillConsuming := rt.activity["h1"].isConsumingConcurrencySlot(tAfterGrace.Add(time.Second))
	stillPaused := !rt.activity["h1"].pausedSince.IsZero()
	rt.mu.RUnlock()
	if stillConsuming || !stillPaused {
		t.Fatalf("ambiguous heartbeat corrupted paused state: consuming=%v paused=%v", stillConsuming, stillPaused)
	}

	stop2 := httptest.NewRequest(http.MethodPost, "http://proxy.test/emby/Sessions/Playing/Stopped", strings.NewReader(`{"ItemId":"m2","PlaySessionId":"ps2"}`))
	fin2, _, _, _ := rt.acquireRequestActivityForSite(2, "h2", site, stop2, tAfterGrace.Add(2*time.Second), true)
	fin2()

	tResume := tAfterGrace.Add(3 * time.Second)
	if _, blocked, _, _ := rt.acquireRequestActivityForSite(1, "h1", site, makeProgress(`{"ItemId":"m1","PlaySessionId":"ps1","IsPaused":false}`, tResume), tResume, true); blocked {
		t.Fatalf("explicit resume when slot is free should succeed")
	}
	start3 := httptest.NewRequest(http.MethodPost, "http://proxy.test/emby/Sessions/Playing", strings.NewReader(`{"ItemId":"m3","PlaySessionId":"ps3"}`))
	if _, blocked, _, scope := rt.acquireRequestActivityForSite(3, "h3", site, start3, tResume.Add(time.Second), true); !blocked || scope != "site" {
		t.Fatalf("h3 should be blocked after h1 atomically re-occupied slot: blocked=%v scope=%q", blocked, scope)
	}
}

// Audit Fix #6: Cross-site personal-route switch preserves device identity when
// logging out the old site, and non-strict logout reports 3xx redirects as errors.
func TestV191CrossSiteSwitchOldSiteLogoutReusesIdentity(t *testing.T) {
	var (
		mu             sync.Mutex
		oldSiteLogouts []string
	)
	oldSiteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"tok-old-site-1","User":{"Id":"uid-old-1"}}`))
		case strings.HasSuffix(r.URL.Path, "/Sessions/Logout"):
			mu.Lock()
			oldSiteLogouts = append(oldSiteLogouts, r.Header.Get("X-Emby-Authorization"))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[]}`))
		}
	}))
	defer oldSiteSrv.Close()

	newSiteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"tok-new-site-2","User":{"Id":"uid-new-2"}}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Items":[]}`))
		}
	}))
	defer newSiteSrv.Close()

	app := newTestApp(t)
	siteA, err := app.db.CreateSiteRecord(Site{
		Name: "SiteA-V191", IngressMode: ingressModePath, ListenPort: -64, PathPrefix: "/sitea191",
		TargetURL: oldSiteSrv.URL, UAMode: passthroughUAMode,
	}, SiteAccountInput{AccountName: "a", Username: "ua", Password: "pa"})
	if err != nil {
		t.Fatalf("create siteA: %v", err)
	}
	siteB, err := app.db.CreateSiteRecord(Site{
		Name: "SiteB-V191", IngressMode: ingressModePath, ListenPort: -65, PathPrefix: "/siteb191",
		TargetURL: newSiteSrv.URL, UAMode: passthroughUAMode,
	}, SiteAccountInput{AccountName: "b", Username: "ub", Password: "pb"})
	if err != nil {
		t.Fatalf("create siteB: %v", err)
	}
	if err := app.pm.StartSite(*siteA); err != nil {
		t.Fatalf("start siteA: %v", err)
	}
	defer app.pm.StopSite(siteA.ID)
	if err := app.pm.StartSite(*siteB); err != nil {
		t.Fatalf("start siteB: %v", err)
	}
	defer app.pm.StopSite(siteB.ID)

	uIn, err := app.normalizeShareUserInput(ShareUserInput{
		Username:    "dave191",
		Password:    "dave-password-191",
		RoutePrefix: strPtr("/dave191"),
		Sites:       []ShareUserSiteInput{{SiteID: siteA.ID}, {SiteID: siteB.ID}},
	}, 0, true)
	if err != nil {
		t.Fatalf("normalize user: %v", err)
	}
	userID, err := app.saveShareUser(0, uIn)
	if err != nil {
		t.Fatalf("save user: %v", err)
	}
	app.reloadShareUsers()

	panel := newPersonalSharePanelServer(t, app)

	// 1. Login on personal route (active site = SiteA) with explicit Client/Device/DeviceId.
	loginReq, _ := http.NewRequest(http.MethodPost, panel.URL+"/dave191/emby/Users/AuthenticateByName", strings.NewReader(`{"Username":"dave191","Pw":"dave-password-191"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("X-Emby-Authorization", `MediaBrowser Client="SenPlayer", Device="MatePad", DeviceId="dev-dave-exact-42", Version="1.0.0"`)
	loginResp, err := http.DefaultClient.Do(loginReq)
	if err != nil {
		t.Fatalf("personal route login: %v", err)
	}
	var lp struct {
		AccessToken string `json:"AccessToken"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&lp)
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK || lp.AccessToken == "" {
		t.Fatalf("personal route login failed: code=%d token=%q", loginResp.StatusCode, lp.AccessToken)
	}

	// 2. Switch user's primary site to SiteB and send next request -> seamless cross-site handoff logs out SiteA!
	uUpd, err := app.normalizeShareUserInput(ShareUserInput{
		Username:    "dave191",
		RoutePrefix: strPtr("/dave191"),
		Sites:       []ShareUserSiteInput{{SiteID: siteB.ID}, {SiteID: siteA.ID}},
	}, userID, false)
	if err != nil {
		t.Fatalf("normalize updated user: %v", err)
	}
	if _, err := app.saveShareUser(userID, uUpd); err != nil {
		t.Fatalf("switch primary site: %v", err)
	}
	app.reloadShareUsers()

	nextReq, _ := http.NewRequest(http.MethodGet, panel.URL+"/dave191/emby/Users/uid-old-1/Items", nil)
	nextReq.Header.Set("X-Emby-Token", lp.AccessToken)
	nextResp, err := http.DefaultClient.Do(nextReq)
	if err != nil {
		t.Fatalf("post-switch request: %v", err)
	}
	_, _ = io.Copy(io.Discard, nextResp.Body)
	_ = nextResp.Body.Close()
	if nextResp.StatusCode != http.StatusOK {
		t.Fatalf("post-switch request failed: code=%d", nextResp.StatusCode)
	}

	deadline := time.Now().Add(2 * time.Second)
	var gotAuth string
	for time.Now().Before(deadline) {
		mu.Lock()
		if len(oldSiteLogouts) > 0 {
			gotAuth = oldSiteLogouts[0]
		}
		mu.Unlock()
		if gotAuth != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if gotAuth == "" {
		t.Fatalf("old site did not receive logout after cross-site switch")
	}
	if !strings.Contains(gotAuth, `DeviceId="dev-dave-exact-42"`) || !strings.Contains(gotAuth, `Client="SenPlayer"`) || !strings.Contains(gotAuth, `Device="MatePad"`) {
		t.Fatalf("old site logout lost original device identity: %s", gotAuth)
	}
}

// Feature #7: Tagged Emby item images share the site disk cache across users and
// devices (stripping api_key/token query params), while untagged images and user
// avatars remain strictly identity-isolated.
func TestV191AssetCacheSharesTaggedEmbyItemImagesAcrossUsers(t *testing.T) {
	cache := newAssetCache(t.TempDir())
	site := Site{
		ID:                 11,
		AssetCacheEnabled:  true,
		AssetCacheTTLSec:   3600,
		AssetCacheMaxBytes: 16 << 20,
		AssetCacheRules:    "*/emby/Items/*/Images/*\n*/emby/Users/*/Images/*",
	}
	upstreamBase, _ := url.Parse("https://emby.example")

	reqA := httptest.NewRequest(http.MethodGet, "https://proxy.example/emby/Items/4002247/Images/Primary?maxWidth=540&tag=abc123&quality=90", nil)
	reqA.Header.Set("X-Emby-Token", "token-user-A")
	reqA.Header.Set("Accept", "image/*")

	reqB := httptest.NewRequest(http.MethodGet, "https://proxy.example/emby/Items/4002247/Images/Primary?quality=90&api_key=token-user-B&tag=abc123&maxWidth=540&X-Emby-Device-Id=dev-B", nil)
	reqB.Header.Set("Authorization", "Bearer user-B")
	reqB.Header.Set("Accept", "image/*")

	cReqA := cache.request(site, reqA, assetCacheTargetURL(reqA, upstreamBase))
	cReqB := cache.request(site, reqB, assetCacheTargetURL(reqB, upstreamBase))
	if cReqA == nil || cReqB == nil {
		t.Fatalf("expected both tagged Emby item image requests to be cacheable")
	}
	if cReqA.sharedKey == "" || cReqA.sharedKey != cReqB.sharedKey {
		t.Fatalf("tagged Emby item images did not share public cache key across users: A=%s B=%s", cReqA.sharedKey, cReqB.sharedKey)
	}
	if cReqA.key == cReqB.key {
		t.Fatalf("per-identity fallback keys must remain isolated across users")
	}

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"image/jpeg"}, "Cache-Control": []string{"public, max-age=31536000"}},
	}
	now := time.Now()
	if err := cache.write(site, cReqA, resp, []byte("poster-bytes"), now); err != nil {
		t.Fatalf("cache write: %v", err)
	}
	hit, err := cache.read(cReqB, now.Add(time.Second))
	if err != nil || hit == nil || string(hit.body) != "poster-bytes" {
		t.Fatalf("User B should hit shared tagged poster cache: hit=%#v err=%v", hit, err)
	}

	untaggedA := httptest.NewRequest(http.MethodGet, "https://proxy.example/emby/Items/4002247/Images/Primary.jpg", nil)
	untaggedA.Header.Set("X-Emby-Token", "token-user-A")
	untaggedB := httptest.NewRequest(http.MethodGet, "https://proxy.example/emby/Items/4002247/Images/Primary.jpg", nil)
	untaggedB.Header.Set("X-Emby-Token", "token-user-B")
	if cache.request(site, untaggedA, assetCacheTargetURL(untaggedA, upstreamBase)).key ==
		cache.request(site, untaggedB, assetCacheTargetURL(untaggedB, upstreamBase)).key {
		t.Fatalf("untagged Emby item image must remain identity-isolated")
	}

	avatarA := httptest.NewRequest(http.MethodGet, "https://proxy.example/emby/Users/u1/Images/Primary?tag=av1", nil)
	avatarA.Header.Set("X-Emby-Token", "token-user-A")
	avatarB := httptest.NewRequest(http.MethodGet, "https://proxy.example/emby/Users/u1/Images/Primary?tag=av1", nil)
	avatarB.Header.Set("X-Emby-Token", "token-user-B")
	if cache.request(site, avatarA, assetCacheTargetURL(avatarA, upstreamBase)).key ==
		cache.request(site, avatarB, assetCacheTargetURL(avatarB, upstreamBase)).key {
		t.Fatalf("user avatar image must remain identity-isolated even when tagged")
	}
}
