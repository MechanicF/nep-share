package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Feature 1: >128KB playback item metadata and gzip-compressed responses.
func TestPlaybackTitleFetchLargeGzipResponse(t *testing.T) {
	padding := strings.Repeat("subtitle-track-metadata-", 9000) // ~216KB > old 128KB limit
	payload := map[string]any{
		"Type":         "Movie",
		"Name":         "4K Remux Test Movie",
		"RunTimeTicks": int64(7200) * embyTicksPerSecond,
		"Overview":     padding,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	if len(raw) <= 128<<10 {
		t.Fatalf("expected payload > 128KB, got %d", len(raw))
	}

	var sawGzipAccept bool
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			sawGzipAccept = true
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		var buf bytes.Buffer
		gw := gzip.NewWriter(&buf)
		_, _ = gw.Write(raw)
		_ = gw.Close()
		_, _ = w.Write(buf.Bytes())
	}))
	defer origin.Close()

	target, _ := url.Parse(origin.URL)
	fetch := newPlaybackTitleFetchFunc(origin.Client().Transport, target, UAHeaderPolicy{}, upstreamHeaderPolicy{})
	meta := fetch(context.Background(), "uid-1", "tok-1", "1975717", "CapyPlayer/1.1.8")
	if !sawGzipAccept {
		t.Fatalf("expected fetchPlaybackTitle to advertise Accept-Encoding: gzip")
	}
	if meta.title != "4K Remux Test Movie" || meta.durationSeconds != 7200 {
		t.Fatalf("got metadata %+v, want title=4K Remux Test Movie duration=7200", meta)
	}
}

// Feature 2: Site-level total concurrent stream limit + pause auto-release.
func TestSiteConcurrentStreamLimitAndPauseRelease(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:                 "115-Direct",
		IngressMode:          ingressModePath,
		PathPrefix:           "/s115",
		TargetURL:            "https://origin.example.com",
		PlaybackMode:         "direct",
		MainVideoStreamMode:  mainVideoStreamModeDirect,
		UAMode:               "passthrough",
		MaxConcurrentStreams: 1,
	})
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	in1, err := app.normalizeShareUserInput(ShareUserInput{Username: "alice", Password: "pw1234", Sites: []ShareUserSiteInput{{SiteID: site.ID}}}, 0, true)
	if err != nil {
		t.Fatalf("normalize u1: %v", err)
	}
	u1ID, err := app.saveShareUser(0, in1)
	if err != nil {
		t.Fatalf("save u1: %v", err)
	}
	in2, err := app.normalizeShareUserInput(ShareUserInput{Username: "bob", Password: "pw5678", Sites: []ShareUserSiteInput{{SiteID: site.ID}}}, 0, true)
	if err != nil {
		t.Fatalf("normalize u2: %v", err)
	}
	u2ID, err := app.saveShareUser(0, in2)
	if err != nil {
		t.Fatalf("save u2: %v", err)
	}
	app.reloadShareUsers()
	rt := app.pm.shares

	base := time.Now()
	rt.mu.Lock()
	rt.sessions["h1"] = shareSessionEntry{userID: u1ID, siteID: site.ID, deviceID: "dev-alice"}
	rt.sessions["h2"] = shareSessionEntry{userID: u2ID, siteID: site.ID, deviceID: "dev-bob"}
	rt.mu.Unlock()

	startReq := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing", nil)
	fin1, blocked, _, _ := rt.acquireRequestActivityForSite(u1ID, "h1", *site, startReq, base, true)
	if blocked {
		t.Fatalf("first user should be admitted")
	}
	defer fin1()

	// Second user on same site must be blocked by site limit=1.
	_, blocked, limit, scope := rt.acquireRequestActivityForSite(u2ID, "h2", *site, startReq, base.Add(5*time.Second), true)
	if !blocked || limit != 1 || scope != "site" {
		t.Fatalf("second user expected blocked by site limit=1, got blocked=%v limit=%d scope=%q", blocked, limit, scope)
	}

	// Mark user1 paused at base+10s.
	pausedTrue := true
	pauseReq := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Progress", nil)
	pauseReq = pauseReq.WithContext(context.WithValue(pauseReq.Context(), playbackTitleReportKey{}, playbackTitleReport{
		identity: playbackTitleIdentity{itemID: "item-1"},
		at:       base.Add(10 * time.Second),
		paused:   &pausedTrue,
	}))
	_, _, _, _ = rt.acquireRequestActivityForSite(u1ID, "h1", *site, pauseReq, base.Add(10*time.Second), true)

	// Still paused for only 60s (< 150s grace): slot still held.
	_, blocked, _, _ = rt.acquireRequestActivityForSite(u2ID, "h2", *site, startReq, base.Add(70*time.Second), true)
	if !blocked {
		t.Fatalf("paused session within grace period should still hold site concurrency slot")
	}

	// Keep sending paused heartbeats past the 150s grace window.
	later := base.Add(10*time.Second + sharePausedConcurrencyGrace + 5*time.Second)
	_, _, _, _ = rt.acquireRequestActivityForSite(u1ID, "h1", *site, pauseReq, later.Add(-5*time.Second), true)

	// Now user2 MUST be admitted because user1 has been paused beyond grace.
	fin2, blocked, _, _ := rt.acquireRequestActivityForSite(u2ID, "h2", *site, startReq, later, true)
	if blocked {
		t.Fatalf("expected user2 to be admitted once user1 paused beyond grace")
	}
	defer fin2()

	// While user2 is actively watching, if user1 starts playback again, user1 is now blocked by site limit.
	_, blocked, _, scope = rt.acquireRequestActivityForSite(u1ID, "h1", *site, startReq, later.Add(2*time.Second), true)
	if !blocked || scope != "site" {
		t.Fatalf("expected user1 restart to be blocked while user2 holds the site slot, got blocked=%v scope=%q", blocked, scope)
	}
}

// Feature 3: Direct-mode 302 short cache isolated by IP + UA + session.
func TestDirectRedirectCacheIsolationAndExpiry(t *testing.T) {
	cache := newDirectRedirectCache(60)
	now := time.Now()

	reqA := httptest.NewRequest(http.MethodGet, "/emby/Videos/1975717/original.mp4?MediaSourceId=ms1&Static=true&PlaySessionId=p1", nil)
	reqA.Header.Set("User-Agent", "SenPlayer/1.0.0")
	reqASeek := httptest.NewRequest(http.MethodGet, "/emby/Videos/1975717/original.mp4?MediaSourceId=ms1&Static=true&PlaySessionId=p2", nil)
	reqASeek.Header.Set("User-Agent", "SenPlayer/1.0.0")

	k1 := directRedirectCacheKey(8, "sess-1", "111.16.138.1", reqA)
	k2 := directRedirectCacheKey(8, "sess-1", "111.16.138.1", reqASeek)
	if k1 == "" || k1 != k2 {
		t.Fatalf("expected same cache key across PlaySessionId retries: k1=%q k2=%q", k1, k2)
	}

	cache.put(k1, http.StatusFound, "https://cdnfhnfile.115.com/video-signed-1", now)
	code, loc, ok := cache.get(k2, now.Add(30*time.Second))
	if !ok || code != http.StatusFound || loc != "https://cdnfhnfile.115.com/video-signed-1" {
		t.Fatalf("expected cache hit, got ok=%v code=%d loc=%q", ok, code, loc)
	}

	// Changing client IP (Wi-Fi -> 5G) must miss cache.
	kNewIP := directRedirectCacheKey(8, "sess-1", "112.38.40.157", reqA)
	if _, _, ok := cache.get(kNewIP, now.Add(30*time.Second)); ok {
		t.Fatalf("expected cache miss on client IP change")
	}

	// Changing User-Agent must miss cache (115 binds UA).
	reqOtherUA := httptest.NewRequest(http.MethodGet, "/emby/Videos/1975717/original.mp4?MediaSourceId=ms1&Static=true", nil)
	reqOtherUA.Header.Set("User-Agent", "Hills/1.11.0")
	kOtherUA := directRedirectCacheKey(8, "sess-1", "111.16.138.1", reqOtherUA)
	if _, _, ok := cache.get(kOtherUA, now.Add(30*time.Second)); ok {
		t.Fatalf("expected cache miss on User-Agent change")
	}

	// Expired entry must miss cache.
	if _, _, ok := cache.get(k1, now.Add(61*time.Second)); ok {
		t.Fatalf("expected cache miss after TTL expiry")
	}
}

// Feature 3 + 5 + 7 end-to-end: block_download, 302 cache hit, and X-Accel-Buffering: no.
func TestDirect302CacheBlockDownloadAndNoBufferingE2E(t *testing.T) {
	var videoHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/Videos/999/original.mp4"):
			videoHits.Add(1)
			w.Header().Set("Location", "https://cdnfhnfile.115.com/file/999?sig=abc")
			w.WriteHeader(http.StatusFound)
		case strings.Contains(r.URL.Path, "/Videos/888/stream.mp4"):
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Range", "bytes 0-3/4")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("data"))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}
	}))
	defer origin.Close()

	app := newTestApp(t)
	directSite, err := app.db.CreateSiteRecord(Site{
		Name:                   "115-Test",
		IngressMode:            ingressModePath,
		ListenPort:             -1,
		PathPrefix:             "/d115",
		TargetURL:              origin.URL,
		PlaybackMode:           "direct",
		MainVideoStreamMode:    mainVideoStreamModeDirect,
		UAMode:                 "passthrough",
		BlockDownload:          true,
		DirectRedirectCacheSec: 60,
	})
	if err != nil {
		t.Fatalf("create direct site: %v", err)
	}
	if err := app.pm.StartSite(*directSite); err != nil {
		t.Fatalf("start direct site: %v", err)
	}
	defer app.pm.StopSite(directSite.ID)

	app.pm.mu.RLock()
	inst := app.pm.proxies[directSite.ID]
	app.pm.mu.RUnlock()
	if inst == nil {
		t.Fatalf("missing proxy instance")
	}

	// 1. Block download endpoint.
	dlReq := httptest.NewRequest(http.MethodGet, "/emby/Items/999/Download", nil)
	dlRec := httptest.NewRecorder()
	inst.handler.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for /Items/999/Download, got %d", dlRec.Code)
	}

	dlQueryReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/999/original.mp4?download=true", nil)
	dlQueryRec := httptest.NewRecorder()
	inst.handler.ServeHTTP(dlQueryRec, dlQueryReq)
	if dlQueryRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for download=true, got %d", dlQueryRec.Code)
	}

	// 2. First 302 request misses cache and calls upstream once; second hits cache.
	r1 := httptest.NewRequest(http.MethodGet, "/emby/Videos/999/original.mp4?MediaSourceId=ms1&Static=true", nil)
	r1.RemoteAddr = "111.16.138.1:50000"
	r1.Header.Set("User-Agent", "SenPlayer/1.0.0")
	r1.Header.Set("X-Emby-Token", "tok-direct-1")
	rec1 := httptest.NewRecorder()
	inst.handler.ServeHTTP(rec1, r1)
	if rec1.Code != http.StatusTemporaryRedirect || rec1.Header().Get("Location") != "https://cdnfhnfile.115.com/file/999?sig=abc" {
		t.Fatalf("first direct redirect got code=%d loc=%q", rec1.Code, rec1.Header().Get("Location"))
	}
	if rec1.Header().Get("X-Yundu-Direct-Cache") != "MISS" {
		t.Fatalf("expected X-Yundu-Direct-Cache=MISS, got %q", rec1.Header().Get("X-Yundu-Direct-Cache"))
	}

	r2 := httptest.NewRequest(http.MethodGet, "/emby/Videos/999/original.mp4?MediaSourceId=ms1&Static=true", nil)
	r2.RemoteAddr = "111.16.138.1:50001"
	r2.Header.Set("User-Agent", "SenPlayer/1.0.0")
	r2.Header.Set("X-Emby-Token", "tok-direct-1")
	rec2 := httptest.NewRecorder()
	inst.handler.ServeHTTP(rec2, r2)
	if rec2.Code != http.StatusTemporaryRedirect || rec2.Header().Get("Location") != "https://cdnfhnfile.115.com/file/999?sig=abc" || rec2.Header().Get("X-Yundu-Direct-Cache") != "HIT" {
		t.Fatalf("second direct redirect expected HIT, got code=%d loc=%q cache=%q", rec2.Code, rec2.Header().Get("Location"), rec2.Header().Get("X-Yundu-Direct-Cache"))
	}
	if got := videoHits.Load(); got != 1 {
		t.Fatalf("expected upstream hit count=1, got %d", got)
	}

	// 3. Proxy-mode streaming response sets X-Accel-Buffering: no.
	proxySite, err := app.db.CreateSiteRecord(Site{
		Name:                "Proxy-Stream",
		IngressMode:         ingressModePath,
		ListenPort:          -2,
		PathPrefix:          "/pstream",
		TargetURL:           origin.URL,
		PlaybackMode:        "direct",
		MainVideoStreamMode: mainVideoStreamModeProxy,
		UAMode:              "passthrough",
	})
	if err != nil {
		t.Fatalf("create proxy site: %v", err)
	}
	if err := app.pm.StartSite(*proxySite); err != nil {
		t.Fatalf("start proxy site: %v", err)
	}
	defer app.pm.StopSite(proxySite.ID)
	app.pm.mu.RLock()
	pInst := app.pm.proxies[proxySite.ID]
	app.pm.mu.RUnlock()
	sReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/888/stream.mp4", nil)
	sRec := httptest.NewRecorder()
	pInst.handler.ServeHTTP(sRec, sReq)
	if sRec.Code != http.StatusPartialContent {
		t.Fatalf("expected 206, got %d", sRec.Code)
	}
	if got := sRec.Header().Get("X-Accel-Buffering"); got != "no" {
		t.Fatalf("expected X-Accel-Buffering=no on 206 stream, got %q", got)
	}
}

// Feature 4: Direct-mode profile card copy and live session label.
func TestDirectSiteProfileCardAndLiveSessionLabel(t *testing.T) {
	snap := inPlayerProfileSnapshot{
		Username:              "alice",
		Quota:                 100 << 30,
		UsedBytes:             10 << 30,
		CurrentSiteName:       "115",
		CurrentSiteStreamMode: mainVideoStreamModeDirect,
		ClientRegion:          "中国 · 山东省 · 移动",
		Location:              time.FixedZone("CST", 8*3600),
		Now:                   time.Now(),
	}
	cards := buildInPlayerProfileCardDTOs(snap, "srv-1")
	if len(cards) != 5 {
		t.Fatalf("expected 5 profile cards, got %d", len(cards))
	}
	if !strings.Contains(cards[1]["Overview"].(string), "直连免流") {
		t.Fatalf("expected traffic card overview to mention direct mode, got %q", cards[1]["Overview"])
	}
	if cards[3]["Name"] != "线路 · 直连源站" {
		t.Fatalf("expected route card title '线路 · 直连源站', got %q", cards[3]["Name"])
	}
}

// Feature 6: Subtitle static caching (200 OK cached, Range 206 skipped).
func TestAssetCacheCachesEmbySubtitles(t *testing.T) {
	cache := newAssetCache(t.TempDir())
	site := Site{
		ID:                 42,
		AssetCacheEnabled:  true,
		AssetCacheTTLSec:   3600,
		AssetCacheMaxBytes: 16 << 20,
		AssetCacheRules:    "*/file/*\n*/emby/Items/*/Images/*", // default rules without explicit subtitles
	}
	target, _ := url.Parse("https://origin.example.com/emby/Videos/1975717/mediasource_223993/Subtitles/34/0/Stream.srt")

	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/1975717/mediasource_223993/Subtitles/34/0/Stream.srt", nil)
	cacheReq := cache.request(site, req, target)
	if cacheReq == nil {
		t.Fatalf("expected subtitle request to be eligible for asset cache")
	}

	// Range requests (206) must NOT be cached.
	rangeReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/1975717/mediasource_223993/Subtitles/34/0/Stream.srt", nil)
	rangeReq.Header.Set("Range", "bytes=0-100")
	if cache.request(site, rangeReq, target) != nil {
		t.Fatalf("expected ranged subtitle request to bypass asset cache")
	}

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"text/plain; charset=utf-8"}},
		Request:    req,
	}
	body := []byte("1\n00:00:01,000 --> 00:00:04,000\nHello subtitle\n")
	if err := cache.write(site, cacheReq, resp, body, time.Now()); err != nil {
		t.Fatalf("cache write subtitle: %v", err)
	}
	hit, err := cache.read(cacheReq, time.Now())
	if err != nil || hit == nil || string(hit.body) != string(body) {
		t.Fatalf("expected subtitle cache hit, got hit=%v err=%v", hit, err)
	}
}

// Feature 9: Built-in admin watch account (independent watch password + all_sites auto-sync).
func TestAdminWatchAccountLifecycleAndAllSitesSync(t *testing.T) {
	app := newTestApp(t)
	app.setupToken = strings.Repeat("a", 32)

	// 1. Fresh setup auto-provisions the built-in admin watch account with an independent password.
	setupBody := `{"username":"boss","password":"panel-password-123","setup_token":"` + app.setupToken + `"}`
	setupReq := httptest.NewRequest(http.MethodPost, "/api/auth/setup", strings.NewReader(setupBody))
	setupRec := httptest.NewRecorder()
	app.handleSetup(setupRec, setupReq)
	if setupRec.Code != http.StatusOK {
		t.Fatalf("handleSetup failed: code=%d body=%s", setupRec.Code, setupRec.Body.String())
	}

	adminWatch, err := app.db.getAdminShareUser()
	if err != nil {
		t.Fatalf("expected auto-provisioned admin watch account, got err=%v", err)
	}
	if !adminWatch.IsAdmin || !adminWatch.AllSites || !adminWatch.Enabled {
		t.Fatalf("unexpected admin watch flags: is_admin=%v all_sites=%v enabled=%v", adminWatch.IsAdmin, adminWatch.AllSites, adminWatch.Enabled)
	}
	if strings.EqualFold(adminWatch.Username, "boss") {
		t.Fatalf("admin watch username %q must not collide with panel admin username", adminWatch.Username)
	}
	view := app.shareUserView(adminWatch, true, "https://panel.example.com")
	if view.Password == "" || view.Password == "panel-password-123" {
		t.Fatalf("expected independent watch password distinct from panel password, got %q", view.Password)
	}

	// 2. Creating sites later automatically attaches them to all_sites=1 users.
	s1, err := app.db.CreateSiteRecord(Site{
		Name:        "Site-Alpha",
		IngressMode: ingressModePath,
		ListenPort:  -10,
		PathPrefix:  "/alpha",
		TargetURL:   "https://alpha.example.com",
	})
	if err != nil {
		t.Fatalf("create site 1: %v", err)
	}
	s2, err := app.db.CreateSiteRecord(Site{
		Name:        "Site-115",
		IngressMode: ingressModePath,
		ListenPort:  -11,
		PathPrefix:  "/s115",
		TargetURL:   "https://115.example.com",
	})
	if err != nil {
		t.Fatalf("create site 2: %v", err)
	}
	app.reloadShareUsers()

	adminWatch, err = app.db.getAdminShareUser()
	if err != nil {
		t.Fatalf("reload admin watch: %v", err)
	}
	if len(adminWatch.Sites) != 2 || adminWatch.Sites[0].SiteID != s1.ID || adminWatch.Sites[1].SiteID != s2.ID {
		t.Fatalf("expected both sites auto-attached in order, got %+v", adminWatch.Sites)
	}

	// 3. Direct deletion of admin watch account is blocked.
	delReq := httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/share-users/%d", adminWatch.ID), nil)
	delRec := httptest.NewRecorder()
	app.handleShareUserByID(delRec, delReq)
	if delRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when deleting protected admin watch account, got %d body=%s", delRec.Code, delRec.Body.String())
	}

	// 4. Existing user ("viewer") can be promoted to admin watch account, transferring ownership cleanly.
	viewerInput, err := app.normalizeShareUserInput(ShareUserInput{
		Username: "viewer",
		Password: "viewer-watch-pass",
		Sites:    []ShareUserSiteInput{{SiteID: s1.ID}},
	}, 0, true)
	if err != nil {
		t.Fatalf("normalize viewer: %v", err)
	}
	viewerID, err := app.saveShareUser(0, viewerInput)
	if err != nil {
		t.Fatalf("save viewer: %v", err)
	}
	promoteReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/share-users/%d/admin-owner", viewerID), strings.NewReader(`{"is_admin":true,"all_sites":true}`))
	promoteRec := httptest.NewRecorder()
	app.handleShareUserByID(promoteRec, promoteReq)
	if promoteRec.Code != http.StatusOK {
		t.Fatalf("promote viewer failed: code=%d body=%s", promoteRec.Code, promoteRec.Body.String())
	}
	newAdminWatch, err := app.db.getAdminShareUser()
	if err != nil || newAdminWatch.ID != viewerID || !newAdminWatch.AllSites || len(newAdminWatch.Sites) != 2 {
		t.Fatalf("expected viewer promoted with all 2 sites, got err=%v user=%+v", err, newAdminWatch)
	}
	// List ordering pins the admin watch user first.
	ids, err := app.db.listShareUserIDs()
	if err != nil || len(ids) < 2 || ids[0] != viewerID {
		t.Fatalf("expected admin watch user pinned first, got ids=%v err=%v", ids, err)
	}

	// 5. Panel admin cannot rename to collide with an existing share user.
	var panelAdminID int64
	if err := app.db.db.QueryRow(`SELECT id FROM users ORDER BY id ASC LIMIT 1`).Scan(&panelAdminID); err != nil {
		t.Fatalf("query panel admin id: %v", err)
	}
	if _, err := app.db.UpdateAdminAccount(panelAdminID, "panel-password-123", "viewer", ""); !errors.Is(err, errAdminUsernameConflictsShare) {
		t.Fatalf("expected errAdminUsernameConflictsShare, got %v", err)
	}
}
