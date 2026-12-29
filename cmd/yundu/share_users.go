package main

// Share users let the administrator hand an Emby site to friends without
// giving out the upstream account. A friend signs in to the proxied site with
// a Meridian-issued username and password; Meridian verifies it, swaps the
// login body for the site's saved upstream account and remembers which share
// user owns the upstream access token that comes back. Every later request
// carrying that token is checked against the share user's state (enabled,
// expiry, traffic quota) and its bytes are counted against that user. When a
// share user is blocked, the tokens are rejected locally and logged out
// upstream so they cannot be replayed against the source directly.

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	shareLoginBodyLimit       = 64 << 10
	shareLoginResponseLimit   = 1 << 20
	shareLogoutTimeout        = 10 * time.Second
	shareSessionTouchInterval = time.Minute
)

var shareLoginTotalTimeout = 30 * time.Second

const shareUserSchemaSQL = `
CREATE TABLE IF NOT EXISTS share_users (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	username TEXT NOT NULL UNIQUE COLLATE NOCASE,
	password_hash TEXT NOT NULL,
	password_ciphertext TEXT NOT NULL DEFAULT '',
	note TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1,
	expires_at TEXT NOT NULL DEFAULT '',
	traffic_quota INTEGER NOT NULL DEFAULT 0,
	traffic_used INTEGER NOT NULL DEFAULT 0,
	last_watched_at_ms INTEGER NOT NULL DEFAULT 0,
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE IF NOT EXISTS share_user_sites (
	share_user_id INTEGER NOT NULL REFERENCES share_users(id) ON DELETE CASCADE,
	site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	site_account_id INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(share_user_id, site_id)
);
CREATE INDEX IF NOT EXISTS idx_share_user_sites_site ON share_user_sites(site_id);
CREATE TABLE IF NOT EXISTS share_user_sessions (
	token_hash TEXT PRIMARY KEY,
	share_user_id INTEGER NOT NULL REFERENCES share_users(id) ON DELETE CASCADE,
	site_id INTEGER NOT NULL REFERENCES sites(id) ON DELETE CASCADE,
	token_ciphertext TEXT NOT NULL,
	device_name TEXT NOT NULL DEFAULT '',
	client TEXT NOT NULL DEFAULT '',
	client_ip TEXT NOT NULL DEFAULT '',
	created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
	last_seen_at DATETIME DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_share_user_sessions_user ON share_user_sessions(share_user_id);
CREATE TABLE IF NOT EXISTS share_revoked_tokens (
	token_hash TEXT PRIMARY KEY,
	site_id INTEGER NOT NULL DEFAULT 0,
	revoked_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
`

// Revoked share tokens stay rejected locally for this long, even if the
// upstream logout failed, so a kicked device cannot keep using its token.
const shareRevokedTokenRetention = 90 * 24 * time.Hour

func ensureShareUserSchema(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, shareUserSchemaSQL); err != nil {
		return err
	}
	for _, column := range []struct{ table, name, sql string }{
		{"share_users", "last_watched_at_ms", "ALTER TABLE share_users ADD COLUMN last_watched_at_ms INTEGER NOT NULL DEFAULT 0"},
		{"share_users", "max_devices", "ALTER TABLE share_users ADD COLUMN max_devices INTEGER NOT NULL DEFAULT 0"},
		{"share_users", "max_concurrent_streams", "ALTER TABLE share_users ADD COLUMN max_concurrent_streams INTEGER NOT NULL DEFAULT 0"},
		{"share_users", "traffic_reset_day", "ALTER TABLE share_users ADD COLUMN traffic_reset_day INTEGER NOT NULL DEFAULT 0"},
		{"share_users", "traffic_reset_period", "ALTER TABLE share_users ADD COLUMN traffic_reset_period TEXT NOT NULL DEFAULT ''"},
		{"share_users", "portal_token", "ALTER TABLE share_users ADD COLUMN portal_token TEXT NOT NULL DEFAULT ''"},
		{"share_users", "danmaku_token", "ALTER TABLE share_users ADD COLUMN danmaku_token TEXT NOT NULL DEFAULT ''"},
		{"share_users", "speed_limit", "ALTER TABLE share_users ADD COLUMN speed_limit INTEGER NOT NULL DEFAULT 0"},
		{"share_users", "route_prefix", "ALTER TABLE share_users ADD COLUMN route_prefix TEXT NOT NULL DEFAULT ''"},
		{"share_users", "sort_order", "ALTER TABLE share_users ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0"},
		{"share_users", "is_admin", "ALTER TABLE share_users ADD COLUMN is_admin INTEGER NOT NULL DEFAULT 0"},
		{"share_users", "all_sites", "ALTER TABLE share_users ADD COLUMN all_sites INTEGER NOT NULL DEFAULT 0"},
		{"share_user_sites", "sort_order", "ALTER TABLE share_user_sites ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0"},
		{"share_user_sessions", "device_id", "ALTER TABLE share_user_sessions ADD COLUMN device_id TEXT NOT NULL DEFAULT ''"},
		{"share_user_sessions", "site_account_id", "ALTER TABLE share_user_sessions ADD COLUMN site_account_id INTEGER NOT NULL DEFAULT 0"},
		{"share_user_sessions", "egress_node_id", "ALTER TABLE share_user_sessions ADD COLUMN egress_node_id INTEGER NOT NULL DEFAULT 0"},
		{"share_user_sessions", "upstream_token_ciphertext", "ALTER TABLE share_user_sessions ADD COLUMN upstream_token_ciphertext TEXT NOT NULL DEFAULT ''"},
		{"share_user_sessions", "upstream_user_id", "ALTER TABLE share_user_sessions ADD COLUMN upstream_user_id TEXT NOT NULL DEFAULT ''"},
		{"share_user_sessions", "client_user_id", "ALTER TABLE share_user_sessions ADD COLUMN client_user_id TEXT NOT NULL DEFAULT ''"},
		{"share_user_sessions", "balance_order_revision", "ALTER TABLE share_user_sessions ADD COLUMN balance_order_revision INTEGER NOT NULL DEFAULT 0"},
		{"share_user_sessions", "edge_order_recovery", "ALTER TABLE share_user_sessions ADD COLUMN edge_order_recovery INTEGER NOT NULL DEFAULT 0"},
		{"share_user_sessions", "edge_order_attempt", "ALTER TABLE share_user_sessions ADD COLUMN edge_order_attempt TEXT NOT NULL DEFAULT ''"},
	} {
		var exists int
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_table_info('"+column.table+"') WHERE name=?", column.name).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			if _, err := conn.ExecContext(ctx, column.sql); err != nil {
				return err
			}
			if column.table == "share_users" && column.name == "sort_order" {
				if _, err := conn.ExecContext(ctx, `UPDATE share_users SET sort_order = id`); err != nil {
					return err
				}
			}
			if column.table == "share_user_sites" && column.name == "sort_order" {
				if _, err := conn.ExecContext(ctx, `UPDATE share_user_sites SET sort_order = COALESCE((SELECT s.sort_order FROM sites s WHERE s.id = share_user_sites.site_id), site_id)`); err != nil {
					return err
				}
			}
		}
	}
	if _, err := conn.ExecContext(ctx, "UPDATE share_users SET portal_token=lower(hex(randomblob(16))) WHERE portal_token=''"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "CREATE UNIQUE INDEX IF NOT EXISTS idx_share_users_portal ON share_users(portal_token) WHERE portal_token <> ''"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "UPDATE share_users SET danmaku_token=lower(hex(randomblob(16))) WHERE danmaku_token=''"); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "CREATE UNIQUE INDEX IF NOT EXISTS idx_share_users_danmaku ON share_users(danmaku_token) WHERE danmaku_token <> ''"); err != nil {
		return err
	}
	_, err := conn.ExecContext(ctx, "CREATE UNIQUE INDEX IF NOT EXISTS idx_share_users_route_prefix ON share_users(route_prefix) WHERE route_prefix <> ''")
	return err
}

func newSharePortalToken() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

// shareResetPeriod names the traffic cycle that contains now for a monthly
// reset on day (1–28): the cycle starts on that day of the month.
func shareResetPeriod(now time.Time, day int) (string, time.Time) {
	if day < 1 || day > 28 {
		return "", time.Time{}
	}
	start := time.Date(now.Year(), now.Month(), day, 0, 0, 0, 0, now.Location())
	if now.Before(start) {
		start = start.AddDate(0, -1, 0)
	}
	return start.Format("2006-01-02"), start.AddDate(0, 1, 0)
}

func (d *DB) shareLocation() *time.Location {
	settings := d.currentSystemSettings()
	return timezoneLocationByName(settings.ScheduleTimezoneName, settings.ScheduleTimezone)
}

// ---------------------------------------------------------------------------
// Runtime state

const directStreamNodeLabel = "直连"

var (
	shareStreamIdleTimeout      = 25 * time.Second
	sharePlayingIdleTimeout     = 90 * time.Second
	sharePausedConcurrencyGrace = 150 * time.Second
	shareDrainSweepInterval     = 5 * time.Second
	// shareLiveNodeNameMaxAge bounds how long a recorded playback node
	// may be shown as the current node. Node observations are
	// last-write-wins with no timestamp and no persistence, so an
	// observation older than this is hidden instead of shown stale.
	shareLiveNodeNameMaxAge = 5 * time.Minute
)

// shareLiveDebugEnabled gates live-session diagnostic logs (node
// attribution + playback-title tracing). Off by default; enable with
// SHARE_LIVE_DEBUG=1. Logs carry only a token-hash prefix, never a
// full token or any credential.
var shareLiveDebugEnabled = envBool("SHARE_LIVE_DEBUG")

func logShareLiveDebugf(format string, args ...any) {
	if shareLiveDebugEnabled {
		log.Printf("[live-debug] "+format, args...)
	}
}

func shortShareTokenHash(tokenHash string) string {
	if len(tokenHash) > 8 {
		return tokenHash[:8]
	}
	return tokenHash
}

type shareSessionActivity struct {
	activeStreams      int
	activeStreamsSince time.Time
	playing            bool
	// playingSince marks the start of the current watching episode
	// (wall clock). The dashboard shows elapsed time from here, not
	// the media position: seeks must not move it. Stamped once on the
	// false->true transition of playing, cleared on stop.
	playingSince                 time.Time
	lastPlaybackAt               time.Time
	pausedSince                  time.Time
	lastNodeID                   int64
	hasNode                      bool
	lastNodeName                 string
	lastNodeAt                   time.Time
	draining                     bool
	drainingSince                time.Time
	mediaTitle                   sharePlaybackTitleState
	rate                         shareSessionRateTracker
	edgeFullRequests             int
	edgeFullStops                int
	edgeFullIdle                 chan struct{}
	edgeFullSockets              map[*http.Request]edgeFullSocket
	edgeFullStopped              bool
	edgeFullStopUnconfirmedUntil time.Time
}

func (a *shareSessionActivity) isWatching(now time.Time) bool {
	if a == nil {
		return false
	}
	if a.activeStreams > 0 {
		return true
	}
	if a.playing && !a.lastPlaybackAt.IsZero() && now.Sub(a.lastPlaybackAt) < sharePlayingIdleTimeout {
		return true
	}
	if !a.lastPlaybackAt.IsZero() && now.Sub(a.lastPlaybackAt) < shareStreamIdleTimeout {
		return true
	}
	return false
}

// freshNodeName returns the node this session was last observed playing
// on, and whether that observation is still fresh enough to display.
// Display-time recomputation (selectNodeForSessionDispatch) cannot fix a
// stale name: it honours session stickiness, i.e. it reads back the same
// recorded node while the session is watching. Expiry is the honest fix:
// a node nobody has confirmed recently is shown as unknown, not guessed.
func (a *shareSessionActivity) freshNodeName(now time.Time) (string, bool) {
	if a == nil || a.lastNodeName == "" || a.lastNodeAt.IsZero() || now.Sub(a.lastNodeAt) > shareLiveNodeNameMaxAge {
		return "", false
	}
	return a.lastNodeName, true
}

// markPlayingStarted flips playing on and stamps the episode start once.
// Progress heartbeats and seeks call this repeatedly; only the
// false->true transition moves playingSince, so the dashboard elapsed
// time keeps counting from the real start.
func (a *shareSessionActivity) markPlayingStarted(now time.Time) {
	if a == nil {
		return
	}
	if !a.playing {
		a.playingSince = now
	}
	a.playing = true
}

// isConsumingConcurrencySlot reports whether this session should count toward
// concurrent playback limits. A session paused continuously beyond
// sharePausedConcurrencyGrace with no active media transfer releases its slot
// so idle paused players (such as SenPlayer sending IsPaused:true heartbeats)
// do not block other viewers.
func (a *shareSessionActivity) isConsumingConcurrencySlot(now time.Time) bool {
	if !a.isWatching(now) {
		return false
	}
	if a.activeStreams > 0 {
		return true
	}
	if !a.pausedSince.IsZero() && now.Sub(a.pausedSince) >= sharePausedConcurrencyGrace {
		return false
	}
	return true
}

type shareSessionEntry struct {
	loginGeneration      uint64
	userID               int64
	siteID               int64
	siteAccountID        int64
	egressNodeID         int64
	clientToken          string
	upstreamToken        string
	clientUID            string
	upstreamUID          string
	deviceID             string
	deviceName           string
	clientName           string
	clientIP             string
	ispGroup             string
	lastHandoffAt        time.Time
	balanceOrderRevision int64
	edgeOrderRecovery    int
	edgeOrderAttempt     edgeOrderAttempt
	edgeOrderRetryAt     time.Time
	lastSiteSwitchAt     time.Time
}

type shareUserState struct {
	id int64
	// The fields below are guarded by shareUserRuntime.mu.
	username             string
	passwordHash         string
	routePrefix          string
	enabled              bool
	expiresAt            time.Time
	quota                int64
	persistedUsed        int64
	lastWatchedMS        int64
	savedLastWatchedMS   int64
	maxDevices           int
	maxConcurrentStreams int
	speedLimit           int               // Mbps, 0 = unlimited
	limiter              *shareRateLimiter // nil when unlimited
	resetDay             int
	resetPeriod          string
	siteOrder            []int64         // ordered site IDs (first enabled = active site)
	sites                map[int64]int64 // site ID -> preferred site_account ID (0 = first usable)
	switchEpoch          uint32          // rotates on primary site change so clients clear stale local favorite cache

	pending atomic.Int64 // bytes metered but not yet written to share_users.traffic_used
}

type selectorCacheEntry struct {
	siteID    int64
	expiresAt time.Time
}

type shareUserRuntime struct {
	db *DB
	pm *ProxyManager

	// Serialize persisted session changes with reload's snapshot and publication.
	// A handoff takes its per-session lock first, then sessionStoreMu, then mu.
	sessionStoreMu  sync.Mutex
	loginGeneration uint64 // guarded by mu

	mu                  sync.RWMutex
	users               map[int64]*shareUserState
	byName              map[string]int64
	byRoute             map[string]int64 // normalized route prefix (e.g. "/ws") -> user ID
	sessions            map[string]shareSessionEntry
	revoked             map[string]int64 // token hash -> site ID
	lastSeen            map[string]time.Time
	dirtyClientIP       map[string]string
	activity            map[string]*shareSessionActivity
	playbackTitleSlots  chan struct{}
	drainTimer          *time.Timer
	revoking            map[int64]bool
	inflightLoginTokens map[string]int
	flushMu             sync.Mutex

	handoffMu            sync.Mutex
	handoffLocks         map[string]*sync.Mutex
	loginTokenLockShards [64]sync.Mutex

	capMu         sync.Mutex
	capabilities  map[string]shareCapabilityOwner
	selectorMu    sync.Mutex
	selectorCache map[string]selectorCacheEntry
	loadError     error
	loadedOnce    bool // guarded by mu
	accountRR     atomic.Uint64

	// loginLimiter throttles share-login credential failures by both
	// client IP and account (site+username): IP-only limiting is
	// bypassed by distributed guessing against one account, and
	// account-only limiting would let one IP spray many accounts.
	loginLimiter     *loginRateLimiter
	loginLimiterOnce sync.Once
}

func (rt *shareUserRuntime) shareLoginLimiter() *loginRateLimiter {
	rt.loginLimiterOnce.Do(func() {
		if rt.loginLimiter == nil {
			rt.loginLimiter = newLoginRateLimiter()
		}
	})
	return rt.loginLimiter
}

func newShareUserRuntime(db *DB, pm *ProxyManager) *shareUserRuntime {
	rt := &shareUserRuntime{
		db:                  db,
		pm:                  pm,
		users:               make(map[int64]*shareUserState),
		byName:              make(map[string]int64),
		byRoute:             make(map[string]int64),
		sessions:            make(map[string]shareSessionEntry),
		revoked:             make(map[string]int64),
		lastSeen:            make(map[string]time.Time),
		dirtyClientIP:       make(map[string]string),
		activity:            make(map[string]*shareSessionActivity),
		playbackTitleSlots:  make(chan struct{}, playbackTitleLookupSlots),
		revoking:            make(map[int64]bool),
		inflightLoginTokens: make(map[string]int),
		handoffLocks:        make(map[string]*sync.Mutex),
		selectorCache:       make(map[string]selectorCacheEntry),
	}
	if db != nil {
		if err := db.syncAllSitesShareUsers(); err != nil {
			log.Printf("share users: syncAllSitesShareUsers: %v", err)
		}
		if err := rt.reload(); err != nil {
			rt.loadError = err
			log.Printf("share users: initial load failed: %v", err)
			go rt.retryShareInitialLoad()
		}
	}
	return rt
}

func (rt *shareUserRuntime) retryShareInitialLoad() {
	backoff := 5 * time.Second
	for {
		time.Sleep(backoff)
		if err := rt.reload(); err != nil {
			rt.mu.Lock()
			rt.loadError = err
			rt.mu.Unlock()
			log.Printf("share users: initial load retry failed: %v", err)
			backoff *= 2
			if backoff > 60*time.Second {
				backoff = 60 * time.Second
			}
			continue
		}
		rt.mu.Lock()
		rt.loadError = nil
		rt.loadedOnce = true
		rt.mu.Unlock()
		log.Printf("share users: initial load succeeded after retry")
		return
	}
}

func (rt *shareUserRuntime) shareLoadBlocked() bool {
	if rt == nil {
		return true
	}
	rt.mu.RLock()
	blocked := rt.loadError != nil && !rt.loadedOnce
	rt.mu.RUnlock()
	return blocked
}

func shareTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func asciiLowerShareName(s string) string {
	hasUpper := false
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			hasUpper = true
			break
		}
	}
	if !hasUpper {
		return s
	}
	b := []byte(s)
	for i := 0; i < len(b); i++ {
		if b[i] >= 'A' && b[i] <= 'Z' {
			b[i] += 'a' - 'A'
		}
	}
	return string(b)
}

func (d *DB) shareExpiryTime(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	parsed, err := d.parseSiteAccountExpiry(value)
	if err != nil {
		// An unreadable expiry fails closed: treat it as already expired.
		return time.Unix(1, 0)
	}
	if len(value) == len("2006-01-02") {
		// A date-only expiry stays valid through the whole day.
		parsed = parsed.AddDate(0, 0, 1)
	}
	return parsed
}

// reload refreshes users, site assignments and sessions from the database.
// Existing *shareUserState values are updated in place so in-flight traffic
// meters keep pointing at the live record.
func (rt *shareUserRuntime) reload() error {
	if rt == nil || rt.db == nil {
		return nil
	}
	rt.sessionStoreMu.Lock()
	defer rt.sessionStoreMu.Unlock()
	type row struct {
		id                                         int64
		username, hash, routePrefix, expires       string
		enabled                                    bool
		quota, used                                int64
		lastWatchedMS                              int64
		maxDevices, maxConcurrentStreams, resetDay int
		speedLimit                                 int
		resetPeriod                                string
	}
	rows, err := rt.db.db.Query(`SELECT id, username, password_hash, route_prefix, enabled, expires_at, traffic_quota, traffic_used, max_devices, max_concurrent_streams, traffic_reset_day, traffic_reset_period, speed_limit, last_watched_at_ms FROM share_users`)
	if err != nil {
		return err
	}
	var loaded []row
	for rows.Next() {
		var item row
		var enabled int
		if err := rows.Scan(&item.id, &item.username, &item.hash, &item.routePrefix, &enabled, &item.expires, &item.quota, &item.used, &item.maxDevices, &item.maxConcurrentStreams, &item.resetDay, &item.resetPeriod, &item.speedLimit, &item.lastWatchedMS); err != nil {
			rows.Close()
			return err
		}
		item.enabled = enabled != 0
		loaded = append(loaded, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	siteRows, err := rt.db.db.Query(`SELECT a.share_user_id, a.site_id, a.site_account_id FROM share_user_sites a LEFT JOIN sites s ON s.id=a.site_id ORDER BY a.share_user_id, a.sort_order, COALESCE(s.sort_order, a.site_id), a.site_id`)
	if err != nil {
		return err
	}
	assignments := make(map[int64]map[int64]int64)
	siteOrders := make(map[int64][]int64)
	for siteRows.Next() {
		var userID, siteID, accountID int64
		if err := siteRows.Scan(&userID, &siteID, &accountID); err != nil {
			siteRows.Close()
			return err
		}
		if assignments[userID] == nil {
			assignments[userID] = make(map[int64]int64)
		}
		assignments[userID][siteID] = accountID
		siteOrders[userID] = append(siteOrders[userID], siteID)
	}
	if err := siteRows.Err(); err != nil {
		siteRows.Close()
		return err
	}
	siteRows.Close()

	sessionRows, err := rt.db.db.Query(`SELECT token_hash, share_user_id, site_id, site_account_id, egress_node_id, token_ciphertext, upstream_token_ciphertext, client_user_id, upstream_user_id, device_id, device_name, client, client_ip, balance_order_revision, edge_order_recovery, edge_order_attempt FROM share_user_sessions`)
	if err != nil {
		return err
	}
	sessions := make(map[string]shareSessionEntry)
	var badHashes []struct {
		hash   string
		siteID int64
	}
	for sessionRows.Next() {
		var hash, tokenCipher, upTokenCipher, orderAttempt string
		var entry shareSessionEntry
		if err := sessionRows.Scan(&hash, &entry.userID, &entry.siteID, &entry.siteAccountID, &entry.egressNodeID, &tokenCipher, &upTokenCipher, &entry.clientUID, &entry.upstreamUID, &entry.deviceID, &entry.deviceName, &entry.clientName, &entry.clientIP, &entry.balanceOrderRevision, &entry.edgeOrderRecovery, &orderAttempt); err != nil {
			sessionRows.Close()
			return err
		}
		if orderAttempt != "" {
			if err := json.Unmarshal([]byte(orderAttempt), &entry.edgeOrderAttempt); err != nil {
				log.Printf("share users: load edge order transition for user %d: %v", entry.userID, err)
				badHashes = append(badHashes, struct {
					hash   string
					siteID int64
				}{hash, entry.siteID})
				continue
			}
		}
		if entry.clientUID == "" && entry.upstreamUID != "" {
			entry.clientUID = entry.upstreamUID
		}
		if tokenCipher != "" {
			plain, decErr := decryptSiteAccountSecret(tokenCipher)
			if decErr == nil {
				entry.clientToken = plain
				entry.upstreamToken = plain
			} else {
				log.Printf("share users: decrypt token cipher for user %d session %.8s: %v", entry.userID, hash, decErr)
			}
		}
		if upTokenCipher != "" {
			plain, decErr := decryptSiteAccountSecret(upTokenCipher)
			if decErr == nil && plain != "" {
				entry.upstreamToken = plain
			} else if decErr != nil {
				log.Printf("share users: decrypt upstream token cipher for user %d session %.8s: %v", entry.userID, hash, decErr)
			}
		}
		if rt.pm != nil && rt.pm.edges != nil && entry.clientIP != "" {
			entry.ispGroup = rt.pm.edges.lookupISPGroup(entry.clientIP)
		}
		sessions[hash] = entry
	}
	if err := sessionRows.Err(); err != nil {
		sessionRows.Close()
		return err
	}
	sessionRows.Close()

	revokedRows, err := rt.db.db.Query(`SELECT token_hash, site_id FROM share_revoked_tokens`)
	if err != nil {
		return err
	}
	revoked := make(map[string]int64)
	for revokedRows.Next() {
		var hash string
		var siteID int64
		if err := revokedRows.Scan(&hash, &siteID); err != nil {
			revokedRows.Close()
			return err
		}
		revoked[hash] = siteID
	}
	if err := revokedRows.Err(); err != nil {
		revokedRows.Close()
		return err
	}
	revokedRows.Close()

	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.revoked = revoked
	seen := make(map[int64]bool, len(loaded))
	byName := make(map[string]int64, len(loaded))
	byRoute := make(map[string]int64, len(loaded))
	for _, item := range loaded {
		seen[item.id] = true
		state := rt.users[item.id]
		var prevFirstSite int64
		if state == nil {
			state = &shareUserState{id: item.id, switchEpoch: nextInPlayerSwitchEpoch(0)}
			rt.users[item.id] = state
		} else if len(state.siteOrder) > 0 {
			prevFirstSite = state.siteOrder[0]
		}
		state.username = item.username
		state.passwordHash = item.hash
		state.routePrefix = item.routePrefix
		state.enabled = item.enabled
		state.expiresAt = rt.db.shareExpiryTime(item.expires)
		state.quota = item.quota
		state.persistedUsed = item.used
		state.lastWatchedMS = max(state.lastWatchedMS, item.lastWatchedMS)
		state.savedLastWatchedMS = max(state.savedLastWatchedMS, item.lastWatchedMS)
		state.maxDevices = item.maxDevices
		state.maxConcurrentStreams = item.maxConcurrentStreams
		state.speedLimit = item.speedLimit
		if item.speedLimit > 0 {
			if state.limiter == nil {
				state.limiter = &shareRateLimiter{}
			}
			state.limiter.setRate(item.speedLimit)
		} else {
			state.limiter = nil
		}
		state.resetDay = item.resetDay
		state.resetPeriod = item.resetPeriod
		state.siteOrder = siteOrders[item.id]
		if len(state.siteOrder) > 0 && prevFirstSite > 0 && state.siteOrder[0] != prevFirstSite {
			state.switchEpoch = nextInPlayerSwitchEpoch(state.switchEpoch)
		} else if state.switchEpoch == 0 {
			state.switchEpoch = nextInPlayerSwitchEpoch(0)
		}
		state.sites = assignments[item.id]
		if state.sites == nil {
			state.sites = map[int64]int64{}
		}
		byName[asciiLowerShareName(item.username)] = item.id
		if item.routePrefix != "" {
			byRoute[item.routePrefix] = item.id
		}
	}
	for id := range rt.users {
		if !seen[id] {
			delete(rt.users, id)
		}
	}
	rt.byName = byName
	rt.byRoute = byRoute
	prevSessions := rt.sessions
	for hash, entry := range sessions {
		if prev, exists := prevSessions[hash]; exists {
			entry.loginGeneration = prev.loginGeneration
			entry.edgeOrderRetryAt = prev.edgeOrderRetryAt
			if !prev.lastHandoffAt.IsZero() {
				entry.lastHandoffAt = prev.lastHandoffAt
			}
			if !prev.lastSiteSwitchAt.IsZero() {
				entry.lastSiteSwitchAt = prev.lastSiteSwitchAt
			}
			if prev.ispGroup != "" && entry.ispGroup == "" {
				entry.ispGroup = prev.ispGroup
			}
			if pendingIP, dirty := rt.dirtyClientIP[hash]; dirty && pendingIP != "" {
				entry.clientIP = pendingIP
			}
			sessions[hash] = entry
		}
	}
	rt.sessions = sessions
	for hash := range rt.lastSeen {
		if _, ok := sessions[hash]; !ok {
			delete(rt.lastSeen, hash)
		}
	}
	for hash := range rt.activity {
		if _, ok := sessions[hash]; !ok {
			delete(rt.activity, hash)
		}
	}
	for hash := range rt.dirtyClientIP {
		if _, ok := sessions[hash]; !ok {
			delete(rt.dirtyClientIP, hash)
		}
	}
	for _, bad := range badHashes {
		rt.revoked[bad.hash] = bad.siteID
	}
	rt.selectorMu.Lock()
	rt.selectorCache = make(map[string]selectorCacheEntry)
	rt.selectorMu.Unlock()
	rt.loadError = nil
	rt.loadedOnce = true
	return nil
}

// blockReasonLocked reports why a share user may not use the proxy right now.
// The caller holds rt.mu (read or write).
func (s *shareUserState) blockReasonLocked(now time.Time) string {
	if s == nil {
		return "missing"
	}
	if !s.enabled {
		return "disabled"
	}
	if !s.expiresAt.IsZero() && !now.Before(s.expiresAt) {
		return "expired"
	}
	if s.quota > 0 && s.persistedUsed+s.pending.Load() >= s.quota {
		return "quota"
	}
	return ""
}

func shareBlockMessage(reason string) string {
	switch reason {
	case "disabled":
		return "分享账号已停用"
	case "expired":
		return "分享账号已过期"
	case "quota":
		return "分享账号流量已用完"
	case "site":
		return "分享账号无权访问此服务器"
	case "account":
		return "服务器暂未配置可用的源站账号"
	default:
		return "分享账号不可用"
	}
}

func writeShareJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	body, _ := json.Marshal(map[string]string{"error": message})
	_, _ = w.Write(body)
}

// ---------------------------------------------------------------------------
// Emby request parsing

func isShareLoginRequest(r *http.Request) bool {
	if r == nil || r.Method != http.MethodPost || r.URL == nil {
		return false
	}
	return strings.HasSuffix(strings.ToLower(strings.TrimRight(r.URL.Path, "/")), "/users/authenticatebyname")
}

func embyAuthorizationAttribute(value, name string) string {
	value = strings.TrimSpace(value)
	offset := 0
	for offset < len(value) && isEmbyAuthToken(value[offset]) {
		offset++
	}
	scheme := value[:offset]
	if !strings.EqualFold(scheme, "MediaBrowser") && !strings.EqualFold(scheme, "Emby") {
		return ""
	}
	attributes, ok := parseEmbyAuthorizationAttributes(value, offset)
	if !ok {
		return ""
	}
	for _, attribute := range attributes {
		if strings.EqualFold(attribute.name, name) {
			return value[attribute.valueStart:attribute.valueEnd]
		}
	}
	return ""
}

func embyRequestAuthorizationAttribute(r *http.Request, name string) string {
	for _, header := range []string{"X-Emby-Authorization", "Authorization"} {
		for _, value := range r.Header.Values(header) {
			if found := embyAuthorizationAttribute(value, name); found != "" {
				return found
			}
		}
	}
	return ""
}

// embyRequestTokens returns every access token candidate the request carries.
func embyRequestTokens(r *http.Request) []string {
	if r == nil {
		return nil
	}
	tokens := make([]string, 0, 2)
	add := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" || len(value) > 512 {
			return
		}
		for _, existing := range tokens {
			if existing == value {
				return
			}
		}
		tokens = append(tokens, value)
	}
	add(r.Header.Get("X-Emby-Token"))
	add(r.Header.Get("X-MediaBrowser-Token"))
	add(embyRequestAuthorizationAttribute(r, "Token"))
	if r.URL != nil && r.URL.RawQuery != "" {
		for key, values := range r.URL.Query() {
			switch strings.ToLower(key) {
			case "api_key", "apikey", "x-emby-token", "x-mediabrowser-token":
				for _, value := range values {
					add(value)
				}
			}
		}
	}
	return tokens
}

type shareLoginBody struct {
	json     map[string]any
	form     url.Values
	username string
	password string
}

func parseShareLoginBody(contentType string, body []byte) (*shareLoginBody, bool) {
	trimmed := bytes.TrimSpace(body)
	if strings.Contains(strings.ToLower(contentType), "json") || (len(trimmed) > 0 && trimmed[0] == '{') {
		values := map[string]any{}
		decoder := json.NewDecoder(bytes.NewReader(trimmed))
		decoder.UseNumber()
		if err := decoder.Decode(&values); err != nil {
			return nil, false
		}
		parsed := &shareLoginBody{json: values}
		var fallbackPassword string
		for key, value := range values {
			text, _ := value.(string)
			switch strings.ToLower(key) {
			case "username":
				parsed.username = text
			case "pw":
				parsed.password = text
			case "password":
				fallbackPassword = text
			}
		}
		if parsed.password == "" && fallbackPassword != "" {
			parsed.password = fallbackPassword
		}
		return parsed, true
	}
	form, err := url.ParseQuery(string(trimmed))
	if err != nil {
		return nil, false
	}
	parsed := &shareLoginBody{form: form}
	var fallbackPassword string
	for key, values := range form {
		if len(values) == 0 {
			continue
		}
		switch strings.ToLower(key) {
		case "username":
			parsed.username = values[0]
		case "pw":
			parsed.password = values[0]
		case "password":
			fallbackPassword = values[0]
		}
	}
	if parsed.password == "" && fallbackPassword != "" {
		parsed.password = fallbackPassword
	}
	return parsed, true
}

// rewrite replaces the credentials and drops legacy hashed password fields so
// the upstream only sees the saved account.
func (b *shareLoginBody) rewrite(username, password string) ([]byte, string) {
	if b.json != nil {
		next := make(map[string]any, len(b.json))
		for key, value := range b.json {
			switch strings.ToLower(key) {
			case "username", "pw", "password", "passwordmd5":
				continue
			}
			next[key] = value
		}
		next["Username"] = username
		next["Pw"] = password
		encoded, _ := json.Marshal(next)
		return encoded, "application/json"
	}
	next := url.Values{}
	for key, values := range b.form {
		switch strings.ToLower(key) {
		case "username", "pw", "password", "passwordmd5":
			continue
		}
		next[key] = values
	}
	next.Set("Username", username)
	next.Set("Pw", password)
	return []byte(next.Encode()), "application/x-www-form-urlencoded"
}

type replayBody struct {
	io.Reader
	closer io.Closer
}

func (b *replayBody) Close() error {
	if b.closer == nil {
		return nil
	}
	return b.closer.Close()
}

// ---------------------------------------------------------------------------
// Personal share routes and playback-aware switching

func shareNormalizedPath(r *http.Request) string {
	if r == nil || r.URL == nil {
		return ""
	}
	return strings.ToLower(strings.TrimRight(r.URL.Path, "/"))
}

func isSharePlaybackStartRequest(r *http.Request) bool {
	return r != nil && r.Method == http.MethodPost && strings.HasSuffix(shareNormalizedPath(r), "/sessions/playing")
}

func isSharePlaybackProgressRequest(r *http.Request) bool {
	return r != nil && r.Method == http.MethodPost && strings.HasSuffix(shareNormalizedPath(r), "/sessions/playing/progress")
}

func isSharePlaybackStoppedRequest(r *http.Request) bool {
	return r != nil && r.Method == http.MethodPost && strings.HasSuffix(shareNormalizedPath(r), "/sessions/playing/stopped")
}

func isShareActiveMediaRequest(r *http.Request) bool {
	if r == nil || r.URL == nil || hasUpgradeIntent(r) {
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	path := strings.ToLower(r.URL.Path)
	if strings.Contains(path, "/images/") || strings.Contains(path, "/subtitles/") {
		return false
	}
	return isReservedDynamicRoute(r.URL.Path) || isPlaybackRequest(r.URL.Path) || isPlaybackRedirectEndpoint(r.URL.Path) || isMainVideoStreamRequest(r)
}

func (rt *shareUserRuntime) matchRoutePrefix(requestPath string) (int64, string, bool) {
	if rt == nil {
		return 0, "", false
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	for prefix, userID := range rt.byRoute {
		if ingressPathMatches(requestPath, prefix) || embeddedIngressPathMatches(requestPath, prefix) {
			return userID, prefix, true
		}
	}
	return 0, "", false
}

func (rt *shareUserRuntime) routePrefixUserID(prefix string) (int64, bool) {
	if rt == nil || prefix == "" {
		return 0, false
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	userID, ok := rt.byRoute[prefix]
	return userID, ok
}

// userStateByID returns the loaded share user state for id, or nil.
// NEP Share metering only: personal-route traffic is attributed to the
// route owner for counting purposes. It never grants a session and
// never affects authentication, quotas, or any other enforcement.
func (rt *shareUserRuntime) userStateByID(id int64) *shareUserState {
	if rt == nil || id == 0 {
		return nil
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.users[id]
}

// activeSiteID returns the first operational site in the share user's ordered
// site list, falling back to the first assigned site if ProxyManager is absent.
func (rt *shareUserRuntime) activeSiteID(userID int64) int64 {
	if rt == nil {
		return 0
	}
	rt.mu.RLock()
	state := rt.users[userID]
	var order []int64
	if state != nil && len(state.siteOrder) > 0 {
		order = append([]int64(nil), state.siteOrder...)
	}
	rt.mu.RUnlock()
	for _, siteID := range order {
		if rt.pm == nil {
			return siteID
		}
		if handler, ok := rt.pm.SiteHandler(siteID); ok && handler != nil {
			return siteID
		}
	}
	return 0
}

// matchRouteSiteSelector resolves a route selector segment to one of the
// user's assigned sites. Path-prefix selectors are matched first;
// host-ingress site names (lowercased) second, so a path prefix always
// wins when a name collides with it. Returns 0 when nothing matches.
// The segment right after /emby/ is usually an Emby API route (System,
// Users, Items, ...), never a selector, so those skip the lookup.
func (rt *shareUserRuntime) matchRouteSiteSelector(userID int64, segment string) int64 {
	if rt == nil || userID == 0 || segment == "" || rt.db == nil {
		return 0
	}
	if isKnownMediaApplicationRoute("/" + segment) {
		return 0
	}
	key := fmt.Sprintf("%d|%s", userID, strings.ToLower(segment))
	rt.selectorMu.Lock()
	if entry, ok := rt.selectorCache[key]; ok && time.Now().Before(entry.expiresAt) {
		rt.selectorMu.Unlock()
		return entry.siteID
	}
	rt.selectorMu.Unlock()

	rt.mu.RLock()
	state := rt.users[userID]
	var order []int64
	if state != nil && len(state.siteOrder) > 0 {
		order = append([]int64(nil), state.siteOrder...)
	}
	rt.mu.RUnlock()
	if len(order) == 0 {
		rt.storeSelectorCache(key, 0)
		return 0
	}
	sites := make([]Site, 0, len(order))
	for _, siteID := range order {
		site, err := rt.db.GetSite(siteID)
		if err != nil || site == nil {
			continue
		}
		sites = append(sites, *site)
	}
	// Pass 1: path-prefix selectors.
	for _, site := range sites {
		if prefix := strings.Trim(strings.TrimSpace(site.PathPrefix), "/"); prefix != "" && strings.EqualFold(prefix, segment) {
			rt.storeSelectorCache(key, site.ID)
			return site.ID
		}
	}
	// Pass 2: host-ingress site names (lowercased).
	for _, site := range sites {
		if name := strings.ToLower(strings.TrimSpace(site.Name)); name != "" && strings.EqualFold(name, segment) {
			rt.storeSelectorCache(key, site.ID)
			return site.ID
		}
	}
	rt.storeSelectorCache(key, 0)
	return 0
}

func (rt *shareUserRuntime) storeSelectorCache(key string, siteID int64) {
	rt.selectorMu.Lock()
	if rt.selectorCache == nil || len(rt.selectorCache) > 4096 {
		rt.selectorCache = make(map[string]selectorCacheEntry)
	}
	rt.selectorCache[key] = selectorCacheEntry{siteID: siteID, expiresAt: time.Now().Add(30 * time.Second)}
	rt.selectorMu.Unlock()
}

// resolveRouteSiteSelector checks whether a personal-route request targets
// a specific site via /<prefix>/emby/<selector>/... (the route prefix has
// already been stripped from the path by the caller). When the segment
// after /emby/ matches one of the user's sites, the selector segment is
// stripped so upstream only sees /emby/... and the site ID is returned.
// A non-matching segment leaves the request untouched.
func (rt *shareUserRuntime) resolveRouteSiteSelector(userID int64, r *http.Request) (int64, bool) {
	if rt == nil || r == nil || r.URL == nil {
		return 0, false
	}
	path := r.URL.Path
	if len(path) < len("/emby/")+1 || !strings.EqualFold(path[:len("/emby/")], "/emby/") {
		return 0, false
	}
	rest := path[len("/emby/"):]
	segment := rest
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		segment = rest[:i]
	}
	if segment == "" {
		return 0, false
	}
	siteID := rt.matchRouteSiteSelector(userID, segment)
	if siteID == 0 {
		return 0, false
	}
	remainder := rest[len(segment):] // "" or "/..."
	if remainder == "" {
		r.URL.Path = "/emby"
	} else {
		r.URL.Path = "/emby" + remainder
	}
	r.URL.RawPath = ""
	return siteID, true
}

// resolveShareRouteTarget selects which site should serve a request arriving
// on a share user's fixed personal prefix (e.g. /ws). New logins and
// unauthenticated pre-login probes always hit the user's #1 active site; an
// existing session on a previous site continues hitting that old site while it
// is actively finishing a video playback (draining), and otherwise seamlessly
// hands off to the new #1 active site without forcing re-login.
func (rt *shareUserRuntime) resolveShareRouteTarget(userID int64, r *http.Request, clientIP string) (int64, int, string) {
	if rt == nil {
		return 0, http.StatusServiceUnavailable, "服务暂不可用"
	}
	if rt.shareLoadBlocked() {
		return 0, http.StatusServiceUnavailable, "服务暂不可用"
	}
	activeSite := rt.activeSiteID(userID)
	now := time.Now()
	// NEP Share per-server route: /<prefix>/emby/<selector>/... — when the
	// segment after /emby/ matches one of this user's sites, that site
	// serves this request instead of the preferred site. The selector
	// segment is stripped (upstream only sees /emby/...). The login,
	// token, draining and handoff logic below then runs against the
	// selector site exactly as it would against the preferred site, so
	// revocation, blocks and session rules still apply. A non-matching
	// segment leaves activeSite (and the path) untouched.
	if siteID, ok := rt.resolveRouteSiteSelector(userID, r); ok {
		activeSite = siteID
	}
	if isShareLoginRequest(r) {
		if activeSite == 0 {
			return 0, http.StatusServiceUnavailable, "暂无可用服务器"
		}
		return activeSite, 0, ""
	}
	if isReservedDynamicRoute(r.URL.Path) {
		owner, ok := rt.capabilityOwnerInfo(r.URL.Path)
		if !ok || owner.userID != userID {
			return 0, http.StatusUnauthorized, "播放链接已失效，请重新登录"
		}
		rt.mu.RLock()
		state := rt.users[userID]
		reason := state.blockReasonLocked(now)
		var sessionOK bool
		var act *shareSessionActivity
		if owner.tokenHash != "" {
			entry, exists := rt.sessions[owner.tokenHash]
			sessionOK = exists && entry.userID == userID
			act = rt.activity[owner.tokenHash]
		} else {
			sessionOK = true
		}
		rt.mu.RUnlock()
		if reason != "" {
			return 0, http.StatusUnauthorized, shareBlockMessage(reason)
		}
		if !sessionOK {
			return 0, http.StatusUnauthorized, "登录已失效，请重新登录"
		}
		if owner.siteID == activeSite || (act != nil && act.draining && act.isWatching(now)) {
			return owner.siteID, 0, ""
		}
		// Return 404 (not 401) for a stale media capability from an older site so
		// clients keep their saved session token and simply refresh the home library.
		return 0, http.StatusNotFound, "服务器已切换，请返回首页刷新后重新播放"
	}
	for _, token := range embyRequestTokens(r) {
		hash := shareTokenHash(token)
		rt.mu.RLock()
		entry, ok := rt.sessions[hash]
		_, revoked := rt.revoked[hash]
		if !ok && revoked {
			rt.mu.RUnlock()
			return 0, http.StatusUnauthorized, "登录已失效，请重新登录"
		}
		if !ok {
			rt.mu.RUnlock()
			continue
		}
		if entry.userID != userID {
			rt.mu.RUnlock()
			return 0, http.StatusUnauthorized, "此入口仅限对应分享账号使用"
		}
		state := rt.users[userID]
		reason := state.blockReasonLocked(now)
		act := rt.activity[hash]
		drainingAllowed := act != nil && act.draining && (act.isWatching(now) || isSharePlaybackStoppedRequest(r))
		rt.mu.RUnlock()
		if reason != "" {
			if state != nil {
				rt.revokeAsync(userID, 0, reason)
			}
			return 0, http.StatusUnauthorized, shareBlockMessage(reason)
		}
		// Logout always targets the existing share login rather than signing in
		// to the preferred site first. Any live handler can finish a personal
		// route logout if its session's former proxy has already stopped.
		if isShareClientLogoutRequest(r) {
			if handler, ok := rt.pm.SiteHandler(entry.siteID); ok && handler != nil {
				return entry.siteID, 0, ""
			}
			if activeSite > 0 {
				return activeSite, 0, ""
			}
		}
		if entry.siteID == activeSite {
			return entry.siteID, 0, ""
		}
		if drainingAllowed || isInPlayerSiteSwitchRequest(r) || isInPlayerProfileRequest(r) {
			return entry.siteID, 0, ""
		}
		if activeSite == 0 {
			_ = rt.revokeSession(hash, &entry)
			return 0, http.StatusServiceUnavailable, "暂无可用服务器"
		}
		if status, msg := rt.handoffPersonalRouteSite(withShareHandoffClientHeaders(r.Context(), r), hash, activeSite, clientIP); status != 0 {
			return 0, status, msg
		}
		return activeSite, 0, ""
	}
	if activeSite == 0 {
		return 0, http.StatusServiceUnavailable, "暂无可用服务器"
	}
	return activeSite, 0, ""
}

// acquireRequestActivity atomically checks the concurrent stream limit (when
// required) and registers request playback/stream activity under a single
// rt.mu.Lock() acquisition so simultaneous playback starts from different
// devices cannot both bypass a 1-stream cap.
func (rt *shareUserRuntime) acquireRequestActivity(userID int64, tokenHash string, r *http.Request, now time.Time, checkLimit bool) (func(), bool, int) {
	finish, blocked, limit, _ := rt.acquireRequestActivityForSite(userID, tokenHash, Site{}, r, now, checkLimit)
	return finish, blocked, limit
}

func (rt *shareUserRuntime) acquireRequestActivityForSite(userID int64, tokenHash string, site Site, r *http.Request, now time.Time, checkLimit bool) (func(), bool, int, string) {
	noop := func() {}
	if rt == nil || tokenHash == "" {
		return noop, false, 0, ""
	}
	isStart := isSharePlaybackStartRequest(r)
	isProgress := isSharePlaybackProgressRequest(r)
	isStopped := isSharePlaybackStoppedRequest(r)
	isMedia := isShareActiveMediaRequest(r)
	var progressReport playbackTitleReport
	var hasProgressReport bool
	if isProgress {
		progressReport, hasProgressReport = r.Context().Value(playbackTitleReportKey{}).(playbackTitleReport)
	}
	if !isStart && !isProgress && !isStopped && !isMedia {
		return noop, false, 0, ""
	}
	if now.IsZero() {
		now = time.Now()
	}
	rt.mu.Lock()
	existingAct := rt.activity[tokenHash]
	hasExplicitPaused := isProgress && hasProgressReport && progressReport.paused != nil
	// A progress heartbeat without an explicit pause/resume field inherits the
	// session's known paused state instead of passing resume admission while
	// leaving pausedSince set.
	isProgressResume := false
	if isProgress {
		if hasExplicitPaused {
			isProgressResume = !*progressReport.paused
		} else if existingAct == nil || existingAct.pausedSince.IsZero() {
			isProgressResume = true
		}
	}
	needsResumeAdmission := isProgressResume && (existingAct == nil || !existingAct.isConsumingConcurrencySlot(now))
	if checkLimit && userID > 0 && (isMedia || isStart || needsResumeAdmission) {
		if state := rt.users[userID]; state != nil && state.maxConcurrentStreams > 0 {
			otherPlaying := rt.activeStreamCountForUserLocked(userID, tokenHash, now)
			if otherPlaying >= state.maxConcurrentStreams {
				limit := state.maxConcurrentStreams
				rt.mu.Unlock()
				return noop, true, limit, "user"
			}
		}
		if site.ID > 0 && site.MaxConcurrentStreams > 0 {
			otherSitePlaying := rt.activeStreamCountForSiteLocked(site.ID, tokenHash, now)
			if otherSitePlaying >= site.MaxConcurrentStreams {
				limit := site.MaxConcurrentStreams
				rt.mu.Unlock()
				return noop, true, limit, "site"
			}
		}
	}
	act := existingAct
	if act == nil {
		act = &shareSessionActivity{}
		rt.activity[tokenHash] = act
	}
	if isStart || isProgress {
		act.markPlayingStarted(now)
		act.lastPlaybackAt = now
		if site.MainVideoStreamMode == mainVideoStreamModeDirect {
			act.lastNodeName = directStreamNodeLabel
			act.lastNodeAt = now
		}
	}
	if isStart || isMedia {
		act.edgeFullStopped = false
		act.pausedSince = time.Time{}
	}
	if hasExplicitPaused {
		if *progressReport.paused {
			if act.pausedSince.IsZero() {
				act.pausedSince = now
			}
		} else {
			act.pausedSince = time.Time{}
		}
	}
	if isMedia {
		if act.activeStreams == 0 {
			act.activeStreamsSince = now
		}
		act.activeStreams++
		act.lastPlaybackAt = now
		if site.MainVideoStreamMode == mainVideoStreamModeDirect {
			act.lastNodeName = directStreamNodeLabel
			act.lastNodeAt = now
		}
		// No master-name fallback here: an empty lastNodeName means the
		// node is unconfirmed, and stamping the master name as a guess
		// is what made the dashboard claim sessions were on Master
		// while their video actually flowed via an edge node. The name
		// stays blank until an edge playback mark or a traffic batch
		// confirms the node.
	}
	rt.mu.Unlock()
	if !isMedia && !isStopped {
		return noop, false, 0, ""
	}
	return func() {
		revokeNow := false
		rt.mu.Lock()
		act := rt.activity[tokenHash]
		if act != nil {
			if isMedia {
				if act.activeStreams > 0 {
					act.activeStreams--
					if act.activeStreams == 0 {
						act.activeStreamsSince = time.Time{}
					}
				}
				if act.edgeFullStopped && act.activeStreams == 0 {
					act.lastPlaybackAt = time.Time{}
				} else {
					act.lastPlaybackAt = time.Now()
				}
				if act.draining {
					rt.scheduleDrainSweepLocked()
				}
			}
			if isStopped {
				if report, ok := r.Context().Value(playbackTitleReportKey{}).(playbackTitleReport); ok && act.mediaTitle.ignoresStop(report, report.at) {
					rt.mu.Unlock()
					return
				}
				act.playing = false
				act.playingSince = time.Time{}
				act.pausedSince = time.Time{}
				if act.activeStreams == 0 {
					act.lastPlaybackAt = time.Time{}
					act.hasNode = false
					act.lastNodeID = 0
					act.lastNodeName = ""
					act.lastNodeAt = time.Time{}
				}
				if act.draining {
					var canSeamless bool
					if entry, exists := rt.sessions[tokenHash]; exists {
						if st := rt.users[entry.userID]; st != nil && st.routePrefix != "" && len(st.siteOrder) > 0 {
							canSeamless = true
						}
					}
					if canSeamless {
						act.draining = false
						act.drainingSince = time.Time{}
					} else {
						revokeNow = true
					}
				}
			}
		}
		rt.mu.Unlock()
		if revokeNow {
			_ = rt.revokeByHash(tokenHash)
		}
	}, false, 0, ""
}

func (rt *shareUserRuntime) beginRequestActivity(tokenHash string, r *http.Request) func() {
	finish, _, _ := rt.acquireRequestActivity(0, tokenHash, r, time.Now(), false)
	return finish
}

func (rt *shareUserRuntime) scheduleDrainSweepLocked() {
	if rt == nil || rt.drainTimer != nil {
		return
	}
	interval := shareDrainSweepInterval
	if interval <= 0 {
		interval = time.Second
	}
	rt.drainTimer = time.AfterFunc(interval, func() {
		rt.mu.Lock()
		rt.drainTimer = nil
		rt.mu.Unlock()
		rt.sweepDrainingSessions(time.Now())
	})
}

func (rt *shareUserRuntime) sweepDrainingSessions(now time.Time) {
	if rt == nil {
		return
	}
	var toRevoke []string
	hasRemaining := false
	rt.mu.Lock()
	for hash, act := range rt.activity {
		if !act.draining {
			continue
		}
		entry, exists := rt.sessions[hash]
		if !exists {
			delete(rt.activity, hash)
			continue
		}
		if !act.isWatching(now) {
			st := rt.users[entry.userID]
			if st != nil && st.routePrefix != "" && len(st.siteOrder) > 0 {
				act.draining = false
				act.drainingSince = time.Time{}
			} else {
				toRevoke = append(toRevoke, hash)
			}
		} else {
			hasRemaining = true
		}
	}
	if hasRemaining {
		rt.scheduleDrainSweepLocked()
	}
	rt.mu.Unlock()
	for _, hash := range toRevoke {
		_ = rt.revokeByHash(hash)
	}
}

// reconcileSiteSwitch handles switching a share user's active/assigned sites.
// For personal-route accounts with an available active site, idle sessions stay
// alive for seamless cross-site handoff on the next client request (counted in
// seamless) while actively playing sessions drain until playback ends. For
// non-personal-route accounts or forceImmediate, mismatched sessions are
// revoked immediately if idle or drained while watching.
func (rt *shareUserRuntime) reconcileSiteSwitch(userID int64, forceImmediate bool) (revoked int, draining int, seamless int) {
	if rt == nil || rt.db == nil {
		return 0, 0, 0
	}
	sessions, err := rt.listSessions(userID)
	if err != nil {
		return 0, 0, 0
	}
	activeSite := rt.activeSiteID(userID)
	now := time.Now()
	rt.mu.Lock()
	state := rt.users[userID]
	if state == nil {
		rt.mu.Unlock()
		return 0, 0, 0
	}
	hasPersonalRoute := state.routePrefix != ""
	var immediate []shareStoredSession
	for _, session := range sessions {
		_, assigned := state.sites[session.SiteID]
		matchesActive := !hasPersonalRoute || activeSite == 0 || session.SiteID == activeSite
		if assigned && matchesActive {
			if act := rt.activity[session.TokenHash]; act != nil {
				act.draining = false
				act.drainingSince = time.Time{}
			}
			continue
		}
		act := rt.activity[session.TokenHash]
		if !forceImmediate && act != nil && act.isWatching(now) {
			if !act.draining {
				act.draining = true
				act.drainingSince = now
			}
			draining++
			rt.scheduleDrainSweepLocked()
			continue
		}
		if !forceImmediate && hasPersonalRoute && activeSite > 0 {
			if act != nil {
				act.draining = false
				act.drainingSince = time.Time{}
			}
			seamless++
			continue
		}
		immediate = append(immediate, session)
	}
	rt.mu.Unlock()
	for _, session := range immediate {
		if err := rt.revokeOne(session); err == nil {
			revoked++
		}
	}
	return revoked, draining, seamless
}

func (rt *shareUserRuntime) drainingCount(userID int64) int {
	if rt == nil {
		return 0
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	count := 0
	for hash, entry := range rt.sessions {
		if entry.userID != userID {
			continue
		}
		if act := rt.activity[hash]; act != nil && act.draining {
			count++
		}
	}
	return count
}

func (rt *shareUserRuntime) effectiveSpeedLimitMbps(user *shareUserState) int {
	if rt == nil || user == nil {
		return 0
	}
	rt.mu.RLock()
	limit := user.speedLimit
	rt.mu.RUnlock()
	return limit
}

func (rt *shareUserRuntime) markEdgePlayback(tokenHash string, nodeID int64, nodeName string) {
	if rt == nil || tokenHash == "" {
		return
	}
	now := time.Now()
	rt.mu.Lock()
	act := rt.activity[tokenHash]
	if act == nil {
		act = &shareSessionActivity{}
		rt.activity[tokenHash] = act
	}
	act.markPlayingStarted(now)
	act.lastPlaybackAt = now
	act.lastNodeID = nodeID
	act.hasNode = true
	if strings.TrimSpace(nodeName) != "" {
		act.lastNodeName = strings.TrimSpace(nodeName)
		act.lastNodeAt = now
	}
	rt.mu.Unlock()
	logShareLiveDebugf("markEdgePlayback: token=%s node=%d(%s)", shortShareTokenHash(tokenHash), nodeID, strings.TrimSpace(nodeName))
}

func (rt *shareUserRuntime) markMasterPlayback(tokenHash, masterName string) {
	if rt == nil || tokenHash == "" {
		return
	}
	now := time.Now()
	rt.mu.Lock()
	act := rt.activity[tokenHash]
	if act == nil {
		act = &shareSessionActivity{}
		rt.activity[tokenHash] = act
	}
	act.markPlayingStarted(now)
	act.lastPlaybackAt = now
	act.lastNodeID = 0
	act.hasNode = true
	// Deliberately do NOT stamp lastNodeName here. NodeID 0 only means
	// this request was not offloaded to an edge node; it does not
	// confirm the session's video is flowing via Master, and stamping
	// the master name as a guess is what made the dashboard claim
	// sessions were on Master ("通用线路") while their video actually
	// flowed via an edge node. The name stays blank until an edge
	// playback mark or a traffic batch confirms the node.
	rt.mu.Unlock()
	logShareLiveDebugf("markMasterPlayback: hash=%s master=%q (node name left blank, unconfirmed)", shortShareTokenHash(tokenHash), masterName)
}

func (rt *shareUserRuntime) activeWatchingSessionNode(tokenHash string, now time.Time) (int64, bool) {
	if rt == nil || tokenHash == "" {
		return 0, false
	}
	rt.mu.RLock()
	act := rt.activity[tokenHash]
	var nodeID int64
	var ok bool
	if act != nil && act.isWatching(now) && act.hasNode {
		nodeID = act.lastNodeID
		ok = true
	}
	rt.mu.RUnlock()
	return nodeID, ok
}

// activeWatchingCountsByNode counts active watching device sessions globally
// per node ID (0 = Master, >0 = Edge). One watching device counts as 1 stream
// regardless of parallel Range connections opened by clients like Infuse.
func (rt *shareUserRuntime) activeWatchingCountsByNode(now time.Time, excludeTokenHash string) map[int64]int {
	counts := make(map[int64]int)
	if rt == nil {
		return counts
	}
	rt.mu.RLock()
	for hash, act := range rt.activity {
		if hash == excludeTokenHash || act == nil || !act.isWatching(now) {
			continue
		}
		if act.hasNode {
			counts[act.lastNodeID]++
		} else {
			counts[0]++
		}
	}
	rt.mu.RUnlock()
	return counts
}

// sessionEgressNodeID returns the session's bound egress node for
// edge_full sites (0 = master/unbound, -1 = explicitly master). This
// is a routing pin written at login/handoff time, not an observation
// field: direct-mode stream offload decisions are per-request and
// must not be backfilled here, or a later edge_full request/logout
// would be pinned to whatever node happened to serve one stream.
// Observed playback node attribution lives in request_logs.node_id
// and the in-memory activity mark (markEdgePlayback).
func (rt *shareUserRuntime) sessionEgressNodeID(tokenHash string) (int64, bool) {
	if rt == nil || tokenHash == "" {
		return 0, false
	}
	rt.mu.RLock()
	entry, ok := rt.sessions[tokenHash]
	rt.mu.RUnlock()
	if !ok {
		return 0, false
	}
	return entry.egressNodeID, true
}

func (rt *shareUserRuntime) revokeByHash(tokenHash string) error {
	if rt == nil || rt.db == nil || tokenHash == "" {
		return nil
	}
	return rt.revokeSession(tokenHash, nil)
}

// ---------------------------------------------------------------------------
// Proxy interception

type shareUpstreamCandidate struct {
	accountID int64
	username  string
	password  string
}

type shareLoginPending struct {
	rt                   *shareUserRuntime
	user                 *shareUserState
	siteID               int64
	siteName             string
	deviceID             string
	device               string
	client               string
	clientIP             string
	clientHeaders        shareHandoffClientHeaders
	egressNodeID         int64
	balanceOrderRevision int64
	virtualServerID      string
	parsed               *shareLoginBody
	candidates           []shareUpstreamCandidate
	candidateIdx         int
	limiterIPKey         string
	limiterAcctKey       string
}

func (p *shareLoginPending) currentAccountID() int64 {
	if p == nil || p.candidateIdx < 0 || p.candidateIdx >= len(p.candidates) {
		return 0
	}
	return p.candidates[p.candidateIdx].accountID
}

func (p *shareLoginPending) applyCandidate(r *http.Request) {
	if p == nil || p.candidateIdx < 0 || p.candidateIdx >= len(p.candidates) {
		return
	}
	cand := p.candidates[p.candidateIdx]
	body, contentType := p.parsed.rewrite(cand.username, cand.password)
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	r.Header.Set("Content-Type", contentType)
	// The login response is parsed for the access token, so keep it plain.
	r.Header.Set("Accept-Encoding", "identity")
}

func (p *shareLoginPending) advanceCandidate(r *http.Request) bool {
	if p == nil || p.candidateIdx+1 >= len(p.candidates) {
		return false
	}
	p.candidateIdx++
	p.applyCandidate(r)
	return true
}

// intercept runs before a proxied request is forwarded. It returns the request
// to forward, a pending login when the request is a share-user sign-in, the
// share user to meter traffic against, the active session token hash, a finish
// hook for playback tracking, and whether a response was already written.
func (rt *shareUserRuntime) intercept(w http.ResponseWriter, r *http.Request, site Site, clientIP string) (*http.Request, *shareLoginPending, *shareUserState, string, func(), bool) {
	noop := func() {}
	if rt == nil {
		return r, nil, nil, "", noop, false
	}
	if rt.shareLoadBlocked() {
		writeShareJSONError(w, http.StatusServiceUnavailable, "服务暂不可用")
		return r, nil, nil, "", noop, true
	}
	if isShareLoginRequest(r) {
		req, pending, user, handled := rt.interceptLogin(w, r, site, clientIP)
		return req, pending, user, "", noop, handled
	}
	tokens := embyRequestTokens(r)
	now := time.Now()
	for _, token := range tokens {
		hash := shareTokenHash(token)
		rt.mu.RLock()
		entry, ok := rt.sessions[hash]
		_, revoked := rt.revoked[hash]
		if revoked && !(ok && entry.siteID == site.ID) {
			rt.mu.RUnlock()
			writeShareJSONError(w, http.StatusUnauthorized, "登录已失效，请重新登录")
			return r, nil, nil, "", noop, true
		}
		if !ok || entry.siteID != site.ID {
			rt.mu.RUnlock()
			continue
		}
		state := rt.users[entry.userID]
		reason := state.blockReasonLocked(now)
		act := rt.activity[hash]
		draining := act != nil && act.draining
		if reason == "" {
			if _, allowed := state.sites[site.ID]; !allowed {
				if !(draining && (act.isWatching(now) || isSharePlaybackStoppedRequest(r))) {
					reason = "site"
				}
			}
		}
		last := rt.lastSeen[hash]
		prevClientIP := entry.clientIP
		rt.mu.RUnlock()
		if reason != "" {
			if state != nil {
				if reason == "site" {
					_ = rt.revokeSession(hash, &entry)
				} else {
					rt.revokeAsync(entry.userID, 0, reason)
				}
			}
			writeShareJSONError(w, http.StatusUnauthorized, shareBlockMessage(reason))
			return r, nil, nil, "", noop, true
		}
		needTouch := now.Sub(last) >= shareSessionTouchInterval
		needIPUpdate := clientIP != "" && clientIP != prevClientIP
		if needTouch || needIPUpdate {
			rt.mu.Lock()
			if needTouch {
				rt.lastSeen[hash] = now
			}
			if needIPUpdate {
				if cur, exists := rt.sessions[hash]; exists {
					cur.clientIP = clientIP
					rt.sessions[hash] = cur
				}
				if _, exists := rt.dirtyClientIP[hash]; exists || len(rt.dirtyClientIP) < 20000 {
					rt.dirtyClientIP[hash] = clientIP
				}
			}
			rt.mu.Unlock()
		}
		if report, ok := readPlaybackTitleReport(r); ok {
			report.at = now
			r = r.WithContext(context.WithValue(r.Context(), playbackTitleReportKey{}, report))
		}
		if site.EdgeRoutingMode == edgeRoutingModeEdgeFull && site.EdgePinnedNodeID <= 0 {
			return r, nil, state, hash, noop, false
		}
		finish, blocked, limit, scope := rt.acquireRequestActivityForSite(entry.userID, hash, site, r, now, true)
		if blocked {
			msg := shareConcurrentStreamLimitMessage(limit)
			if scope == "site" {
				msg = shareSiteConcurrentStreamLimitMessage(site.Name, limit)
			}
			writeShareJSONError(w, http.StatusTooManyRequests, msg)
			return r, nil, nil, "", noop, true
		}
		return r, nil, state, hash, finish, false
	}
	// Dynamic playback routes carry no Emby token; attribute them through the
	// capability handed to the share user earlier.
	if userID, tokenHash, ok := rt.capabilityOwner(r.URL.Path, site.ID); ok {
		rt.mu.RLock()
		state := rt.users[userID]
		reason := state.blockReasonLocked(now)
		var act *shareSessionActivity
		sessionOK := true
		if tokenHash != "" {
			entry, exists := rt.sessions[tokenHash]
			sessionOK = exists && entry.userID == userID && entry.siteID == site.ID
			act = rt.activity[tokenHash]
		}
		if reason == "" && !sessionOK {
			reason = "revoked"
		}
		if reason == "" {
			if _, allowed := state.sites[site.ID]; !allowed {
				if !(act != nil && act.draining && act.isWatching(now)) {
					reason = "site"
				}
			}
		}
		rt.mu.RUnlock()
		if reason != "" {
			msg := shareBlockMessage(reason)
			if reason == "revoked" {
				msg = "登录已失效，请重新登录"
			}
			writeShareJSONError(w, http.StatusUnauthorized, msg)
			return r, nil, nil, "", noop, true
		}
		if site.EdgeRoutingMode == edgeRoutingModeEdgeFull && site.EdgePinnedNodeID <= 0 && tokenHash != "" {
			return r, nil, state, tokenHash, noop, false
		}
		finish, blocked, limit, scope := rt.acquireRequestActivityForSite(userID, tokenHash, site, r, now, isShareActiveMediaRequest(r))
		if blocked {
			msg := shareConcurrentStreamLimitMessage(limit)
			if scope == "site" {
				msg = shareSiteConcurrentStreamLimitMessage(site.Name, limit)
			}
			writeShareJSONError(w, http.StatusTooManyRequests, msg)
			return r, nil, nil, "", noop, true
		}
		return r, nil, state, tokenHash, finish, false
	}
	return r, nil, nil, "", noop, false
}

func (rt *shareUserRuntime) interceptLogin(w http.ResponseWriter, r *http.Request, site Site, clientIP string) (*http.Request, *shareLoginPending, *shareUserState, bool) {
	// NEP Share: pure reverse proxy with light session registration.
	// The user's own credentials pass straight through to the upstream
	// server, which validates them. No credential swap, no local password
	// check, no block/expiry/device/concurrency enforcement at login.
	// When the upstream login succeeds, the returned access token is
	// registered as a session for the share user that owns this route
	// (personal route) or whose username was used (direct site login),
	// so the panel can see the login. Registration is best effort:
	// if it fails, the login itself still succeeds (see finish()).
	if r.Body == nil {
		return r, nil, nil, false
	}
	original := r.Body
	buffered, err := io.ReadAll(io.LimitReader(original, shareLoginBodyLimit+1))
	restore := func() *http.Request {
		r.Body = &replayBody{Reader: io.MultiReader(bytes.NewReader(buffered), original), closer: original}
		return r
	}
	if err != nil || len(buffered) > shareLoginBodyLimit {
		return restore(), nil, nil, false
	}
	parsed, ok := parseShareLoginBody(r.Header.Get("Content-Type"), buffered)
	if !ok || strings.TrimSpace(parsed.username) == "" {
		return restore(), nil, nil, false
	}
	limiterIPKey := "share-login-ip:" + clientIP
	limiterAcctKey := "share-login-acct:" + strconv.FormatInt(site.ID, 10) + ":" + asciiLowerShareName(strings.TrimSpace(parsed.username))
	{
		now := time.Now()
		limiter := rt.shareLoginLimiter()
		if allowed, retryAfter := limiter.allow(limiterIPKey, now); !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retryAfter.Seconds()))))
			writeShareJSONError(w, http.StatusTooManyRequests, "登录尝试过于频繁，请稍后再试")
			return r, nil, nil, true
		}
		if allowed, retryAfter := limiter.allow(limiterAcctKey, now); !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retryAfter.Seconds()))))
			writeShareJSONError(w, http.StatusTooManyRequests, "登录尝试过于频繁，请稍后再试")
			return r, nil, nil, true
		}
	}
	routeUserID, isPersonalRoute := shareRouteUserFromContext(r.Context())
	var state *shareUserState
	if isPersonalRoute {
		state = rt.userStateByID(routeUserID)
	} else {
		lookup := asciiLowerShareName(strings.TrimSpace(parsed.username))
		rt.mu.RLock()
		userID, known := rt.byName[lookup]
		s := rt.users[userID]
		var assigned bool
		if known && s != nil {
			_, assigned = s.sites[site.ID]
		}
		rt.mu.RUnlock()
		if !known || s == nil || !assigned {
			return restore(), nil, nil, false
		}
		state = s
	}
	if state == nil {
		return restore(), nil, nil, false
	}
	device := firstNonEmptyString(
		embyRequestAuthorizationAttribute(r, "Device"),
		r.Header.Get("X-Emby-Device-Name"),
		queryParamCaseInsensitive(r, "X-Emby-Device-Name"),
	)
	client := firstNonEmptyString(
		embyRequestAuthorizationAttribute(r, "Client"),
		r.Header.Get("X-Emby-Client"),
		queryParamCaseInsensitive(r, "X-Emby-Client"),
	)
	if decoded, err := url.QueryUnescape(device); err == nil {
		device = decoded
	}
	deviceID := firstNonEmptyString(
		embyRequestAuthorizationAttribute(r, "DeviceId"),
		r.Header.Get("X-Emby-Device-Id"),
		queryParamCaseInsensitive(r, "X-Emby-Device-Id"),
	)
	var virtualServerID string
	if isPersonalRoute {
		virtualServerID = rt.personalVirtualServerID(state.id)
	}
	pending := &shareLoginPending{
		rt:              rt,
		user:            state,
		siteID:          site.ID,
		siteName:        site.Name,
		deviceID:        truncateShareText(deviceID, 128),
		device:          truncateShareText(device, 128),
		client:          truncateShareText(client, 128),
		clientIP:        clientIP,
		clientHeaders:   extractShareHandoffClientHeaders(r),
		virtualServerID: virtualServerID,
		parsed:          parsed,
		limiterIPKey:    limiterIPKey,
		limiterAcctKey:  limiterAcctKey,
		// candidates intentionally empty: no credential swap, no
		// failover. The request body is passed through untouched.
	}
	// The login response is captured and decoded for the access token
	// (gzip/identity only), so never let the client's Accept-Encoding
	// reach the origin: a client advertising zstd (e.g. WWPlayer) makes
	// some origins answer Content-Encoding: zstd, which the decoder
	// rejects and the login 502s even though the origin returned 200.
	r.Header.Set("Accept-Encoding", "identity")
	return restore(), pending, state, false
}

func truncateShareText(value string, limit int) string {
	value = strings.TrimSpace(value)
	if limit <= 0 {
		return ""
	}
	if len(value) <= limit {
		return value
	}
	value = value[:limit]
	for !utf8.ValidString(value) && value != "" {
		_, size := utf8.DecodeLastRuneInString(value)
		if size <= 0 {
			break
		}
		value = value[:len(value)-size]
	}
	return value
}

// upstreamCredentialCandidates returns an ordered list of valid upstream
// accounts for a site: if preferredAccount > 0 it is placed first with other
// accounts as failover backups; when preferredAccount == 0 (auto-balance) all
// non-expired accounts are ordered by fewest active sessions with round-robin
// tie-breaking, followed by any expired accounts as last resort.
var errNoSavedSiteAccountCredentials = errors.New("site has no saved account with a password")

func (rt *shareUserRuntime) upstreamCredentialCandidates(siteID, preferredAccount int64) ([]shareUpstreamCandidate, error) {
	accounts, err := rt.db.listSiteAccounts(siteID)
	if err != nil {
		return nil, err
	}
	activeCounts := make(map[int64]int)
	if rows, err := rt.db.db.Query(`SELECT site_account_id, COUNT(*) FROM share_user_sessions WHERE site_id=? AND site_account_id>0 GROUP BY site_account_id`, siteID); err == nil {
		for rows.Next() {
			var accID int64
			var cnt int
			if scanErr := rows.Scan(&accID, &cnt); scanErr != nil {
				log.Printf("share users: active account count scan: %v", scanErr)
				continue
			}
			activeCounts[accID] = cnt
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			log.Printf("share users: active account count rows: %v", rowsErr)
		}
		_ = rows.Close()
	}
	now := time.Now()
	type scoredCandidate struct {
		cand    shareUpstreamCandidate
		expired bool
		active  int
	}
	var preferred *scoredCandidate
	others := make([]scoredCandidate, 0, len(accounts))
	for _, item := range accounts {
		if item.Username == "" || item.PasswordCiphertext == "" {
			continue
		}
		password, decErr := decryptSiteAccountSecret(item.PasswordCiphertext)
		if decErr != nil || password == "" {
			continue
		}
		expired := false
		if exp := rt.db.shareExpiryTime(item.ExpiresAt); !exp.IsZero() && !now.Before(exp) {
			expired = true
		}
		sc := scoredCandidate{
			cand: shareUpstreamCandidate{
				accountID: item.ID,
				username:  item.Username,
				password:  password,
			},
			expired: expired,
			active:  activeCounts[item.ID],
		}
		if preferredAccount > 0 && item.ID == preferredAccount {
			preferred = &sc
		} else {
			others = append(others, sc)
		}
	}
	if len(others) > 1 {
		rr := rt.accountRR.Add(1)
		sort.SliceStable(others, func(i, j int) bool {
			if others[i].expired != others[j].expired {
				return !others[i].expired
			}
			if others[i].active != others[j].active {
				return others[i].active < others[j].active
			}
			return others[i].cand.accountID < others[j].cand.accountID
		})
		// Rotate equal-priority leading accounts so concurrent or zero-session logins spread evenly.
		sameEnd := 1
		for sameEnd < len(others) && others[sameEnd].expired == others[0].expired && others[sameEnd].active == others[0].active {
			sameEnd++
		}
		if sameEnd > 1 {
			shift := int(rr % uint64(sameEnd)) // #nosec G115 -- sameEnd is positive and bounded by len(others).
			if shift > 0 {
				rotated := append([]scoredCandidate{}, others[shift:sameEnd]...)
				rotated = append(rotated, others[:shift]...)
				copy(others[:sameEnd], rotated)
			}
		}
	}
	result := make([]shareUpstreamCandidate, 0, len(others)+1)
	if preferred != nil {
		result = append(result, preferred.cand)
	}
	for _, sc := range others {
		result = append(result, sc.cand)
	}
	if len(result) == 0 {
		return nil, errNoSavedSiteAccountCredentials
	}
	return result, nil
}

// shareLoginCapture buffers the upstream login response so the access token
// can be recorded before the response reaches the client, and headers stay
// isolated until flushed so 401/403/429 account failover never leaks stale headers.
type shareLoginCaptureKey struct{}

type shareLoginCapture struct {
	target      http.ResponseWriter
	headers     http.Header
	status      int
	buffer      bytes.Buffer
	passthrough bool
	overflowed  bool
	timedOut    bool
	wroteHeader bool
}

type shareLoginLimitedBody struct {
	rc      io.ReadCloser
	capture *shareLoginCapture
	limit   int64
	read    int64
	closed  bool
}

func (b *shareLoginLimitedBody) Read(p []byte) (int, error) {
	if b.closed {
		return 0, io.EOF
	}
	remaining := b.limit + 1 - b.read
	if remaining <= 0 {
		b.capture.overflowed = true
		b.closed = true
		_ = b.rc.Close()
		return 0, io.EOF
	}
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := b.rc.Read(p)
	b.read += int64(n)
	if b.read > b.limit {
		b.capture.overflowed = true
		b.closed = true
		_ = b.rc.Close()
		excess := int(b.read - b.limit)
		if excess <= n {
			n -= excess
		}
		return n, io.EOF
	}
	if err != nil && err != io.EOF {
		if errors.Is(err, context.DeadlineExceeded) {
			b.capture.timedOut = true
		}
		b.closed = true
		_ = b.rc.Close()
		return n, io.EOF
	}
	return n, err
}

func (b *shareLoginLimitedBody) Close() error {
	if b.closed {
		return nil
	}
	b.closed = true
	return b.rc.Close()
}

var shareLoginBestEffortTokenRE = regexp.MustCompile(`"(?i:AccessToken)"\s*:\s*"([^"\\\r\n]{8,512})"`)

func extractBestEffortShareLoginToken(body []byte) string {
	match := shareLoginBestEffortTokenRE.FindSubmatch(body)
	if len(match) != 2 {
		return ""
	}
	return strings.TrimSpace(string(match[1]))
}

func newShareLoginCapture(target http.ResponseWriter) *shareLoginCapture {
	return &shareLoginCapture{target: target, headers: make(http.Header)}
}

func (c *shareLoginCapture) Header() http.Header {
	if c.passthrough {
		return c.target.Header()
	}
	return c.headers
}

func (c *shareLoginCapture) copyHeadersToTarget() {
	dst := c.target.Header()
	for k, vals := range c.headers {
		dst[k] = append([]string(nil), vals...)
	}
}

func (c *shareLoginCapture) shouldFailover() bool {
	if c.passthrough || c.overflowed {
		return false
	}
	return c.status == http.StatusUnauthorized || c.status == http.StatusForbidden || c.status == http.StatusTooManyRequests
}

func (c *shareLoginCapture) WriteHeader(status int) {
	if c.wroteHeader {
		return
	}
	c.wroteHeader = true
	c.status = status
}

func (c *shareLoginCapture) Write(b []byte) (int, error) {
	if !c.wroteHeader {
		c.WriteHeader(http.StatusOK)
	}
	if c.passthrough {
		return c.target.Write(b)
	}
	if c.overflowed {
		return len(b), nil
	}
	if c.buffer.Len()+len(b) > shareLoginResponseLimit {
		if c.status == http.StatusOK {
			// Never pass through an oversized 200 OK share-login response; keep up to
			// the limit for best-effort token cleanup and fail closed in finish.
			remaining := shareLoginResponseLimit - c.buffer.Len()
			if remaining > 0 {
				_, _ = c.buffer.Write(b[:remaining])
			}
			c.overflowed = true
			return len(b), nil
		}
		c.passthrough = true
		c.copyHeadersToTarget()
		c.target.WriteHeader(c.status)
		if _, err := c.target.Write(c.buffer.Bytes()); err != nil { // #nosec G705 -- relays the upstream non-200 error response unchanged.
			return 0, err
		}
		c.buffer.Reset()
		return c.target.Write(b)
	}
	return c.buffer.Write(b)
}

// Flush is a no-op while buffering; the whole response is written in finish.
func (c *shareLoginCapture) Flush() {}

func (rt *shareUserRuntime) loginTokenLock(hash string) *sync.Mutex {
	var sum byte
	for i := 0; i < len(hash); i++ {
		sum += hash[i]
	}
	return &rt.loginTokenLockShards[int(sum)%len(rt.loginTokenLockShards)]
}

func (rt *shareUserRuntime) beginInflightLoginToken(token string) func() {
	token = strings.TrimSpace(token)
	if rt == nil || token == "" {
		return func() {}
	}
	hash := shareTokenHash(token)
	rt.mu.Lock()
	if rt.inflightLoginTokens == nil {
		rt.inflightLoginTokens = make(map[string]int)
	}
	rt.inflightLoginTokens[hash]++
	rt.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			rt.mu.Lock()
			if rt.inflightLoginTokens[hash] <= 1 {
				delete(rt.inflightLoginTokens, hash)
			} else {
				rt.inflightLoginTokens[hash]--
			}
			rt.mu.Unlock()
		})
	}
}

func (rt *shareUserRuntime) shouldCleanupFailedLoginTokenLocked(siteID int64, token string) bool {
	token = strings.TrimSpace(token)
	if rt == nil || siteID <= 0 || token == "" {
		return false
	}
	hash := shareTokenHash(token)
	if rt.inflightLoginTokens[hash] > 0 {
		return false
	}
	if existing, ok := rt.sessions[hash]; ok && existing.siteID == siteID {
		return false
	}
	for _, existing := range rt.sessions {
		if existing.siteID != siteID {
			continue
		}
		if existing.upstreamToken == token || existing.clientToken == token {
			return false
		}
	}
	return true
}

func (rt *shareUserRuntime) cleanupFailedShareLoginToken(pending *shareLoginPending, token string) {
	token = strings.TrimSpace(token)
	if rt == nil || pending == nil || token == "" || rt.pm == nil {
		return
	}
	hash := shareTokenHash(token)
	tokLock := rt.loginTokenLock(hash)
	tokLock.Lock()

	rt.sessionStoreMu.Lock()
	rt.mu.RLock()
	canCleanup := rt.shouldCleanupFailedLoginTokenLocked(pending.siteID, token)
	rt.mu.RUnlock()
	rt.sessionStoreMu.Unlock()
	if !canCleanup {
		tokLock.Unlock()
		log.Printf("share login: skip rollback logout for active/inflight token on site #%d", pending.siteID)
		return
	}

	rt.pm.mu.RLock()
	inst := rt.pm.proxies[pending.siteID]
	rt.pm.mu.RUnlock()
	if inst == nil || inst.shareLogout == nil {
		tokLock.Unlock()
		return
	}
	var egressTarget *edgeEgressTarget
	if inst.Site.EdgeRoutingMode == edgeRoutingModeEdgeFull {
		nodeID := inst.Site.EdgePinnedNodeID
		if nodeID <= 0 {
			nodeID = pending.egressNodeID
		}
		if nodeID > 0 {
			if rt.pm.edges == nil {
				tokLock.Unlock()
				log.Printf("[%s] skip rollback logout: bound edge node #%d unavailable", inst.Site.Name, nodeID)
				return
			}
			decision, ok := rt.pm.edges.nodeCleanupDecisionByID(nodeID)
			if !ok {
				tokLock.Unlock()
				log.Printf("[%s] skip rollback logout: bound edge node #%d offline (preventing master IP leak)", inst.Site.Name, nodeID)
				return
			}
			egressTarget = &edgeEgressTarget{
				NodeID:    decision.NodeID,
				NodeName:  decision.NodeName,
				PublicURL: decision.PublicURL,
				Token:     decision.Token,
			}
		}
	}
	logoutCtx := withShareLogoutIdentity(context.Background(), pending.client, pending.device, pending.deviceID)
	if pending.clientHeaders != (shareHandoffClientHeaders{}) {
		logoutCtx = context.WithValue(logoutCtx, shareHandoffClientHeadersKey{}, pending.clientHeaders)
	}
	logout := inst.shareLogout
	siteName := inst.Site.Name
	go func() {
		defer tokLock.Unlock()
		ctx, cancel := context.WithTimeout(logoutCtx, shareLogoutTimeout)
		defer cancel()
		if egressTarget != nil {
			ctx = withEdgeEgressTarget(ctx, *egressTarget)
		}
		if err := logout(ctx, token); err != nil {
			log.Printf("[%s] share login rollback logout failed: %v", siteName, err)
		}
	}()
}

func decodeShareLoginJSONBody(raw []byte, contentEncoding string) ([]byte, error) {
	encoding := strings.ToLower(strings.TrimSpace(contentEncoding))
	switch encoding {
	case "", "identity":
		return raw, nil
	case "gzip":
		gr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		defer gr.Close()
		unpacked, err := io.ReadAll(io.LimitReader(gr, shareLoginResponseLimit+1))
		if err != nil {
			return nil, err
		}
		if len(unpacked) > shareLoginResponseLimit {
			return nil, errors.New("decompressed login response exceeds limit")
		}
		return unpacked, nil
	default:
		return nil, fmt.Errorf("unsupported login response encoding %q", encoding)
	}
}

func (c *shareLoginCapture) finish(pending *shareLoginPending) {
	// Credential failures (upstream 401/403) feed the IP+account login
	// limiter, including the passthrough path where the body already
	// streamed to the client. Upstream 429/5xx are not credential
	// failures and are not counted.
	if pending != nil && (c.status == http.StatusUnauthorized || c.status == http.StatusForbidden) {
		now := time.Now()
		limiter := pending.rt.shareLoginLimiter()
		if pending.limiterIPKey != "" {
			limiter.recordFailure(pending.limiterIPKey, now)
		}
		if pending.limiterAcctKey != "" {
			limiter.recordFailure(pending.limiterAcctKey, now)
		}
	}
	if c.passthrough {
		return
	}
	status := c.status
	if status == 0 {
		status = http.StatusOK
	}
	bodyBytes := c.buffer.Bytes()
	if status == http.StatusOK && pending != nil {
		if c.timedOut {
			log.Printf("share login: upstream 200 response timed out on site #%d", pending.siteID)
			if leakedToken := extractBestEffortShareLoginToken(bodyBytes); leakedToken != "" {
				pending.rt.cleanupFailedShareLoginToken(pending, leakedToken)
			}
			writeShareJSONError(c.target, http.StatusGatewayTimeout, "源站登录响应超时，请稍后重试")
			return
		}
		if c.overflowed {
			log.Printf("share login: upstream 200 response exceeded %d bytes limit on site #%d", shareLoginResponseLimit, pending.siteID)
			if leakedToken := extractBestEffortShareLoginToken(bodyBytes); leakedToken != "" {
				pending.rt.cleanupFailedShareLoginToken(pending, leakedToken)
			}
			writeShareJSONError(c.target, http.StatusBadGateway, "源站登录响应过大，请稍后重试")
			return
		}
		decodedBody, decodeErr := decodeShareLoginJSONBody(bodyBytes, c.headers.Get("Content-Encoding"))
		if decodeErr != nil {
			log.Printf("share login: decode upstream 200 response on site #%d: %v", pending.siteID, decodeErr)
			writeShareJSONError(c.target, http.StatusBadGateway, "源站登录响应异常，请稍后重试")
			return
		}
		var payload struct {
			AccessToken string `json:"AccessToken"`
			User        struct {
				ID string `json:"Id"`
			} `json:"User"`
		}
		if err := json.Unmarshal(decodedBody, &payload); err != nil || strings.TrimSpace(payload.AccessToken) == "" {
			log.Printf("share login: invalid upstream 200 login payload on site #%d: %v", pending.siteID, err)
			if leakedToken := extractBestEffortShareLoginToken(decodedBody); leakedToken != "" {
				pending.rt.cleanupFailedShareLoginToken(pending, leakedToken)
			}
			writeShareJSONError(c.target, http.StatusBadGateway, "源站登录响应异常，请稍后重试")
			return
		}
		token := strings.TrimSpace(payload.AccessToken)
		// Valid upstream login: clear both limiter keys so a user who
		// mistyped a few times is not punished after succeeding.
		limiter := pending.rt.shareLoginLimiter()
		if pending.limiterIPKey != "" {
			limiter.reset(pending.limiterIPKey)
		}
		if pending.limiterAcctKey != "" {
			limiter.reset(pending.limiterAcctKey)
		}
		finishInflight := pending.rt.beginInflightLoginToken(token)
		err := pending.rt.registerSession(pending, token, strings.TrimSpace(payload.User.ID))
		finishInflight()
		if err != nil {
			// Light registration is best effort: the upstream login
			// already succeeded, so never block it (and never log the
			// user out upstream) just because the session could not
			// be recorded. The panel simply won't show this login.
			log.Printf("share login: record session failed (best effort, login continues): %v", err)
		}
		if pending.virtualServerID != "" {
			if rewritten := rewriteShareLoginResponseServerID(decodedBody, pending.virtualServerID); len(rewritten) > 0 {
				bodyBytes = rewritten
				c.headers.Del("Content-Encoding")
				c.headers.Set("Content-Length", strconv.Itoa(len(bodyBytes)))
			}
		}
	}
	c.copyHeadersToTarget()
	c.target.WriteHeader(status)
	_, _ = c.target.Write(bodyBytes) // #nosec G705 -- relays the upstream Emby login response unchanged except normalized virtual ServerId.
}

func (rt *shareUserRuntime) registerSession(pending *shareLoginPending, token string, upstreamUIDs ...string) error {
	upstreamUID := ""
	if len(upstreamUIDs) > 0 {
		upstreamUID = strings.TrimSpace(upstreamUIDs[0])
	}
	ciphertext, err := encryptSiteAccountSecret(token)
	if err != nil {
		return err
	}
	hash := shareTokenHash(token)
	accountID := pending.currentAccountID()
	ispGroup := ""
	if rt.pm != nil && rt.pm.edges != nil && pending.clientIP != "" {
		ispGroup = rt.pm.edges.lookupISPGroup(pending.clientIP)
	}
	tokLock := rt.loginTokenLock(hash)
	tokLock.Lock()
	rt.sessionStoreMu.Lock()
	if err := rt.persistRegisteredSession(pending, hash, ciphertext, upstreamUID); err != nil {
		rt.sessionStoreMu.Unlock()
		tokLock.Unlock()
		return err
	}
	rt.mu.Lock()
	delete(rt.revoked, hash)
	delete(rt.dirtyClientIP, hash)
	rt.loginGeneration++
	rt.sessions[hash] = shareSessionEntry{
		loginGeneration:      rt.loginGeneration,
		userID:               pending.user.id,
		siteID:               pending.siteID,
		siteAccountID:        accountID,
		egressNodeID:         pending.egressNodeID,
		clientToken:          token,
		upstreamToken:        token,
		clientUID:            upstreamUID,
		upstreamUID:          upstreamUID,
		deviceID:             pending.deviceID,
		deviceName:           pending.device,
		clientName:           pending.client,
		clientIP:             pending.clientIP,
		ispGroup:             ispGroup,
		balanceOrderRevision: pending.balanceOrderRevision,
	}
	rt.lastSeen[hash] = time.Now()
	if act := rt.activity[hash]; act != nil {
		act.draining = false
		act.drainingSince = time.Time{}
	}
	rt.mu.Unlock()
	rt.sessionStoreMu.Unlock()
	tokLock.Unlock()
	// NEP Share light registration: no device count limit, but a
	// re-login from the same device replaces that device's older
	// session on the same site, so one device cannot pile up a
	// session per login. Best effort like the registration itself:
	// the upstream login already succeeded, so a failure here must
	// not block it. maxDevices 0 keeps the count limit disabled.
	if err := rt.enforceDeviceLimit(pending.user.id, pending.siteID, hash, pending.deviceID, 0); err != nil {
		log.Printf("share login: replace stale same-device session failed (best effort): %v", err)
	}
	return nil
}

// persistRegisteredSession is called with sessionStoreMu held.
func (rt *shareUserRuntime) persistRegisteredSession(pending *shareLoginPending, hash, ciphertext, upstreamUID string) error {
	tx, err := rt.db.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO share_user_sessions(token_hash, share_user_id, site_id, site_account_id, egress_node_id, token_ciphertext, upstream_token_ciphertext, client_user_id, upstream_user_id, device_id, device_name, client, client_ip, balance_order_revision) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(token_hash) DO UPDATE SET share_user_id=excluded.share_user_id, site_id=excluded.site_id, site_account_id=excluded.site_account_id, egress_node_id=excluded.egress_node_id, token_ciphertext=excluded.token_ciphertext, upstream_token_ciphertext=excluded.upstream_token_ciphertext, client_user_id=excluded.client_user_id, upstream_user_id=excluded.upstream_user_id, device_id=excluded.device_id, device_name=excluded.device_name, client=excluded.client, client_ip=excluded.client_ip, balance_order_revision=excluded.balance_order_revision, edge_order_recovery=0, edge_order_attempt='', last_seen_at=CURRENT_TIMESTAMP`,
		hash, pending.user.id, pending.siteID, pending.currentAccountID(), pending.egressNodeID, ciphertext, "", upstreamUID, upstreamUID, pending.deviceID, pending.device, pending.client, pending.clientIP, pending.balanceOrderRevision); err != nil {
		return err
	}
	// Upstreams may hand the same token back to a device that signs in again.
	if _, err := tx.Exec(`DELETE FROM share_revoked_tokens WHERE token_hash=?`, hash); err != nil {
		return err
	}
	return tx.Commit()
}

// enforceDeviceLimit drops the older token of a device that signed in again
// and, when maxDevices > 0, signs out the least recently active devices so the
// user keeps at most maxDevices. A device is identified by its Emby DeviceId,
// or by its token when the client sent none; all of a device's sessions (one
// per site) count once.
func (rt *shareUserRuntime) enforceDeviceLimit(userID, siteID int64, keepHash, deviceID string, maxDevices int) error {
	sessions, err := rt.listSessions(userID)
	if err != nil {
		return err
	}
	rt.mu.RLock()
	for i := range sessions {
		if at, ok := rt.lastSeen[sessions[i].TokenHash]; ok {
			sessions[i].lastSeen = at
		}
	}
	rt.mu.RUnlock()
	key := func(session shareStoredSession) string {
		if session.DeviceID != "" {
			return "d:" + session.DeviceID
		}
		return "t:" + session.TokenHash
	}
	keepKey := "t:" + keepHash
	if deviceID != "" {
		keepKey = "d:" + deviceID
	}
	var stale []shareStoredSession
	groups := make(map[string][]shareStoredSession)
	latest := make(map[string]time.Time)
	for _, session := range sessions {
		if session.TokenHash == keepHash {
			continue
		}
		k := key(session)
		if k == keepKey && (session.SiteID == siteID || session.Draining) {
			stale = append(stale, session)
			continue
		}
		groups[k] = append(groups[k], session)
		if session.lastSeen.After(latest[k]) {
			latest[k] = session.lastSeen
		}
	}
	for _, session := range stale {
		if err := rt.revokeOneSkipLogoutIfWatching(session); err != nil {
			return err
		}
	}
	if maxDevices <= 0 {
		return nil
	}
	others := make([]string, 0, len(groups))
	for k := range groups {
		if k != keepKey {
			others = append(others, k)
		}
	}
	allowed := maxDevices
	if keepHash != "" {
		allowed-- // the device that just signed in always stays
	}
	if len(others) <= allowed {
		return nil
	}
	sort.Slice(others, func(i, j int) bool { return latest[others[i]].After(latest[others[j]]) })
	for _, k := range others[allowed:] {
		for _, session := range groups[k] {
			if err := rt.revokeOne(session); err != nil {
				return err
			}
		}
	}
	return nil
}

// deviceCount counts a user's signed-in devices the same way as the limit.
func (rt *shareUserRuntime) deviceCount(userID int64) int {
	sessions, err := rt.listSessions(userID)
	if err != nil {
		return 0
	}
	seen := make(map[string]bool, len(sessions))
	for _, session := range sessions {
		k := "t:" + session.TokenHash
		if session.DeviceID != "" {
			k = "d:" + session.DeviceID
		}
		seen[k] = true
	}
	return len(seen)
}

// runtimeUsed returns metered-but-unflushed traffic for a user, the same
// figure shareUserView folds into TrafficUsed.
func (rt *shareUserRuntime) runtimeUsed(userID int64) (int64, bool) {
	if rt == nil {
		return 0, false
	}
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	state := rt.users[userID]
	if state == nil {
		return 0, false
	}
	return state.persistedUsed + state.pending.Load(), true
}

// shareStaleSessionRetention bounds how long an idle share session stays
// in the database. Sessions untouched for longer are deleted (database row
// and in-memory entry); the upstream token is not logged out, it is simply
// forgotten, so a client that comes back must sign in again.
const shareStaleSessionRetention = 30 * 24 * time.Hour

// pruneStaleSessions deletes share sessions whose last_seen_at is older
// than shareStaleSessionRetention and drops them from the in-memory
// session store. It returns the number of deleted rows.
func (rt *shareUserRuntime) pruneStaleSessions(now time.Time) (int, error) {
	if rt == nil || rt.db == nil {
		return 0, nil
	}
	cutoffTime := now.Add(-shareStaleSessionRetention)
	cutoff := cutoffTime.UTC().Format("2006-01-02 15:04:05")
	tx, err := rt.db.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT token_hash FROM share_user_sessions WHERE last_seen_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	hashes := make([]string, 0)
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			rows.Close()
			return 0, err
		}
		hashes = append(hashes, hash)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	if len(hashes) == 0 {
		return 0, tx.Commit()
	}
	if _, err := tx.Exec(`DELETE FROM share_user_sessions WHERE last_seen_at < ?`, cutoff); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	// Drop the pruned sessions from memory. A hash re-registered after
	// the transaction committed has a fresh lastSeen, so only drop
	// entries that are absent from lastSeen or older than the cutoff.
	rt.sessionStoreMu.Lock()
	rt.mu.Lock()
	for _, hash := range hashes {
		if at, ok := rt.lastSeen[hash]; ok && !at.Before(cutoffTime) {
			continue
		}
		delete(rt.sessions, hash)
		delete(rt.lastSeen, hash)
		delete(rt.dirtyClientIP, hash)
		delete(rt.activity, hash)
	}
	rt.mu.Unlock()
	rt.sessionStoreMu.Unlock()
	rt.handoffMu.Lock()
	for _, hash := range hashes {
		delete(rt.handoffLocks, hash)
	}
	rt.handoffMu.Unlock()
	return len(hashes), nil
}

// ---------------------------------------------------------------------------
// Revocation

type shareStoredSession struct {
	TokenHash          string `json:"-"`
	SessionID          string `json:"session_id,omitempty"`
	ciphertext         string
	upstreamCiphertext string
	orderAttempt       edgeOrderAttempt
	egressNodeID       int64
	lastSeen           time.Time
	nodeNameStale      bool
	SiteID             int64  `json:"site_id"`
	SiteName           string `json:"site_name"`
	DeviceID           string `json:"-"`
	DeviceName         string `json:"device_name"`
	Client             string `json:"client"`
	ClientIP           string `json:"client_ip"`
	ClientRegion       string `json:"client_region,omitempty"`
	NodeName           string `json:"node_name,omitempty"`
	CreatedAt          string `json:"created_at"`
	LastSeenAt         string `json:"last_seen_at"`
	Draining           bool   `json:"draining,omitempty"`
	Playing            bool   `json:"playing,omitempty"`
	CurrentBytesPerSec int64  `json:"current_bytes_per_sec,omitempty"`
}

type liveShareSessionView struct {
	ShareUserID               int64  `json:"share_user_id"`
	Username                  string `json:"username"`
	SessionID                 string `json:"session_id"`
	SiteID                    int64  `json:"site_id"`
	SiteName                  string `json:"site_name"`
	DeviceName                string `json:"device_name"`
	Client                    string `json:"client"`
	ClientIP                  string `json:"client_ip"`
	ClientRegion              string `json:"client_region,omitempty"`
	NodeName                  string `json:"node_name,omitempty"`
	Playing                   bool   `json:"playing"`
	NowPlayingTitle           string `json:"now_playing_title,omitempty"`
	NowPlayingPositionSeconds *int64 `json:"now_playing_position_seconds,omitempty"`
	NowPlayingDurationSeconds int64  `json:"now_playing_duration_seconds,omitempty"`
	NowPlayingPaused          *bool  `json:"now_playing_paused,omitempty"`
	CurrentBytesPerSec        int64  `json:"current_bytes_per_sec,omitempty"`
	Draining                  bool   `json:"draining,omitempty"`
	LastSeenAt                string `json:"last_seen_at"`
	// PlayingSince is the start of the current watching episode
	// (memory only, same "2006-01-02 15:04:05" UTC rendering as
	// LastPlaybackAt). The dashboard shows elapsed wall time from here
	// instead of the media position, so seeks do not move it.
	PlayingSince string `json:"playing_since,omitempty"`
	// LastPlaybackAt is the session's last observed playback time
	// (memory only, same "2006-01-02 15:04:05" UTC rendering as
	// LastSeenAt). The dashboard shows it instead of last_seen_at for
	// playing rows: last_seen_at only moves on token-bearing
	// intercepted requests, throttled to once a minute, while video
	// segments/progress can flow for much longer without touching it.
	LastPlaybackAt string `json:"last_playback_at,omitempty"`
	// nodeNameStale marks a row whose recorded node observation
	// expired; never serialized, only gates the stored-egress fallback.
	nodeNameStale bool
}

func (rt *shareUserRuntime) lookupSessionRegion(clientIP string) string {
	if rt == nil || rt.pm == nil || rt.pm.edges == nil || rt.pm.edges.ip2region == nil || strings.TrimSpace(clientIP) == "" {
		return ""
	}
	if disp, ok := rt.pm.edges.ip2region.LookupDisplay(clientIP); ok {
		return disp
	}
	return ""
}

func (rt *shareUserRuntime) listSessions(userID int64) ([]shareStoredSession, error) {
	rows, err := rt.db.db.Query(`SELECT s.token_hash, s.token_ciphertext, s.upstream_token_ciphertext, s.site_id, COALESCE(t.name, ''), COALESCE(t.main_video_stream_mode, 'proxy'), s.device_id, s.device_name, s.client, s.client_ip, s.egress_node_id, COALESCE(s.created_at, ''), COALESCE(s.last_seen_at, '') FROM share_user_sessions s LEFT JOIN sites t ON t.id=s.site_id WHERE s.share_user_id=? ORDER BY s.last_seen_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]shareStoredSession, 0)
	streamModes := make([]string, 0)
	for rows.Next() {
		var item shareStoredSession
		var streamMode string
		if err := rows.Scan(&item.TokenHash, &item.ciphertext, &item.upstreamCiphertext, &item.SiteID, &item.SiteName, &streamMode, &item.DeviceID, &item.DeviceName, &item.Client, &item.ClientIP, &item.egressNodeID, &item.CreatedAt, &item.LastSeenAt); err != nil {
			return nil, err
		}
		item.SessionID = item.TokenHash
		if parsed, err := time.Parse("2006-01-02 15:04:05", item.LastSeenAt); err == nil {
			item.lastSeen = parsed
		}
		result = append(result, item)
		streamModes = append(streamModes, streamMode)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	masterName := rt.masterNodeName()
	now := time.Now()
	rt.mu.RLock()
	for i := range result {
		if entry, ok := rt.sessions[result[i].TokenHash]; ok {
			if entry.clientIP != "" {
				result[i].ClientIP = entry.clientIP
			}
			if entry.egressNodeID != 0 {
				result[i].egressNodeID = entry.egressNodeID
			}
		}
		if act := rt.activity[result[i].TokenHash]; act != nil {
			result[i].Draining = act.draining
			result[i].Playing = act.isWatching(now)
			if streamModes[i] == mainVideoStreamModeDirect && result[i].Playing {
				result[i].NodeName = directStreamNodeLabel
			} else if nodeName, fresh := act.freshNodeName(now); fresh {
				if nodeName == defaultMasterNodeName {
					result[i].NodeName = masterName
				} else {
					result[i].NodeName = nodeName
				}
			} else if act.lastNodeName != "" {
				// Recorded node expired: never present it as the current
				// node for a playing session. Idle rows keep the
				// stored-egress fallback below.
				result[i].nodeNameStale = true
			}
			// No Playing fallback to the master name here: an
			// unconfirmed node is shown as unknown, never guessed.
			if result[i].Playing && streamModes[i] != mainVideoStreamModeDirect {
				result[i].CurrentBytesPerSec = act.rate.bytesPerSec(now)
			}
		}
	}
	rt.mu.RUnlock()
	for i := range result {
		result[i].ClientRegion = rt.lookupSessionRegion(result[i].ClientIP)
		if result[i].NodeName == "" && !(result[i].Playing && result[i].nodeNameStale) {
			if streamModes[i] == mainVideoStreamModeDirect {
				result[i].NodeName = directStreamNodeLabel
			} else if result[i].egressNodeID > 0 && rt.pm != nil && rt.pm.edges != nil {
				result[i].NodeName = rt.pm.edges.nodeNameByID(result[i].egressNodeID)
			} else if result[i].egressNodeID < 0 {
				result[i].NodeName = masterName
			}
		}
	}
	return result, nil
}

func (rt *shareUserRuntime) masterNodeName() string {
	if rt != nil && rt.pm != nil && rt.pm.edges != nil {
		return rt.pm.edges.masterDisplayName()
	}
	return defaultMasterNodeName
}

func (rt *shareUserRuntime) analyticsSessionSummary() (onlineCount, masterPlaying, totalPlaying int, playingByUser map[int64]int) {
	playingByUser = make(map[int64]int)
	if rt == nil || rt.db == nil {
		return 0, 0, 0, playingByUser
	}
	_ = rt.db.db.QueryRow(`SELECT COUNT(*) FROM share_user_sessions`).Scan(&onlineCount)
	masterName := rt.masterNodeName()
	now := time.Now()
	rt.mu.RLock()
	for tokenHash, act := range rt.activity {
		if act != nil && act.isWatching(now) {
			totalPlaying++
			if entry, ok := rt.sessions[tokenHash]; ok && entry.userID > 0 {
				playingByUser[entry.userID]++
			}
			if act.lastNodeName != directStreamNodeLabel && (act.lastNodeName == "" || act.lastNodeName == defaultMasterNodeName || act.lastNodeName == masterName) {
				masterPlaying++
			}
		}
	}
	rt.mu.RUnlock()
	if totalPlaying > onlineCount {
		onlineCount = totalPlaying
	}
	return onlineCount, masterPlaying, totalPlaying, playingByUser
}

func (rt *shareUserRuntime) listAllLiveSessions() ([]liveShareSessionView, error) {
	if rt == nil || rt.db == nil {
		return []liveShareSessionView{}, nil
	}
	rows, err := rt.db.db.Query(`SELECT s.share_user_id, COALESCE(u.username, ''), s.token_hash, s.site_id, COALESCE(t.name, ''), COALESCE(t.main_video_stream_mode, 'proxy'), s.device_name, s.client, s.client_ip, s.egress_node_id, COALESCE(s.last_seen_at, '') FROM share_user_sessions s JOIN share_users u ON u.id=s.share_user_id LEFT JOIN sites t ON t.id=s.site_id ORDER BY s.last_seen_at DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]liveShareSessionView, 0)
	egressNodes := make([]int64, 0)
	streamModes := make([]string, 0)
	for rows.Next() {
		var item liveShareSessionView
		var egressNodeID int64
		var streamMode string
		if err := rows.Scan(&item.ShareUserID, &item.Username, &item.SessionID, &item.SiteID, &item.SiteName, &streamMode, &item.DeviceName, &item.Client, &item.ClientIP, &egressNodeID, &item.LastSeenAt); err != nil {
			return nil, err
		}
		result = append(result, item)
		egressNodes = append(egressNodes, egressNodeID)
		streamModes = append(streamModes, streamMode)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	masterName := rt.masterNodeName()
	now := time.Now()
	rt.mu.RLock()
	for i := range result {
		if entry, ok := rt.sessions[result[i].SessionID]; ok {
			if entry.clientIP != "" {
				result[i].ClientIP = entry.clientIP
			}
			if entry.egressNodeID != 0 {
				egressNodes[i] = entry.egressNodeID
			}
		}
		if act := rt.activity[result[i].SessionID]; act != nil {
			result[i].Draining = act.draining
			result[i].Playing = act.isWatching(now)
			if !act.lastPlaybackAt.IsZero() {
				result[i].LastPlaybackAt = act.lastPlaybackAt.UTC().Format("2006-01-02 15:04:05")
			}
			if result[i].Playing && !act.playingSince.IsZero() {
				result[i].PlayingSince = act.playingSince.UTC().Format("2006-01-02 15:04:05")
			}
			if current := act.mediaTitle.current; result[i].Playing && current != nil && now.Sub(act.mediaTitle.updatedAt) < sharePlayingIdleTimeout {
				result[i].NowPlayingTitle = current.metadata.title
				result[i].NowPlayingPositionSeconds = current.positionSeconds
				result[i].NowPlayingDurationSeconds = current.metadata.durationSeconds
				result[i].NowPlayingPaused = current.paused
			}
			if streamModes[i] == mainVideoStreamModeDirect && result[i].Playing {
				result[i].NodeName = directStreamNodeLabel
			} else if nodeName, fresh := act.freshNodeName(now); fresh {
				if nodeName == defaultMasterNodeName {
					result[i].NodeName = masterName
				} else {
					result[i].NodeName = nodeName
				}
			} else if act.lastNodeName != "" {
				// Recorded node expired: never present it as the current
				// node for a playing session. Idle rows keep the
				// stored-egress fallback below.
				result[i].nodeNameStale = true
			}
			// No Playing fallback to the master name here: an
			// unconfirmed node is shown as unknown, never guessed.
			if result[i].Playing && streamModes[i] != mainVideoStreamModeDirect {
				result[i].CurrentBytesPerSec = act.rate.bytesPerSec(now)
			}
		}
	}
	rt.mu.RUnlock()
	for i := range result {
		result[i].ClientRegion = rt.lookupSessionRegion(result[i].ClientIP)
		if result[i].NodeName == "" && !(result[i].Playing && result[i].nodeNameStale) {
			if streamModes[i] == mainVideoStreamModeDirect {
				result[i].NodeName = directStreamNodeLabel
			} else if egressNodes[i] > 0 && rt.pm != nil && rt.pm.edges != nil {
				result[i].NodeName = rt.pm.edges.nodeNameByID(egressNodes[i])
			} else if egressNodes[i] < 0 {
				result[i].NodeName = masterName
			}
		}
	}
	// Sort playing sessions first, preserving recency order within each bucket.
	playing := make([]liveShareSessionView, 0, len(result))
	idle := make([]liveShareSessionView, 0, len(result))
	for _, item := range result {
		if item.Playing {
			playing = append(playing, item)
		} else {
			idle = append(idle, item)
		}
	}
	return append(playing, idle...), nil
}

func (rt *shareUserRuntime) revokeUserSession(userID int64, sessionID string) (bool, error) {
	if rt == nil || rt.db == nil {
		return false, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false, nil
	}
	var session shareStoredSession
	err := rt.db.db.QueryRow(`SELECT token_hash, token_ciphertext, upstream_token_ciphertext, site_id, device_id, egress_node_id FROM share_user_sessions WHERE share_user_id=? AND token_hash=?`, userID, sessionID).
		Scan(&session.TokenHash, &session.ciphertext, &session.upstreamCiphertext, &session.SiteID, &session.DeviceID, &session.egressNodeID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := rt.revokeOne(session); err != nil {
		return false, err
	}
	return true, nil
}

// revokeOne denylists one session's token, removes it and logs it out upstream.
func (rt *shareUserRuntime) revokeOne(session shareStoredSession) error {
	return rt.revokeSession(session.TokenHash, nil)
}

// revokeOneSkipLogoutIfWatching is revokeOne for the same-device re-login
// replacement: see revokeSessionSkipLogoutIfWatching.
func (rt *shareUserRuntime) revokeOneSkipLogoutIfWatching(session shareStoredSession) error {
	return rt.revokeSessionSkipLogoutIfWatching(session.TokenHash)
}

// Re-read the session under the store lock so a kick logs out the token that
// actually owns the session, even if it moved to a different site meanwhile.
func (rt *shareUserRuntime) revokeSession(tokenHash string, expected *shareSessionEntry) error {
	return rt.revokeSessionWithLogoutPolicy(tokenHash, expected, false)
}

// revokeSessionSkipLogoutIfWatching revokes the session locally but leaves
// the upstream token valid when the session is still streaming. It is only
// for the same-device re-login replacement in enforceDeviceLimit: the user
// just signed in again (clients re-authenticate often) and did not ask to
// kill the in-flight video. An admin kick, site-switch cleanup or any other
// revoke keeps the old behavior and always logs out upstream, even while
// the session is watching.
func (rt *shareUserRuntime) revokeSessionSkipLogoutIfWatching(tokenHash string) error {
	return rt.revokeSessionWithLogoutPolicy(tokenHash, nil, true)
}

func (rt *shareUserRuntime) revokeSessionWithLogoutPolicy(tokenHash string, expected *shareSessionEntry, skipLogoutIfWatching bool) error {
	rt.sessionStoreMu.Lock()
	if expected != nil {
		rt.mu.RLock()
		cur, exists := rt.sessions[tokenHash]
		rt.mu.RUnlock()
		if !exists || !cur.sameHandoffSource(*expected) {
			rt.sessionStoreMu.Unlock()
			return nil
		}
	}
	// Snapshot playback state under the store lock, immediately before
	// revocation deletes the activity record, so the decision and the
	// deletion are atomic with respect to other revocations. The proxy
	// still blocks the old token for new requests (it lands in the
	// revoked map); only the upstream logout is skipped, and the skip
	// is logged.
	watching := false
	if skipLogoutIfWatching {
		rt.mu.RLock()
		act := rt.activity[tokenHash]
		watching = act != nil && act.isWatching(time.Now())
		rt.mu.RUnlock()
	}
	session, err := rt.revokeSessionLocked(tokenHash)
	rt.sessionStoreMu.Unlock()
	if err != nil {
		return err
	}
	if watching {
		siteName := ""
		if rt.pm != nil {
			rt.pm.mu.RLock()
			if inst := rt.pm.proxies[session.SiteID]; inst != nil {
				siteName = inst.Site.Name
			}
			rt.pm.mu.RUnlock()
		}
		log.Printf("[%s] skip upstream logout for revoked session: still watching (token %s)", siteName, shortShareTokenHash(tokenHash))
		return nil
	}
	rt.logoutStoredShareSession(context.Background(), session)
	return nil
}

func (rt *shareUserRuntime) revokeSessionLocked(tokenHash string) (shareStoredSession, error) {
	session, exists, err := rt.persistSessionRevocation(tokenHash)
	if err != nil {
		return session, err
	}
	rt.mu.Lock()
	delete(rt.sessions, tokenHash)
	delete(rt.lastSeen, tokenHash)
	delete(rt.dirtyClientIP, tokenHash)
	delete(rt.activity, tokenHash)
	if exists {
		rt.revoked[tokenHash] = session.SiteID
	}
	rt.mu.Unlock()
	rt.handoffMu.Lock()
	delete(rt.handoffLocks, tokenHash)
	rt.handoffMu.Unlock()
	return session, nil
}

func (rt *shareUserRuntime) logoutStoredShareSession(ctx context.Context, session shareStoredSession) {
	logoutCtx := withShareLogoutIdentity(ctx, session.Client, session.DeviceName, session.DeviceID)
	if session.orderAttempt.CleanupCipher != "" {
		rt.logoutStoredOrderAttempt(logoutCtx, session.SiteID, session.orderAttempt)
	}
	activeCipher := session.upstreamCiphertext
	if activeCipher == "" {
		activeCipher = session.ciphertext
	}
	if token, err := decryptSiteAccountSecret(activeCipher); err == nil && token != "" {
		rt.logoutUpstreamWithContext(logoutCtx, session.SiteID, token, session.egressNodeID)
	}
}

// For a registered share session the gateway owns the logout. Persist the
// revocation before acknowledging it, then clean up its actual upstream token
// independently of the request. Native upstream logouts still pass through.
func (rt *shareUserRuntime) handleShareClientLogout(w http.ResponseWriter, r *http.Request, siteID int64) bool {
	if rt == nil || !isShareClientLogoutRequest(r) {
		return false
	}
	routeUserID, personal := shareRouteUserFromContext(r.Context())
	for _, token := range embyRequestTokens(r) {
		hash := shareTokenHash(token)
		rt.sessionStoreMu.Lock()
		rt.mu.RLock()
		entry, exists := rt.sessions[hash]
		rt.mu.RUnlock()
		if !exists || (personal && entry.userID != routeUserID) || (!personal && entry.siteID != siteID) {
			rt.sessionStoreMu.Unlock()
			continue
		}
		session, err := rt.revokeSessionLocked(hash)
		rt.sessionStoreMu.Unlock()
		if err != nil {
			log.Printf("share user #%d: persist client logout: %v", entry.userID, err)
			writeShareJSONError(w, http.StatusServiceUnavailable, "暂时无法退出，请重试")
		} else {
			rt.logoutStoredShareSession(withShareHandoffClientHeaders(r.Context(), r), session)
			w.WriteHeader(http.StatusNoContent)
		}
		return true
	}
	return false
}

// persistSessionRevocation is called with sessionStoreMu held.
func (rt *shareUserRuntime) persistSessionRevocation(tokenHash string) (session shareStoredSession, exists bool, err error) {
	tx, err := rt.db.db.Begin()
	if err != nil {
		return session, false, err
	}
	defer tx.Rollback()
	var orderAttempt string
	err = tx.QueryRow(`SELECT token_ciphertext, upstream_token_ciphertext, site_id, egress_node_id, edge_order_attempt, COALESCE(device_id, ''), COALESCE(device_name, ''), COALESCE(client, '') FROM share_user_sessions WHERE token_hash=?`, tokenHash).
		Scan(&session.ciphertext, &session.upstreamCiphertext, &session.SiteID, &session.egressNodeID, &orderAttempt, &session.DeviceID, &session.DeviceName, &session.Client)
	if errors.Is(err, sql.ErrNoRows) {
		return session, false, nil
	}
	if err != nil {
		return session, false, err
	}
	if orderAttempt != "" {
		_ = json.Unmarshal([]byte(orderAttempt), &session.orderAttempt)
	}
	if _, err := tx.Exec(`INSERT INTO share_revoked_tokens(token_hash, site_id) VALUES(?,?) ON CONFLICT(token_hash) DO UPDATE SET site_id=excluded.site_id, revoked_at=CURRENT_TIMESTAMP`, tokenHash, session.SiteID); err != nil {
		return session, false, err
	}
	if _, err := tx.Exec(`DELETE FROM share_user_sessions WHERE token_hash=?`, tokenHash); err != nil {
		return session, false, err
	}
	return session, true, tx.Commit()
}

// revokeSessions deletes the user's sessions (all sites when siteID is 0, or
// every site except keepSites when keepSites is non-nil) and logs the tokens
// out upstream. It returns the number of sessions removed.
func (rt *shareUserRuntime) revokeSessions(userID int64, siteID int64, keepSites map[int64]int64) (int, error) {
	if rt == nil || rt.db == nil {
		return 0, nil
	}
	sessions, err := rt.listSessions(userID)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, session := range sessions {
		if siteID > 0 && session.SiteID != siteID {
			continue
		}
		if keepSites != nil {
			if _, keep := keepSites[session.SiteID]; keep {
				continue
			}
		}
		if err := rt.revokeOne(session); err != nil {
			return removed, err
		}
		removed++
	}
	return removed, nil
}

func (rt *shareUserRuntime) revokeAsync(userID, siteID int64, reason string) {
	rt.mu.Lock()
	if rt.revoking[userID] {
		rt.mu.Unlock()
		return
	}
	rt.revoking[userID] = true
	rt.mu.Unlock()
	go func() {
		defer func() {
			rt.mu.Lock()
			delete(rt.revoking, userID)
			rt.mu.Unlock()
		}()
		if count, err := rt.revokeSessions(userID, siteID, nil); err != nil {
			log.Printf("share user %d: revoke sessions (%s): %v", userID, reason, err)
		} else if count > 0 {
			log.Printf("share user %d: revoked %d session(s) (%s)", userID, count, reason)
		}
	}()
}

func (rt *shareUserRuntime) logoutUpstream(siteID int64, token string, egressNodeID int64) {
	rt.logoutUpstreamWithContext(context.Background(), siteID, token, egressNodeID)
}

func (rt *shareUserRuntime) logoutUpstreamWithContext(ctx context.Context, siteID int64, token string, egressNodeID int64) {
	if rt.pm == nil {
		return
	}
	rt.pm.mu.RLock()
	inst := rt.pm.proxies[siteID]
	rt.pm.mu.RUnlock()
	if inst == nil || inst.shareLogout == nil {
		return
	}
	var egressTarget *edgeEgressTarget
	if inst.Site.EdgeRoutingMode == edgeRoutingModeEdgeFull {
		nodeID := inst.Site.EdgePinnedNodeID
		if nodeID <= 0 {
			nodeID = egressNodeID
		}
		if nodeID > 0 {
			if rt.pm.edges == nil {
				log.Printf("[%s] skip upstream logout: bound edge node #%d unavailable", inst.Site.Name, nodeID)
				return
			}
			decision, ok := rt.pm.edges.nodeCleanupDecisionByID(nodeID)
			if !ok {
				log.Printf("[%s] skip upstream logout: bound edge node #%d offline (preventing master IP leak)", inst.Site.Name, nodeID)
				return
			}
			egressTarget = &edgeEgressTarget{
				NodeID:    decision.NodeID,
				NodeName:  decision.NodeName,
				PublicURL: decision.PublicURL,
				Token:     decision.Token,
			}
		}
	}
	logout := inst.shareLogout
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shareLogoutTimeout)
		defer cancel()
		if egressTarget != nil {
			ctx = withEdgeEgressTarget(ctx, *egressTarget)
		}
		if err := logout(ctx, token); err != nil {
			log.Printf("[%s] share session upstream logout failed: %v", inst.Site.Name, err)
		}
	}()
}

type shareLogoutIdentityKey struct{}

func withShareLogoutIdentity(ctx context.Context, client, device, deviceID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(client) == "" && strings.TrimSpace(device) == "" && strings.TrimSpace(deviceID) == "" {
		return ctx
	}
	return context.WithValue(ctx, shareLogoutIdentityKey{}, edgeOrderLogoutIdentity{
		client:   strings.TrimSpace(client),
		device:   strings.TrimSpace(device),
		deviceID: strings.TrimSpace(deviceID),
	})
}

// newShareLogoutFunc builds the upstream /Sessions/Logout call for a site with
// the same transport, identity policy and configured headers as proxied traffic.
func newShareLogoutFunc(transport http.RoundTripper, target *url.URL, policy UAHeaderPolicy, headers upstreamHeaderPolicy) func(context.Context, string) error {
	return func(ctx context.Context, token string) error {
		endpoint := *target
		endpoint.Path = singleJoiningSlash(target.Path, "/Sessions/Logout")
		endpoint.RawPath = ""
		endpoint.RawQuery = ""
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), nil)
		if err != nil {
			return err
		}
		clientHdrs := shareHandoffClientHeadersFromContext(ctx)
		request.Header.Set("User-Agent", sanitizeShareHandoffUserAgent(clientHdrs.UserAgent))
		request.Header.Set("X-Emby-Token", token)
		authVersion := quoteEmbyAuthValue(clientHdrs.ClientVersion, defaultUpstreamEmbyClientVersion)
		identity, strict := ctx.Value(edgeOrderStrictLogout{}).(edgeOrderLogoutIdentity)
		if !strict {
			if stored, ok := ctx.Value(shareLogoutIdentityKey{}).(edgeOrderLogoutIdentity); ok {
				identity = stored
			}
		}
		client := quoteEmbyAuthValue(firstNonEmptyString(identity.client, clientHdrs.ClientName), defaultUpstreamEmbyClient)
		device := quoteEmbyAuthValue(firstNonEmptyString(identity.device, clientHdrs.DeviceName), defaultUpstreamEmbyDevice)
		rawDeviceID := firstNonEmptyString(identity.deviceID, clientHdrs.DeviceID)
		if rawDeviceID == "" {
			rawDeviceID = newNeutralEmbyDeviceID()
		}
		deviceID := quoteEmbyAuthValue(rawDeviceID, defaultUpstreamEmbyDevice)
		request.Header.Set("X-Emby-Authorization", fmt.Sprintf(`MediaBrowser Client="%s", Device="%s", DeviceId="%s", Version="%s"`, client, device, deviceID, authVersion))
		applyUAHeaderPolicy(request.Header, policy)
		headers.apply(request.Header, &endpoint)
		clientHTTP := &http.Client{
			Transport: transport,
			Timeout:   shareLogoutTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		response, err := clientHTTP.Do(request)
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
		_ = response.Body.Close()
		if strict && (response.StatusCode < 200 || response.StatusCode >= 300) {
			_, viaEdge := edgeEgressTargetFrom(ctx)
			if response.StatusCode != http.StatusUnauthorized || (viaEdge && response.Header.Get(edgeOrderSourceUnauthorizedHeader) != "1") {
				return fmt.Errorf("upstream logout returned %d", response.StatusCode)
			}
		}
		if response.StatusCode >= 300 && response.StatusCode < 400 {
			return fmt.Errorf("upstream logout redirected (%d)", response.StatusCode)
		}
		if response.StatusCode >= 400 &&
			response.StatusCode != http.StatusUnauthorized &&
			response.StatusCode != http.StatusNotFound &&
			response.StatusCode != http.StatusMethodNotAllowed {
			return fmt.Errorf("upstream returned %d", response.StatusCode)
		}
		return nil
	}
}

// ---------------------------------------------------------------------------
// Persistence and periodic enforcement

func (rt *shareUserRuntime) flush() {
	if rt == nil || rt.db == nil {
		return
	}
	rt.flushMu.Lock()
	defer rt.flushMu.Unlock()
	rt.mu.Lock()
	states := make([]*shareUserState, 0, len(rt.users))
	for _, state := range rt.users {
		states = append(states, state)
	}
	touched := make(map[string]time.Time, len(rt.lastSeen))
	for hash, at := range rt.lastSeen {
		touched[hash] = at
	}
	dirtyIPs := make(map[string]string, len(rt.dirtyClientIP))
	for hash, ip := range rt.dirtyClientIP {
		dirtyIPs[hash] = ip
	}
	rt.dirtyClientIP = make(map[string]string)
	rt.mu.Unlock()

	for _, state := range states {
		delta := state.pending.Swap(0)
		var lastWatchedMS int64
		rt.mu.RLock()
		if state.lastWatchedMS > state.savedLastWatchedMS {
			lastWatchedMS = state.lastWatchedMS
		}
		rt.mu.RUnlock()
		if delta == 0 && lastWatchedMS == 0 {
			continue
		}
		if _, err := rt.db.db.Exec(`UPDATE share_users SET traffic_used=traffic_used+?, last_watched_at_ms=MAX(last_watched_at_ms, ?) WHERE id=?`, delta, lastWatchedMS, state.id); err != nil {
			state.pending.Add(delta)
			log.Printf("share user %d: flush usage: %v", state.id, err)
			continue
		}
		rt.mu.Lock()
		state.persistedUsed += delta
		state.savedLastWatchedMS = max(state.savedLastWatchedMS, lastWatchedMS)
		rt.mu.Unlock()
	}
	restoreDirty := func() {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		for hash, ip := range dirtyIPs {
			if _, exists := rt.dirtyClientIP[hash]; !exists {
				rt.dirtyClientIP[hash] = ip
			}
		}
	}
	tx, err := rt.db.db.Begin()
	if err != nil {
		log.Printf("share users: flush batch begin: %v", err)
		restoreDirty()
	} else {
		failed := false
		for hash, at := range touched {
			if _, err := tx.Exec(`UPDATE share_user_sessions SET last_seen_at=? WHERE token_hash=?`, at.UTC().Format("2006-01-02 15:04:05"), hash); err != nil {
				log.Printf("share users: flush last_seen batch: %v", err)
				failed = true
				break
			}
		}
		if !failed {
			for hash, ip := range dirtyIPs {
				if _, err := tx.Exec(`UPDATE share_user_sessions SET client_ip=? WHERE token_hash=?`, ip, hash); err != nil {
					log.Printf("share users: flush client ip batch: %v", err)
					failed = true
					break
				}
			}
		}
		if failed {
			if rbErr := tx.Rollback(); rbErr != nil {
				log.Printf("share users: flush batch rollback: %v", rbErr)
			}
			restoreDirty()
		} else if err := tx.Commit(); err != nil {
			log.Printf("share users: flush batch commit: %v", err)
			if rbErr := tx.Rollback(); rbErr != nil {
				log.Printf("share users: flush batch rollback after commit error: %v", rbErr)
			}
			restoreDirty()
		}
	}
	rt.mu.Lock()
	nowSweep := time.Now()
	for hash, act := range rt.activity {
		if act.activeStreams > 0 && !act.activeStreamsSince.IsZero() && nowSweep.Sub(act.activeStreamsSince) > 12*time.Hour {
			log.Printf("share users: active stream watchdog reset session %.8s after 12h", hash)
			act.activeStreams = 0
			act.activeStreamsSince = time.Time{}
		}
	}
	rt.mu.Unlock()
	rt.applyMonthlyResets(time.Now().In(rt.db.shareLocation()))
	cutoff := time.Now().Add(-shareRevokedTokenRetention).UTC().Format("2006-01-02 15:04:05")
	if _, err := rt.db.db.Exec(`DELETE FROM share_revoked_tokens WHERE revoked_at < ?`, cutoff); err != nil {
		log.Printf("share users: revoked cleanup: %v", err)
	}
	if err := rt.reload(); err != nil {
		log.Printf("share users: reload: %v", err)
		return
	}
	rt.sweepDrainingSessions(time.Now())
	rt.enforce(time.Now())
}

// applyMonthlyResets clears the used traffic of users whose monthly cycle has
// rolled over since the last reset. The caller holds flushMu.
func (rt *shareUserRuntime) applyMonthlyResets(now time.Time) {
	rows, err := rt.db.db.Query(`SELECT id, traffic_reset_day, traffic_reset_period FROM share_users WHERE traffic_reset_day > 0`)
	if err != nil {
		log.Printf("share users: monthly reset query: %v", err)
		return
	}
	type due struct {
		id     int64
		period string
	}
	var resets []due
	for rows.Next() {
		var id int64
		var day int
		var period string
		if err := rows.Scan(&id, &day, &period); err != nil {
			log.Printf("share users: monthly reset scan: %v", err)
			continue
		}
		if current, _ := shareResetPeriod(now, day); current != "" && current != period {
			resets = append(resets, due{id: id, period: current})
		}
	}
	if err := rows.Err(); err != nil {
		log.Printf("share users: monthly reset rows: %v", err)
	}
	rows.Close()
	for _, item := range resets {
		if _, err := rt.db.db.Exec(`UPDATE share_users SET traffic_used=0, traffic_reset_period=?, updated_at=CURRENT_TIMESTAMP WHERE id=?`, item.period, item.id); err != nil {
			log.Printf("share user %d: monthly reset: %v", item.id, err)
			continue
		}
		rt.mu.Lock()
		if state := rt.users[item.id]; state != nil {
			state.pending.Store(0)
			state.persistedUsed = 0
			state.resetPeriod = item.period
		}
		rt.mu.Unlock()
		log.Printf("share user %d: monthly traffic reset (%s)", item.id, item.period)
	}
}

// enforce revokes the sessions of every user who is no longer allowed in.
func (rt *shareUserRuntime) enforce(now time.Time) {
	rt.mu.RLock()
	blocked := make(map[int64]string)
	for _, entry := range rt.sessions {
		if _, done := blocked[entry.userID]; done {
			continue
		}
		state := rt.users[entry.userID]
		if state == nil {
			continue
		}
		if reason := state.blockReasonLocked(now); reason != "" {
			blocked[entry.userID] = reason
		}
	}
	rt.mu.RUnlock()
	for userID, reason := range blocked {
		rt.revokeAsync(userID, 0, reason)
	}
}

func (rt *shareUserRuntime) usage(userID int64) (used int64, sessions int) {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	if state := rt.users[userID]; state != nil {
		used = state.persistedUsed + state.pending.Load()
	}
	for _, entry := range rt.sessions {
		if entry.userID == userID {
			sessions++
		}
	}
	return used, sessions
}

func (rt *shareUserRuntime) resetTraffic(userID int64) error {
	rt.flushMu.Lock()
	defer rt.flushMu.Unlock()
	if _, err := rt.db.db.Exec(`UPDATE share_users SET traffic_used=0, updated_at=CURRENT_TIMESTAMP WHERE id=?`, userID); err != nil {
		return err
	}
	rt.mu.Lock()
	if state := rt.users[userID]; state != nil {
		state.pending.Store(0)
		state.persistedUsed = 0
	}
	rt.mu.Unlock()
	return nil
}

// reencryptShareSecrets moves share-user secrets to a new credential key during
// a restore. Older backups without the tables are skipped. A secret that cannot
// be decrypted is dropped rather than failing the restore: the stored bcrypt
// hash still verifies the password, and an orphaned session only needs a new
// sign-in.
func reencryptShareSecrets(tx *sql.Tx, oldKey, newKey []byte) error {
	hasUsers, err := backupSQLiteColumnExists(tx, "share_users", "password_ciphertext")
	if err != nil || !hasUsers {
		return err
	}
	type secretUpdate struct {
		key    string
		cipher string
	}
	migrate := func(query, update string) error {
		rows, err := tx.Query(query)
		if err != nil {
			return err
		}
		var updates []secretUpdate
		for rows.Next() {
			var item secretUpdate
			if err := rows.Scan(&item.key, &item.cipher); err != nil {
				rows.Close()
				return err
			}
			if item.cipher == "" {
				continue
			}
			plain, err := decryptSiteAccountSecretWithSecrets(item.cipher, [][]byte{oldKey, newKey})
			if err != nil {
				item.cipher = ""
			} else if item.cipher, err = encryptSiteAccountSecretWithSecret(plain, newKey); err != nil {
				rows.Close()
				return err
			}
			updates = append(updates, item)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, item := range updates {
			if _, err := tx.Exec(update, item.cipher, item.key); err != nil {
				return err
			}
		}
		return nil
	}
	if err := migrate("SELECT CAST(id AS TEXT), password_ciphertext FROM share_users", "UPDATE share_users SET password_ciphertext=? WHERE CAST(id AS TEXT)=?"); err != nil {
		return err
	}
	if err := migrate("SELECT token_hash, token_ciphertext FROM share_user_sessions", "UPDATE share_user_sessions SET token_ciphertext=? WHERE token_hash=?"); err != nil {
		return err
	}
	if hasUpToken, err := backupSQLiteColumnExists(tx, "share_user_sessions", "upstream_token_ciphertext"); err != nil {
		return err
	} else if hasUpToken {
		if err := migrate("SELECT token_hash, upstream_token_ciphertext FROM share_user_sessions", "UPDATE share_user_sessions SET upstream_token_ciphertext=? WHERE token_hash=?"); err != nil {
			return err
		}
	}
	if hasOrderAttempt, err := backupSQLiteColumnExists(tx, "share_user_sessions", "edge_order_attempt"); err != nil {
		return err
	} else if hasOrderAttempt {
		if err := migrate(`SELECT token_hash, COALESCE(json_extract(edge_order_attempt, '$.cleanup'), '') FROM share_user_sessions WHERE edge_order_attempt<>''`,
			`UPDATE share_user_sessions SET edge_order_attempt=json_set(edge_order_attempt, '$.cleanup', ?) WHERE token_hash=?`); err != nil {
			return err
		}
	}
	_, err = tx.Exec("DELETE FROM share_user_sessions WHERE token_ciphertext=''")
	return err
}

func generateSharePassword(length int) (string, error) {
	const alphabet = "abcdefghjkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	var builder strings.Builder
	for i := 0; i < length; i++ {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", err
		}
		builder.WriteByte(alphabet[n.Int64()])
	}
	return builder.String(), nil
}
