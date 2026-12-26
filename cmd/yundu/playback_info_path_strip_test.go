package main

import (
	"context"
	"strings"
	"testing"
)

// A Path that is an absolute HTTP URL whose host fails target validation
// (no recognized public suffix, or a non-public IP) used to reject the
// whole PlaybackInfo response in both the primary rewrite and the
// automatic fallback. It must now be stripped while the real playback
// URLs keep being rewritten and proxied.
func TestPlaybackInfoUnproxyablePathStrippedPrimary(t *testing.T) {
	for _, test := range []struct {
		name    string
		profile string
		payload string
	}{
		{
			name:    "extreme invalid suffix with direct stream",
			profile: dynamicProfileExtreme,
			payload: `{"MediaSources":[{"Protocol":"Http","Path":"http://backend.invalidtld/movie.mkv","DirectStreamUrl":"/Videos/1/stream.mkv"}]}`,
		},
		{
			name:    "extreme invalid suffix path only",
			profile: dynamicProfileExtreme,
			payload: `{"MediaSources":[{"Protocol":"Http","Path":"http://backend.invalidtld/movie.mkv"}]}`,
		},
		{
			name:    "extreme private IP path with direct stream",
			profile: dynamicProfileExtreme,
			payload: `{"MediaSources":[{"Protocol":"Http","Path":"http://192.168.1.10:8096/movie.mkv","DirectStreamUrl":"/Videos/1/stream.mkv"}]}`,
		},
		{
			name:    "compatible http invalid suffix with direct stream",
			profile: dynamicProfileCompatible,
			payload: `{"MediaSources":[{"Protocol":"Http","Path":"http://backend.invalidtld/movie.mkv","DirectStreamUrl":"/Videos/1/stream.mkv"}]}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			issuer := newStructuredDiscoveryTestIssuerForProfile(t, test.profile)
			session := &dynamicRewriteSession{ctx: context.Background(), issuer: issuer, base: mustStructuredURL(t, "https://api.example.com/Items/1/PlaybackInfo"), source: dynamicDiscoverySourcePlaybackInfo}
			defer session.rollback()
			rewritten, err := rewritePlaybackInfoResponse([]byte(test.payload), session)
			if err != nil {
				t.Fatalf("rewrite PlaybackInfo with unproxyable Path: %v", err)
			}
			text := string(rewritten)
			if !strings.Contains(text, `"Path":""`) {
				t.Fatalf("unproxyable Path was not stripped: %s", text)
			}
			if strings.Contains(text, "invalidtld") || strings.Contains(text, "192.168.1.10") {
				t.Fatalf("unproxyable Path host leaked: %s", text)
			}
			if strings.Contains(test.payload, "DirectStreamUrl") && !strings.Contains(text, `"DirectStreamUrl":"/Videos/1/stream.mkv"`) {
				t.Fatalf("direct stream URL changed: %s", text)
			}
		})
	}
}

func TestPlaybackInfoUnproxyablePathStrippedFallback(t *testing.T) {
	for _, test := range []struct {
		name    string
		payload string
	}{
		{
			name:    "invalid suffix with direct stream",
			payload: `{"MediaSources":[{"Protocol":"Http","Path":"http://backend.invalidtld/movie.mkv","DirectStreamUrl":"/Videos/1/stream.mkv"}]}`,
		},
		{
			name:    "invalid suffix path only",
			payload: `{"MediaSources":[{"Protocol":"Http","Path":"http://backend.invalidtld/movie.mkv"}]}`,
		},
		{
			name:    "private IP path with direct stream",
			payload: `{"MediaSources":[{"Protocol":"Http","Path":"http://192.168.1.10:8096/movie.mkv","DirectStreamUrl":"/Videos/1/stream.mkv"}]}`,
		},
		{
			name:    "userinfo invalid suffix path",
			payload: `{"MediaSources":[{"Protocol":"Http","Path":"http://user:pass@backend.invalidtld/movie.mkv","DirectStreamUrl":"/Videos/1/stream.mkv"}]}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			issuer := newStructuredDiscoveryTestIssuerForProfile(t, dynamicProfileExtreme)
			session := &dynamicRewriteSession{ctx: context.Background(), issuer: issuer, base: mustStructuredURL(t, "https://api.example.com/Items/1/PlaybackInfo"), source: dynamicDiscoverySourcePlaybackInfo}
			defer session.rollback()
			rewritten, err := rewriteAutomaticPlaybackInfoResponse([]byte(test.payload), session)
			if err != nil {
				t.Fatalf("automatic fallback with unproxyable Path: %v", err)
			}
			text := string(rewritten)
			if !strings.Contains(text, `"Path":""`) {
				t.Fatalf("unproxyable Path was not stripped in fallback: %s", text)
			}
			if strings.Contains(text, "invalidtld") || strings.Contains(text, "192.168.1.10") {
				t.Fatalf("unproxyable Path host leaked in fallback: %s", text)
			}
		})
	}
}

// Only Path is stripped. An unproxyable DirectStreamUrl must still reject
// the response in both rewrites.
func TestPlaybackInfoUnproxyableDirectStreamURLStillRejected(t *testing.T) {
	payload := []byte(`{"MediaSources":[{"Protocol":"Http","DirectStreamUrl":"http://backend.invalidtld/movie.mkv"}]}`)

	issuer := newStructuredDiscoveryTestIssuerForProfile(t, dynamicProfileExtreme)
	primary := &dynamicRewriteSession{ctx: context.Background(), issuer: issuer, base: mustStructuredURL(t, "https://api.example.com/Items/1/PlaybackInfo"), source: dynamicDiscoverySourcePlaybackInfo}
	defer primary.rollback()
	if _, err := rewritePlaybackInfoResponse(payload, primary); err == nil {
		t.Fatal("primary rewrite accepted unproxyable DirectStreamUrl")
	}

	fallback := &dynamicRewriteSession{ctx: context.Background(), issuer: issuer, base: mustStructuredURL(t, "https://api.example.com/Items/1/PlaybackInfo"), source: dynamicDiscoverySourcePlaybackInfo}
	defer fallback.rollback()
	if _, err := rewriteAutomaticPlaybackInfoResponse(payload, fallback); err == nil {
		t.Fatal("automatic fallback accepted unproxyable DirectStreamUrl")
	}
}

// Normal Path forms must be byte-identical to before: a valid absolute
// HTTP Path is capability-bound, a File path is preserved.
func TestPlaybackInfoNormalPathUnchanged(t *testing.T) {
	issuer := newStructuredDiscoveryTestIssuerForProfile(t, dynamicProfileExtreme)
	session := &dynamicRewriteSession{ctx: context.Background(), issuer: issuer, base: mustStructuredURL(t, "https://api.example.com/Items/1/PlaybackInfo"), source: dynamicDiscoverySourcePlaybackInfo}
	defer session.rollback()
	rewritten, err := rewritePlaybackInfoResponse([]byte(`{"MediaSources":[{"Protocol":"Http","Path":"https://path.example.com/movie.mkv?token=path-secret","DirectStreamUrl":"/Videos/1/stream.mkv"}]}`), session)
	if err != nil {
		t.Fatalf("rewrite valid absolute Path: %v", err)
	}
	text := string(rewritten)
	if strings.Contains(text, `"Path":""`) || strings.Contains(text, "path.example.com") || !strings.Contains(text, dynamicRoutePrefix) {
		t.Fatalf("valid absolute Path was not capability-bound as before: %s", text)
	}

	fileIssuer := newStructuredDiscoveryTestIssuer(t)
	fileSession := &dynamicRewriteSession{ctx: context.Background(), issuer: fileIssuer, base: mustStructuredURL(t, "https://api.example.com/Items/1/PlaybackInfo"), source: dynamicDiscoverySourcePlaybackInfo}
	defer fileSession.rollback()
	fileOutput, err := rewritePlaybackInfoResponse([]byte(`{"MediaSources":[{"Protocol":"File","Path":"C:\\Media\\movie.mkv"}]}`), fileSession)
	if err != nil || !strings.Contains(string(fileOutput), `C:\\Media\\movie.mkv`) {
		t.Fatalf("Windows File path changed: output=%s err=%v", fileOutput, err)
	}
}
