package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEmbyImageRequestRecognition(t *testing.T) {
	for _, test := range []struct {
		path string
		want bool
	}{
		{path: "/emby/Items/ve-101464/Images/Primary", want: true},
		{path: "/emby/Items/vl-6723/Images/Backdrop/0", want: true},
		{path: "/Items/abc123/Images/Logo", want: true},
		{path: "/emby/Users/uid123/Images/Primary", want: true},
		{path: "/Users/uid123/Images/Primary/0", want: true},
		{path: "/EMBY/ITEMS/ABC/Images/PRIMARY", want: true},
		{path: "/emby/Items/abc/Images/Thumb/12", want: true},
		// Not image endpoints.
		{path: "/emby/Items/abc/Images", want: false},
		{path: "/emby/Items/abc/Images/", want: false},
		{path: "/emby/Items/abc/Images/Primary/extra", want: false},
		{path: "/emby/Items/abc/Images/Primary/0/extra", want: false},
		{path: "/emby/Items/abc", want: false},
		{path: "/emby/Users/AuthenticateByName", want: false},
		{path: "/emby/Library/Images/Primary", want: false},
		{path: "/favicon.ico", want: false},
		{path: "/emby/Items//Images/Primary", want: false},
		{path: "/emby/Items/abc/Images//0", want: false},
	} {
		if got := isEmbyImageRequest(test.path); got != test.want {
			t.Errorf("isEmbyImageRequest(%q) = %t, want %t", test.path, got, test.want)
		}
	}
}

func TestEmbyImageRequestDynamicEligibility(t *testing.T) {
	for _, path := range []string{
		"/emby/Items/ve-101464/Images/Primary",
		"/emby/Items/vl-6723/Images/Backdrop/0",
		"/emby/Users/uid123/Images/Primary",
		"/Items/abc123/Images/Logo",
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			request := httptest.NewRequest(method, "http://line.example.com"+path, nil)
			if !isDynamicRedirectEligibleRequest(request) {
				t.Fatalf("%s %s was not dynamically eligible", method, path)
			}
			if !shouldInternallyFollowDynamicRedirect(request) {
				t.Fatalf("%s %s was not internally followed", method, path)
			}
			if got := classifyRequestLogResource(request); got != requestLogCategoryImage {
				t.Fatalf("%s %s log category = %q, want %q", method, path, got, requestLogCategoryImage)
			}
		}
		request := httptest.NewRequest(http.MethodPost, "http://line.example.com"+path, nil)
		if isDynamicRedirectEligibleRequest(request) || shouldInternallyFollowDynamicRedirect(request) {
			t.Fatalf("POST %s was treated as an image redirect", path)
		}
	}
}

// TestEmbyImageRedirectFollowsTwoHopChainEndToEnd covers the real cover
// failure: upstream 301s the image to image.theotherdb.org, which 301s again
// to asset.theotherdb.org. The second hop's path is the image host's own
// path, not an Emby image path, so the whole chain must still be followed
// server-side and the client must get 200 bytes, not another 301.
func TestEmbyImageRedirectFollowsTwoHopChainEndToEnd(t *testing.T) {
	app := newTestApp(t)
	imageBody := "fake-jpeg-bytes"
	apiUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/emby/Items/ve-1/Images/Primary" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Location", "https://image.theotherdb.org/poster/1.jpg")
		w.WriteHeader(http.StatusMovedPermanently)
	}))
	defer apiUpstream.Close()

	captures := make(chan redirectRuntimeDialCapture, 2)
	_, port := startPlaybackRedirectEndpointTestSite(t, app, apiUpstream.URL, []string{"image.theotherdb.org", "asset.theotherdb.org"}, redirectRuntimeFactory(captures, func(r *http.Request) string {
		switch r.Host {
		case "image.theotherdb.org":
			return "HTTP/1.1 301 Moved Permanently\r\nLocation: https://asset.theotherdb.org/poster/1.jpg\r\nContent-Length: 0\r\n\r\n"
		case "asset.theotherdb.org":
			return fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n%s", len(imageBody), imageBody)
		default:
			return "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n"
		}
	}))

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/emby/Items/ve-1/Images/Primary", port))
	if err != nil {
		t.Fatalf("request image: %v", err)
	}
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil || response.StatusCode != http.StatusOK || string(body) != imageBody {
		t.Fatalf("image redirect response status=%d read=%v body=%q location=%q", response.StatusCode, readErr, body, response.Header.Get("Location"))
	}
	if response.Header.Get("Location") != "" {
		t.Fatalf("image redirect leaked a Location header: %q", response.Header.Get("Location"))
	}
	if got := response.Header.Get("Content-Type"); got != "image/jpeg" {
		t.Fatalf("image Content-Type = %q, want image/jpeg", got)
	}

	for _, want := range []struct{ host, uri string }{
		{host: "image.theotherdb.org", uri: "/poster/1.jpg"},
		{host: "asset.theotherdb.org", uri: "/poster/1.jpg"},
	} {
		select {
		case capture := <-captures:
			if capture.err != nil || capture.address != "1.1.1.1:443" || capture.request.Host != want.host || capture.request.URL.RequestURI() != want.uri {
				t.Fatalf("image hop capture = %#v, want host %q uri %q", capture, want.host, want.uri)
			}
		case <-time.After(time.Second):
			t.Fatalf("image redirect chain did not dial %s", want.host)
		}
	}
}

func TestNormalizeDuplicatedEmbyPrefix(t *testing.T) {
	for _, test := range []struct {
		path string
		want string
	}{
		{path: "/emby/emby/Items/ve-1/Images/Primary", want: "/emby/Items/ve-1/Images/Primary"},
		{path: "/emby/emby/Users/AuthenticateByName", want: "/emby/Users/AuthenticateByName"},
		{path: "/emby/emby", want: "/emby"},
		{path: "/emby/emby/", want: "/emby/"},
		{path: "/EMBY/Emby/Items/ve-1/Images/Primary", want: "/EMBY/Items/ve-1/Images/Primary"},
		// Exactly one duplicate is stripped; a triple keeps one duplicate.
		{path: "/emby/emby/emby/Items/ve-1/Images/Primary", want: "/emby/emby/Items/ve-1/Images/Primary"},
		// Not a doubled prefix: left untouched.
		{path: "/emby/Items/ve-1/Images/Primary", want: "/emby/Items/ve-1/Images/Primary"},
		{path: "/emby", want: "/emby"},
		{path: "/emby/", want: "/emby/"},
		{path: "/", want: "/"},
		{path: "", want: ""},
		{path: "/emby/embyfoo/Items", want: "/emby/embyfoo/Items"},
		{path: "/three/emby/emby/Items", want: "/three/emby/emby/Items"},
	} {
		if got := normalizeDuplicatedEmbyPrefix(test.path); got != test.want {
			t.Errorf("normalizeDuplicatedEmbyPrefix(%q) = %q, want %q", test.path, got, test.want)
		}
	}
}

// TestEmbyImageRedirectSkipsStreamLease covers the live failure where image
// follows were denied with capacity_limit (503) while video streams held the
// whole stream-lease pool. Image chains skip the lease, so they still follow
// when the pool is exhausted (MaxStreams=0 here); a video follow with the
// same exhausted pool still fails with capacity_limit, proving the pool
// really is exhausted in the test.
func TestEmbyImageRedirectSkipsStreamLease(t *testing.T) {
	imageBody := "fake-jpeg-bytes"
	videoBody := "fake-video-bytes"
	captures := make(chan redirectRuntimeDialCapture, 4)
	factory := redirectRuntimeFactory(captures, func(r *http.Request) string {
		switch r.Host {
		case "image.example.com":
			return fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n%s", len(imageBody), imageBody)
		case "cdn.example.com":
			return fmt.Sprintf("HTTP/1.1 206 Partial Content\r\nContent-Type: video/mp4\r\nContent-Length: %d\r\n\r\n%s", len(videoBody), videoBody)
		default:
			return "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n"
		}
	})
	buildTransport := func(t *testing.T) *redirectFollowTransport {
		t.Helper()
		limits, ok := dynamicLimitsForProfile(dynamicProfileExtreme)
		if !ok {
			t.Fatal("extreme limits are unavailable")
		}
		limits.MaxStreams = 0 // every acquireStream fails: pool exhausted
		_, state := redirectRuntimeState(t, limits, dynamicIPResolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("1.1.1.1")}}, nil
		}))
		t.Cleanup(state.close)
		return &redirectFollowTransport{
			base: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/Images/Primary"):
					return redirectRuntimeResponse(req, http.StatusMovedPermanently, []string{"https://image.example.com/poster.jpg"}, nil), nil
				default:
					return redirectRuntimeResponse(req, http.StatusFound, []string{"https://cdn.example.com/video.mp4"}, nil), nil
				}
			}),
			configuredAuthorities:  map[string]bool{"https://origin.example.com": true},
			followUnknownRedirects: true,
			dynamicPolicy: dynamicRedirectPolicy{
				configured: true, available: true, profile: dynamicProfileExtreme,
				limits: limits, sources: allDynamicDiscoverySources(),
			},
			dynamicState:            state,
			dynamicTransportFactory: factory,
		}
	}

	t.Run("image follows without a stream lease", func(t *testing.T) {
		transport := buildTransport(t)
		req := redirectRuntimeEligibleRequest(http.MethodGet, "https://origin.example.com/emby/Items/ve-1/Images/Primary")
		resp, err := transport.RoundTrip(req)
		if err != nil {
			t.Fatalf("image redirect with exhausted pool: %v", err)
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK || string(body) != imageBody {
			t.Fatalf("image redirect status=%d read=%v body=%q, want 200 %q", resp.StatusCode, readErr, body, imageBody)
		}
	})

	t.Run("video still needs a stream lease", func(t *testing.T) {
		transport := buildTransport(t)
		req := redirectRuntimeEligibleRequest(http.MethodGet, "https://origin.example.com/emby/Videos/1/stream.mkv")
		_, err := transport.RoundTrip(req)
		if err == nil {
			t.Fatal("video redirect with exhausted pool succeeded, want capacity_limit")
		}
		redirectRuntimeAssertError(t, err, dynamicObservationReasonCapacityLimit)
	})
}
