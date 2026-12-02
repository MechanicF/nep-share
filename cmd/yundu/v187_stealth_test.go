package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func assertNoProxyBrandHeaders(t *testing.T, label string, h http.Header) {
	t.Helper()
	for k, vals := range h {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "yundu") || strings.Contains(lk, "meridian") {
			t.Fatalf("%s leaked proxy brand header name %q", label, k)
		}
		for _, v := range vals {
			lv := strings.ToLower(v)
			if strings.Contains(lv, "yundu") || strings.Contains(lv, "meridian") {
				t.Fatalf("%s leaked proxy brand in header %s=%q", label, k, v)
			}
		}
	}
}

func TestUpstreamEmbyAuthNeverLeaksYunduIdentity(t *testing.T) {
	var lastLoginHeaders http.Header
	var lastLogoutHeaders http.Header

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName"):
			lastLoginHeaders = r.Header.Clone()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"tok-up-1","User":{"Id":"uid-up-1"}}`))
		case strings.HasSuffix(r.URL.Path, "/Sessions/Logout"):
			lastLogoutHeaders = r.Header.Clone()
			w.WriteHeader(http.StatusNoContent)
		case strings.Contains(r.URL.Path, "/Users/uid-up-1/Images/Primary"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream: %v", err)
	}
	loginFn := newShareLoginFunc(http.DefaultTransport, target, UAHeaderPolicy{}, upstreamHeaderPolicy{})
	logoutFn := newShareLogoutFunc(http.DefaultTransport, target, UAHeaderPolicy{}, upstreamHeaderPolicy{})

	// 1. Empty fallback login & logout must use neutral Emby Web / Chrome identity (never Yundu/Meridian).
	tok, uid, status, err := loginFn(context.Background(), "u", "p", "", "", "")
	if err != nil || status != http.StatusOK || tok != "tok-up-1" || uid != "uid-up-1" {
		t.Fatalf("fallback login failed: tok=%q uid=%q status=%d err=%v", tok, uid, status, err)
	}
	assertNoProxyBrandHeaders(t, "fallback login", lastLoginHeaders)
	authHdr := lastLoginHeaders.Get("X-Emby-Authorization")
	if !strings.Contains(authHdr, `Client="Emby Web"`) || !strings.Contains(authHdr, `Device="Chrome"`) {
		t.Fatalf("expected neutral Emby Web / Chrome fallback, got %q", authHdr)
	}

	if err := logoutFn(context.Background(), tok); err != nil {
		t.Fatalf("fallback logout failed: %v", err)
	}
	assertNoProxyBrandHeaders(t, "fallback logout", lastLogoutHeaders)

	// 2. Live request headers (including query-param identity) must be inherited by handoff login.
	liveReq := httptest.NewRequest(http.MethodGet, "/emby/System/Info?X-Emby-Client=SenPlayer&X-Emby-Device-Name=iPhone%2016&X-Emby-Device-Id=dev-sen-123&X-Emby-Client-Version=2.5.1", nil)
	liveReq.Header.Set("User-Agent", "SenPlayer/2.5.1 (iOS)")
	ctxWithClient := withShareHandoffClientHeaders(context.Background(), liveReq)
	if _, _, status, err := loginFn(ctxWithClient, "u", "p", "", "", ""); err != nil || status != http.StatusOK {
		t.Fatalf("inherited handoff login failed: status=%d err=%v", status, err)
	}
	assertNoProxyBrandHeaders(t, "inherited login", lastLoginHeaders)
	inheritedAuth := lastLoginHeaders.Get("X-Emby-Authorization")
	for _, want := range []string{`Client="SenPlayer"`, `Device="iPhone 16"`, `DeviceId="dev-sen-123"`, `Version="2.5.1"`} {
		if !strings.Contains(inheritedAuth, want) {
			t.Fatalf("expected %s in %q", want, inheritedAuth)
		}
	}
	if gotUA := lastLoginHeaders.Get("User-Agent"); gotUA != "SenPlayer/2.5.1 (iOS)" {
		t.Fatalf("expected inherited UA, got %q", gotUA)
	}

	// 3. Site icon account-avatar fallback probe must NEVER send Yundu identity.
	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:        "Stealth-115",
		IngressMode: ingressModePath,
		ListenPort:  -30,
		PathPrefix:  "/s115",
		TargetURL:   upstream.URL,
		UAMode:      passthroughUAMode,
	}, SiteAccountInput{
		AccountName: "main",
		Username:    "emby-user",
		Password:    "emby-pass",
	})
	if err != nil {
		t.Fatalf("create site: %v", err)
	}
	if err := app.pm.StartSite(*site); err != nil {
		t.Fatalf("start site: %v", err)
	}
	defer app.pm.StopSite(site.ID)

	lastLoginHeaders = nil
	lastLogoutHeaders = nil
	_, _ = app.pm.shares.fetchSiteIconWithOutcome(context.Background(), site.ID, 0, true)
	if lastLoginHeaders == nil {
		t.Fatalf("expected icon probe to invoke upstream login")
	}
	assertNoProxyBrandHeaders(t, "site icon probe login", lastLoginHeaders)
	if lastLogoutHeaders != nil {
		assertNoProxyBrandHeaders(t, "site icon probe logout", lastLogoutHeaders)
	}
}
