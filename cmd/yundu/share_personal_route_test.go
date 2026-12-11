package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeTaggedEmby struct {
	server        *httptest.Server
	tag           string
	mu            sync.Mutex
	stoppedHits   int
	logoutTokens  []string
	streamRelease chan struct{}
	streamStarted chan struct{}
}

func newFakeTaggedEmby(t *testing.T, tag string, holdStream bool) *fakeTaggedEmby {
	t.Helper()
	fake := &fakeTaggedEmby{tag: tag}
	if holdStream {
		fake.streamRelease = make(chan struct{})
		fake.streamStarted = make(chan struct{}, 4)
	}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.ToLower(strings.TrimRight(r.URL.Path, "/"))
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/users/authenticatebyname"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["Username"] != "real-"+tag || body["Pw"] != "pass-"+tag {
				http.Error(w, "invalid upstream credentials", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"token-` + tag + `","ServerId":"srv-` + tag + `"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/sessions/logout"):
			fake.mu.Lock()
			fake.logoutTokens = append(fake.logoutTokens, r.Header.Get("X-Emby-Token"))
			fake.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/sessions/playing"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/sessions/playing/progress"):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && strings.HasSuffix(path, "/sessions/playing/stopped"):
			fake.mu.Lock()
			fake.stoppedHits++
			fake.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case strings.Contains(path, "/videos/"):
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("head-" + tag + ":"))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			if fake.streamStarted != nil {
				select {
				case fake.streamStarted <- struct{}{}:
				default:
				}
				<-fake.streamRelease
			}
			_, _ = w.Write([]byte("tail-" + tag))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"server":"` + tag + `","path":"` + r.URL.Path + `"}`))
		}
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func startTaggedShareSite(t *testing.T, app *App, name, tag, targetURL string) *Site {
	t.Helper()
	port := freePort(t)
	releasePort(port)
	site, err := app.db.CreateSiteRecord(Site{
		Name:         name,
		ListenPort:   port,
		IngressMode:  ingressModePort,
		TargetURL:    targetURL,
		PlaybackMode: "direct",
		StreamHosts:  "[]",
		UAMode:       "infuse",
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateSiteRecord(%s): %v", name, err)
	}
	if _, err := app.db.saveSiteAccount(site.ID, 0, SiteAccountInput{
		Username: "real-" + tag,
		Password: "pass-" + tag,
	}); err != nil {
		t.Fatalf("saveSiteAccount(%s): %v", name, err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("StartSite(%s): %v", name, err)
	}
	t.Cleanup(func() { _ = app.pm.StopSite(site.ID) })
	return site
}

func newPersonalSharePanelServer(t *testing.T, app *App) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/me/login", app.csrfMiddleware(app.handleShareSelfLogin))
	mux.HandleFunc("/api/me", app.handleShareSelf)
	mux.HandleFunc("/api/me/", app.handleShareSelf)
	mux.HandleFunc("/api/share-users", app.handleShareUsers)
	mux.HandleFunc("/api/share-users/", app.handleShareUserByID)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("panel-root"))
	})
	srv := httptest.NewServer(app.publicHostRouter(mux))
	t.Cleanup(srv.Close)
	return srv
}

func TestSharePersonalRouteValidationAndConflicts(t *testing.T) {
	app := newTestApp(t)
	sitePort := freePort(t)
	releasePort(sitePort)
	site, err := app.db.CreateSiteRecord(Site{
		Name:         "path-site",
		ListenPort:   sitePort,
		IngressMode:  ingressModePath,
		PathPrefix:   "/taken",
		TargetURL:    "http://127.0.0.1:8096",
		PlaybackMode: "direct",
		StreamHosts:  "[]",
		UAMode:       "infuse",
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("StartSite: %v", err)
	}
	t.Cleanup(func() { _ = app.pm.StopSite(site.ID) })

	for _, bad := range []string{"api", "app", "legacy", "_meridian", "bad space", "taken"} {
		if _, err := app.normalizeShareUserInput(ShareUserInput{
			Username:    "u-" + strings.ReplaceAll(bad, " ", ""),
			Password:    "pass1234",
			RoutePrefix: strPtr(bad),
			Sites:       []ShareUserSiteInput{{SiteID: site.ID}},
		}, 0, true); err == nil {
			t.Fatalf("expected route_prefix %q to be rejected", bad)
		}
	}

	valid, err := app.normalizeShareUserInput(ShareUserInput{
		Username:    "wsuser",
		Password:    "pass1234",
		RoutePrefix: strPtr("WS"),
		Sites:       []ShareUserSiteInput{{SiteID: site.ID}},
	}, 0, true)
	if err != nil {
		t.Fatalf("valid route_prefix rejected: %v", err)
	}
	if *valid.RoutePrefix != "/ws" {
		t.Fatalf("normalized route_prefix = %q, want /ws", *valid.RoutePrefix)
	}
	firstID, err := app.saveShareUser(0, valid)
	if err != nil {
		t.Fatalf("saveShareUser: %v", err)
	}
	app.reloadShareUsers()

	// Duplicate share route_prefix must be rejected for another user, but allowed for self.
	if _, err := app.normalizeShareUserInput(ShareUserInput{
		Username:    "other",
		Password:    "pass1234",
		RoutePrefix: strPtr("/ws"),
		Sites:       []ShareUserSiteInput{{SiteID: site.ID}},
	}, 0, true); err == nil {
		t.Fatal("duplicate route_prefix should be rejected")
	}
	if _, err := app.normalizeShareUserInput(ShareUserInput{
		Username:    "wsuser",
		RoutePrefix: strPtr("ws"),
		Sites:       []ShareUserSiteInput{{SiteID: site.ID}},
	}, firstID, false); err != nil {
		t.Fatalf("updating same user with same route_prefix failed: %v", err)
	}
}

func TestSharePersonalRouteSwitchWhenIdle(t *testing.T) {
	app := newTestApp(t)
	embyA := newFakeTaggedEmby(t, "alpha", false)
	embyB := newFakeTaggedEmby(t, "beta", false)
	siteA := startTaggedShareSite(t, app, "Alpha 服", "alpha", embyA.server.URL)
	siteB := startTaggedShareSite(t, app, "Beta 服", "beta", embyB.server.URL)

	input, err := app.normalizeShareUserInput(ShareUserInput{
		Username:    "ws",
		Password:    "secret123",
		RoutePrefix: strPtr("ws"),
		Sites:       []ShareUserSiteInput{{SiteID: siteA.ID}, {SiteID: siteB.ID}},
	}, 0, true)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	userID, err := app.saveShareUser(0, input)
	if err != nil {
		t.Fatalf("saveShareUser: %v", err)
	}
	app.reloadShareUsers()

	panel := newPersonalSharePanelServer(t, app)

	// 1. Exact prefix redirects to trailing slash.
	noRedirectClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	redirResp, err := noRedirectClient.Get(panel.URL + "/ws")
	if err != nil {
		t.Fatalf("GET /ws: %v", err)
	}
	_ = redirResp.Body.Close()
	if redirResp.StatusCode != http.StatusPermanentRedirect || redirResp.Header.Get("Location") != "/ws/" {
		t.Fatalf("GET /ws = %d (%q), want 308 /ws/", redirResp.StatusCode, redirResp.Header.Get("Location"))
	}

	// 2. Share credentials are not upstream credentials: passthrough to the
	// upstream returns 401 and registers no session (代登已关闭).
	badResp, _ := doShareLogin(t, panel.URL+"/ws", "ws", "secret123")
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("share-credential login on /ws = %d, want 401", badResp.StatusCode)
	}

	// 3. The source account signs in through /ws -> hits Site A (#1).
	resp, body := doShareLogin(t, panel.URL+"/ws", "real-alpha", "pass-alpha")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "token-alpha") {
		t.Fatalf("first /ws login = %d %s", resp.StatusCode, string(body))
	}

	reqA, _ := http.NewRequest(http.MethodGet, panel.URL+"/ws/Items", nil)
	reqA.Header.Set("X-Emby-Token", "token-alpha")
	resA, err := http.DefaultClient.Do(reqA)
	if err != nil {
		t.Fatalf("GET /ws/Items: %v", err)
	}
	bodyA, _ := io.ReadAll(resA.Body)
	_ = resA.Body.Close()
	if resA.StatusCode != http.StatusOK || !strings.Contains(string(bodyA), `"server":"alpha"`) {
		t.Fatalf("GET /ws/Items before switch = %d %s", resA.StatusCode, string(bodyA))
	}

	// 4. Share text uses single fixed URL.
	stored, err := app.db.getShareUser(userID)
	if err != nil {
		t.Fatalf("getShareUser: %v", err)
	}
	shareText, err := app.shareUserText(stored, "https://emby.example.com")
	if err != nil {
		t.Fatalf("shareUserText: %v", err)
	}
	if !strings.Contains(shareText, "https://emby.example.com/ws") || !strings.Contains(shareText, "Alpha 服") {
		t.Fatalf("shareText missing fixed route:\n%s", shareText)
	}

	// 5. The preferred server is switched to Site B (the /api/me/sites/order
	// endpoint was removed in nep.29, so the switch is driven the way the
	// admin panel does it: direct sort_order write + reload + reconcile).
	if _, err := app.db.db.Exec(`UPDATE share_user_sites SET sort_order=1 WHERE share_user_id=? AND site_id=?`, userID, siteB.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec(`UPDATE share_user_sites SET sort_order=2 WHERE share_user_id=? AND site_id=?`, userID, siteA.ID); err != nil {
		t.Fatal(err)
	}
	app.reloadShareUsers()
	revoked, draining, seamless := app.pm.shares.reconcileSiteSwitch(userID, false)
	if revoked != 0 || draining != 0 || seamless != 1 {
		t.Fatalf("reconcile after switch = revoked:%d draining:%d seamless:%d, want 0, 0, 1", revoked, draining, seamless)
	}
	switched, err := app.db.getShareUser(userID)
	if err != nil {
		t.Fatalf("getShareUser after switch: %v", err)
	}
	if len(switched.Sites) == 0 || switched.Sites[0].SiteID != siteB.ID {
		t.Fatalf("active site after switch = %+v, want siteB %d first", switched.Sites, siteB.ID)
	}

	// 6. Existing client token seamlessly hands off to Site B without re-login!
	nextReq, _ := http.NewRequest(http.MethodGet, panel.URL+"/ws/Items", nil)
	nextReq.Header.Set("X-Emby-Token", "token-alpha")
	nextRes, err := http.DefaultClient.Do(nextReq)
	if err != nil {
		t.Fatalf("seamless GET /ws/Items: %v", err)
	}
	nextBody, _ := io.ReadAll(nextRes.Body)
	_ = nextRes.Body.Close()
	if nextRes.StatusCode != http.StatusOK || !strings.Contains(string(nextBody), `"server":"beta"`) {
		t.Fatalf("seamless token after idle switch = %d %s, want 200 beta", nextRes.StatusCode, string(nextBody))
	}

	// Fresh login on /ws also enters Site B directly.
	respB, bodyB := doShareLogin(t, panel.URL+"/ws", "real-beta", "pass-beta")
	if respB.StatusCode != http.StatusOK || !strings.Contains(string(bodyB), "token-beta") {
		t.Fatalf("re-login on /ws after switch = %d %s", respB.StatusCode, string(bodyB))
	}
}

func TestSharePersonalRouteDrainsActiveVideoUntilStopped(t *testing.T) {
	app := newTestApp(t)
	embyA := newFakeTaggedEmby(t, "alpha", false)
	embyB := newFakeTaggedEmby(t, "beta", false)
	siteA := startTaggedShareSite(t, app, "Alpha 服", "alpha", embyA.server.URL)
	siteB := startTaggedShareSite(t, app, "Beta 服", "beta", embyB.server.URL)

	input, err := app.normalizeShareUserInput(ShareUserInput{
		Username:    "viewer",
		Password:    "secret123",
		RoutePrefix: strPtr("viewer"),
		Sites:       []ShareUserSiteInput{{SiteID: siteA.ID}, {SiteID: siteB.ID}},
	}, 0, true)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	userID, err := app.saveShareUser(0, input)
	if err != nil {
		t.Fatalf("saveShareUser: %v", err)
	}
	app.reloadShareUsers()

	panel := newPersonalSharePanelServer(t, app)
	resp, body := doShareLogin(t, panel.URL+"/viewer", "real-alpha", "pass-alpha")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "token-alpha") {
		t.Fatalf("initial login = %d %s", resp.StatusCode, string(body))
	}

	// Start Emby playback on Site A.
	playReq, _ := http.NewRequest(http.MethodPost, panel.URL+"/viewer/Sessions/Playing", strings.NewReader(`{}`))
	playReq.Header.Set("X-Emby-Token", "token-alpha")
	playRes, err := http.DefaultClient.Do(playReq)
	if err != nil || playRes.StatusCode != http.StatusNoContent {
		t.Fatalf("Sessions/Playing failed: %v", err)
	}
	_ = playRes.Body.Close()

	// Switch priority to Site B while video is playing.
	if _, err := app.db.db.Exec(`UPDATE share_user_sites SET sort_order=1 WHERE share_user_id=? AND site_id=?`, userID, siteB.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.db.Exec(`UPDATE share_user_sites SET sort_order=2 WHERE share_user_id=? AND site_id=?`, userID, siteA.ID); err != nil {
		t.Fatal(err)
	}
	app.reloadShareUsers()
	revoked, draining, seamless := app.pm.shares.reconcileSiteSwitch(userID, false)
	if revoked != 0 || draining != 1 || seamless != 0 {
		t.Fatalf("reconcile while playing = revoked:%d draining:%d seamless:%d, want 0, 1, 0", revoked, draining, seamless)
	}

	// Video stream & progress continue routing to Site A uninterrupted!
	vidReq, _ := http.NewRequest(http.MethodGet, panel.URL+"/viewer/Videos/123/stream.mkv", nil)
	vidReq.Header.Set("X-Emby-Token", "token-alpha")
	vidRes, err := http.DefaultClient.Do(vidReq)
	if err != nil {
		t.Fatalf("GET video while draining: %v", err)
	}
	vidBody, _ := io.ReadAll(vidRes.Body)
	_ = vidRes.Body.Close()
	if vidRes.StatusCode != http.StatusOK || !strings.Contains(string(vidBody), "head-alpha:tail-alpha") {
		t.Fatalf("video during drain = %d %q", vidRes.StatusCode, string(vidBody))
	}

	// Closing the video sends Sessions/Playing/Stopped -> reaches Site A AND immediately cuts off the old session.
	stopReq, _ := http.NewRequest(http.MethodPost, panel.URL+"/viewer/Sessions/Playing/Stopped", strings.NewReader(`{}`))
	stopReq.Header.Set("X-Emby-Token", "token-alpha")
	stopRes, err := http.DefaultClient.Do(stopReq)
	if err != nil {
		t.Fatalf("Sessions/Playing/Stopped: %v", err)
	}
	_ = stopRes.Body.Close()
	if stopRes.StatusCode != http.StatusNoContent {
		t.Fatalf("Stopped status = %d, want 204", stopRes.StatusCode)
	}
	embyA.mu.Lock()
	stoppedHits := embyA.stoppedHits
	embyA.mu.Unlock()
	if stoppedHits != 1 {
		t.Fatalf("Site A stoppedHits = %d, want 1", stoppedHits)
	}

	// Immediately after closing video, next browse request seamlessly hands off to Site B!
	afterReq, _ := http.NewRequest(http.MethodGet, panel.URL+"/viewer/Items", nil)
	afterReq.Header.Set("X-Emby-Token", "token-alpha")
	afterRes, err := http.DefaultClient.Do(afterReq)
	if err != nil {
		t.Fatalf("GET after stop: %v", err)
	}
	afterBody, _ := io.ReadAll(afterRes.Body)
	_ = afterRes.Body.Close()
	if afterRes.StatusCode != http.StatusOK || !strings.Contains(string(afterBody), `"server":"beta"`) {
		t.Fatalf("old token after video stopped = %d %s, want 200 beta", afterRes.StatusCode, string(afterBody))
	}

	// Re-login with same URL and credentials also enters Site B.
	loginB, bodyB := doShareLogin(t, panel.URL+"/viewer", "real-beta", "pass-beta")
	if loginB.StatusCode != http.StatusOK || !strings.Contains(string(bodyB), "token-beta") {
		t.Fatalf("re-login after video stopped = %d %s", loginB.StatusCode, string(bodyB))
	}
}

func TestSharePersonalRouteDrainsInFlightStreamOnAdminSwitchAndExpiresOnIdle(t *testing.T) {
	origIdle := shareStreamIdleTimeout
	origSweep := shareDrainSweepInterval
	shareStreamIdleTimeout = 120 * time.Millisecond
	shareDrainSweepInterval = 40 * time.Millisecond
	t.Cleanup(func() {
		shareStreamIdleTimeout = origIdle
		shareDrainSweepInterval = origSweep
	})

	app := newTestApp(t)
	embyA := newFakeTaggedEmby(t, "alpha", true)
	embyB := newFakeTaggedEmby(t, "beta", false)
	siteA := startTaggedShareSite(t, app, "Alpha 服", "alpha", embyA.server.URL)
	siteB := startTaggedShareSite(t, app, "Beta 服", "beta", embyB.server.URL)

	input, err := app.normalizeShareUserInput(ShareUserInput{
		Username:    "streamuser",
		Password:    "secret123",
		RoutePrefix: strPtr("su"),
		Sites:       []ShareUserSiteInput{{SiteID: siteA.ID}, {SiteID: siteB.ID}},
	}, 0, true)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	userID, err := app.saveShareUser(0, input)
	if err != nil {
		t.Fatalf("saveShareUser: %v", err)
	}
	app.reloadShareUsers()
	panel := newPersonalSharePanelServer(t, app)

	resp, _ := doShareLogin(t, panel.URL+"/su", "real-alpha", "pass-alpha")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d", resp.StatusCode)
	}

	// Start an in-flight video stream on Site A.
	streamDone := make(chan string, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, panel.URL+"/su/Videos/99/stream.mkv", nil)
		req.Header.Set("X-Emby-Token", "token-alpha")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			streamDone <- "err:" + err.Error()
			return
		}
		data, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		streamDone <- strconv.Itoa(res.StatusCode) + ":" + string(data)
	}()

	select {
	case <-embyA.streamStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight video stream")
	}

	// Admin switches this user to Site B ONLY (removing Site A in the backend).
	adminBody, _ := json.Marshal(ShareUserInput{
		Username:    "streamuser",
		RoutePrefix: strPtr("su"),
		Sites:       []ShareUserSiteInput{{SiteID: siteB.ID}},
	})
	adminReq, _ := http.NewRequest(http.MethodPut, panel.URL+"/api/share-users/"+strconv.FormatInt(userID, 10), bytes.NewReader(adminBody))
	adminReq.Header.Set("Content-Type", "application/json")
	adminRes, err := http.DefaultClient.Do(adminReq)
	if err != nil {
		t.Fatalf("admin PUT share-user: %v", err)
	}
	_ = adminRes.Body.Close()
	if adminRes.StatusCode != http.StatusOK {
		t.Fatalf("admin PUT share-user = %d", adminRes.StatusCode)
	}
	if app.pm.shares.drainingCount(userID) != 1 {
		t.Fatalf("drainingCount = %d, want 1", app.pm.shares.drainingCount(userID))
	}

	// Release the in-flight stream: it must complete intact!
	close(embyA.streamRelease)
	result := <-streamDone
	if result != "200:head-alpha:tail-alpha" {
		t.Fatalf("in-flight stream interrupted: %q", result)
	}

	// After idle timeout with no Stopped call, draining finishes and next request seamlessly hands off to Site B.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if app.pm.shares.drainingCount(userID) == 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if app.pm.shares.drainingCount(userID) != 0 {
		t.Fatal("draining session did not clear after stream idle timeout")
	}
	nextReq, _ := http.NewRequest(http.MethodGet, panel.URL+"/su/Items", nil)
	nextReq.Header.Set("X-Emby-Token", "token-alpha")
	nextRes, err := http.DefaultClient.Do(nextReq)
	if err != nil {
		t.Fatalf("GET after drain timeout: %v", err)
	}
	nextBody, _ := io.ReadAll(nextRes.Body)
	_ = nextRes.Body.Close()
	if nextRes.StatusCode != http.StatusOK || !strings.Contains(string(nextBody), `"server":"beta"`) {
		t.Fatalf("token after idle drain timeout = %d %s, want 200 beta", nextRes.StatusCode, string(nextBody))
	}
}

func TestSharePersonalRouteFallbackWhenFirstSiteDisabled(t *testing.T) {
	app := newTestApp(t)
	embyA := newFakeTaggedEmby(t, "alpha", false)
	embyB := newFakeTaggedEmby(t, "beta", false)
	siteA := startTaggedShareSite(t, app, "Alpha 服", "alpha", embyA.server.URL)
	siteB := startTaggedShareSite(t, app, "Beta 服", "beta", embyB.server.URL)

	input, err := app.normalizeShareUserInput(ShareUserInput{
		Username:    "fallback",
		Password:    "secret123",
		RoutePrefix: strPtr("fb"),
		Sites:       []ShareUserSiteInput{{SiteID: siteA.ID}, {SiteID: siteB.ID}},
	}, 0, true)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if _, err := app.saveShareUser(0, input); err != nil {
		t.Fatalf("saveShareUser: %v", err)
	}
	app.reloadShareUsers()

	// Disable #1 site: /fb must automatically fall back to #2 enabled site (Site B).
	if err := app.pm.StopSite(siteA.ID); err != nil {
		t.Fatalf("StopSite: %v", err)
	}
	if err := app.db.SetSiteEnabled(siteA.ID, false); err != nil {
		t.Fatalf("SetSiteEnabled: %v", err)
	}

	panel := newPersonalSharePanelServer(t, app)
	resp, body := doShareLogin(t, panel.URL+"/fb", "real-beta", "pass-beta")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "token-beta") {
		t.Fatalf("login with #1 disabled = %d %s, want token-beta", resp.StatusCode, string(body))
	}
}

// TestShareUserPartialUpdateKeepsOmittedFields is the regression test for
// the P0 #1 data-loss bug: a partial PUT (the legacy panel only sends the
// fields it edits) must not wipe route_prefix or the other optional fields.
// An explicitly provided empty value still clears the field.
func TestShareUserPartialUpdateKeepsOmittedFields(t *testing.T) {
	app := newTestApp(t)
	sitePort := freePort(t)
	releasePort(sitePort)
	site, err := app.db.CreateSiteRecord(Site{
		Name:         "partial-site",
		ListenPort:   sitePort,
		IngressMode:  ingressModePath,
		PathPrefix:   "/partial",
		TargetURL:    "http://127.0.0.1:8096",
		PlaybackMode: "direct",
		StreamHosts:  "[]",
		UAMode:       "infuse",
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("StartSite: %v", err)
	}
	t.Cleanup(func() { _ = app.pm.StopSite(site.ID) })

	created, err := app.normalizeShareUserInput(ShareUserInput{
		Username:             "partial",
		Password:             "secret123",
		RoutePrefix:          strPtr("keepme"),
		Note:                 strPtr("original note"),
		ExpiresAt:            strPtr("2030-01-01"),
		TrafficQuota:         int64Ptr(10 * 1024 * 1024 * 1024),
		MaxDevices:           intPtr(3),
		MaxConcurrentStreams: intPtr(2),
		SpeedLimit:           intPtr(50),
		ResetDay:             intPtr(15),
		Sites:                []ShareUserSiteInput{{SiteID: site.ID}},
	}, 0, true)
	if err != nil {
		t.Fatalf("create normalize: %v", err)
	}
	id, err := app.saveShareUser(0, created)
	if err != nil {
		t.Fatalf("saveShareUser create: %v", err)
	}

	// Partial update: only username + sites, like the legacy panel payload.
	updated, err := app.normalizeShareUserInput(ShareUserInput{
		Username: "partial",
		Sites:    []ShareUserSiteInput{{SiteID: site.ID}},
	}, id, false)
	if err != nil {
		t.Fatalf("partial update normalize: %v", err)
	}
	if _, err := app.saveShareUser(id, updated); err != nil {
		t.Fatalf("saveShareUser update: %v", err)
	}
	stored, err := app.db.getShareUser(id)
	if err != nil {
		t.Fatalf("getShareUser: %v", err)
	}
	if stored.RoutePrefix != "/keepme" {
		t.Fatalf("route_prefix = %q, want /keepme (omitted field was wiped)", stored.RoutePrefix)
	}
	if stored.Note != "original note" {
		t.Fatalf("note = %q, want original note", stored.Note)
	}
	if stored.ExpiresAt != "2030-01-01" {
		t.Fatalf("expires_at = %q, want 2030-01-01", stored.ExpiresAt)
	}
	if stored.TrafficQuota != 10*1024*1024*1024 {
		t.Fatalf("traffic_quota = %d, want %d", stored.TrafficQuota, 10*1024*1024*1024)
	}
	if stored.MaxDevices != 3 {
		t.Fatalf("max_devices = %d, want 3", stored.MaxDevices)
	}
	if stored.MaxConcurrentStreams != 2 {
		t.Fatalf("max_concurrent_streams = %d, want 2", stored.MaxConcurrentStreams)
	}
	if stored.SpeedLimit != 50 {
		t.Fatalf("speed_limit = %d, want 50", stored.SpeedLimit)
	}
	if stored.ResetDay != 15 {
		t.Fatalf("traffic_reset_day = %d, want 15", stored.ResetDay)
	}

	// Explicitly provided empty route_prefix still clears it.
	cleared, err := app.normalizeShareUserInput(ShareUserInput{
		Username:    "partial",
		RoutePrefix: strPtr(""),
		Sites:       []ShareUserSiteInput{{SiteID: site.ID}},
	}, id, false)
	if err != nil {
		t.Fatalf("clear normalize: %v", err)
	}
	if _, err := app.saveShareUser(id, cleared); err != nil {
		t.Fatalf("saveShareUser clear: %v", err)
	}
	stored, err = app.db.getShareUser(id)
	if err != nil {
		t.Fatalf("getShareUser: %v", err)
	}
	if stored.RoutePrefix != "" {
		t.Fatalf("explicit empty route_prefix = %q, want empty", stored.RoutePrefix)
	}
}
