package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeShareUpstream struct {
	mu        sync.Mutex
	logins    []string
	loggedOut []string
	server    *httptest.Server
}

func newFakeShareUpstream(t *testing.T) *fakeShareUpstream {
	t.Helper()
	fake := &fakeShareUpstream{}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.EqualFold(r.URL.Path, "/Users/AuthenticateByName"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			username, _ := body["Username"].(string)
			password, _ := body["Pw"].(string)
			fake.mu.Lock()
			fake.logins = append(fake.logins, username+":"+password)
			fake.mu.Unlock()
			if username != "real-user" || password != "real-pass" {
				http.Error(w, "bad credentials", http.StatusUnauthorized)
				return
			}
			// One token per device, like Emby: DeviceId d1 keeps the legacy token.
			token := "upstream-token-1"
			if device := embyRequestAuthorizationAttribute(r, "DeviceId"); device != "" && device != "d1" {
				token = "upstream-token-" + device
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"` + token + `","User":{"Name":"real-user"}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/Sessions/Logout":
			fake.mu.Lock()
			fake.loggedOut = append(fake.loggedOut, r.Header.Get("X-Emby-Token"))
			fake.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/Items":
			if !strings.HasPrefix(r.Header.Get("X-Emby-Token"), "upstream-token-") && !strings.HasPrefix(r.URL.Query().Get("api_key"), "upstream-token-") {
				http.Error(w, "no token", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write(bytes.Repeat([]byte("x"), 4096))
		default:
			_, _ = w.Write([]byte("ok"))
		}
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeShareUpstream) snapshot() ([]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.logins...), append([]string(nil), f.loggedOut...)
}

func startShareTestSite(t *testing.T, app *App, upstream string) (*Site, string) {
	t.Helper()
	port := freePort(t)
	releasePort(port)
	site, err := app.db.CreateSiteRecord(Site{
		Name:         "share-site",
		ListenPort:   port,
		IngressMode:  ingressModePort,
		TargetURL:    upstream,
		PlaybackMode: "direct",
		StreamHosts:  "[]",
		UAMode:       "infuse",
	})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	if _, err := app.db.saveSiteAccount(site.ID, 0, SiteAccountInput{Username: "real-user", Password: "real-pass"}); err != nil {
		t.Fatalf("saveSiteAccount: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("StartSite: %v", err)
	}
	t.Cleanup(func() { _ = app.pm.StopSite(site.ID) })
	return site, fmt.Sprintf("http://127.0.0.1:%d", port)
}

func createShareUserForTest(t *testing.T, app *App, siteID int64, quota int64) int64 {
	t.Helper()
	input, err := app.normalizeShareUserInput(ShareUserInput{Username: "Friend", Password: "friend-pass", TrafficQuota: int64Ptr(quota), Sites: []ShareUserSiteInput{{SiteID: siteID}}}, 0, true)
	if err != nil {
		t.Fatalf("normalizeShareUserInput: %v", err)
	}
	id, err := app.saveShareUser(0, input)
	if err != nil {
		t.Fatalf("saveShareUser: %v", err)
	}
	app.reloadShareUsers()
	return id
}

// createShareUserWithRouteForTest is createShareUserForTest with a fixed
// personal-route prefix. Light registration only creates a session when
// the login arrives through a personal route (or another path that can
// identify the route owner), so tests that need a session must use it.
func createShareUserWithRouteForTest(t *testing.T, app *App, siteID int64, quota int64, route string) int64 {
	t.Helper()
	input, err := app.normalizeShareUserInput(ShareUserInput{Username: "Friend", Password: "friend-pass", RoutePrefix: strPtr(route), TrafficQuota: int64Ptr(quota), Sites: []ShareUserSiteInput{{SiteID: siteID}}}, 0, true)
	if err != nil {
		t.Fatalf("normalizeShareUserInput: %v", err)
	}
	id, err := app.saveShareUser(0, input)
	if err != nil {
		t.Fatalf("saveShareUser: %v", err)
	}
	app.reloadShareUsers()
	return id
}

func doShareLogin(t *testing.T, base, username, password string) (*http.Response, []byte) {
	t.Helper()
	return doShareLoginDevice(t, base, username, password, "d1")
}

func doShareLoginDevice(t *testing.T, base, username, password, device string) (*http.Response, []byte) {
	t.Helper()
	body := fmt.Sprintf(`{"Username":%q,"Pw":%q}`, username, password)
	request, _ := http.NewRequest(http.MethodPost, base+"/Users/AuthenticateByName", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Test", Device="Phone", DeviceId="`+device+`", Version="1"`)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("login request: %v", err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	return response, data
}

func shareGetItems(t *testing.T, base string) int {
	t.Helper()
	return shareGetItemsWithToken(t, base, "upstream-token-1")
}

func shareGetItemsWithToken(t *testing.T, base, token string) int {
	t.Helper()
	request, _ := http.NewRequest(http.MethodGet, base+"/Items", nil)
	request.Header.Set("X-Emby-Token", token)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("items request: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	return response.StatusCode
}

// 代登已关闭（2026-12-08 决定）：分享账号凭据不再由服务端换成源站账号，
// 而是原样透传给上游。上游只认源站账号，所以分享凭据登录应 401，且
// 不建 session；源站账号登录透传成功，但直接走站点端口时认不出属于
// 哪个分享账号，同样不建 session。
func TestShareUserLoginPassthroughNoCredentialSwap(t *testing.T) {
	app := newTestApp(t)
	fake := newFakeShareUpstream(t)
	site, base := startShareTestSite(t, app, fake.server.URL)
	userID := createShareUserForTest(t, app, site.ID, 0)

	// A wrong share password now reaches upstream (passthrough) instead of
	// being rejected locally by the removed代登 check.
	response, body := doShareLogin(t, base, "friend", "wrong")
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password status = %d body=%s", response.StatusCode, body)
	}
	if logins, _ := fake.snapshot(); len(logins) != 1 || logins[0] != "friend:wrong" {
		t.Fatalf("upstream logins = %v, want [friend:wrong] passed through", logins)
	}

	// Share credentials are not upstream credentials: 401, no session.
	response, body = doShareLogin(t, base, "friend", "friend-pass")
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("share login status = %d body=%s, want 401", response.StatusCode, body)
	}
	if _, sessions := app.pm.shares.usage(userID); sessions != 0 {
		t.Fatalf("sessions = %d, want 0", sessions)
	}

	// Plain upstream logins keep passing through untouched.
	response, body = doShareLogin(t, base, "real-user", "real-pass")
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), "upstream-token-1") {
		t.Fatalf("pass-through login status = %d body=%s", response.StatusCode, body)
	}
	if _, sessions := app.pm.shares.usage(userID); sessions != 0 {
		t.Fatalf("sessions after upstream login = %d, want 0 (direct site login cannot attribute a share user)", sessions)
	}

	// An unknown token still proxies through to upstream, but without a
	// session its traffic is not attributed to the share user: the
	// 4096-byte Items body must not add to the user's usage. (The login
	// request/response bytes above are metered to the site's share user;
	// only the session-less Items traffic must stay out.)
	usedBefore, _ := app.pm.shares.usage(userID)
	if status := shareGetItems(t, base); status != http.StatusOK {
		t.Fatalf("items status = %d", status)
	}
	if used, _ := app.pm.shares.usage(userID); used != usedBefore {
		t.Fatalf("share traffic = %d, want %d (Items without a session must not be attributed)", used, usedBefore)
	}
}

// Disable still rejects an existing session's token on the next request.
// The login itself goes through the personal route with the source
// account, which is how light registration can attribute the session.
func TestShareUserDisableRejectsTokenAndLogsOutUpstream(t *testing.T) {
	app := newTestApp(t)
	fake := newFakeShareUpstream(t)
	site, _ := startShareTestSite(t, app, fake.server.URL)
	userID := createShareUserWithRouteForTest(t, app, site.ID, 0, "friend")
	panel := newPersonalSharePanelServer(t, app)

	if response, body := doShareLogin(t, panel.URL+"/friend", "real-user", "real-pass"); response.StatusCode != http.StatusOK || !strings.Contains(string(body), "upstream-token-1") {
		t.Fatalf("share login status = %d body=%s", response.StatusCode, body)
	}
	if _, sessions := app.pm.shares.usage(userID); sessions != 1 {
		t.Fatalf("sessions = %d, want 1", sessions)
	}
	if status := shareGetItemsWithToken(t, panel.URL+"/friend", "upstream-token-1"); status != http.StatusOK {
		t.Fatalf("items status = %d, want 200", status)
	}

	if _, err := app.db.db.Exec(`UPDATE share_users SET enabled=0 WHERE id=?`, userID); err != nil {
		t.Fatal(err)
	}
	app.reloadShareUsers()
	if status := shareGetItemsWithToken(t, panel.URL+"/friend", "upstream-token-1"); status != http.StatusUnauthorized {
		t.Fatalf("disabled share token status = %d, want 401", status)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, loggedOut := fake.snapshot(); len(loggedOut) == 1 && loggedOut[0] == "upstream-token-1" {
			break
		}
		if time.Now().After(deadline) {
			_, loggedOut := fake.snapshot()
			t.Fatalf("upstream logout calls = %v", loggedOut)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// A fresh login still passes through upstream (P0-2 deferred: the login
	// branch does not check blockReasonLocked), but the new session's token
	// is rejected on the next request just like the old one.
	if response, body := doShareLogin(t, panel.URL+"/friend", "real-user", "real-pass"); response.StatusCode != http.StatusOK {
		t.Fatalf("disabled share login status = %d body=%s, want 200 passthrough (P0-2 deferred)", response.StatusCode, body)
	}
	if status := shareGetItemsWithToken(t, panel.URL+"/friend", "upstream-token-1"); status != http.StatusUnauthorized {
		t.Fatalf("disabled share token after re-login status = %d, want 401", status)
	}
}

func TestShareUserQuotaBlocksFurtherRequests(t *testing.T) {
	app := newTestApp(t)
	fake := newFakeShareUpstream(t)
	site, _ := startShareTestSite(t, app, fake.server.URL)
	createShareUserWithRouteForTest(t, app, site.ID, 1024, "friend")
	panel := newPersonalSharePanelServer(t, app)
	if response, body := doShareLogin(t, panel.URL+"/friend", "real-user", "real-pass"); response.StatusCode != http.StatusOK {
		t.Fatalf("share login status = %d body=%s", response.StatusCode, body)
	}
	if status := shareGetItemsWithToken(t, panel.URL+"/friend", "upstream-token-1"); status != http.StatusOK {
		t.Fatalf("first items status = %d", status)
	}
	if status := shareGetItemsWithToken(t, panel.URL+"/friend", "upstream-token-1"); status != http.StatusUnauthorized {
		t.Fatalf("over-quota items status = %d, want 401", status)
	}
}

func TestShareUserKickedTokenStaysRejectedLocally(t *testing.T) {
	app := newTestApp(t)
	fake := newFakeShareUpstream(t)
	site, _ := startShareTestSite(t, app, fake.server.URL)
	userID := createShareUserWithRouteForTest(t, app, site.ID, 0, "friend")
	panel := newPersonalSharePanelServer(t, app)
	if response, body := doShareLogin(t, panel.URL+"/friend", "real-user", "real-pass"); response.StatusCode != http.StatusOK {
		t.Fatalf("share login status = %d body=%s", response.StatusCode, body)
	}
	if count, err := app.pm.shares.revokeSessions(userID, 0, nil); err != nil || count != 1 {
		t.Fatalf("revokeSessions = %d, %v", count, err)
	}
	// The fake upstream ignores logout, so only the local denylist can stop it.
	if status := shareGetItemsWithToken(t, panel.URL+"/friend", "upstream-token-1"); status != http.StatusUnauthorized {
		t.Fatalf("kicked token status = %d, want 401", status)
	}
	app.reloadShareUsers()
	if status := shareGetItemsWithToken(t, panel.URL+"/friend", "upstream-token-1"); status != http.StatusUnauthorized {
		t.Fatalf("kicked token after reload status = %d, want 401", status)
	}
	// Signing in again re-issues the same upstream token and must clear it.
	if response, body := doShareLogin(t, panel.URL+"/friend", "real-user", "real-pass"); response.StatusCode != http.StatusOK {
		t.Fatalf("second share login status = %d body=%s", response.StatusCode, body)
	}
	if status := shareGetItemsWithToken(t, panel.URL+"/friend", "upstream-token-1"); status != http.StatusOK {
		t.Fatalf("re-issued token status = %d, want 200", status)
	}
}

// Device limits are no longer enforced (nep.12 removed enforceDeviceLimit
// from registerSession): logging in from a third device must not kick the
// least-recent one, and all devices keep working.
func TestShareUserDeviceLimitIsNotEnforced(t *testing.T) {
	app := newTestApp(t)
	fake := newFakeShareUpstream(t)
	site, _ := startShareTestSite(t, app, fake.server.URL)
	userID := createShareUserWithRouteForTest(t, app, site.ID, 0, "friend")
	if _, err := app.db.db.Exec(`UPDATE share_users SET max_devices=2 WHERE id=?`, userID); err != nil {
		t.Fatal(err)
	}
	app.reloadShareUsers()
	panel := newPersonalSharePanelServer(t, app)
	for _, device := range []string{"phone", "tv", "pad"} {
		if response, body := doShareLoginDevice(t, panel.URL+"/friend", "real-user", "real-pass", device); response.StatusCode != http.StatusOK {
			t.Fatalf("login %s status = %d body=%s", device, response.StatusCode, body)
		}
	}
	if got := app.pm.shares.deviceCount(userID); got != 3 {
		t.Fatalf("devices = %d, want 3 (no limit enforced)", got)
	}
	for _, token := range []string{"upstream-token-phone", "upstream-token-tv", "upstream-token-pad"} {
		if status := shareGetItemsWithToken(t, panel.URL+"/friend", token); status != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", token, status)
		}
	}
	// Signing in again from the same device replaces its old session.
	if response, _ := doShareLoginDevice(t, panel.URL+"/friend", "real-user", "real-pass", "pad"); response.StatusCode != http.StatusOK {
		t.Fatalf("pad re-login status = %d", response.StatusCode)
	}
	if got := app.pm.shares.deviceCount(userID); got != 3 {
		t.Fatalf("devices after re-login = %d, want 3", got)
	}
}

func TestShareResetPeriodAndMonthlyReset(t *testing.T) {
	location := time.FixedZone("CST", 8*3600)
	cases := []struct {
		now          time.Time
		day          int
		period, next string
	}{
		{time.Date(2026, 11, 11, 9, 0, 0, 0, location), 1, "2026-11-01", "2026-12-01"},
		{time.Date(2026, 11, 11, 9, 0, 0, 0, location), 15, "2026-10-15", "2026-11-15"},
		{time.Date(2026, 1, 3, 9, 0, 0, 0, location), 5, "2025-12-05", "2026-01-05"},
	}
	for _, tc := range cases {
		period, next := shareResetPeriod(tc.now, tc.day)
		if period != tc.period || next.Format("2006-01-02") != tc.next {
			t.Fatalf("shareResetPeriod(%s, %d) = %s, %s", tc.now, tc.day, period, next.Format("2006-01-02"))
		}
	}
	if period, _ := shareResetPeriod(time.Now(), 0); period != "" {
		t.Fatalf("disabled reset day returned %q", period)
	}

	app := newTestApp(t)
	fake := newFakeShareUpstream(t)
	site, _ := startShareTestSite(t, app, fake.server.URL)
	userID := createShareUserForTest(t, app, site.ID, 0)
	if _, err := app.db.db.Exec(`UPDATE share_users SET traffic_used=5000, traffic_reset_day=1, traffic_reset_period='2000-01-01' WHERE id=?`, userID); err != nil {
		t.Fatal(err)
	}
	app.reloadShareUsers()
	app.pm.shares.flush()
	var used int64
	var period string
	if err := app.db.db.QueryRow(`SELECT traffic_used, traffic_reset_period FROM share_users WHERE id=?`, userID).Scan(&used, &period); err != nil {
		t.Fatal(err)
	}
	if used != 0 || period == "2000-01-01" {
		t.Fatalf("after monthly reset used=%d period=%q", used, period)
	}
	// A second flush in the same cycle keeps new usage.
	if _, err := app.db.db.Exec(`UPDATE share_users SET traffic_used=42 WHERE id=?`, userID); err != nil {
		t.Fatal(err)
	}
	app.pm.shares.flush()
	if err := app.db.db.QueryRow(`SELECT traffic_used FROM share_users WHERE id=?`, userID).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if used != 42 {
		t.Fatalf("usage reset twice in one cycle: %d", used)
	}
}

func shareSelfRequest(method, path, body string, cookies []*http.Cookie) *http.Request {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	request := httptest.NewRequest(method, "http://panel.test"+path, reader)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "http://panel.test")
	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	return request
}

func TestShareSelfServiceLoginViewAndPasswordChange(t *testing.T) {
	app := newTestApp(t)
	fake := newFakeShareUpstream(t)
	site, _ := startShareTestSite(t, app, fake.server.URL)
	createShareUserForTest(t, app, site.ID, 10*1024*1024*1024)

	recorder := httptest.NewRecorder()
	app.handleShareSelfLogin(recorder, shareSelfRequest(http.MethodPost, "/api/me/login", `{"username":"nobody","password":"x"}`, nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("unknown account status = %d, want unified 401", recorder.Code)
	}
	recorder = httptest.NewRecorder()
	app.handleShareSelfLogin(recorder, shareSelfRequest(http.MethodPost, "/api/me/login", `{"username":"friend","password":"wrong"}`, nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password status = %d", recorder.Code)
	}
	recorder = httptest.NewRecorder()
	app.handleShareSelfLogin(recorder, shareSelfRequest(http.MethodPost, "/api/me/login", `{"username":"FRIEND","password":"friend-pass"}`, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("login status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	cookies := recorder.Result().Cookies()

	// The share session must never pass the administrator middleware.
	adminProbe := httptest.NewRecorder()
	app.authMiddleware(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })(adminProbe, shareSelfRequest(http.MethodGet, "/api/share-users", "", cookies))
	if adminProbe.Code != http.StatusUnauthorized {
		t.Fatalf("share session reached admin API: %d", adminProbe.Code)
	}

	recorder = httptest.NewRecorder()
	app.handleShareSelf(recorder, shareSelfRequest(http.MethodGet, "/api/me", "", cookies))
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK || !strings.Contains(body, `"username":"Friend"`) || !strings.Contains(body, "share-site") {
		t.Fatalf("me status=%d body=%s", recorder.Code, body)
	}
	if strings.Contains(body, "friend-pass") || strings.Contains(body, "real-pass") || strings.Contains(body, "real-user") {
		t.Fatalf("self view leaked credentials: %s", body)
	}

	recorder = httptest.NewRecorder()
	app.handleShareSelf(recorder, shareSelfRequest(http.MethodPost, "/api/me/password", `{"current_password":"friend-pass","new_password":"new-pass-1"}`, cookies))
	if recorder.Code != http.StatusOK {
		t.Fatalf("password change status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	fresh := recorder.Result().Cookies()
	recorder = httptest.NewRecorder()
	app.handleShareSelf(recorder, shareSelfRequest(http.MethodGet, "/api/me", "", cookies))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("old session after password change status = %d", recorder.Code)
	}
	recorder = httptest.NewRecorder()
	app.handleShareSelf(recorder, shareSelfRequest(http.MethodGet, "/api/me", "", fresh))
	if recorder.Code != http.StatusOK {
		t.Fatalf("new session status = %d", recorder.Code)
	}
}

func TestShareRateLimiterThrottlesSharedBudget(t *testing.T) {
	limiter := &shareRateLimiter{}
	limiter.setRate(8) // 1,000,000 bytes per second
	ctx := context.Background()
	start := time.Now()
	// The burst allowance covers the first 0.5 s; 1.5 MB more needs ~1 s.
	for i := 0; i < 20; i++ {
		if err := limiter.wait(ctx, 100_000); err != nil {
			t.Fatal(err)
		}
	}
	elapsed := time.Since(start)
	if elapsed < 1300*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("2 MB at 1 MB/s took %s", elapsed)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := limiter.wait(cancelled, 5_000_000); err == nil {
		t.Fatal("wait ignored a cancelled context")
	}
}

func TestShareCapabilityAttributionAndLimitWriter(t *testing.T) {
	app := newTestApp(t)
	rt := app.pm.shares
	rt.rememberCapabilities(`{"DirectStreamUrl":"/_meridian/d/AbCdEfGhIjKlMnOpQrSt_-123/video.mp4"}`, 7, 3, "tok-hash")
	if user, hash, ok := rt.capabilityOwner("/_meridian/d/AbCdEfGhIjKlMnOpQrSt_-123/video.mp4", 3); !ok || user != 7 || hash != "tok-hash" {
		t.Fatalf("capability owner = %d, %q, %v", user, hash, ok)
	}
	if user, _, ok := rt.capabilityOwner("/emby/_meridian/d/AbCdEfGhIjKlMnOpQrSt_-123", 3); !ok || user != 7 {
		t.Fatalf("emby-prefixed capability owner = %d, %v", user, ok)
	}
	if _, _, ok := rt.capabilityOwner("/_meridian/d/AbCdEfGhIjKlMnOpQrSt_-123", 4); ok {
		t.Fatal("capability matched on another site")
	}

	state := &shareUserState{id: 9, limiter: &shareRateLimiter{}}
	state.limiter.setRate(8)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/Items", nil)
	writer := rt.wrapWriter(recorder, request, state, 5, "tok-hash-2")
	writer.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	writer.WriteHeader(http.StatusOK)
	// Split a capability across two writes to exercise the carried tail.
	_, _ = writer.Write([]byte("#EXTM3U\n/_meridian/d/ZyXwVuTsRqPo"))
	_, _ = writer.Write([]byte("NmLkJi987/seg.ts\n"))
	if user, hash, ok := rt.capabilityOwner("/_meridian/d/ZyXwVuTsRqPoNmLkJi987/seg.ts", 5); !ok || user != 9 || hash != "tok-hash-2" {
		t.Fatalf("split capability owner = %d, %q, %v", user, hash, ok)
	}
	if !strings.Contains(recorder.Body.String(), "seg.ts") {
		t.Fatalf("limited writer lost data: %q", recorder.Body.String())
	}
}

func TestEmbyRequestTokensReadsHeadersAndQuery(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, "/Videos/1/stream?api_key=query-token", nil)
	request.Header.Set("X-Emby-Authorization", `MediaBrowser Client="A", Token="header-token"`)
	tokens := embyRequestTokens(request)
	joined := strings.Join(tokens, ",")
	if !strings.Contains(joined, "header-token") || !strings.Contains(joined, "query-token") {
		t.Fatalf("tokens = %v", tokens)
	}
}

func TestShareTextOriginUsesPublicPanelAddress(t *testing.T) {
	app := newTestApp(t)
	app.panelListenPort = 9090

	req := httptest.NewRequest(http.MethodGet, "http://emby.example.com:9090/api/share-users/1/text", nil)
	if got := app.shareTextOrigin(req); got != "http://emby.example.com:9090" {
		t.Fatalf("direct panel origin = %q", got)
	}

	// An SSH tunnel address is useless to a friend: fall back to the domain,
	// which behind the installer's Nginx proxy is plain HTTPS on 443.
	app.panelHost = "emby.example.com"
	app.panelBindLoopback = true
	app.panelTLSEnabled = false
	tunnel := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9090/api/share-users/1/text", nil)
	if got := app.shareTextOrigin(tunnel); got != "https://emby.example.com" {
		t.Fatalf("tunnel origin = %q", got)
	}
	if got := app.panelAccessURL(); got != "https://emby.example.com" {
		t.Fatalf("panelAccessURL behind external proxy = %q", got)
	}
}
