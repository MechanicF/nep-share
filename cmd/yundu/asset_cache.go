package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var assetCacheBlockedExtensions = map[string]bool{
	".m3u8": true, ".m3u": true, ".mpd": true, ".ts": true, ".m4s": true,
	".mp4": true, ".m4v": true, ".mkv": true, ".webm": true, ".mov": true,
	".avi": true, ".flv": true, ".mp3": true, ".aac": true, ".m4a": true,
	".flac": true, ".ogg": true, ".opus": true, ".wav": true,
}

func assetCacheRuleMatches(rules string, target *url.URL) bool {
	if target == nil {
		return false
	}
	candidate := strings.ToLower(target.Host + target.EscapedPath())
	for _, line := range strings.Split(strings.ReplaceAll(rules, "\r\n", "\n"), "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		pattern := "^" + regexp.QuoteMeta(line) + "$"
		pattern = strings.ReplaceAll(pattern, `\*`, ".*")
		if matched, _ := regexp.MatchString(pattern, candidate); matched {
			return true
		}
	}
	return false
}

type assetCacheMeta struct {
	Status       int                 `json:"status"`
	Headers      map[string][]string `json:"headers"`
	CreatedAtMS  int64               `json:"created_at_ms"`
	ExpiresAtMS  int64               `json:"expires_at_ms"`
	AccessedAtMS int64               `json:"accessed_at_ms"`
	Size         int64               `json:"size"`
}

type assetCacheHit struct {
	meta assetCacheMeta
	body []byte
}

// assetCacheEntry is one cached object as tracked by the in-memory index.
// The index is the source of truth for budget enforcement and size
// reporting; disk is only read once per site to build it.
type assetCacheEntry struct {
	size     int64
	accessed int64 // UnixMilli of last hit or write
	expires  int64 // UnixMilli
}

type assetCacheSiteIndex struct {
	entries map[string]*assetCacheEntry // key: relative meta path, e.g. "7/ab/<key>.json"
	total   int64
	built   bool
}

type assetCache struct {
	dir string
	// mu guards index only. Disk I/O happens outside this lock; same-key
	// disk operations are serialized by keyShards instead, so concurrent
	// reads/writes for different keys no longer block each other.
	mu    sync.RWMutex
	index map[int64]*assetCacheSiteIndex
	// keyShards serializes disk operations on the same cache key (meta/body
	// file pair). A fixed shard array avoids an unbounded lock map.
	shards [64]sync.Mutex
}

func (c *assetCache) keyShard(key string) *sync.Mutex {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return &c.shards[h.Sum64()%uint64(len(c.shards))]
}

// lockAllShards serializes clear operations against per-key disk writes.
// Shards are always taken in index order before mu (the same shard -> mu
// order the write/read paths use), so this cannot deadlock with them: a
// writer holding a shard waits for mu, which a clear does not hold yet
// while it is still acquiring shards.
func (c *assetCache) lockAllShards() {
	for i := range c.shards {
		c.shards[i].Lock()
	}
}

func (c *assetCache) unlockAllShards() {
	for i := range c.shards {
		c.shards[i].Unlock()
	}
}

// siteIDFromMetaName parses the leading "<siteID>/" segment of a relative
// cache path such as "7/ab/<key>.json".
func siteIDFromMetaName(metaName string) int64 {
	head, _, _ := strings.Cut(filepath.ToSlash(metaName), "/")
	id, _ := strconv.ParseInt(head, 10, 64)
	return id
}

// buildSiteIndex scans one site directory once and records every entry
// found on disk. It runs outside mu; the caller installs the result.
func (c *assetCache) buildSiteIndex(siteID int64) *assetCacheSiteIndex {
	idx := &assetCacheSiteIndex{entries: make(map[string]*assetCacheEntry), built: true}
	root, err := c.openRoot(false)
	if err != nil {
		return idx
	}
	defer root.Close()
	siteDir := strconv.FormatInt(siteID, 10)
	_ = fs.WalkDir(root.FS(), siteDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			return nil
		}
		data, err := root.ReadFile(path)
		if err != nil {
			return nil
		}
		var meta assetCacheMeta
		if json.Unmarshal(data, &meta) != nil || meta.Size < 0 {
			return nil
		}
		idx.entries[path] = &assetCacheEntry{size: meta.Size, accessed: meta.AccessedAtMS, expires: meta.ExpiresAtMS}
		idx.total += meta.Size
		return nil
	})
	return idx
}

// ensureIndex returns the in-memory index for a site, building it from disk
// on first use. The disk scan happens at most once per site per process;
// afterwards all budget/size decisions use the index.
func (c *assetCache) ensureIndex(siteID int64) *assetCacheSiteIndex {
	c.mu.RLock()
	if idx, ok := c.index[siteID]; ok && idx.built {
		c.mu.RUnlock()
		return idx
	}
	c.mu.RUnlock()
	built := c.buildSiteIndex(siteID)
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.index[siteID]; ok && existing.built {
		return existing
	}
	if c.index == nil {
		c.index = make(map[int64]*assetCacheSiteIndex)
	}
	c.index[siteID] = built
	return built
}

// touchEntry refreshes the in-memory recency of an entry after a cache hit.
// Hits no longer rewrite the meta file on disk.
func (c *assetCache) touchEntry(siteID int64, metaName string, size, accessed, expires int64) {
	idx := c.ensureIndex(siteID)
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := idx.entries[metaName]; ok {
		entry.accessed = accessed
		return
	}
	idx.entries[metaName] = &assetCacheEntry{size: size, accessed: accessed, expires: expires}
	idx.total += size
}

// storeIndexed records a newly written entry in the index.
func (c *assetCache) storeIndexed(siteID int64, metaName string, size, accessed, expires int64) {
	idx := c.ensureIndex(siteID)
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := idx.entries[metaName]; ok {
		idx.total -= old.size
	}
	idx.entries[metaName] = &assetCacheEntry{size: size, accessed: accessed, expires: expires}
	idx.total += size
}

// noteRemoved drops an entry from the index after its files were deleted
// (expired or corrupt entry found on read). No-op when the index does not
// track the entry.
func (c *assetCache) noteRemoved(siteID int64, metaName string) {
	c.mu.RLock()
	idx, ok := c.index[siteID]
	c.mu.RUnlock()
	if !ok || !idx.built {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := idx.entries[metaName]; ok {
		idx.total -= entry.size
		delete(idx.entries, metaName)
	}
}

type assetCacheContextKey struct{}

type assetCacheRequest struct {
	key            string
	metaName       string
	bodyName       string
	metaPath       string
	bodyPath       string
	method         string
	sharedImage    bool
	sharedKey      string
	sharedMetaName string
	sharedBodyName string
}

func newAssetCache(dir string) *assetCache {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil
	}
	return &assetCache{dir: dir}
}

func assetCacheTargetURL(r *http.Request, upstream *url.URL) *url.URL {
	if r == nil || r.URL == nil || upstream == nil {
		return nil
	}
	target := *r.URL
	applyUpstreamURL(&target, upstream)
	target.Fragment = ""
	target.RawFragment = ""
	return &target
}

var assetCacheSubtitleExtensions = map[string]bool{
	".srt": true, ".ass": true, ".ssa": true, ".vtt": true,
	".sub": true, ".sup": true, ".ttml": true, ".smi": true,
	".lrc": true, ".idx": true,
}

func isEmbySubtitlePath(rawPath string) bool {
	lower := strings.ToLower(strings.TrimSpace(rawPath))
	if !strings.Contains(lower, "/subtitles/") {
		return false
	}
	ext := strings.ToLower(filepath.Ext(lower))
	return assetCacheSubtitleExtensions[ext]
}

func assetCacheRequestEligible(site Site, r *http.Request, target *url.URL) bool {
	if !site.AssetCacheEnabled || r == nil || target == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	if r.Header.Get("Range") != "" || hasUpgradeIntent(r) || isReservedDynamicRoute(r.URL.Path) || isPlaybackRedirectEndpoint(r.URL.Path) || isPlaybackInfoRequest(r.URL.Path) || dynamicStructuredRequestSource(r.URL.Path) != "" {
		return false
	}
	ext := strings.ToLower(filepath.Ext(target.Path))
	if assetCacheBlockedExtensions[ext] {
		return false
	}
	return assetCacheRuleMatches(site.AssetCacheRules, target) || isEmbySubtitlePath(target.Path)
}

func assetCacheIdentity(r *http.Request) string {
	if r == nil {
		return ""
	}
	identity := strings.Join([]string{
		r.Header.Get("Authorization"),
		r.Header.Get("X-Emby-Authorization"),
		r.Header.Get("X-Emby-Token"),
		r.Header.Get("X-MediaBrowser-Token"),
		r.Header.Get("Cookie"),
	}, "\n")
	if identity == "\n\n\n\n" {
		return "anonymous"
	}
	digest := sha256.Sum256([]byte(identity))
	return fmt.Sprintf("%x", digest[:])
}

var (
	sharedTaggedEmbyItemImagePathRE = regexp.MustCompile(`(?i)(?:^|/)items/[^/]+/images/[^/]+`)
	embyUserImagePathRE             = regexp.MustCompile(`(?i)(?:^|/)users/`)
)

func isSharedTaggedEmbyItemImage(target *url.URL) bool {
	if target == nil || target.RawQuery == "" {
		return false
	}
	if embyUserImagePathRE.MatchString(target.Path) || !sharedTaggedEmbyItemImagePathRE.MatchString(target.Path) {
		return false
	}
	for k, vals := range target.Query() {
		if strings.EqualFold(strings.TrimSpace(k), "tag") {
			for _, v := range vals {
				if strings.TrimSpace(v) != "" {
					return true
				}
			}
		}
	}
	return false
}

func canonicalSharedEmbyImageURL(target *url.URL) string {
	cloned := *target
	q := cloned.Query()
	for k := range q {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "api_key", "apikey", "authorization",
			"x-emby-token", "x-mediabrowser-token", "x-emby-authorization",
			"x-emby-client", "x-emby-client-version", "x-emby-device-id",
			"x-emby-device-name", "x-emby-language":
			q.Del(k)
		}
	}
	cloned.RawQuery = q.Encode()
	cloned.Fragment = ""
	cloned.RawFragment = ""
	return cloned.String()
}

func assetCacheHasPublicDirective(cacheControl string) bool {
	for _, part := range strings.Split(strings.ToLower(cacheControl), ",") {
		directive := strings.TrimSpace(part)
		if directive == "" {
			continue
		}
		if name, _, ok := strings.Cut(directive, "="); ok {
			directive = strings.TrimSpace(name)
		}
		if directive == "public" || directive == "s-maxage" {
			return true
		}
	}
	return false
}

func (c *assetCache) request(site Site, r *http.Request, target *url.URL) *assetCacheRequest {
	if c == nil || !assetCacheRequestEligible(site, r, target) {
		return nil
	}
	raw := strings.Join([]string{
		strconv.FormatInt(site.ID, 10),
		target.String(),
		r.Header.Get("Accept"),
		r.Header.Get("Accept-Encoding"),
		assetCacheIdentity(r),
	}, "\n")
	digest := sha256.Sum256([]byte(raw))
	key := fmt.Sprintf("%x", digest[:])
	relDir := filepath.Join(strconv.FormatInt(site.ID, 10), key[:2])
	metaName := filepath.Join(relDir, key+".json")
	bodyName := filepath.Join(relDir, key+".body")
	req := &assetCacheRequest{
		key:      key,
		method:   r.Method,
		metaName: metaName,
		bodyName: bodyName,
		metaPath: filepath.Join(c.dir, metaName),
		bodyPath: filepath.Join(c.dir, bodyName),
	}
	if isSharedTaggedEmbyItemImage(target) {
		// Content-addressed Emby item posters/backdrops carrying a tag parameter
		// may use the v2 site-shared cache slot only when upstream explicitly
		// authorizes shared caching via Cache-Control: public or s-maxage.
		// Responses without explicit public caching stay isolated in req.key.
		sharedRaw := strings.Join([]string{
			strconv.FormatInt(site.ID, 10),
			canonicalSharedEmbyImageURL(target),
			r.Header.Get("Accept"),
			r.Header.Get("Accept-Encoding"),
			"shared-emby-item-image-v2",
		}, "\n")
		sharedDigest := sha256.Sum256([]byte(sharedRaw))
		sharedKey := fmt.Sprintf("%x", sharedDigest[:])
		sharedRelDir := filepath.Join(strconv.FormatInt(site.ID, 10), sharedKey[:2])
		req.sharedImage = true
		req.sharedKey = sharedKey
		req.sharedMetaName = filepath.Join(sharedRelDir, sharedKey+".json")
		req.sharedBodyName = filepath.Join(sharedRelDir, sharedKey+".body")
	}
	return req
}

func (c *assetCache) openRoot(create bool) (*os.Root, error) {
	if create {
		cleanDir, err := filepath.Abs(filepath.Clean(c.dir))
		if err != nil {
			return nil, err
		}
		parent := filepath.Dir(cleanDir)
		base := filepath.Base(cleanDir)
		parentRoot, err := os.OpenRoot(parent)
		if err != nil {
			return nil, err
		}
		err = parentRoot.Mkdir(base, 0700)
		_ = parentRoot.Close()
		if err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	return os.OpenRoot(c.dir)
}

// sizeBySite reports the bytes occupied by cached response bodies. Metadata
// files are intentionally excluded so the panel matches the configured cache
// budget, which is also enforced against response body sizes. Sizes come
// from the in-memory index; each site directory is scanned at most once per
// process instead of on every call.
func (c *assetCache) sizeBySite() (map[int64]int64, int64, error) {
	sizes := make(map[int64]int64)
	if c == nil {
		return sizes, 0, nil
	}
	root, err := c.openRoot(false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return sizes, 0, nil
		}
		return nil, 0, err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return sizes, 0, nil
		}
		return nil, 0, err
	}
	var total int64
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		siteID, err := strconv.ParseInt(entry.Name(), 10, 64)
		if err != nil || siteID <= 0 {
			continue
		}
		idx := c.ensureIndex(siteID)
		c.mu.RLock()
		siteTotal, count := idx.total, len(idx.entries)
		c.mu.RUnlock()
		if count == 0 {
			continue
		}
		sizes[siteID] = siteTotal
		total += siteTotal
	}
	return sizes, total, nil
}

// clear removes only entries beneath the configured asset-cache root. The
// root directory itself remains available for subsequent cache writes.
func (c *assetCache) clear() error {
	if c == nil {
		return nil
	}
	// Hold every key shard while the tree is removed: a concurrent write
	// that renames files in after RemoveAll would leave orphaned files
	// the wiped index no longer tracks.
	c.lockAllShards()
	defer c.unlockAllShards()
	c.mu.Lock()
	defer c.mu.Unlock()
	root, err := c.openRoot(false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if err := root.RemoveAll(entry.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	c.index = make(map[int64]*assetCacheSiteIndex)
	return nil
}

func (c *assetCache) clearSite(siteID int64) error {
	if c == nil || siteID <= 0 {
		return nil
	}
	// See clear: hold every key shard so no write can rename files into
	// the site directory while it is being removed.
	c.lockAllShards()
	defer c.unlockAllShards()
	c.mu.Lock()
	defer c.mu.Unlock()
	root, err := c.openRoot(false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer root.Close()
	if err := root.RemoveAll(strconv.FormatInt(siteID, 10)); err != nil {
		return err
	}
	delete(c.index, siteID)
	return nil
}

// readOne serves one cache slot (private or shared). Disk I/O runs without
// the global lock; only operations on the same key are serialized, via the
// key shard. A hit refreshes recency in the in-memory index only — the meta
// file is no longer rewritten on every hit.
func (c *assetCache) readOne(metaName, bodyName string, now time.Time) (*assetCacheHit, error) {
	siteID := siteIDFromMetaName(metaName)
	shard := c.keyShard(metaName)
	shard.Lock()
	defer shard.Unlock()
	root, err := c.openRoot(false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer root.Close()
	metaBytes, err := root.ReadFile(metaName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var meta assetCacheMeta
	if json.Unmarshal(metaBytes, &meta) != nil || meta.ExpiresAtMS <= now.UnixMilli() || meta.Size < 0 || meta.Size > maxAssetCacheObject {
		_ = root.Remove(metaName)
		_ = root.Remove(bodyName)
		c.noteRemoved(siteID, metaName)
		return nil, nil
	}
	body, err := root.ReadFile(bodyName)
	if err != nil || int64(len(body)) != meta.Size {
		_ = root.Remove(metaName)
		_ = root.Remove(bodyName)
		c.noteRemoved(siteID, metaName)
		return nil, nil
	}
	c.touchEntry(siteID, metaName, meta.Size, now.UnixMilli(), meta.ExpiresAtMS)
	return &assetCacheHit{meta: meta, body: body}, nil
}

func (c *assetCache) read(req *assetCacheRequest, now time.Time) (*assetCacheHit, error) {
	if c == nil || req == nil {
		return nil, nil
	}
	if req.sharedImage && req.sharedMetaName != "" && req.sharedBodyName != "" {
		if hit, err := c.readOne(req.sharedMetaName, req.sharedBodyName, now); err != nil || hit != nil {
			return hit, err
		}
	}
	return c.readOne(req.metaName, req.bodyName, now)
}

// assetCacheHeadersEligible checks everything about a response that is
// known before its body is read: status, cache directives, Vary and media
// type. Size checks need the body and live in assetCacheResponseEligible.
func assetCacheHeadersEligible(resp *http.Response) bool {
	if resp == nil || resp.StatusCode != http.StatusOK || len(resp.Header.Values("Set-Cookie")) > 0 {
		return false
	}
	cacheControl := strings.ToLower(resp.Header.Get("Cache-Control"))
	if strings.Contains(cacheControl, "no-store") || strings.Contains(cacheControl, "no-cache") || strings.Contains(cacheControl, "private") {
		return false
	}
	vary := strings.ToLower(resp.Header.Get("Vary"))
	for _, name := range strings.Split(vary, ",") {
		name = strings.TrimSpace(name)
		if name != "" && name != "accept" && name != "accept-encoding" {
			return false
		}
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	mediaType = strings.ToLower(mediaType)
	if strings.HasPrefix(mediaType, "video/") || strings.HasPrefix(mediaType, "audio/") || strings.Contains(mediaType, "mpegurl") || mediaType == "application/dash+xml" {
		return false
	}
	if resp.Request != nil && resp.Request.URL != nil && isEmbySubtitlePath(resp.Request.URL.Path) {
		switch mediaType {
		case "", "text/plain", "text/vtt", "text/srt", "text/x-ssa", "text/xml",
			"application/x-subrip", "application/x-ssa", "application/ttml+xml",
			"application/octet-stream":
			return true
		}
	}
	return strings.HasPrefix(mediaType, "image/") || strings.HasPrefix(mediaType, "font/") || mediaType == "text/css" || strings.Contains(mediaType, "javascript") || mediaType == "application/wasm" || mediaType == "application/font-woff"
}

func assetCacheResponseEligible(resp *http.Response, body []byte) bool {
	if len(body) == 0 || int64(len(body)) > maxAssetCacheObject {
		return false
	}
	return assetCacheHeadersEligible(resp)
}

func cacheableResponseHeaders(header http.Header) map[string][]string {
	result := make(map[string][]string)
	for _, name := range []string{"Content-Type", "Content-Language", "Content-Encoding", "ETag", "Last-Modified", "Cache-Control", "Expires", "Vary"} {
		if values := header.Values(name); len(values) > 0 {
			result[name] = append([]string(nil), values...)
		}
	}
	return result
}

func (c *assetCache) cacheSlotFor(req *assetCacheRequest, resp *http.Response) (metaName, bodyName string) {
	metaName, bodyName = req.metaName, req.bodyName
	if req.sharedImage && req.sharedMetaName != "" && req.sharedBodyName != "" {
		mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if strings.HasPrefix(strings.ToLower(mediaType), "image/") && assetCacheHasPublicDirective(resp.Header.Get("Cache-Control")) {
			metaName, bodyName = req.sharedMetaName, req.sharedBodyName
		}
	}
	return metaName, bodyName
}

func (c *assetCache) write(site Site, req *assetCacheRequest, resp *http.Response, body []byte, now time.Time) error {
	if c == nil || req == nil || !assetCacheResponseEligible(resp, body) {
		return nil
	}
	metaName, bodyName := c.cacheSlotFor(req, resp)
	meta := assetCacheMeta{
		Status:       resp.StatusCode,
		Headers:      cacheableResponseHeaders(resp.Header),
		CreatedAtMS:  now.UnixMilli(),
		ExpiresAtMS:  now.Add(time.Duration(site.AssetCacheTTLSec) * time.Second).UnixMilli(),
		AccessedAtMS: now.UnixMilli(),
		Size:         int64(len(body)),
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	shard := c.keyShard(metaName)
	shard.Lock()
	defer shard.Unlock()
	root, err := c.openRoot(true)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll(filepath.Dir(bodyName), 0700); err != nil {
		return err
	}
	bodyTmp := bodyName + ".tmp"
	metaTmp := metaName + ".tmp"
	if err := root.WriteFile(bodyTmp, body, 0600); err != nil {
		return err
	}
	if err := root.WriteFile(metaTmp, metaBytes, 0600); err != nil {
		_ = root.Remove(bodyTmp)
		return err
	}
	if err := root.Rename(bodyTmp, bodyName); err != nil {
		_ = root.Remove(bodyTmp)
		_ = root.Remove(metaTmp)
		return err
	}
	if err := root.Rename(metaTmp, metaName); err != nil {
		_ = root.Remove(metaTmp)
		_ = root.Remove(bodyName)
		return err
	}
	c.storeIndexed(site.ID, metaName, meta.Size, now.UnixMilli(), meta.ExpiresAtMS)
	return c.enforceBudget(site, root, metaName)
}

type assetCacheFile struct {
	metaName string
	bodyName string
	accessed int64
	size     int64
}

// enforceBudget evicts least-recently-used entries of one site until the
// indexed total fits the site budget. Victims are picked from the in-memory
// index — no directory walk and no meta reads on the write path. The
// just-written entry (keepMeta) is never evicted by its own write.
//
// Each victim is evicted while holding its own key shard (shard -> mu lock
// order, the same order the write/read paths use): the index entry is
// removed under mu first, then the files are deleted, so a concurrent
// write to the same key cannot interleave a rename between the two and
// leave the disk and the index disagreeing. A victim whose shard is busy
// is skipped — eviction is best-effort and the next write retries — so
// enforcement never blocks on an in-flight write to another key.
func (c *assetCache) enforceBudget(site Site, root *os.Root, keepMeta string) error {
	idx := c.ensureIndex(site.ID)
	c.mu.RLock()
	if idx.total <= site.AssetCacheMaxBytes {
		c.mu.RUnlock()
		return nil
	}
	files := make([]assetCacheFile, 0, len(idx.entries))
	for metaName, entry := range idx.entries {
		files = append(files, assetCacheFile{
			metaName: metaName,
			bodyName: strings.TrimSuffix(metaName, ".json") + ".body",
			accessed: entry.accessed,
			size:     entry.size,
		})
	}
	c.mu.RUnlock()
	sort.Slice(files, func(i, j int) bool { return files[i].accessed < files[j].accessed })
	for _, file := range files {
		if file.metaName == keepMeta {
			continue
		}
		c.mu.RLock()
		current := c.index[site.ID]
		over := current == idx && idx.total > site.AssetCacheMaxBytes
		c.mu.RUnlock()
		if !over {
			break
		}
		shard := c.keyShard(file.metaName)
		if !shard.TryLock() {
			continue
		}
		removed := func() bool {
			defer shard.Unlock()
			c.mu.Lock()
			defer c.mu.Unlock()
			entry, ok := idx.entries[file.metaName]
			if !ok || c.index[site.ID] != idx {
				return false
			}
			delete(idx.entries, file.metaName)
			idx.total -= entry.size
			return true
		}()
		if removed {
			_ = root.Remove(file.metaName)
			_ = root.Remove(file.bodyName)
		}
	}
	return nil
}

func prepareAssetCacheResponse(resp *http.Response, cache *assetCache, site Site) error {
	cacheReq, _ := resp.Request.Context().Value(assetCacheContextKey{}).(*assetCacheRequest)
	if cacheReq == nil || resp.Body == nil {
		return nil
	}
	if cacheReq.method == http.MethodHead {
		return nil
	}
	if resp.ContentLength > maxAssetCacheObject {
		resp.Header.Set("X-Meridian-Cache", "BYPASS")
		return nil
	}
	if resp.ContentLength >= 0 && cache != nil && assetCacheHeadersEligible(resp) {
		// Known-length cacheable response: spool it to disk as it is
		// proxied instead of buffering the whole body in memory first.
		if tee := newAssetCacheTeeBody(cache, site, cacheReq, resp); tee != nil {
			resp.Body = tee
			resp.Header.Set("X-Meridian-Cache", "MISS")
			return nil
		}
		// Spool setup failed: fall through to the buffered path below.
	}
	originalBody := resp.Body
	body, err := io.ReadAll(io.LimitReader(originalBody, maxAssetCacheObject+1))
	if err != nil {
		return err
	}
	if int64(len(body)) > maxAssetCacheObject {
		// Unknown-length/chunked responses may still be cacheable. If the body is
		// larger than the object limit, put the bytes already read back in front
		// of the unread stream so the proxy never truncates the upstream response.
		resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body), originalBody))
		resp.Header.Set("X-Meridian-Cache", "BYPASS")
		return nil
	}
	_ = originalBody.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	resp.ContentLength = int64(len(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	if int64(len(body)) <= maxAssetCacheObject {
		_ = cache.write(site, cacheReq, resp, body, time.Now())
	}
	resp.Header.Set("X-Meridian-Cache", "MISS")
	return nil
}

// assetCacheTeeBody streams an upstream response body to the client while
// spooling it to a temp file, so a cacheable response no longer needs to be
// fully buffered in memory (up to 16 MB per concurrent response) before it
// is served. The temp file is finalized into the cache only once the whole
// body has been read; partial, empty or over-limit bodies are discarded.
type assetCacheTeeBody struct {
	rc       io.ReadCloser
	cache    *assetCache
	site     Site
	metaName string
	bodyName string
	resp     *http.Response
	root     *os.Root
	tmpBody  string
	file     *os.File
	written  int64
	over     bool
	done     bool
}

func newAssetCacheTeeBody(cache *assetCache, site Site, req *assetCacheRequest, resp *http.Response) *assetCacheTeeBody {
	metaName, bodyName := cache.cacheSlotFor(req, resp)
	root, err := cache.openRoot(true)
	if err != nil {
		return nil
	}
	if err := root.MkdirAll(filepath.Dir(bodyName), 0700); err != nil {
		_ = root.Close()
		return nil
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		_ = root.Close()
		return nil
	}
	tmpBody := bodyName + fmt.Sprintf(".tmp-%x", suffix)
	file, err := root.Create(tmpBody)
	if err != nil {
		_ = root.Close()
		return nil
	}
	return &assetCacheTeeBody{
		rc: resp.Body, cache: cache, site: site,
		metaName: metaName, bodyName: bodyName, resp: resp,
		root: root, tmpBody: tmpBody, file: file,
	}
}

func (t *assetCacheTeeBody) discard() {
	if t.done {
		return
	}
	t.done = true
	if t.file != nil {
		_ = t.file.Close()
		t.file = nil
	}
	if t.root != nil && t.tmpBody != "" {
		_ = t.root.Remove(t.tmpBody)
	}
}

func (t *assetCacheTeeBody) finalize() {
	if t.done || t.over || t.written == 0 {
		t.discard()
		return
	}
	t.done = true
	_ = t.file.Close()
	t.file = nil
	now := time.Now()
	meta := assetCacheMeta{
		Status:       t.resp.StatusCode,
		Headers:      cacheableResponseHeaders(t.resp.Header),
		CreatedAtMS:  now.UnixMilli(),
		ExpiresAtMS:  now.Add(time.Duration(t.site.AssetCacheTTLSec) * time.Second).UnixMilli(),
		AccessedAtMS: now.UnixMilli(),
		Size:         t.written,
	}
	metaBytes, err := json.Marshal(meta)
	if err != nil {
		_ = t.root.Remove(t.tmpBody)
		return
	}
	shard := t.cache.keyShard(t.metaName)
	shard.Lock()
	defer shard.Unlock()
	metaTmp := t.metaName + ".tmp"
	if err := t.root.WriteFile(metaTmp, metaBytes, 0600); err != nil {
		_ = t.root.Remove(t.tmpBody)
		return
	}
	if err := t.root.Rename(t.tmpBody, t.bodyName); err != nil {
		_ = t.root.Remove(t.tmpBody)
		_ = t.root.Remove(metaTmp)
		return
	}
	if err := t.root.Rename(metaTmp, t.metaName); err != nil {
		_ = t.root.Remove(metaTmp)
		_ = t.root.Remove(t.bodyName)
		return
	}
	t.cache.storeIndexed(t.site.ID, t.metaName, meta.Size, now.UnixMilli(), meta.ExpiresAtMS)
	_ = t.cache.enforceBudget(t.site, t.root, t.metaName)
}

func (t *assetCacheTeeBody) Read(p []byte) (int, error) {
	n, err := t.rc.Read(p)
	if n > 0 && t.file != nil && !t.over {
		if t.written+int64(n) > maxAssetCacheObject {
			t.over = true
			t.discard()
		} else if _, werr := t.file.Write(p[:n]); werr != nil {
			t.over = true
			t.discard()
		} else {
			t.written += int64(n)
		}
	}
	if err == io.EOF {
		t.finalize()
	}
	return n, err
}

func (t *assetCacheTeeBody) Close() error {
	if !t.done {
		t.discard()
	}
	if t.root != nil {
		_ = t.root.Close()
	}
	return t.rc.Close()
}

func serveAssetCacheHit(w http.ResponseWriter, r *http.Request, hit *assetCacheHit) {
	for name, values := range hit.meta.Headers {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	w.Header().Set("X-Meridian-Cache", "HIT")
	w.Header().Set("Age", strconv.FormatInt(max(0, (time.Now().UnixMilli()-hit.meta.CreatedAtMS)/1000), 10))
	w.Header().Set("Content-Length", strconv.Itoa(len(hit.body)))
	w.WriteHeader(hit.meta.Status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(hit.body) // #nosec G705 -- bytes are served only after cache metadata/content-type eligibility checks.
	}
}
