package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// P0-1 light registration (2026-12-10, Simon decision): after a pure
// passthrough login succeeds, register a session so the panel can see
// the login. No limits, no device cap, no block/expiry enforcement.
// Registration failure must never block the login itself.

func newLightRegPanelSetup(t *testing.T) (*App, *fakeTaggedEmby, *Site, int64, *httptest.Server) {
	t.Helper()
	app := newTestApp(t)
	emby := newFakeTaggedEmby(t, "alpha", false)
	site := startTaggedShareSite(t, app, "Alpha \u670d", "alpha", emby.server.URL)
	input, err := app.normalizeShareUserInput(ShareUserInput{
		Username:    "ws",
		Password:    "secret123",
		RoutePrefix: strPtr("ws"),
		Sites:       []ShareUserSiteInput{{SiteID: site.ID}},
	}, 0, true)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	userID, err := app.saveShareUser(0, input)
	if err != nil {
		t.Fatalf("saveShareUser: %v", err)
	}
	app.reloadShareUsers()
	return app, emby, site, userID, newPersonalSharePanelServer(t, app)
}

func lightRegSessionCount(t *testing.T, app *App, userID int64) int {
	t.Helper()
	var n int
	if err := app.db.db.QueryRow(`SELECT COUNT(*) FROM share_user_sessions WHERE share_user_id=?`, userID).Scan(&n); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	return n
}

// Upstream-account login through a personal route registers a session
// for the route owner, and the token then works for normal requests.
func TestShareLightRegistrationPersonalRouteLoginRegistersSession(t *testing.T) {
	app, _, _, userID, panel := newLightRegPanelSetup(t)

	resp, body := doShareLogin(t, panel.URL+"/ws", "real-alpha", "pass-alpha")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "token-alpha") {
		t.Fatalf("personal-route login = %d %s, want 200 token-alpha", resp.StatusCode, string(body))
	}
	if _, sessions := app.pm.shares.usage(userID); sessions != 1 {
		t.Fatalf("in-memory sessions = %d, want 1", sessions)
	}
	if n := lightRegSessionCount(t, app, userID); n != 1 {
		t.Fatalf("DB sessions = %d, want 1", n)
	}

	// The registered token works for subsequent requests (old session path).
	req, _ := http.NewRequest(http.MethodGet, panel.URL+"/ws/Items", nil)
	req.Header.Set("X-Emby-Token", "token-alpha")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /ws/Items: %v", err)
	}
	data, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK || !strings.Contains(string(data), `"server":"alpha"`) {
		t.Fatalf("GET /ws/Items = %d %s, want 200 alpha", res.StatusCode, string(data))
	}
}

// A failed upstream login passes the upstream 401 through unchanged
// and registers no session.
func TestShareLightRegistrationFailedLoginRegistersNothing(t *testing.T) {
	app, _, _, userID, panel := newLightRegPanelSetup(t)

	resp, body := doShareLogin(t, panel.URL+"/ws", "real-alpha", "wrong-pass")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("failed login = %d %s, want upstream 401", resp.StatusCode, string(body))
	}
	if _, sessions := app.pm.shares.usage(userID); sessions != 0 {
		t.Fatalf("in-memory sessions = %d, want 0", sessions)
	}
	if n := lightRegSessionCount(t, app, userID); n != 0 {
		t.Fatalf("DB sessions = %d, want 0", n)
	}
}

// A share username is not an upstream account: logging in with it
// goes upstream as-is, fails there, and registers nothing.
func TestShareLightRegistrationShareUsernameIsNotUpstreamAccount(t *testing.T) {
	app, _, _, userID, panel := newLightRegPanelSetup(t)

	resp, _ := doShareLogin(t, panel.URL+"/ws", "ws", "secret123")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("share-username login = %d, want upstream 401", resp.StatusCode)
	}
	if _, sessions := app.pm.shares.usage(userID); sessions != 0 {
		t.Fatalf("in-memory sessions = %d, want 0", sessions)
	}
}

// Session persistence failure is best effort: the login still succeeds
// with the upstream token, and no upstream logout is issued.
func TestShareLightRegistrationPersistFailureDoesNotBlockLogin(t *testing.T) {
	logoutCh := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"tok-light-1","User":{"Id":"uid-1"}}`))
		case strings.HasSuffix(r.URL.Path, "/Sessions/Logout"):
			logoutCh <- struct{}{}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer upstream.Close()

	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:        "Light-Reg-Persist-Fail",
		IngressMode: ingressModePath,
		ListenPort:  -42,
		PathPrefix:  "/lrfail",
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

	if _, err := app.db.db.Exec(`CREATE TRIGGER deny_session_insert BEFORE INSERT ON share_user_sessions
		BEGIN SELECT RAISE(ABORT, 'forced session persist error'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	app.pm.mu.RLock()
	inst := app.pm.proxies[site.ID]
	app.pm.mu.RUnlock()

	loginReq := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", strings.NewReader(`{"Username":"friend1","Pw":"friend-password"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("X-Emby-Authorization", `MediaBrowser Client="SenPlayer", Device="iPhone", DeviceId="dev-light-1", Version="1.0.0"`)
	loginRec := httptest.NewRecorder()
	inst.handler.ServeHTTP(loginRec, loginReq)

	if loginRec.Code != http.StatusOK || !strings.Contains(loginRec.Body.String(), "tok-light-1") {
		t.Fatalf("persist-failure login = %d body=%s, want 200 with upstream token", loginRec.Code, loginRec.Body.String())
	}
	if _, sessions := app.pm.shares.usage(userID); sessions != 0 {
		t.Fatalf("in-memory sessions = %d, want 0 (persist failed, login still ok)", sessions)
	}
	select {
	case <-logoutCh:
		t.Fatalf("upstream logout must NOT be issued when registration fails")
	case <-time.After(300 * time.Millisecond):
	}
}
