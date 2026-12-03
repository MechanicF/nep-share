package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxSiteConcurrentStreams      = 500
	minDirectRedirectCacheSec     = 10
	maxDirectRedirectCacheSec     = 300
	defaultDirectRedirectCacheSec = 60
	maxDirectRedirectCacheEntries = 512
)

func normalizeSiteMaxConcurrentStreams(value int) (int, error) {
	if value < 0 || value > maxSiteConcurrentStreams {
		return 0, fmt.Errorf("max_concurrent_streams must be between 0 and %d", maxSiteConcurrentStreams)
	}
	return value, nil
}

func normalizeSiteDirectRedirectCacheSec(value int) (int, error) {
	if value < 0 || (value > 0 && value < minDirectRedirectCacheSec) || value > maxDirectRedirectCacheSec {
		return 0, fmt.Errorf("direct_redirect_cache_sec must be 0 or between %d and %d", minDirectRedirectCacheSec, maxDirectRedirectCacheSec)
	}
	return value, nil
}

// isEmbyDownloadRequest reports whether an Emby request attempts to download
// the original media file instead of streaming playback.
func isEmbyDownloadRequest(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}
	p := normalizeEmbyRelativePath(r.URL.Path)
	if strings.HasPrefix(p, "/items/") && strings.HasSuffix(p, "/download") {
		return true
	}
	if strings.HasPrefix(p, "/items/") || strings.HasPrefix(p, "/videos/") {
		for key, vals := range r.URL.Query() {
			if !strings.EqualFold(strings.TrimSpace(key), "download") {
				continue
			}
			for _, raw := range vals {
				v := strings.ToLower(strings.TrimSpace(raw))
				if v == "true" || v == "1" {
					return true
				}
			}
		}
	}
	return false
}

type directRedirectCacheKeyContextKey struct{}

type directRedirectCacheEntry struct {
	statusCode int
	location   string
	expiresAt  time.Time
	createdAt  time.Time
}

// directRedirectCache stores short-lived upstream 302/307 playback redirects
// for direct-mode sites (such as 115 cloud-drive Emby servers) to shield
// upstream APIs from rapid player seek/probe retries while remaining strictly
// isolated by session, client IP, User-Agent, and media parameters.
type directRedirectCache struct {
	ttl     time.Duration
	mu      sync.Mutex
	entries map[string]directRedirectCacheEntry
}

func newDirectRedirectCache(ttlSec int) *directRedirectCache {
	if ttlSec <= 0 {
		return nil
	}
	return &directRedirectCache{
		ttl:     time.Duration(ttlSec) * time.Second,
		entries: make(map[string]directRedirectCacheEntry),
	}
}

func directRedirectCacheKey(siteID int64, sessionHash, clientIP string, r *http.Request) string {
	if siteID <= 0 || r == nil || r.URL == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return ""
	}
	trimmedIP := strings.TrimSpace(clientIP)
	if trimmedIP == "" {
		return ""
	}
	authScope := strings.TrimSpace(sessionHash)
	if authScope != "" {
		authScope = "share:" + authScope
	} else {
		tokens := embyRequestTokens(r)
		// Only cache direct Emby requests when there is a single unambiguous token;
		// multiple conflicting token candidates must bypass cache and go to origin.
		if len(tokens) != 1 {
			return ""
		}
		sum := sha256.Sum256([]byte(tokens[0]))
		authScope = "tok:" + hex.EncodeToString(sum[:16])
	}
	normPath := normalizeEmbyRelativePath(r.URL.Path)
	q := r.URL.Query()
	stableKeys := []string{
		"mediasourceid",
		"audiostreamindex",
		"subtitlestreamindex",
		"static",
		"container",
		"tag",
		"videocodec",
		"audiocodec",
	}
	var queryParts []string
	for k, vals := range q {
		lk := strings.ToLower(strings.TrimSpace(k))
		matched := false
		for _, want := range stableKeys {
			if lk == want {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		sortedVals := append([]string(nil), vals...)
		sort.Strings(sortedVals)
		queryParts = append(queryParts, lk+"="+strings.Join(sortedVals, ","))
	}
	sort.Strings(queryParts)

	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%d\x00%s\x00%s\x00%s\x00%s\x00%s",
		siteID,
		authScope,
		trimmedIP,
		strings.TrimSpace(r.UserAgent()),
		normPath,
		strings.Join(queryParts, "&"),
	)
	return hex.EncodeToString(h.Sum(nil))
}

func (c *directRedirectCache) get(key string, now time.Time) (int, string, bool) {
	if c == nil || key == "" {
		return 0, "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return 0, "", false
	}
	if !entry.expiresAt.After(now) {
		delete(c.entries, key)
		return 0, "", false
	}
	return entry.statusCode, entry.location, true
}

func (c *directRedirectCache) put(key string, statusCode int, location string, now time.Time) {
	if c == nil || key == "" || !isEdgeRedirectStatus(statusCode) {
		return
	}
	loc := strings.TrimSpace(location)
	parsed, err := url.Parse(loc)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range c.entries {
		if !v.expiresAt.After(now) {
			delete(c.entries, k)
		}
	}
	if len(c.entries) >= maxDirectRedirectCacheEntries {
		var oldestKey string
		var oldestAt time.Time
		for k, v := range c.entries {
			if oldestKey == "" || v.createdAt.Before(oldestAt) {
				oldestKey = k
				oldestAt = v.createdAt
			}
		}
		if oldestKey != "" {
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = directRedirectCacheEntry{
		statusCode: statusCode,
		location:   loc,
		expiresAt:  now.Add(c.ttl),
		createdAt:  now,
	}
}
