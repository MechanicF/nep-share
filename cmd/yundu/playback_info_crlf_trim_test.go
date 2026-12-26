package main

import (
	"context"
	"net/url"
	"strings"
	"testing"
)

// WE item 420394 (2026-12-26): the origin returned a DirectStreamUrl
// with a leading CRLF. It survived both rewrites, the client encoded
// it as /%0D%0A/emby/videos/420394/original.mkv, and the origin 404'd
// a route that exists. URL fields must be trimmed before validation.
func TestPlaybackInfoCRLFPaddedURLFieldsTrimmed(t *testing.T) {
	payload := []byte("{\"MediaSources\":[{\"Protocol\":\"Http\"," +
		"\"Path\":\"\\r\\n/emby/videos/420394/original.mkv\"," +
		"\"DirectStreamUrl\":\"\\r\\n/emby/videos/420394/original.mkv?static=true\"," +
		"\"TranscodingUrl\":\"  /emby/videos/420394/master.m3u8  \"}]}")

	for _, rewrite := range []struct {
		name string
		fn   func([]byte, *dynamicRewriteSession) ([]byte, error)
	}{
		{"primary", rewritePlaybackInfoResponse},
		{"fallback", rewriteAutomaticPlaybackInfoResponse},
	} {
		t.Run(rewrite.name, func(t *testing.T) {
			issuer := newStructuredDiscoveryTestIssuerForProfile(t, dynamicProfileExtreme)
			session := &dynamicRewriteSession{ctx: context.Background(), issuer: issuer, base: mustStructuredURL(t, "https://api.example.com/Items/420394/PlaybackInfo"), source: dynamicDiscoverySourcePlaybackInfo}
			defer session.rollback()
			rewritten, err := rewrite.fn(payload, session)
			if err != nil {
				t.Fatalf("%s rewrite with CRLF-padded URLs: %v", rewrite.name, err)
			}
			text := string(rewritten)
			if strings.ContainsAny(text, "\r\n") || strings.Contains(text, `\r`) || strings.Contains(text, `\n`) {
				t.Fatalf("%s output still carries CRLF padding: %q", rewrite.name, text)
			}
			if !strings.Contains(text, `"DirectStreamUrl":"/emby/videos/420394/original.mkv?static=true"`) {
				t.Fatalf("%s DirectStreamUrl not clean: %s", rewrite.name, text)
			}
		})
	}
}

// Clean URLs must pass through byte-identical.
func TestPlaybackInfoCleanURLFieldsUnchangedByTrim(t *testing.T) {
	payload := []byte(`{"MediaSources":[{"Protocol":"Http","Path":"/emby/videos/1/original.mkv","DirectStreamUrl":"/emby/videos/1/original.mkv?static=true"}]}`)
	issuer := newStructuredDiscoveryTestIssuerForProfile(t, dynamicProfileExtreme)
	session := &dynamicRewriteSession{ctx: context.Background(), issuer: issuer, base: mustStructuredURL(t, "https://api.example.com/Items/1/PlaybackInfo"), source: dynamicDiscoverySourcePlaybackInfo}
	defer session.rollback()
	rewritten, err := rewriteAutomaticPlaybackInfoResponse(payload, session)
	if err != nil {
		t.Fatalf("fallback rewrite clean payload: %v", err)
	}
	if !strings.Contains(string(rewritten), `"DirectStreamUrl":"/emby/videos/1/original.mkv?static=true"`) {
		t.Fatalf("clean DirectStreamUrl changed: %s", rewritten)
	}
}

// Entry normalization backstop: a whitespace-encoded segment a client
// built from a CRLF-padded URL is stripped before forwarding.
func TestStripWhitespaceEncodedPathPrefix(t *testing.T) {
	for _, test := range []struct{ in, want string }{
		{"/\r\n/emby/videos/420394/original.mkv", "/emby/videos/420394/original.mkv"},
		{"/%0D%0A/emby/videos/420394/original.mkv", "/%0D%0A/emby/videos/420394/original.mkv"}, // decoded Path form is what matters
		{"/emby/\r\n/videos/420394/original.mkv", "/emby/videos/420394/original.mkv"},
		{"/ \t/videos/1/stream.mkv", "/videos/1/stream.mkv"},
		{"/emby/videos/420394/original.mkv", "/emby/videos/420394/original.mkv"},
		{"/emby/items/420394", "/emby/items/420394"},
		{"/\r\n/panel/settings", "/\r\n/panel/settings"},
		{"/emby/%20name/videos/1", "/emby/%20name/videos/1"},
	} {
		if got := stripWhitespaceEncodedPathPrefix(test.in); got != test.want {
			t.Fatalf("stripWhitespaceEncodedPathPrefix(%q) = %q, want %q", test.in, got, test.want)
		}
	}

	// Through the request-path normalizer with a percent-encoded URL.
	u, err := url.Parse("/%0D%0A/emby/videos/420394/original.mkv?static=true")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !normalizeEmbeddedRegisteredRequestPath(u, func(string) bool { return false }, nil) {
		t.Fatal("normalizeEmbeddedRegisteredRequestPath did not strip CRLF segment")
	}
	if u.Path != "/emby/videos/420394/original.mkv" || u.RawPath != "" {
		t.Fatalf("normalized path = %q raw %q", u.Path, u.RawPath)
	}
}
