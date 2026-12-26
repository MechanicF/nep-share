package main

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// WE login zstd incident (2026-12-26): WWPlayer advertised
// Accept-Encoding: zstd, the origin answered the login 200 with
// Content-Encoding: zstd, and decodeShareLoginJSONBody (gzip/identity
// only) rejected it, so the login 502'd. Captured share logins must
// force Accept-Encoding: identity upstream regardless of the client.
func TestShareLoginForcesIdentityAcceptEncodingUpstream(t *testing.T) {
	var upstreamEncoding atomic.Value
	upstreamEncoding.Store("")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/Users/AuthenticateByName") {
			upstreamEncoding.Store(r.Header.Get("Accept-Encoding"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"tok-enc-1","User":{"Id":"uid-enc-1"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{
		Name:        "Login-Encoding",
		IngressMode: ingressModePath,
		ListenPort:  -43,
		PathPrefix:  "/loginenc",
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
		Username: "friend-enc",
		Password: "friend-password",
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

	loginReq := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName",
		strings.NewReader(`{"Username":"friend-enc","Pw":"friend-password"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	loginReq.Header.Set("X-Emby-Authorization", `MediaBrowser Client="WWPlayer", Device="PC", DeviceId="dev-enc-1", Version="1.3.28"`)
	loginRec := httptest.NewRecorder()
	inst.handler.ServeHTTP(loginRec, loginReq)

	if loginRec.Code != http.StatusOK || !strings.Contains(loginRec.Body.String(), "tok-enc-1") {
		t.Fatalf("login = %d %s, want 200 tok-enc-1", loginRec.Code, loginRec.Body.String())
	}
	if got := upstreamEncoding.Load().(string); got != "identity" {
		t.Fatalf("upstream Accept-Encoding = %q, want identity (client zstd must not pass through)", got)
	}
}

// Decoder regression: identity and gzip still decode, zstd still
// rejected (the fix prevents zstd upstream instead of decoding it).
func TestDecodeShareLoginJSONBodyEncodings(t *testing.T) {
	plain := []byte(`{"AccessToken":"tok"}`)
	for _, enc := range []string{"", "identity"} {
		got, err := decodeShareLoginJSONBody(plain, enc)
		if err != nil || !bytes.Equal(got, plain) {
			t.Fatalf("encoding %q: got %q err %v", enc, got, err)
		}
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(plain); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	got, err := decodeShareLoginJSONBody(buf.Bytes(), "gzip")
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("gzip: got %q err %v", got, err)
	}
	if _, err := decodeShareLoginJSONBody(plain, "zstd"); err == nil {
		t.Fatal("zstd: want unsupported encoding error")
	}
}
