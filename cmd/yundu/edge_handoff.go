package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

var (
	shareHandoffCooldown     = 30 * time.Second
	shareHandoffLoginTimeout = 10 * time.Second
)

func isShareClientLogoutRequest(r *http.Request) bool {
	if r == nil || r.Method != http.MethodPost || r.URL == nil {
		return false
	}
	return strings.HasSuffix(strings.ToLower(strings.TrimRight(r.URL.Path, "/")), "/sessions/logout")
}

// rewriteEmbyAuthHeaderToken replaces Token="..." (or Token=...) inside a
// MediaBrowser/Emby Authorization header when its value matches oldToken.
func rewriteEmbyAuthHeaderToken(value, oldToken, newToken string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" || oldToken == "" || newToken == "" || oldToken == newToken {
		return value
	}
	offset := 0
	for offset < len(trimmed) && isEmbyAuthToken(trimmed[offset]) {
		offset++
	}
	scheme := trimmed[:offset]
	if !strings.EqualFold(scheme, "MediaBrowser") && !strings.EqualFold(scheme, "Emby") {
		return value
	}
	// Walk key=value pairs while preserving exact spacing and other attributes.
	var out strings.Builder
	out.Grow(len(value) + len(newToken))
	pos := 0
	i := offset
	changed := false
	for i < len(trimmed) {
		for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t' || trimmed[i] == ',') {
			i++
		}
		if i >= len(trimmed) {
			break
		}
		keyStart := i
		for i < len(trimmed) && isEmbyAuthToken(trimmed[i]) {
			i++
		}
		key := trimmed[keyStart:i]
		for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t') {
			i++
		}
		if i >= len(trimmed) || trimmed[i] != '=' {
			for i < len(trimmed) && trimmed[i] != ',' {
				i++
			}
			continue
		}
		i++ // skip '='
		for i < len(trimmed) && (trimmed[i] == ' ' || trimmed[i] == '\t') {
			i++
		}
		if i >= len(trimmed) {
			break
		}
		quoted := false
		valStart := i
		var valEnd int
		var rawVal string
		if trimmed[i] == '"' {
			quoted = true
			i++
			valStart = i
			for i < len(trimmed) {
				if trimmed[i] == '\\' && i+1 < len(trimmed) {
					i += 2
					continue
				}
				if trimmed[i] == '"' {
					break
				}
				i++
			}
			valEnd = i
			rawVal = trimmed[valStart:valEnd]
			if i < len(trimmed) && trimmed[i] == '"' {
				i++
			}
		} else {
			for i < len(trimmed) && trimmed[i] != ',' {
				i++
			}
			valEnd = i
			rawVal = strings.TrimSpace(trimmed[valStart:valEnd])
		}
		if strings.EqualFold(key, "Token") && rawVal == oldToken {
			out.WriteString(trimmed[pos:valStart])
			if quoted {
				out.WriteString(strings.ReplaceAll(newToken, `"`, `\"`))
			} else {
				out.WriteString(newToken)
			}
			pos = valEnd
			changed = true
		}
	}
	if !changed {
		return value
	}
	out.WriteString(trimmed[pos:])
	return out.String()
}

// rewriteEmbyRequestToken transparently substitutes the client's original Emby
// access token with the session's active upstream token across headers and URL query.
func rewriteEmbyRequestToken(r *http.Request, oldToken, newToken string) {
	if r == nil || oldToken == "" || newToken == "" || oldToken == newToken {
		return
	}
	for _, hdr := range []string{"X-Emby-Token", "X-MediaBrowser-Token"} {
		if strings.TrimSpace(r.Header.Get(hdr)) == oldToken {
			r.Header.Set(hdr, newToken)
		}
	}
	for _, hdr := range []string{"X-Emby-Authorization", "Authorization"} {
		if vals := r.Header.Values(hdr); len(vals) > 0 {
			for idx, v := range vals {
				vals[idx] = rewriteEmbyAuthHeaderToken(v, oldToken, newToken)
			}
		}
	}
	if r.URL != nil && r.URL.RawQuery != "" {
		q := r.URL.Query()
		queryChanged := false
		for key, values := range q {
			switch strings.ToLower(key) {
			case "api_key", "apikey", "x-emby-token", "x-mediabrowser-token":
				for idx, v := range values {
					if strings.TrimSpace(v) == oldToken {
						values[idx] = newToken
						queryChanged = true
					}
				}
			}
		}
		if queryChanged {
			r.URL.RawQuery = q.Encode()
		}
	}
}

const (
	defaultShareHandoffUserAgent     = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	defaultUpstreamEmbyClient        = "Emby Web"
	defaultUpstreamEmbyDevice        = "Chrome"
	defaultUpstreamEmbyClientVersion = "4.8.10.0"
)

func newNeutralEmbyDeviceID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		b[6] = (b[6] & 0x0f) | 0x40
		b[8] = (b[8] & 0x3f) | 0x80
		return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
	}
	return fmt.Sprintf("web-%x", time.Now().UnixNano())
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func queryParamCaseInsensitive(r *http.Request, names ...string) string {
	if r == nil || r.URL == nil {
		return ""
	}
	q := r.URL.Query()
	for _, want := range names {
		for k, vals := range q {
			if strings.EqualFold(k, want) && len(vals) > 0 {
				if trimmed := strings.TrimSpace(vals[0]); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

type shareHandoffClientHeadersKey struct{}

type shareHandoffClientHeaders struct {
	UserAgent     string
	ClientVersion string
	ClientName    string
	DeviceName    string
	DeviceID      string
}

func extractShareHandoffClientHeaders(r *http.Request) shareHandoffClientHeaders {
	if r == nil {
		return shareHandoffClientHeaders{}
	}
	ua := strings.TrimSpace(r.Header.Get("User-Agent"))
	ver := firstNonEmptyString(
		r.Header.Get("X-Emby-Client-Version"),
		embyRequestAuthorizationAttribute(r, "Version"),
		queryParamCaseInsensitive(r, "X-Emby-Client-Version"),
	)
	clientName := firstNonEmptyString(
		embyRequestAuthorizationAttribute(r, "Client"),
		r.Header.Get("X-Emby-Client"),
		queryParamCaseInsensitive(r, "X-Emby-Client"),
	)
	deviceName := firstNonEmptyString(
		embyRequestAuthorizationAttribute(r, "Device"),
		r.Header.Get("X-Emby-Device-Name"),
		queryParamCaseInsensitive(r, "X-Emby-Device-Name"),
	)
	if decoded, err := url.QueryUnescape(deviceName); err == nil {
		deviceName = strings.TrimSpace(decoded)
	}
	deviceID := firstNonEmptyString(
		embyRequestAuthorizationAttribute(r, "DeviceId"),
		r.Header.Get("X-Emby-Device-Id"),
		queryParamCaseInsensitive(r, "X-Emby-Device-Id"),
	)
	return shareHandoffClientHeaders{
		UserAgent:     ua,
		ClientVersion: ver,
		ClientName:    clientName,
		DeviceName:    deviceName,
		DeviceID:      deviceID,
	}
}

func withShareHandoffClientHeaders(ctx context.Context, r *http.Request) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	hdrs := extractShareHandoffClientHeaders(r)
	if hdrs == (shareHandoffClientHeaders{}) {
		return ctx
	}
	return context.WithValue(ctx, shareHandoffClientHeadersKey{}, hdrs)
}

func shareHandoffClientHeadersFromContext(ctx context.Context) shareHandoffClientHeaders {
	if ctx == nil {
		return shareHandoffClientHeaders{}
	}
	hdrs, _ := ctx.Value(shareHandoffClientHeadersKey{}).(shareHandoffClientHeaders)
	return hdrs
}

func sanitizeShareHandoffUserAgent(ua string) string {
	ua = strings.TrimSpace(strings.NewReplacer("\r", "", "\n", "").Replace(ua))
	if ua == "" || strings.HasPrefix(strings.ToLower(ua), "go-http-client/") {
		return defaultShareHandoffUserAgent
	}
	return ua
}

func quoteEmbyAuthValue(v, fallback string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		v = fallback
	}
	v = strings.NewReplacer(`"`, "", "\r", "", "\n", "").Replace(v)
	return v
}

// newShareLoginFunc builds the upstream /Users/AuthenticateByName call used by
// edge_full seamless handoff, sharing the same transport, identity policy, and
// configured upstream headers as proxied traffic.
func newShareLoginFunc(
	transport http.RoundTripper,
	target *url.URL,
	policy UAHeaderPolicy,
	headers upstreamHeaderPolicy,
) func(context.Context, string, string, string, string, string) (string, string, int, error) {
	return func(ctx context.Context, username, password, deviceID, deviceName, clientName string) (string, string, int, error) {
		endpoint := *target
		endpoint.Path = singleJoiningSlash(target.Path, "/Users/AuthenticateByName")
		endpoint.RawPath = ""
		endpoint.RawQuery = ""
		body, err := json.Marshal(map[string]string{
			"Username": username,
			"Pw":       password,
		})
		if err != nil {
			return "", "", 0, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
		if err != nil {
			return "", "", 0, err
		}
		clientHdrs := shareHandoffClientHeadersFromContext(ctx)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json")
		request.Header.Set("Accept-Encoding", "identity")
		request.Header.Set("User-Agent", sanitizeShareHandoffUserAgent(clientHdrs.UserAgent))
		authClient := quoteEmbyAuthValue(firstNonEmptyString(clientName, clientHdrs.ClientName), defaultUpstreamEmbyClient)
		authDevice := quoteEmbyAuthValue(firstNonEmptyString(deviceName, clientHdrs.DeviceName), defaultUpstreamEmbyDevice)
		rawDeviceID := firstNonEmptyString(deviceID, clientHdrs.DeviceID)
		if rawDeviceID == "" {
			rawDeviceID = newNeutralEmbyDeviceID()
		}
		authDeviceID := quoteEmbyAuthValue(rawDeviceID, defaultUpstreamEmbyDevice)
		authVersion := quoteEmbyAuthValue(clientHdrs.ClientVersion, defaultUpstreamEmbyClientVersion)
		request.Header.Set("X-Emby-Authorization", fmt.Sprintf(
			`MediaBrowser Client="%s", Device="%s", DeviceId="%s", Version="%s"`,
			authClient, authDevice, authDeviceID, authVersion,
		))
		applyUAHeaderPolicy(request.Header, policy)
		headers.apply(request.Header, &endpoint)

		client := &http.Client{
			Transport: transport,
			Timeout:   shareHandoffLoginTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		resp, err := client.Do(request)
		if err != nil {
			return "", "", 0, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, shareLoginResponseLimit))
		if err != nil {
			return "", "", resp.StatusCode, err
		}
		if resp.StatusCode != http.StatusOK {
			return "", "", resp.StatusCode, fmt.Errorf("upstream login returned %d", resp.StatusCode)
		}
		var payload struct {
			AccessToken string `json:"AccessToken"`
			User        struct {
				ID string `json:"Id"`
			} `json:"User"`
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			return "", "", resp.StatusCode, err
		}
		token := strings.TrimSpace(payload.AccessToken)
		if token == "" {
			return "", "", resp.StatusCode, errors.New("upstream login returned empty AccessToken")
		}
		return token, strings.TrimSpace(payload.User.ID), resp.StatusCode, nil
	}
}

func (rt *shareUserRuntime) sessionHandoffLock(tokenHash string) *sync.Mutex {
	rt.handoffMu.Lock()
	defer rt.handoffMu.Unlock()
	if rt.handoffLocks == nil {
		rt.handoffLocks = make(map[string]*sync.Mutex)
	}
	lock := rt.handoffLocks[tokenHash]
	if lock == nil {
		lock = &sync.Mutex{}
		rt.handoffLocks[tokenHash] = lock
	}
	return lock
}

func (rt *shareUserRuntime) handoffCredentials(siteID, accountID int64) (shareUpstreamCandidate, bool) {
	accounts, err := rt.db.listSiteAccounts(siteID)
	if err != nil {
		return shareUpstreamCandidate{}, false
	}
	for _, item := range accounts {
		if accountID > 0 && item.ID != accountID {
			continue
		}
		if item.Username == "" || item.PasswordCiphertext == "" {
			continue
		}
		password, decErr := decryptSiteAccountSecret(item.PasswordCiphertext)
		if decErr != nil || password == "" {
			continue
		}
		return shareUpstreamCandidate{
			accountID: item.ID,
			username:  item.Username,
			password:  password,
		}, true
	}
	return shareUpstreamCandidate{}, false
}

func (rt *shareUserRuntime) applyUpstreamToken(r *http.Request, tokenHash string) {
	if rt == nil || r == nil || tokenHash == "" {
		return
	}
	rt.mu.RLock()
	entry, ok := rt.sessions[tokenHash]
	rt.mu.RUnlock()
	if ok {
		entry.rewriteUpstreamToken(r)
	}
}

type shareDivergedTokenPair struct {
	clientToken   string
	upstreamToken string
}

type shareDivergedTokenPairKey struct{}

func withShareDivergedTokenPair(ctx context.Context, clientToken, upstreamToken string) context.Context {
	if ctx == nil || clientToken == "" || upstreamToken == "" || clientToken == upstreamToken {
		return ctx
	}
	return context.WithValue(ctx, shareDivergedTokenPairKey{}, shareDivergedTokenPair{
		clientToken:   clientToken,
		upstreamToken: upstreamToken,
	})
}

func shareDivergedTokenPairFromContext(ctx context.Context) (shareDivergedTokenPair, bool) {
	if ctx == nil {
		return shareDivergedTokenPair{}, false
	}
	pair, ok := ctx.Value(shareDivergedTokenPairKey{}).(shareDivergedTokenPair)
	if !ok || pair.clientToken == "" || pair.upstreamToken == "" || pair.clientToken == pair.upstreamToken {
		return shareDivergedTokenPair{}, false
	}
	return pair, true
}

func (entry shareSessionEntry) hasDivergedUpstreamToken() bool {
	return entry.clientToken != "" && entry.upstreamToken != "" && entry.clientToken != entry.upstreamToken
}

func (rt *shareUserRuntime) sessionDivergedTokenPair(tokenHash string) (string, string, bool) {
	if rt == nil || tokenHash == "" {
		return "", "", false
	}
	rt.mu.RLock()
	entry, ok := rt.sessions[tokenHash]
	rt.mu.RUnlock()
	if !ok || !entry.hasDivergedUpstreamToken() {
		return "", "", false
	}
	return entry.clientToken, entry.upstreamToken, true
}

func (entry shareSessionEntry) rewriteUpstreamToken(r *http.Request) {
	if !entry.hasDivergedUpstreamToken() {
		return
	}
	rewriteEmbyRequestToken(r, entry.clientToken, entry.upstreamToken)
}

// dropLocalSession removes the source session after a failed edge handoff
// whose old upstream token was already logged out.
func (rt *shareUserRuntime) dropLocalSession(tokenHash string, expected shareSessionEntry) {
	if rt == nil || tokenHash == "" {
		return
	}
	rt.sessionStoreMu.Lock()
	defer rt.sessionStoreMu.Unlock()
	rt.mu.RLock()
	cur, exists := rt.sessions[tokenHash]
	rt.mu.RUnlock()
	if !exists || !cur.sameHandoffSource(expected) {
		return
	}
	if rt.db != nil {
		_, _ = rt.db.db.Exec(`DELETE FROM share_user_sessions WHERE token_hash=?`, tokenHash)
	}
	rt.mu.Lock()
	delete(rt.sessions, tokenHash)
	delete(rt.lastSeen, tokenHash)
	delete(rt.activity, tokenHash)
	delete(rt.dirtyClientIP, tokenHash)
	rt.mu.Unlock()
	rt.handoffMu.Lock()
	delete(rt.handoffLocks, tokenHash)
	rt.handoffMu.Unlock()
}

// maybeHandoffEdgeFull performs a seamless, single-IP-safe session handoff for
// an edge_full auto-ISP share session whenever the client switches networks/ISPs,
// a higher-priority node becomes available, or the previously bound edge node
// goes offline. Active playback is never interrupted while the current node is
// healthy; concurrent requests on the same session wait on a per-session lock so
// all of them transition atomically to the new upstream token and node.
func (rt *shareUserRuntime) maybeHandoffEdgeFull(
	ctx context.Context,
	inst *ProxyInstance,
	r *http.Request,
	tokenHash string,
	clientIP string,
) (int, string) {
	if rt == nil || inst == nil || rt.pm == nil || rt.pm.edges == nil || tokenHash == "" {
		return 0, ""
	}
	site := inst.Site
	if site.EdgeRoutingMode != edgeRoutingModeEdgeFull || site.EdgePinnedNodeID > 0 {
		return 0, ""
	}
	if inst.shareLogin == nil || isShareClientLogoutRequest(r) {
		return 0, ""
	}

	rt.mu.RLock()
	entry, ok := rt.sessions[tokenHash]
	wasWatching := rt.activity[tokenHash].isWatching(time.Now())
	rt.mu.RUnlock()
	if !ok || entry.egressNodeID == 0 {
		return 0, ""
	}
	if entry.siteID != site.ID {
		return http.StatusServiceUnavailable, "会话站点已变更，请重试"
	}

	// The caller holds the session handoff lock through request admission.
	eval := rt.pm.edges.evaluateEdgeFullHandoff(clientIP, entry.egressNodeID, entry.ispGroup, entry.balanceOrderRevision, tokenHash)
	if !eval.shouldHandoff && entry.edgeOrderRecovery == 0 && eval.targetLockedID == entry.egressNodeID && eval.clientISPGroup != entry.ispGroup {
		// The same egress won in the new ISP. Consume that ISP's current order
		// so a later manual reorder uses the protected same-ISP handoff path.
		entry.balanceOrderRevision = max(entry.balanceOrderRevision, eval.targetDecision.balanceOrderRevision)
		entry.ispGroup = eval.clientISPGroup
		entry.clientIP = clientIP
		return rt.recordEdgeOrderState(tokenHash, entry)
	}
	if entry.edgeOrderRecovery != 0 || (eval.reorderPending && eval.currentRoutable && eval.currentAllowed) {
		return rt.handoffEdgeBalanceOrder(ctx, inst, r, tokenHash, clientIP, entry, eval, wasWatching)
	}
	if !eval.shouldHandoff {
		return 0, ""
	}
	if wasWatching && eval.currentRoutable {
		return 0, ""
	}
	if eval.currentRoutable && !entry.lastHandoffAt.IsZero() && time.Since(entry.lastHandoffAt) < shareHandoffCooldown {
		return 0, ""
	}
	if eval.currentRoutable && time.Now().Before(entry.edgeOrderRetryAt) {
		return 0, ""
	}

	cred, hasCred := rt.handoffCredentials(site.ID, entry.siteAccountID)
	if !hasCred {
		// No credentials to rebind the session. Do not 503 here: let the
		// request proceed so the proxy path can serve it — from the bound
		// node if it is healthy, or from the temporary master fallback
		// if the node is down. The session stays bound to its node so a
		// later request can rebind it (async rebind).
		return 0, ""
	}

	oldNodeID := entry.egressNodeID
	oldNodeName := rt.pm.edges.masterDisplayName()
	if oldNodeID > 0 {
		if name := rt.pm.edges.nodeNameByID(oldNodeID); name != "" {
			oldNodeName = name
		}
	}

	// Re-resolve the bound old egress for control-plane cleanup separately from
	// traffic routability so quota-full or ISP-tripped edge nodes that are still
	// online still retire active streams and log out upstream before handoff,
	// while offline edge nodes never fall back to the master IP.
	oldCleanupDecision, oldCleanupErr := resolveEdgeFullCleanupDecision(rt.pm, inst.Site, oldNodeID)
	oldDecision, _, oldErr := resolveEdgeFullDecision(rt.pm, inst.Site, clientIP, oldNodeID, false)
	if eval.currentRoutable && oldNodeID > 0 && oldCleanupErr != nil {
		log.Printf("[%s] edge_full handoff deferred: bound edge %s became unavailable before logout", site.Name, oldNodeName)
		return http.StatusServiceUnavailable, edgeOrderUnavailable
	}

	starting := isSharePlaybackStartRequest(r) || isShareActiveMediaRequest(r) || isPlaybackInfoRequest(r.URL.Path)

	// Step 1: When the bound old egress is online/reachable (even if quota-full
	// or ISP-tripped), retire active streams on that edge, close tracked
	// WebSockets, and strictly log out the old upstream token via that egress
	// before contacting any new node.
	if oldCleanupErr == nil {
		if oldCleanupDecision.NodeID > 0 {
			status := retireEdgeOrderPlayback(ctx, oldCleanupDecision, inst.Site.ID, tokenHash)
			if status == http.StatusConflict && starting {
				wait, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				ticker := time.NewTicker(150 * time.Millisecond)
				defer ticker.Stop()
				for status == http.StatusConflict {
					select {
					case <-ticker.C:
						status = retireEdgeOrderPlayback(wait, oldCleanupDecision, inst.Site.ID, tokenHash)
					case <-wait.Done():
						return http.StatusServiceUnavailable, edgeOrderUnavailable
					}
				}
				if wait.Err() != nil {
					return http.StatusServiceUnavailable, edgeOrderUnavailable
				}
			}
			if status != http.StatusNoContent {
				if status != http.StatusConflict {
					rt.deferEdgeOrderRetry(tokenHash)
					log.Printf("[%s] edge_full auto-handoff: cannot retire playback on %s (HTTP %d)", site.Name, oldNodeName, status)
				}
				if eval.currentRoutable {
					return 0, ""
				}
				return http.StatusServiceUnavailable, edgeOrderUnavailable
			}
		}
		if !rt.closeEdgeFullSockets(ctx, tokenHash) {
			return http.StatusServiceUnavailable, edgeOrderUnavailable
		}
		if inst.shareLogout != nil && entry.upstreamToken != "" {
			entry.edgeOrderRecovery = edgeOrderLogoutPending
			if status, message := rt.recordEdgeOrderState(tokenHash, entry); status != 0 {
				return status, message
			}
			if err := edgeOrderLogout(context.WithoutCancel(ctx), inst, r, oldCleanupDecision, entry, entry.upstreamToken); err != nil {
				log.Printf("[%s] edge_full handoff old-node logout (%s): %v", site.Name, oldNodeName, err)
				rt.deferEdgeOrderRetry(tokenHash)
				return http.StatusServiceUnavailable, edgeOrderUnavailable
			}
		}
		entry.edgeOrderRecovery = edgeOrderOldLoggedOut
		if status, _ := rt.recordEdgeOrderState(tokenHash, entry); status != 0 {
			entry.edgeOrderRecovery = edgeOrderLogoutPending
			rt.deferEdgeOrderRetry(tokenHash)
			return http.StatusServiceUnavailable, edgeOrderUnavailable
		}
	} else {
		// Bound old edge node is genuinely offline/unreachable: never fall back
		// to the Master IP for logout; fail over cleanly onto the online target.
		entry.edgeOrderRecovery = edgeOrderOldLoggedOut
		if status, message := rt.recordEdgeOrderState(tokenHash, entry); status != 0 {
			return status, message
		}
	}

	// Step 2: Re-authenticate with the exact same upstream account via the new
	// node using the persisted recovery flow so transient failures return 503
	// without dropping the client's local Yundu session.
	targetDecision := eval.targetDecision
	if eval.targetLockedID > 0 {
		resolvedTarget, _, targetErr := resolveEdgeFullDecision(rt.pm, inst.Site, clientIP, eval.targetLockedID, false)
		if targetErr != nil {
			log.Printf("[%s] edge_full handoff target edge #%d unavailable before login", site.Name, eval.targetLockedID)
			rt.deferEdgeOrderRetry(tokenHash)
			return http.StatusServiceUnavailable, edgeOrderUnavailable
		}
		targetDecision = resolvedTarget
	}
	handoffCtx := context.WithoutCancel(ctx)
	ok, safeToRestore, identityMismatch := rt.tryEdgeOrderLogin(
		handoffCtx, inst, r, tokenHash, &entry, cred, targetDecision, eval.targetLockedID,
		clientIP, eval.clientISPGroup, eval.targetDecision.balanceOrderRevision,
	)
	if ok {
		newNodeName := targetDecision.NodeName
		if newNodeName == "" {
			newNodeName = rt.pm.edges.masterDisplayName()
		}
		log.Printf("[%s] edge_full seamless handoff (%s): %s -> %s (client_ip=%s, isp=%s)",
			site.Name, eval.reason, oldNodeName, newNodeName, clientIP, eval.clientISPGroup)
		return 0, ""
	}
	if identityMismatch {
		log.Printf("[%s] edge_full handoff aborted: upstream User.Id changed", site.Name)
		rt.dropLocalSession(tokenHash, entry)
		return http.StatusUnauthorized, "源站账号信息已变更，请重新登录"
	}
	if safeToRestore && oldErr == nil {
		restored, _, restoreMismatch := rt.tryEdgeOrderLogin(
			handoffCtx, inst, r, tokenHash, &entry, cred, oldDecision, oldNodeID,
			"", entry.ispGroup, entry.balanceOrderRevision,
		)
		if restoreMismatch {
			rt.dropLocalSession(tokenHash, entry)
			return http.StatusUnauthorized, "源站账号信息已变更，请重新登录"
		}
		rt.deferEdgeOrderRetry(tokenHash)
		if restored {
			return 0, ""
		}
		return http.StatusServiceUnavailable, edgeOrderUnavailable
	}
	rt.deferEdgeOrderRetry(tokenHash)
	return http.StatusServiceUnavailable, edgeOrderUnavailable
}

func (rt *shareUserRuntime) commitEdgeFullHandoff(tokenHash string, prior shareSessionEntry, token, uid, cipher, clientIP, ispGroup string, nodeID int64, nodeName string, orderRevision int64) (int, string) {
	rt.sessionStoreMu.Lock()
	defer rt.sessionStoreMu.Unlock()
	rt.mu.RLock()
	cur, exists := rt.sessions[tokenHash]
	_, revoked := rt.revoked[tokenHash]
	rt.mu.RUnlock()
	if !exists || revoked {
		return http.StatusUnauthorized, "登录已失效，请重新登录"
	}
	if !cur.sameHandoffSource(prior) {
		return http.StatusServiceUnavailable, "会话状态已变更，请重试"
	}
	if clientIP == "" {
		clientIP = cur.clientIP
	}
	orderRevision = max(orderRevision, cur.balanceOrderRevision)
	res, err := rt.db.db.Exec(
		`UPDATE share_user_sessions SET upstream_token_ciphertext=?, upstream_user_id=CASE WHEN upstream_user_id='' THEN ? ELSE upstream_user_id END, egress_node_id=?, client_ip=?, balance_order_revision=?, edge_order_recovery=0, edge_order_attempt='', last_seen_at=CURRENT_TIMESTAMP
		 WHERE token_hash=? AND share_user_id=? AND site_id=?
		   AND NOT EXISTS (SELECT 1 FROM share_revoked_tokens WHERE token_hash=?)`,
		cipher, uid, nodeID, clientIP, orderRevision, tokenHash, prior.userID, prior.siteID, tokenHash,
	)
	if err != nil {
		log.Printf("share session #%d edge_full handoff persist: %v", prior.userID, err)
		return http.StatusServiceUnavailable, "保存线路切换失败，请稍后重试"
	}
	if affected, err := res.RowsAffected(); err != nil || affected != 1 {
		return http.StatusUnauthorized, "登录已失效，请重新登录"
	}

	rt.mu.Lock()
	cur = rt.sessions[tokenHash]
	cur.upstreamToken = token
	if cur.upstreamUID == "" {
		cur.upstreamUID = uid
	}
	cur.egressNodeID = nodeID
	cur.balanceOrderRevision = orderRevision
	cur.edgeOrderRecovery = 0
	cur.edgeOrderAttempt = edgeOrderAttempt{}
	if clientIP != "" {
		cur.clientIP = clientIP
	}
	cur.ispGroup = ispGroup
	cur.lastHandoffAt = time.Now()
	rt.sessions[tokenHash] = cur
	delete(rt.dirtyClientIP, tokenHash)
	if act := rt.activity[tokenHash]; act != nil {
		act.lastNodeName = nodeName
		act.lastNodeID = max(0, nodeID)
		act.hasNode = true
		if strings.TrimSpace(nodeName) != "" {
			act.lastNodeAt = time.Now()
		}
	}
	rt.mu.Unlock()
	return 0, ""
}
