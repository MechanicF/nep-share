package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPlaybackTitleSendsEmbyAuthorizationForStrictOrigin(t *testing.T) {
	var seenAuth string
	var seenToken string
	var seenUA string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/Users/up-uid-1/Items/432025" {
			http.NotFound(w, r)
			return
		}
		seenAuth = r.Header.Get("X-Emby-Authorization")
		seenToken = r.Header.Get("X-Emby-Token")
		seenUA = r.Header.Get("User-Agent")
		if !strings.Contains(seenAuth, `Client="Hills Windows"`) ||
			!strings.Contains(seenAuth, `Device="DESKTOP-S41SPJK"`) ||
			!strings.Contains(seenAuth, `DeviceId="dev-sntp-1"`) ||
			!strings.Contains(seenAuth, `Version="1.7.2"`) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ErrorCode":"invalid_client_identity","Message":"A valid client identity is required."}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"Type":"Episode","Name":"第十集","SeriesName":"恶搞之家","ParentIndexNumber":1,"IndexNumber":10,"RunTimeTicks":13200000000}`))
	}))
	defer upstream.Close()

	targetURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rt := newShareUserRuntime(nil, nil)
	rt.activity["sess-sntp"] = &shareSessionActivity{}
	rt.sessions["sess-sntp"] = shareSessionEntry{
		userID:        1,
		siteID:        3,
		upstreamUID:   "up-uid-1",
		upstreamToken: "sntp-tok",
		clientName:    "Hills Windows",
		deviceName:    "DESKTOP-S41SPJK",
		deviceID:      "dev-sntp-1",
	}
	inst := &ProxyInstance{
		Site:               Site{ID: 3},
		ctx:                context.Background(),
		fetchPlaybackTitle: newPlaybackTitleFetchFunc(upstream.Client().Transport, targetURL, UAHeaderPolicy{}, upstreamHeaderPolicy{}),
	}

	req := httptest.NewRequest(
		http.MethodPost,
		"/sonthy/emby/Sessions/Playing?X-Emby-Client=Hills+Windows&X-Emby-Device-Name=DESKTOP-S41SPJK&X-Emby-Device-Id=dev-sntp-1&X-Emby-Client-Version=1.7.2",
		strings.NewReader(`{"ItemId":"432025","PlaySessionId":"ps-1","PositionTicks":110000000}`),
	)
	req.Header.Set("User-Agent", "Hills Windows/1.7.2 (windows; 19041)")
	report, ok := readPlaybackTitleReport(req)
	if !ok {
		t.Fatal("failed to parse playback report")
	}
	report.at = time.Now()
	req = req.WithContext(context.WithValue(req.Context(), playbackTitleReportKey{}, report))

	observe := rt.preparePlaybackTitleReport(inst, "sess-sntp", req)
	if observe == nil {
		t.Fatal("expected playback title observer")
	}
	observe()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rt.mu.RLock()
		cur := rt.activity["sess-sntp"].mediaTitle.current
		title := ""
		if cur != nil {
			title = cur.metadata.title
		}
		rt.mu.RUnlock()
		if title != "" {
			if title != "恶搞之家 S01E10" {
				t.Fatalf("got title %q, want 恶搞之家 S01E10", title)
			}
			if seenToken != "sntp-tok" || !strings.Contains(seenUA, "Hills Windows/1.7.2") {
				t.Fatalf("unexpected headers token=%q ua=%q auth=%q", seenToken, seenUA, seenAuth)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for strict origin title lookup; last auth=%q", seenAuth)
}

func TestDirectPlaybackDivergedTokenRewritesToProxyAndRedirectsExternal302(t *testing.T) {
	originBase, _ := url.Parse("https://roseveil.example.com/emby/Items/4009151/PlaybackInfo")
	payload := `{
		"MediaSources": [
			{
				"DirectStreamUrl": "/videos/4009151/original.mkv?MediaSourceId=ms1&api_key=new-upstream-token",
				"TranscodingUrl": "https://roseveil.example.com/videos/4009151/master.m3u8?X-Emby-Token=new-upstream-token"
			},
			{
				"DirectStreamUrl": "https://cdn115.example.net/file.mkv?sign=abc"
			}
		]
	}`

	// Diverged session keeps origin URLs on Meridian with ingress prefix and swaps upstream token -> client token.
	ctx := withShareDivergedTokenPair(context.Background(), "old-client-token", "new-upstream-token")
	ctx = context.WithValue(ctx, pathIngressContextKey{}, "/sonthy")
	req := httptest.NewRequest(http.MethodPost, originBase.String(), nil).WithContext(ctx)
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(payload)),
		Request:    req,
	}
	if err := rewriteSiteStructuredResponse(resp, true, nil, false, dynamicDiscoverySourcePlaybackInfo); err != nil {
		t.Fatalf("rewrite diverged direct playback: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if strings.Contains(text, "new-upstream-token") {
		t.Fatalf("upstream token leaked into diverged direct PlaybackInfo: %s", text)
	}
	if !strings.Contains(text, `"/sonthy/videos/4009151/original.mkv?MediaSourceId=ms1&api_key=old-client-token"`) &&
		!strings.Contains(text, `"/sonthy/videos/4009151/original.mkv?MediaSourceId=ms1\u0026api_key=old-client-token"`) {
		t.Fatalf("expected prefixed proxy DirectStreamUrl with client token, got: %s", text)
	}
	if !strings.Contains(text, `"/sonthy/videos/4009151/master.m3u8?X-Emby-Token=old-client-token"`) {
		t.Fatalf("expected same-origin absolute TranscodingUrl rewritten to proxy path, got: %s", text)
	}
	if !strings.Contains(text, `"https://cdn115.example.net/file.mkv?sign=abc"`) {
		t.Fatalf("expected external CDN DirectStreamUrl preserved direct, got: %s", text)
	}

	// Non-diverged session still rewrites to direct origin URL.
	plainReq := httptest.NewRequest(http.MethodPost, originBase.String(), nil)
	plainResp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"MediaSources":[{"DirectStreamUrl":"/videos/4009151/original.mkv?api_key=same-tok"}]}`)),
		Request:    plainReq,
	}
	if err := rewriteSiteStructuredResponse(plainResp, true, nil, false, dynamicDiscoverySourcePlaybackInfo); err != nil {
		t.Fatalf("rewrite normal direct playback: %v", err)
	}
	plainBody, _ := io.ReadAll(plainResp.Body)
	if !strings.Contains(string(plainBody), `"https://roseveil.example.com/videos/4009151/original.mkv?api_key=same-tok"`) {
		t.Fatalf("expected non-diverged direct playback to point at origin, got: %s", string(plainBody))
	}
}

func TestDirectTransportDivergedTokenRedirectsExternal302AndProxiesNon302(t *testing.T) {
	// Case A: 302 to external 115 CDN -> returns 307 Location to external CDN.
	extServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://cdn115.example.net/direct-video.mkv?sign=ok", http.StatusFound)
	}))
	defer extServer.Close()

	fallbackURL, _ := url.Parse(extServer.URL + "/videos/1/original.mkv")
	tr := &redirectFollowTransport{base: extServer.Client().Transport, mainVideoDirect: true}
	ctx := withShareDivergedTokenPair(context.Background(), "old-tok", "new-tok")
	ctx = context.WithValue(ctx, mainVideoDirectFallbackContextKey{}, fallbackURL)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fallbackURL.String(), nil)
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("external 302 roundtrip failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTemporaryRedirect || resp.Header.Get("Location") != "https://cdn115.example.net/direct-video.mkv?sign=ok" {
		t.Fatalf("got status=%d location=%q, want 307 to external CDN", resp.StatusCode, resp.Header.Get("Location"))
	}

	// Case B: Non-302 origin returns 206 directly -> re-issues with client's original Range header and proxies bytes.
	var seenRanges []string
	rawServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenRanges = append(seenRanges, r.Header.Get("Range"))
		if r.Header.Get("Range") == "bytes=0-1" {
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("ab"))
			return
		}
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("full-range-payload"))
	}))
	defer rawServer.Close()

	rawURL, _ := url.Parse(rawServer.URL + "/videos/2/original.mkv")
	trRaw := &redirectFollowTransport{base: rawServer.Client().Transport, mainVideoDirect: true}
	ctxRaw := withShareDivergedTokenPair(context.Background(), "old-tok", "new-tok")
	ctxRaw = context.WithValue(ctxRaw, mainVideoDirectFallbackContextKey{}, rawURL)
	reqRaw, _ := http.NewRequestWithContext(ctxRaw, http.MethodGet, rawURL.String(), nil)
	reqRaw.Header.Set("Range", "bytes=100-200")
	respRaw, err := trRaw.RoundTrip(reqRaw)
	if err != nil {
		t.Fatalf("non-302 diverged roundtrip failed: %v", err)
	}
	data, _ := io.ReadAll(respRaw.Body)
	_ = respRaw.Body.Close()
	if respRaw.StatusCode != http.StatusPartialContent || string(data) != "full-range-payload" {
		t.Fatalf("got status=%d body=%q, want proxied full-range-payload", respRaw.StatusCode, string(data))
	}
	if len(seenRanges) != 2 || seenRanges[0] != "bytes=0-1" || seenRanges[1] != "bytes=100-200" {
		t.Fatalf("unexpected probe/replay ranges: %v", seenRanges)
	}
}

func TestShareSessionRateTrackerMasterAndEdgeThroughput(t *testing.T) {
	var tracker shareSessionRateTracker
	base := time.Unix(1_700_000_000, 0)

	// Master streaming: 2 MB over 2 seconds -> ~1 MB/s.
	tracker.addMasterBytes(1024*1024, base)
	tracker.addMasterBytes(1024*1024, base.Add(time.Second))
	if rate := tracker.bytesPerSec(base.Add(time.Second)); rate != 1024*1024 {
		t.Fatalf("master rate = %d, want %d", rate, 1024*1024)
	}
	// Expires cleanly after idle window.
	if rate := tracker.bytesPerSec(base.Add(15 * time.Second)); rate != 0 {
		t.Fatalf("master rate after idle = %d, want 0", rate)
	}

	// Edge heartbeat: 5 MB over default 5s interval -> 1 MB/s, then 10 MB over 5s -> 2 MB/s.
	tracker.recordEdgeBytes(5*1024*1024, base.Add(20*time.Second))
	if rate := tracker.bytesPerSec(base.Add(21 * time.Second)); rate != 1024*1024 {
		t.Fatalf("first edge rate = %d, want %d", rate, 1024*1024)
	}
	tracker.recordEdgeBytes(10*1024*1024, base.Add(25*time.Second))
	if rate := tracker.bytesPerSec(base.Add(26 * time.Second)); rate != 2*1024*1024 {
		t.Fatalf("second edge rate = %d, want %d", rate, 2*1024*1024)
	}
	// Edge rate decays to 0 after >18s without traffic.
	if rate := tracker.bytesPerSec(base.Add(50 * time.Second)); rate != 0 {
		t.Fatalf("edge rate after idle = %d, want 0", rate)
	}
}
