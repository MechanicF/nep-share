package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Audit Fix #1: Direct 302 cache requires identifiable auth, isolates distinct
// tokens cleanly, and never caches local fallback 307 responses when upstream fails.
func TestV190Direct302CacheIsolationAndNoFallbackCaching(t *testing.T) {
	var failUpstream atomic.Bool
	var upstreamHits atomic.Int32

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/emby/Videos/777/") {
			upstreamHits.Add(1)
			if failUpstream.Load() {
				// Abruptly hijack and close connection to trigger transport error -> local fallback 307.
				if hj, ok := w.(http.Hijacker); ok {
					if conn, _, err := hj.Hijack(); err == nil {
						_ = conn.Close()
						return
					}
				}
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			tok := r.Header.Get("X-Emby-Token")
			if tok == "" {
				tok = r.URL.Query().Get("api_key")
			}
			w.Header().Set("Location", "https://cdnfhnfile.115.com/file/777?owner="+tok)
			w.WriteHeader(http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer origin.Close()

	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:                   "115-Audit",
		IngressMode:            ingressModePath,
		ListenPort:             -41,
		PathPrefix:             "/d115a",
		TargetURL:              origin.URL,
		PlaybackMode:           "direct",
		MainVideoStreamMode:    mainVideoStreamModeDirect,
		UAMode:                 passthroughUAMode,
		DirectRedirectCacheSec: 60,
	})
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("start site: %v", err)
	}
	defer app.pm.StopSite(site.ID)

	app.pm.mu.RLock()
	inst := app.pm.proxies[site.ID]
	app.pm.mu.RUnlock()

	// 1a. Unauthenticated request (no share session, no Emby token) must NOT be cached.
	anon1 := httptest.NewRequest(http.MethodGet, "/emby/Videos/777/original.mp4?MediaSourceId=m1", nil)
	anon1.RemoteAddr = "111.16.138.9:40001"
	anon1.Header.Set("User-Agent", "SenPlayer/1.0.0")
	recAnon1 := httptest.NewRecorder()
	inst.handler.ServeHTTP(recAnon1, anon1)
	if recAnon1.Header().Get("X-Yundu-Direct-Cache") != "" {
		t.Fatalf("anonymous request must bypass direct cache, got header %q", recAnon1.Header().Get("X-Yundu-Direct-Cache"))
	}
	anon2 := httptest.NewRequest(http.MethodGet, "/emby/Videos/777/original.mp4?MediaSourceId=m1", nil)
	anon2.RemoteAddr = "111.16.138.9:40002"
	anon2.Header.Set("User-Agent", "SenPlayer/1.0.0")
	recAnon2 := httptest.NewRecorder()
	inst.handler.ServeHTTP(recAnon2, anon2)
	if recAnon2.Header().Get("X-Yundu-Direct-Cache") != "" || upstreamHits.Load() != 2 {
		t.Fatalf("anonymous repeat must not hit cache: header=%q hits=%d", recAnon2.Header().Get("X-Yundu-Direct-Cache"), upstreamHits.Load())
	}

	// 1b. Two distinct tokens from same IP + UA get isolated Locations and never cross-hit.
	reqA := httptest.NewRequest(http.MethodGet, "/emby/Videos/777/original.mp4?MediaSourceId=m1", nil)
	reqA.RemoteAddr = "111.16.138.9:40003"
	reqA.Header.Set("User-Agent", "SenPlayer/1.0.0")
	reqA.Header.Set("X-Emby-Token", "tok-alice")
	recA := httptest.NewRecorder()
	inst.handler.ServeHTTP(recA, reqA)
	if recA.Header().Get("Location") != "https://cdnfhnfile.115.com/file/777?owner=tok-alice" || recA.Header().Get("X-Yundu-Direct-Cache") != "MISS" {
		t.Fatalf("alice first req got loc=%q cache=%q", recA.Header().Get("Location"), recA.Header().Get("X-Yundu-Direct-Cache"))
	}

	reqB := httptest.NewRequest(http.MethodGet, "/emby/Videos/777/original.mp4?MediaSourceId=m1&api_key=tok-bob", nil)
	reqB.RemoteAddr = "111.16.138.9:40004"
	reqB.Header.Set("User-Agent", "SenPlayer/1.0.0")
	recB := httptest.NewRecorder()
	inst.handler.ServeHTTP(recB, reqB)
	if recB.Header().Get("Location") != "https://cdnfhnfile.115.com/file/777?owner=tok-bob" || recB.Header().Get("X-Yundu-Direct-Cache") != "MISS" {
		t.Fatalf("bob must not get alice's cached URL: loc=%q cache=%q", recB.Header().Get("Location"), recB.Header().Get("X-Yundu-Direct-Cache"))
	}

	// Alice repeat hits Alice's cached entry.
	reqA2 := httptest.NewRequest(http.MethodGet, "/emby/Videos/777/original.mp4?MediaSourceId=m1", nil)
	reqA2.RemoteAddr = "111.16.138.9:40005"
	reqA2.Header.Set("User-Agent", "SenPlayer/1.0.0")
	reqA2.Header.Set("X-Emby-Token", "tok-alice")
	recA2 := httptest.NewRecorder()
	inst.handler.ServeHTTP(recA2, reqA2)
	if recA2.Header().Get("Location") != "https://cdnfhnfile.115.com/file/777?owner=tok-alice" || recA2.Header().Get("X-Yundu-Direct-Cache") != "HIT" {
		t.Fatalf("alice repeat expected HIT, got loc=%q cache=%q", recA2.Header().Get("Location"), recA2.Header().Get("X-Yundu-Direct-Cache"))
	}

	// 1c. When upstream fails and triggers local fallback 307, fallback must NOT be cached;
	// once upstream recovers, the next request immediately resolves the real 115 URL.
	failUpstream.Store(true)
	reqFail := httptest.NewRequest(http.MethodGet, "/emby/Videos/777/original.mp4?MediaSourceId=m2", nil)
	reqFail.RemoteAddr = "111.16.138.9:40006"
	reqFail.Header.Set("User-Agent", "SenPlayer/1.0.0")
	reqFail.Header.Set("X-Emby-Token", "tok-carol")
	recFail := httptest.NewRecorder()
	inst.handler.ServeHTTP(recFail, reqFail)
	if recFail.Code != http.StatusTemporaryRedirect || !strings.HasPrefix(recFail.Header().Get("Location"), origin.URL) {
		t.Fatalf("expected local fallback 307 to origin, got code=%d loc=%q", recFail.Code, recFail.Header().Get("Location"))
	}
	if recFail.Header().Get("X-Yundu-Direct-Cache") != "" {
		t.Fatalf("fallback 307 must not be written to direct cache, got cache=%q", recFail.Header().Get("X-Yundu-Direct-Cache"))
	}

	failUpstream.Store(false)
	reqRecover := httptest.NewRequest(http.MethodGet, "/emby/Videos/777/original.mp4?MediaSourceId=m2", nil)
	reqRecover.RemoteAddr = "111.16.138.9:40007"
	reqRecover.Header.Set("User-Agent", "SenPlayer/1.0.0")
	reqRecover.Header.Set("X-Emby-Token", "tok-carol")
	recRecover := httptest.NewRecorder()
	inst.handler.ServeHTTP(recRecover, reqRecover)
	if recRecover.Header().Get("Location") != "https://cdnfhnfile.115.com/file/777?owner=tok-carol" || recRecover.Header().Get("X-Yundu-Direct-Cache") != "MISS" {
		t.Fatalf("after recovery expected fresh 115 URL (not cached fallback), got loc=%q cache=%q", recRecover.Header().Get("Location"), recRecover.Header().Get("X-Yundu-Direct-Cache"))
	}
}

// P0-1 light registration (2026-12-10): session persistence is best effort.
// If local session persistence fails, the upstream login still succeeds
// with its token and no upstream logout is issued; the panel simply does
// not show this login. (Supersedes the old fail-closed Audit Fix #2.)
func TestV190ShareLoginBestEffortOnPersistError(t *testing.T) {
	logoutCh := make(chan http.Header, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"tok-ephemeral-1","User":{"Id":"uid-1"}}`))
		case strings.HasSuffix(r.URL.Path, "/Sessions/Logout"):
			logoutCh <- r.Header.Clone()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer upstream.Close()

	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:        "Persist-Fail-Site",
		IngressMode: ingressModePath,
		ListenPort:  -42,
		PathPrefix:  "/pfail",
		TargetURL:   upstream.URL,
		UAMode:      passthroughUAMode,
	}, SiteAccountInput{
		AccountName: "main",
		Username:    "up-user",
		Password:    "up-pass",
	})
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("start site: %v", err)
	}
	defer app.pm.StopSite(site.ID)

	uIn, err := app.normalizeShareUserInput(ShareUserInput{
		Username: "friend1",
		Password: "friend-password",
		Sites:    []ShareUserSiteInput{{SiteID: site.ID}},
	}, 0, true)
	if err != nil {
		t.Fatalf("normalize user: %v", err)
	}
	userID, err := app.saveShareUser(0, uIn)
	if err != nil {
		t.Fatalf("save user: %v", err)
	}
	app.reloadShareUsers()

	// Inject a SQLite trigger that forces session persistence to fail.
	if _, err := app.db.db.Exec(`CREATE TRIGGER deny_session_insert BEFORE INSERT ON share_user_sessions
		BEGIN SELECT RAISE(ABORT, 'forced session persist error'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	app.pm.mu.RLock()
	inst := app.pm.proxies[site.ID]
	app.pm.mu.RUnlock()

	loginReq := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", strings.NewReader(`{"Username":"friend1","Pw":"friend-password"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("User-Agent", "SenPlayer/1.0.0")
	loginReq.Header.Set("X-Emby-Authorization", `MediaBrowser Client="SenPlayer", Device="iPhone", DeviceId="dev-fail-1", Version="1.0.0"`)
	loginRec := httptest.NewRecorder()
	inst.handler.ServeHTTP(loginRec, loginReq)

	if loginRec.Code != http.StatusOK || !strings.Contains(loginRec.Body.String(), "tok-ephemeral-1") {
		t.Fatalf("expected 200 with upstream token when persistence fails, got %d body=%s", loginRec.Code, loginRec.Body.String())
	}
	if _, sessions := app.pm.shares.usage(userID); sessions != 0 {
		t.Fatalf("sessions = %d, want 0 (persist failed, login still ok)", sessions)
	}

	// No upstream logout may be issued: the login succeeded.
	select {
	case hdr := <-logoutCh:
		t.Fatalf("unexpected upstream logout on persist failure, token=%q", hdr.Get("X-Emby-Token"))
	case <-time.After(300 * time.Millisecond):
	}

	// Once DB recovers, login succeeds and registers the session cleanly.
	if _, err := app.db.db.Exec(`DROP TRIGGER deny_session_insert`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	loginReq2 := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", strings.NewReader(`{"Username":"friend1","Pw":"friend-password"}`))
	loginReq2.Header.Set("Content-Type", "application/json")
	loginReq2.Header.Set("User-Agent", "SenPlayer/1.0.0")
	loginReq2.Header.Set("X-Emby-Authorization", `MediaBrowser Client="SenPlayer", Device="iPhone", DeviceId="dev-fail-1", Version="1.0.0"`)
	loginRec2 := httptest.NewRecorder()
	inst.handler.ServeHTTP(loginRec2, loginReq2)
	if loginRec2.Code != http.StatusOK || !strings.Contains(loginRec2.Body.String(), "tok-ephemeral-1") {
		t.Fatalf("expected 200 after DB recovery, got %d body=%s", loginRec2.Code, loginRec2.Body.String())
	}
}

// Audit Fix #4: Once a paused session releases its concurrency slot (>=150s),
// resuming via Progress(IsPaused:false) must re-run concurrency admission.
func TestV190PauseReleasedSessionResumeReChecksConcurrency(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:                 "115-Resume-Cap",
		IngressMode:          ingressModePath,
		ListenPort:           -43,
		PathPrefix:           "/rcap",
		TargetURL:            "https://origin.example.com",
		MainVideoStreamMode:  mainVideoStreamModeDirect,
		MaxConcurrentStreams: 1,
	})
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	u1In, _ := app.normalizeShareUserInput(ShareUserInput{Username: "uA", Password: "password1", Sites: []ShareUserSiteInput{{SiteID: site.ID}}}, 0, true)
	u2In, _ := app.normalizeShareUserInput(ShareUserInput{Username: "uB", Password: "password2", Sites: []ShareUserSiteInput{{SiteID: site.ID}}}, 0, true)
	u1ID, _ := app.saveShareUser(0, u1In)
	u2ID, _ := app.saveShareUser(0, u2In)
	app.reloadShareUsers()

	rt := app.pm.shares
	rt.mu.Lock()
	rt.sessions["hA"] = shareSessionEntry{userID: u1ID, siteID: site.ID, deviceID: "devA"}
	rt.sessions["hB"] = shareSessionEntry{userID: u2ID, siteID: site.ID, deviceID: "devB"}
	rt.mu.Unlock()

	base := time.Now()
	startReq := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing", nil)

	// 1. User A starts watching and holds the 1 slot.
	finA, blocked, _, _ := rt.acquireRequestActivityForSite(u1ID, "hA", *site, startReq, base, true)
	if blocked {
		t.Fatalf("user A should be admitted")
	}
	finA()

	// 2. User A pauses for >150s -> releases the slot.
	pausedTrue := true
	pauseReq := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Progress", nil)
	pauseReq = pauseReq.WithContext(context.WithValue(pauseReq.Context(), playbackTitleReportKey{}, playbackTitleReport{paused: &pausedTrue}))
	_, blocked, _, _ = rt.acquireRequestActivityForSite(u1ID, "hA", *site, pauseReq, base.Add(10*time.Second), true)
	if blocked {
		t.Fatalf("pause heartbeat should not be blocked")
	}

	later := base.Add(10*time.Second + sharePausedConcurrencyGrace + 5*time.Second)
	_, blocked, _, _ = rt.acquireRequestActivityForSite(u1ID, "hA", *site, pauseReq, later, true)
	if blocked {
		t.Fatalf("continued pause heartbeat should not be blocked")
	}

	// 3. User B starts watching and acquires the freed slot.
	finB, blocked, _, _ := rt.acquireRequestActivityForSite(u2ID, "hB", *site, startReq, later.Add(time.Second), true)
	if blocked {
		t.Fatalf("user B should be admitted after user A paused past grace")
	}
	finB()

	// 4. User A clicks resume (only sending Progress with IsPaused=false) -> MUST be blocked (429)!
	pausedFalse := false
	resumeReq := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Progress", nil)
	resumeReq = resumeReq.WithContext(context.WithValue(resumeReq.Context(), playbackTitleReportKey{}, playbackTitleReport{paused: &pausedFalse}))
	_, blocked, limit, scope := rt.acquireRequestActivityForSite(u1ID, "hA", *site, resumeReq, later.Add(2*time.Second), true)
	if !blocked || limit != 1 || scope != "site" {
		t.Fatalf("expected user A resume to be blocked by site cap=1 while B holds slot, got blocked=%v limit=%d scope=%q", blocked, limit, scope)
	}

	// 5. User B stops -> User A's resume now succeeds and re-acquires the slot.
	stopReq := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Stopped", nil)
	finStop, _, _, _ := rt.acquireRequestActivityForSite(u2ID, "hB", *site, stopReq, later.Add(3*time.Second), false)
	finStop()

	_, blocked, _, _ = rt.acquireRequestActivityForSite(u1ID, "hA", *site, resumeReq, later.Add(4*time.Second), true)
	if blocked {
		t.Fatalf("user A resume should succeed after user B stopped")
	}

	// 6. Parallel Range media requests on User A's same device still count as 1 slot.
	mediaReq := httptest.NewRequest(http.MethodGet, "/emby/Videos/100/stream.mp4", nil)
	finR1, blocked1, _, _ := rt.acquireRequestActivityForSite(u1ID, "hA", *site, mediaReq, later.Add(5*time.Second), true)
	finR2, blocked2, _, _ := rt.acquireRequestActivityForSite(u1ID, "hA", *site, mediaReq, later.Add(5*time.Second), true)
	if blocked1 || blocked2 {
		t.Fatalf("parallel range requests on same device must not self-block: b1=%v b2=%v", blocked1, blocked2)
	}
	finR1()
	finR2()
}

// Audit Fix #5: Site icon probe & background session revocation reuse the exact
// login DeviceId/Client/Device, and logout never follows cross-origin redirects.
func TestV190LogoutReusesDeviceIdentityAndBlocksRedirects(t *testing.T) {
	// 5a. Logout MUST NOT follow cross-origin redirect or forward X-Emby-Token to third-party host.
	var thirdPartyHit atomic.Int32
	thirdParty := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		thirdPartyHit.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer thirdParty.Close()

	var mu sync.Mutex
	var loginAuths []string
	var logoutAuths []string
	redirectLogout := atomic.Bool{}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			mu.Lock()
			loginAuths = append(loginAuths, r.Header.Get("X-Emby-Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"tok-icon-1","User":{"Id":"uid-icon-1"}}`))
		case strings.HasSuffix(r.URL.Path, "/Sessions/Logout"):
			mu.Lock()
			logoutAuths = append(logoutAuths, r.Header.Get("X-Emby-Authorization"))
			mu.Unlock()
			if redirectLogout.Load() {
				http.Redirect(w, r, thirdParty.URL+"/steal", http.StatusFound)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.Contains(r.URL.Path, "/Users/uid-icon-1/Images/Primary"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	target, _ := url.Parse(upstream.URL)
	logoutFn := newShareLogoutFunc(http.DefaultTransport, target, UAHeaderPolicy{}, upstreamHeaderPolicy{})
	redirectLogout.Store(true)
	if err := logoutFn(withShareLogoutIdentity(context.Background(), "SenPlayer", "iPad", "dev-ipad-9"), "tok-secret"); err == nil || !strings.Contains(err.Error(), "redirected (302)") {
		t.Fatalf("non-strict logout on 302 should stop redirect and return redirect error, got %v", err)
	}
	if thirdPartyHit.Load() != 0 {
		t.Fatalf("logout followed cross-origin redirect and leaked credentials (%d hits)", thirdPartyHit.Load())
	}
	redirectLogout.Store(false)

	// 5b. Site icon probe login & logout must share the exact same DeviceId.
	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:        "Icon-Logout-Match",
		IngressMode: ingressModePath,
		ListenPort:  -44,
		PathPrefix:  "/iconmatch",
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

	mu.Lock()
	loginAuths = nil
	logoutAuths = nil
	mu.Unlock()

	_, _ = app.pm.shares.fetchSiteIconWithOutcome(context.Background(), site.ID, 0, true)

	mu.Lock()
	if len(loginAuths) != 1 || len(logoutAuths) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 login and 1 logout, got login=%d logout=%d", len(loginAuths), len(logoutAuths))
	}
	loginHdr, logoutHdr := loginAuths[0], logoutAuths[0]
	mu.Unlock()

	loginDev := parseAttrFromHeader(loginHdr, "DeviceId")
	logoutDev := parseAttrFromHeader(logoutHdr, "DeviceId")
	if loginDev == "" || loginDev != logoutDev {
		t.Fatalf("site icon logout DeviceId mismatch: login=%q logout=%q (hdrs: %q vs %q)", loginDev, logoutDev, loginHdr, logoutHdr)
	}

	// 5c. Background revokeSession must pass stored DeviceId/Client/Device to upstream logout.
	uIn, _ := app.normalizeShareUserInput(ShareUserInput{Username: "kickee", Password: "password123", Sites: []ShareUserSiteInput{{SiteID: site.ID}}}, 0, true)
	uID, _ := app.saveShareUser(0, uIn)
	app.reloadShareUsers()

	tokCipher, _ := encryptSiteAccountSecret("tok-stored-1")
	tokHash := shareTokenHash("tok-stored-1")
	if _, err := app.db.db.Exec(
		`INSERT INTO share_user_sessions(token_hash, share_user_id, site_id, site_account_id, egress_node_id, token_ciphertext, upstream_token_ciphertext, client_user_id, upstream_user_id, device_id, device_name, client, client_ip) VALUES(?,?,?,0,0,?,?,?,?,?,?,?,?)`,
		tokHash, uID, site.ID, tokCipher, "", "uid-1", "uid-1", "dev-hills-77", "Xiaomi 15", "Hills", "111.16.138.1",
	); err != nil {
		t.Fatalf("insert stored session: %v", err)
	}
	app.reloadShareUsers()

	mu.Lock()
	logoutAuths = nil
	mu.Unlock()

	if err := app.pm.shares.revokeSession(tokHash, nil); err != nil {
		t.Fatalf("revokeSession: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(logoutAuths)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(logoutAuths) == 0 {
		t.Fatalf("expected background revokeSession to invoke upstream logout")
	}
	if !strings.Contains(logoutAuths[0], `DeviceId="dev-hills-77"`) || !strings.Contains(logoutAuths[0], `Client="Hills"`) || !strings.Contains(logoutAuths[0], `Device="Xiaomi 15"`) {
		t.Fatalf("revokeSession logout did not reuse stored session identity: %q", logoutAuths[0])
	}
}

func parseAttrFromHeader(hdr, key string) string {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Emby-Authorization", hdr)
	return embyRequestAuthorizationAttribute(req, key)
}

// Regression: upstream logout must carry the token ONLY in X-Emby-Token.
// The X-Emby-Authorization header must not contain the real token, a
// Token attribute, or a fmt %!(EXTRA...) marker (4 verbs / 4 args).
func TestV190LogoutAuthorizationHasNoToken(t *testing.T) {
	var gotToken, gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/Sessions/Logout") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		gotToken = r.Header.Get("X-Emby-Token")
		gotAuth = r.Header.Get("X-Emby-Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream: %v", err)
	}
	logoutFn := newShareLogoutFunc(http.DefaultTransport, target, UAHeaderPolicy{}, upstreamHeaderPolicy{})
	if err := logoutFn(withShareLogoutIdentity(context.Background(), "SenPlayer", "iPad", "dev-ipad-9"), "tok-secret-123"); err != nil {
		t.Fatalf("logout: %v", err)
	}
	if gotToken != "tok-secret-123" {
		t.Fatalf("X-Emby-Token = %q, want tok-secret-123", gotToken)
	}
	if strings.Contains(gotAuth, "tok-secret-123") || strings.Contains(gotAuth, "Token=") || strings.Contains(gotAuth, "%!(EXTRA") {
		t.Fatalf("X-Emby-Authorization must not carry the token: %q", gotAuth)
	}
	for _, want := range []string{`Client="SenPlayer"`, `Device="iPad"`, `DeviceId="dev-ipad-9"`, `Version=`} {
		if !strings.Contains(gotAuth, want) {
			t.Fatalf("X-Emby-Authorization missing %s: %q", want, gotAuth)
		}
	}
}
