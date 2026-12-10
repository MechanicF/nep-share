package main

import (
	"bytes"
	"context"
	"crypto/sha256"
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

// Audit Fix #1 (v1.9.2): Tagged Emby item images only enter the v2 site-shared
// cache when upstream explicitly declares Cache-Control: public or s-maxage.
// Responses without explicit public caching stay strictly isolated per identity,
// and legacy v1.9.1 shared keys are not read.
func TestV192AssetCacheRequiresExplicitPublicDirectiveForSharing(t *testing.T) {
	cache := newAssetCache(t.TempDir())
	site := Site{
		ID:                 11,
		AssetCacheEnabled:  true,
		AssetCacheTTLSec:   3600,
		AssetCacheMaxBytes: 16 << 20,
		AssetCacheRules:    "*/emby/Items/*/Images/*",
	}
	upstreamBase, _ := url.Parse("https://emby.example")
	now := time.Now()

	// 1. Tagged poster WITHOUT Cache-Control: public -> MUST stay isolated per user!
	reqA := httptest.NewRequest(http.MethodGet, "https://proxy.example/emby/Items/101/Images/Primary?maxWidth=540&tag=restricted1&quality=90", nil)
	reqA.Header.Set("X-Emby-Token", "tok-user-A")
	reqA.Header.Set("Accept", "image/*")
	reqB := httptest.NewRequest(http.MethodGet, "https://proxy.example/emby/Items/101/Images/Primary?maxWidth=540&tag=restricted1&quality=90", nil)
	reqB.Header.Set("X-Emby-Token", "tok-user-B")
	reqB.Header.Set("Accept", "image/*")

	cReqA := cache.request(site, reqA, assetCacheTargetURL(reqA, upstreamBase))
	cReqB := cache.request(site, reqB, assetCacheTargetURL(reqB, upstreamBase))
	if cReqA == nil || cReqB == nil {
		t.Fatalf("expected cache requests")
	}

	nonPublicResp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"image/jpeg"}, "Cache-Control": []string{"max-age=3600"}},
	}
	if err := cache.write(site, cReqA, nonPublicResp, []byte("restricted-poster"), now); err != nil {
		t.Fatalf("write non-public poster: %v", err)
	}
	// User A hits their own per-identity entry.
	if hitA, err := cache.read(cReqA, now.Add(time.Second)); err != nil || hitA == nil || string(hitA.body) != "restricted-poster" {
		t.Fatalf("User A should hit own isolated entry: hit=%#v err=%v", hitA, err)
	}
	// User B MUST MISS (zero permission bypass across users!).
	if hitB, err := cache.read(cReqB, now.Add(time.Second)); err != nil || hitB != nil {
		t.Fatalf("User B MUST NOT hit non-public poster cached by User A: hit=%#v err=%v", hitB, err)
	}

	// 2. Tagged poster WITH Cache-Control: public -> shared across users in v2 slot!
	pubA := httptest.NewRequest(http.MethodGet, "https://proxy.example/emby/Items/202/Images/Primary?maxWidth=540&tag=pub2&quality=90", nil)
	pubA.Header.Set("X-Emby-Token", "tok-user-A")
	pubA.Header.Set("Accept", "image/*")
	pubB := httptest.NewRequest(http.MethodGet, "https://proxy.example/emby/Items/202/Images/Primary?quality=90&api_key=tok-user-B&tag=pub2&maxWidth=540", nil)
	pubB.Header.Set("Authorization", "Bearer user-B")
	pubB.Header.Set("Accept", "image/*")

	cPubA := cache.request(site, pubA, assetCacheTargetURL(pubA, upstreamBase))
	cPubB := cache.request(site, pubB, assetCacheTargetURL(pubB, upstreamBase))
	publicResp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"image/jpeg"}, "Cache-Control": []string{"public, max-age=31536000"}},
	}
	if err := cache.write(site, cPubA, publicResp, []byte("public-poster"), now); err != nil {
		t.Fatalf("write public poster: %v", err)
	}
	if hitB, err := cache.read(cPubB, now.Add(time.Second)); err != nil || hitB == nil || string(hitB.body) != "public-poster" {
		t.Fatalf("User B should hit explicitly public shared poster: hit=%#v err=%v", hitB, err)
	}

	// 3. Legacy v1.9.1 shared key (without -v2) MUST NOT match v1.9.2 sharedKey.
	legacyRaw := strings.Join([]string{
		strconv.FormatInt(site.ID, 10),
		canonicalSharedEmbyImageURL(assetCacheTargetURL(pubA, upstreamBase)),
		"image/*",
		"",
		"shared-emby-item-image",
	}, "\n")
	legacyDigest := sha256.Sum256([]byte(legacyRaw))
	legacyKey := fmt.Sprintf("%x", legacyDigest[:])
	if legacyKey == cPubA.sharedKey {
		t.Fatalf("v1.9.2 shared key must differ from legacy v1.9.1 key to invalidate pre-fix entries")
	}
}

// Audit Fix #2 (v1.9.2): edge_full auto-handoff must still retire playback and
// log out via the old edge node when the old node is online but ISP-tripped or
// quota-exhausted (never falsely treating it as already logged out).
func TestV192EdgeFullAutoHandoffRetiresAndLogsOutQuotaFullAndTrippedEdge(t *testing.T) {
	origCooldown := shareHandoffCooldown
	shareHandoffCooldown = 20 * time.Millisecond
	t.Cleanup(func() { shareHandoffCooldown = origCooldown })

	dbPath := filepath.Join(t.TempDir(), "handoff192.db")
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
	})
	if err := os.WriteFile(filepath.Join(ipDir, "ip2region_v4.xdb"), v4Raw, 0o600); err != nil {
		t.Fatalf("write v4 xdb: %v", err)
	}
	ipMgr := newIP2RegionManager(ipDir, nil)
	defer ipMgr.Close()

	var (
		mu             sync.Mutex
		tokenSeq       int
		events         []string
		masterRequests atomic.Int32
	)

	sourceSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		via := r.Header.Get("X-Test-Edge")
		if via == "" {
			via = "master"
			masterRequests.Add(1)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			mu.Lock()
			tokenSeq++
			tok := "tok-v192-" + strconv.Itoa(tokenSeq)
			events = append(events, "login:"+via+":"+tok)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"` + tok + `","User":{"Id":"uid-v192-1"}}`))
		case strings.HasSuffix(r.URL.Path, "/Sessions/Logout"):
			mu.Lock()
			events = append(events, "logout:"+via+":"+r.Header.Get("X-Emby-Token"))
			mu.Unlock()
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

	pm := NewProxyManager(db, bytes.Repeat([]byte{0x77}, 32))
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

	// CM route: Edge-1 -> Edge-2 -> Master.
	body := fmt.Sprintf(`{"group":"cm","strategy":%q,"nodes":[{"node_id":%d,"enabled":true},{"node_id":%d,"enabled":true},{"node_id":0,"enabled":true}]}`, ispStrategyPriority, edge1ID, edge2ID)
	rec := httptest.NewRecorder()
	app.handleISPRoutes(rec, httptest.NewRequest(http.MethodPut, "/api/isp-routes", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("setRoute status=%d body=%s", rec.Code, rec.Body.String())
	}

	site, err := db.CreateSiteRecord(Site{
		Name:            "AutoHandoffV192",
		IngressMode:     ingressModePath,
		ListenPort:      -71,
		PathPrefix:      "/ah192",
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
		strings.NewReader(fmt.Sprintf(`{"username":"eva192","password":"eva-password-192","enabled":true,"sites":[{"site_id":%d,"site_account_id":0}]}`, site.ID))))
	if shareRec.Code != http.StatusCreated {
		t.Fatalf("create share user status=%d body=%s", shareRec.Code, shareRec.Body.String())
	}

	siteHandler, _ := pm.SiteHandler(site.ID)
	masterSrv := httptest.NewServer(siteHandler)
	defer masterSrv.Close()

	// 1. Login on CM -> Edge-1 (tok-v192-1).
	loginReq, _ := http.NewRequest(http.MethodPost, masterSrv.URL+"/Users/AuthenticateByName", strings.NewReader(`{"Username":"eva192","Pw":"eva-password-192"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("X-Real-IP", "2.2.2.2")
	loginResp, err := http.DefaultClient.Do(loginReq)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	var lp struct {
		AccessToken string `json:"AccessToken"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&lp)
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK || lp.AccessToken == "" {
		t.Fatalf("login failed: %d", loginResp.StatusCode)
	}
	clientToken := lp.AccessToken

	callItems := func() (int, string) {
		req, _ := http.NewRequest(http.MethodGet, masterSrv.URL+"/Items", nil)
		req.Header.Set("X-Real-IP", "2.2.2.2")
		req.Header.Set("X-Emby-Token", clientToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("call items: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("X-Seen-Via")
	}

	// 2. Trip ISP circuit breaker on Edge-1 for CM (Edge-1 is STILL ONLINE!).
	edgeRT.mu.Lock()
	if edgeRT.nodes[edge1ID].ispHealth == nil {
		edgeRT.nodes[edge1ID].ispHealth = make(map[string]*ispHealthState)
	}
	edgeRT.nodes[edge1ID].ispHealth["cm"] = &ispHealthState{tripped: true}
	edgeRT.mu.Unlock()
	time.Sleep(30 * time.Millisecond)

	code, via := callItems()
	if code != http.StatusOK || via != "edge-2" {
		t.Fatalf("ISP-tripped handoff got status=%d via=%q, want 200 edge-2", code, via)
	}

	// Verify Edge-1 was logged out BEFORE Edge-2 logged in!
	mu.Lock()
	ev1 := append([]string(nil), events...)
	mu.Unlock()
	logoutIdx, login2Idx := -1, -1
	for i, ev := range ev1 {
		if ev == "logout:edge-1:tok-v192-1" {
			logoutIdx = i
		}
		if ev == "login:edge-2:tok-v192-2" {
			login2Idx = i
		}
	}
	if logoutIdx < 0 || login2Idx < 0 || logoutIdx >= login2Idx {
		t.Fatalf("ISP-tripped online edge-1 must log out BEFORE edge-2 login; events=%v", ev1)
	}

	// 3. Untrip Edge-1, and exhaust quota on Edge-2 (Edge-2 is STILL ONLINE!).
	edgeRT.mu.Lock()
	edgeRT.nodes[edge1ID].ispHealth["cm"] = &ispHealthState{tripped: false}
	edgeRT.nodes[edge2ID].quota = 100
	edgeRT.nodes[edge2ID].persistedUsed = 200
	edgeRT.mu.Unlock()
	time.Sleep(30 * time.Millisecond)

	code, via = callItems()
	if code != http.StatusOK || via != "edge-1" {
		t.Fatalf("quota-full handoff got status=%d via=%q, want 200 edge-1", code, via)
	}

	// Verify quota-full online Edge-2 was logged out BEFORE Edge-1 logged in!
	mu.Lock()
	ev2 := append([]string(nil), events...)
	mu.Unlock()
	logout2Idx, login3Idx := -1, -1
	for i, ev := range ev2 {
		if ev == "logout:edge-2:tok-v192-2" {
			logout2Idx = i
		}
		if ev == "login:edge-1:tok-v192-3" {
			login3Idx = i
		}
	}
	if logout2Idx < 0 || login3Idx < 0 || logout2Idx >= login3Idx {
		t.Fatalf("quota-full online edge-2 must log out BEFORE edge-1 login; events=%v", ev2)
	}
	if got := masterRequests.Load(); got != 0 {
		t.Fatalf("expected ZERO Master IP requests during edge-to-edge handoffs, got %d", got)
	}
}

// Audit Fix #3 (v1.9.2): Serialized login rollback token ownership prevents a
// failing login from logging out a token currently in-flight or committed by a
// concurrent login for the same site.
func TestV192ConcurrentLoginTokenCommitAndRollbackSerialization(t *testing.T) {
	var (
		mu        sync.Mutex
		loggedOut []string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/Sessions/Logout") {
			mu.Lock()
			loggedOut = append(loggedOut, r.Header.Get("X-Emby-Token"))
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name: "SerializeRollbackV192", IngressMode: ingressModePath, ListenPort: -72, PathPrefix: "/sr192",
		TargetURL: upstream.URL, UAMode: passthroughUAMode,
	}, SiteAccountInput{AccountName: "main", Username: "u", Password: "p"})
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("start site: %v", err)
	}
	defer app.pm.StopSite(site.ID)

	rt := app.pm.shares
	pending := &shareLoginPending{
		rt:       rt,
		siteID:   site.ID,
		client:   "SenPlayer",
		device:   "Pad",
		deviceID: "dev-ser-1",
	}

	// Simulate concurrent Login B holding an in-flight reference to tok-shared-race.
	releaseB := rt.beginInflightLoginToken("tok-shared-race")
	rt.cleanupFailedShareLoginToken(pending, "tok-shared-race")
	releaseB()

	time.Sleep(80 * time.Millisecond)
	mu.Lock()
	for _, tok := range loggedOut {
		if tok == "tok-shared-race" {
			mu.Unlock()
			t.Fatalf("rollback logged out token %q while concurrent login was in-flight", tok)
		}
	}
	mu.Unlock()

	// Standalone orphan token (not in-flight, not active) MUST still be cleaned up.
	rt.cleanupFailedShareLoginToken(pending, "tok-standalone-orphan")
	deadline := time.Now().Add(2 * time.Second)
	found := false
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, tok := range loggedOut {
			if tok == "tok-standalone-orphan" {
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
		t.Fatalf("expected standalone orphan token to be cleaned up")
	}
}

// Audit Fix #4 (v1.9.2): trackPlaybackTitle must not overwrite act.pausedSince
// managed by acquireRequestActivityForSite (even after a prior pause report
// failed upstream so mediaTitle.current.paused remained stale).
func TestV192TrackPlaybackTitleDoesNotOverwritePausedSinceAfterUpstreamFailure(t *testing.T) {
	app := newTestApp(t)
	rt := app.pm.shares
	site := Site{ID: 82, Name: "SinglePauseWriter", MaxConcurrentStreams: 1, MainVideoStreamMode: mainVideoStreamModeDirect}

	rt.mu.Lock()
	rt.users[1] = &shareUserState{id: 1, username: "u1", enabled: true, maxConcurrentStreams: 1, sites: map[int64]int64{82: 0}}
	entry := shareSessionEntry{userID: 1, siteID: 82, upstreamToken: "t1", loginGeneration: 1}
	rt.sessions["h1"] = entry
	rt.mu.Unlock()

	inst := &ProxyInstance{
		Site: site,
		fetchPlaybackTitle: func(context.Context, string, string, string, string) playbackItemMetadata {
			return playbackItemMetadata{title: "Test Movie", durationSeconds: 3600}
		},
	}
	t0 := time.Now()

	// 1. Start playback + trackPlaybackTitle records unpaused current state.
	startReq := httptest.NewRequest(http.MethodPost, "http://proxy.test/emby/Sessions/Playing", strings.NewReader(`{"ItemId":"m1","PlaySessionId":"ps1"}`))
	if _, blocked, _, _ := rt.acquireRequestActivityForSite(1, "h1", site, startReq, t0, true); blocked {
		t.Fatalf("start should succeed")
	}
	unpaused := false
	rt.trackPlaybackTitle(context.Background(), inst, "h1", entry, playbackTitleReport{
		start:    true,
		identity: playbackTitleIdentity{itemID: "m1", playID: "ps1"},
		paused:   &unpaused,
		at:       t0,
	}, "SenPlayer/1.0.0", t0)

	// 2. Client pauses (IsPaused: true) -> acquireRequestActivityForSite sets pausedSince,
	//    but upstream fails (500) so trackPlaybackTitle does NOT run (mediaTitle.current.paused stays false!).
	tPause := t0.Add(time.Second)
	pauseReq := httptest.NewRequest(http.MethodPost, "http://proxy.test/emby/Sessions/Playing/Progress", strings.NewReader(`{"ItemId":"m1","PlaySessionId":"ps1","IsPaused":true}`))
	if rep, ok := readPlaybackTitleReport(pauseReq); ok {
		rep.at = tPause
		pauseReq = pauseReq.WithContext(context.WithValue(pauseReq.Context(), playbackTitleReportKey{}, rep))
	}
	if _, blocked, _, _ := rt.acquireRequestActivityForSite(1, "h1", site, pauseReq, tPause, true); blocked {
		t.Fatalf("pause should succeed")
	}

	// 3. After grace period, client sends a Progress WITHOUT IsPaused and upstream succeeds (204).
	tLater := tPause.Add(sharePausedConcurrencyGrace + 10*time.Second)
	hbReq := httptest.NewRequest(http.MethodPost, "http://proxy.test/emby/Sessions/Playing/Progress", strings.NewReader(`{"ItemId":"m1","PlaySessionId":"ps1","PositionTicks":50000000}`))
	rep, ok := readPlaybackTitleReport(hbReq)
	if !ok {
		t.Fatalf("expected progress report")
	}
	rep.at = tLater
	hbReq = hbReq.WithContext(context.WithValue(hbReq.Context(), playbackTitleReportKey{}, rep))
	if _, blocked, _, _ := rt.acquireRequestActivityForSite(1, "h1", site, hbReq, tLater, true); blocked {
		t.Fatalf("ambiguous heartbeat while paused should succeed")
	}
	rt.trackPlaybackTitle(context.Background(), inst, "h1", entry, rep, "SenPlayer/1.0.0", tLater)

	// pausedSince MUST NOT be cleared by trackPlaybackTitle's stale current.paused=false!
	rt.mu.RLock()
	act := rt.activity["h1"]
	stillPaused := !act.pausedSince.IsZero()
	consuming := act.isConsumingConcurrencySlot(tLater)
	rt.mu.RUnlock()
	if !stillPaused || consuming {
		t.Fatalf("trackPlaybackTitle overwrote pausedSince: stillPaused=%v consuming=%v", stillPaused, consuming)
	}
}

// Audit Fix #5 (v1.9.2): Oversized 200 OK share-login responses immediately abort
// upstream body reading instead of draining to EOF, and slow logins time out cleanly with 504.
func TestV192ShareLoginOversizedAbortsUpstreamImmediatelyAndTimeoutReturns504(t *testing.T) {
	origTimeout := shareLoginTotalTimeout
	shareLoginTotalTimeout = 250 * time.Millisecond
	t.Cleanup(func() { shareLoginTotalTimeout = origTimeout })

	var (
		mu             sync.Mutex
		mode           string
		bytesSent      atomic.Int64
		loggedOutTok   []string
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			mu.Lock()
			curMode := mode
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			switch curMode {
			case "infinite":
				prefix := []byte(`{"AccessToken":"tok-abort-stream-1","User":{"Id":"u1"},"Pad":"`)
				n, _ := w.Write(prefix)
				bytesSent.Add(int64(n))
				chunk := bytes.Repeat([]byte("X"), 64*1024)
				for i := 0; i < 512; i++ { // up to 32 MiB if not aborted
					select {
					case <-r.Context().Done():
						return
					default:
					}
					n, err := w.Write(chunk)
					bytesSent.Add(int64(n))
					if flusher, ok := w.(http.Flusher); ok {
						flusher.Flush()
					}
					if err != nil {
						return
					}
				}
			case "slow-body":
				_, _ = w.Write([]byte(`{"AccessToken":"tok-slow-timeout-2"`))
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
				select {
				case <-time.After(2 * time.Second):
				case <-r.Context().Done():
				}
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
		Name: "AbortLoginV192", IngressMode: ingressModePath, ListenPort: -73, PathPrefix: "/al192",
		TargetURL: upstream.URL, UAMode: passthroughUAMode,
	}, SiteAccountInput{AccountName: "main", Username: "u", Password: "p"})
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("start site: %v", err)
	}
	defer app.pm.StopSite(site.ID)

	uIn, err := app.normalizeShareUserInput(ShareUserInput{
		Username: "frank192",
		Password: "frank-password-192",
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

	// 1. Oversized streaming 200 OK -> aborts early with 502 instead of draining 32 MiB!
	mu.Lock()
	mode = "infinite"
	mu.Unlock()
	bytesSent.Store(0)
	req1 := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", strings.NewReader(`{"Username":"frank192","Pw":"frank-password-192"}`))
	req1.Header.Set("Content-Type", "application/json")
	rec1 := httptest.NewRecorder()
	inst.handler.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusBadGateway {
		t.Fatalf("oversized streaming login status=%d body=%s, want 502", rec1.Code, rec1.Body.String())
	}
	// The production limit is 1 MiB (shareLoginResponseLimit); the bound here is
	// deliberately loose. The fake upstream pumps 64 KiB chunks while the
	// -race-instrumented handler processes the abort, so bytes-in-flight on a
	// slow runner can reach ~15 MiB (observed on the CI-fix VM) even though the
	// handler aborts at 1 MiB. 16 MiB still proves the abort lands well before
	// the 32 MiB stream is drained.
	if sent := bytesSent.Load(); sent >= 16*1024*1024 {
		t.Fatalf("upstream was not aborted early on oversized login: sent %d bytes", sent)
	}

	// 2. Slow/stalled 200 OK login body -> times out promptly with 504!
	mu.Lock()
	mode = "slow-body"
	mu.Unlock()
	start := time.Now()
	req2 := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", strings.NewReader(`{"Username":"frank192","Pw":"frank-password-192"}`))
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	inst.handler.ServeHTTP(rec2, req2)
	elapsed := time.Since(start)
	if rec2.Code != http.StatusGatewayTimeout {
		t.Fatalf("slow login body status=%d body=%s, want 504", rec2.Code, rec2.Body.String())
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("slow login body took too long to time out: %v", elapsed)
	}
	deadline := time.Now().Add(2 * time.Second)
	foundAbortLogout := false
	for time.Now().Before(deadline) {
		mu.Lock()
		for _, tok := range loggedOutTok {
			if tok == "tok-abort-stream-1" {
				foundAbortLogout = true
				break
			}
		}
		mu.Unlock()
		if foundAbortLogout {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !foundAbortLogout {
		t.Fatalf("expected oversized aborted login token tok-abort-stream-1 to be cleaned up")
	}
}
