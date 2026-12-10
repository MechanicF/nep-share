package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Direct playback keeps media URLs outside Meridian, including relative Emby
// URLs that would otherwise lose a shared ingress prefix in some clients.
// Metadata, artwork, authentication and playback-state APIs still use the proxy.
func rewriteSiteStructuredResponse(resp *http.Response, direct bool, issuer *dynamicCapabilityIssuer, rewriteRelative bool, source string) error {
	if !direct {
		return rewriteDynamicStructuredResponseExpected(resp, issuer, rewriteRelative, source, 0, false)
	}
	if source != dynamicDiscoverySourcePlaybackInfo || resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.Body == nil || resp.Request == nil || resp.Request.URL == nil {
		return nil
	}
	const limit = 16 << 20
	var reader io.Reader = resp.Body
	if strings.EqualFold(resp.Header.Get("Content-Encoding"), "gzip") {
		decoded, err := gzip.NewReader(resp.Body)
		if err != nil {
			return err
		}
		defer decoded.Close()
		reader = decoded
	} else if encoding := resp.Header.Get("Content-Encoding"); encoding != "" && encoding != "identity" {
		return errors.New("unsupported PlaybackInfo encoding")
	}
	body, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return err
	}
	if len(body) > limit {
		return errors.New("PlaybackInfo response too large")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var payload any
	if err := decoder.Decode(&payload); err != nil {
		return errors.New("invalid PlaybackInfo response")
	}
	base := *resp.Request.URL
	base.RawQuery = ""
	base.Fragment = ""
	base.User = nil
	if diverged, ok := shareDivergedTokenPairFromContext(resp.Request.Context()); ok {
		fallbackPrefix := ""
		if issuer != nil {
			fallbackPrefix = issuer.pathPrefix
		}
		effectivePrefix := requestPathIngressPrefix(resp.Request.Context(), fallbackPrefix)
		rewriteDivergedDirectPlaybackURLs(payload, &base, effectivePrefix, diverged.upstreamToken, diverged.clientToken, 0)
	} else {
		rewriteDirectPlaybackURLs(payload, &base, 0)
	}
	rewritten, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(rewritten))
	resp.ContentLength = int64(len(rewritten))
	resp.Uncompressed = true
	for _, header := range []string{"Content-Encoding", "ETag", "Content-MD5", "Content-Range"} {
		resp.Header.Del(header)
	}
	resp.Header.Set("Content-Length", strconv.Itoa(len(rewritten)))
	return nil
}

func rewriteDirectPlaybackURLs(value any, base *url.URL, depth int) {
	if depth > 64 {
		return
	}
	switch item := value.(type) {
	case map[string]any:
		for key, child := range item {
			if strings.EqualFold(key, "RequiredHttpHeaders") {
				continue
			}
			if strings.EqualFold(key, "DirectStreamUrl") || strings.EqualFold(key, "TranscodingUrl") {
				if raw, ok := child.(string); ok && raw != "" && !strings.ContainsAny(raw, "\\\r\n") {
					parsed, err := url.Parse(raw)
					if err == nil && parsed.User == nil {
						resolved := base.ResolveReference(parsed)
						if resolved.Scheme == "http" || resolved.Scheme == "https" {
							item[key] = resolved.String()
						}
					}
				}
			} else {
				rewriteDirectPlaybackURLs(child, base, depth+1)
			}
		}
	case []any:
		for _, child := range item {
			rewriteDirectPlaybackURLs(child, base, depth+1)
		}
	}
}

// rewriteDivergedDirectPlaybackURLs keeps origin playback URLs routed through
// Meridian for a share session whose client token differs from the current
// upstream token (e.g. after a seamless personal-route site switch). Meridian
// substitutes the upstream token on the single initial /Videos/ request and
// hands any external 302 CDN link straight back to the player.
func rewriteDivergedDirectPlaybackURLs(value any, base *url.URL, ingressPrefix, upstreamToken, clientToken string, depth int) {
	if depth > 64 {
		return
	}
	switch item := value.(type) {
	case map[string]any:
		for key, child := range item {
			if strings.EqualFold(key, "RequiredHttpHeaders") {
				continue
			}
			if strings.EqualFold(key, "DirectStreamUrl") || strings.EqualFold(key, "TranscodingUrl") {
				if raw, ok := child.(string); ok && raw != "" && !strings.ContainsAny(raw, "\\\r\n") {
					if rewritten, changed := rewriteDivergedDirectURL(raw, base, ingressPrefix, upstreamToken, clientToken); changed {
						item[key] = rewritten
					}
				}
			} else {
				rewriteDivergedDirectPlaybackURLs(child, base, ingressPrefix, upstreamToken, clientToken, depth+1)
			}
		}
	case []any:
		for _, child := range item {
			rewriteDivergedDirectPlaybackURLs(child, base, ingressPrefix, upstreamToken, clientToken, depth+1)
		}
	}
}

func rewriteDivergedDirectURL(raw string, base *url.URL, ingressPrefix, upstreamToken, clientToken string) (string, bool) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil {
		return raw, false
	}
	if parsed.IsAbs() {
		if base == nil || !strings.EqualFold(parsed.Host, base.Host) {
			// External CDN URL: leave direct.
			return raw, false
		}
	} else if parsed.Host != "" {
		return raw, false
	}

	rel := *parsed
	rel.Scheme = ""
	rel.Opaque = ""
	rel.User = nil
	rel.Host = ""
	if rel.Path == "" {
		return raw, false
	}
	if !strings.HasPrefix(rel.Path, "/") {
		rel.Path = "/" + rel.Path
	}
	if rel.RawQuery != "" && upstreamToken != "" && clientToken != "" && upstreamToken != clientToken {
		q := rel.Query()
		queryChanged := false
		for k, vals := range q {
			switch strings.ToLower(k) {
			case "api_key", "x-emby-token", "x-mediabrowser-token":
				for i, v := range vals {
					if strings.TrimSpace(v) == upstreamToken {
						vals[i] = clientToken
						queryChanged = true
					}
				}
			}
		}
		if queryChanged {
			rel.RawQuery = q.Encode()
		}
	}
	out := rel.String()
	if ingressPrefix != "" {
		out = addIngressPathPrefix(out, ingressPrefix)
	}
	return out, out != raw
}
