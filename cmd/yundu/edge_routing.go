package main

import (
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

var (
	errEdgeFullNodeUnavailable    = errors.New("bound edge node is offline or unavailable")
	errEdgeAgentEgressUnsupported = errors.New("edge agent does not support full-chain egress; please upgrade agent to v1.4.8+")
)

type edgeEgressTargetContextKey struct{}

type edgeEgressTarget struct {
	NodeID    int64
	NodeName  string
	PublicURL string
	Token     string
}

func withEdgeEgressTarget(ctx context.Context, target edgeEgressTarget) context.Context {
	return context.WithValue(ctx, edgeEgressTargetContextKey{}, target)
}

func edgeEgressTargetFrom(ctx context.Context) (edgeEgressTarget, bool) {
	if ctx == nil {
		return edgeEgressTarget{}, false
	}
	v, ok := ctx.Value(edgeEgressTargetContextKey{}).(edgeEgressTarget)
	if !ok || v.NodeID <= 0 || v.PublicURL == "" || v.Token == "" {
		return edgeEgressTarget{}, false
	}
	return v, true
}

type edgeRequestContextKey struct{}

type edgeRequestContext struct {
	clientIP         string
	shareUser        *shareUserState
	shareTokenHash   string
	edgeFullResolved bool
	edgeFullDecision edgeRouteDecision
}

func withEdgeRequestContext(ctx context.Context, clientIP string, shareUser *shareUserState, shareTokenHash string, edgeFullResolved bool, edgeFullDecision edgeRouteDecision) context.Context {
	return context.WithValue(ctx, edgeRequestContextKey{}, edgeRequestContext{
		clientIP:         clientIP,
		shareUser:        shareUser,
		shareTokenHash:   shareTokenHash,
		edgeFullResolved: edgeFullResolved,
		edgeFullDecision: edgeFullDecision,
	})
}

func edgeRequestContextFrom(ctx context.Context) edgeRequestContext {
	if ctx == nil {
		return edgeRequestContext{}
	}
	v, _ := ctx.Value(edgeRequestContextKey{}).(edgeRequestContext)
	return v
}

// resolveEdgeFullDecision determines the single consistent egress node for a
// site running in edge_full mode. lockedNodeID is >0 for a specific edge node,
// or -1 when explicitly bound to master. Returns errEdgeFullNodeUnavailable
// (fail-closed) if a pinned or session-locked edge node is offline/unroutable.
func resolveEdgeFullDecision(pm *ProxyManager, site Site, clientIP string, sessionEgressNodeID int64, advanceRR bool) (edgeRouteDecision, int64, error) {
	if site.EdgeRoutingMode != edgeRoutingModeEdgeFull {
		return edgeRouteDecision{}, 0, nil
	}
	if site.EdgePinnedNodeID > 0 {
		if pm == nil || pm.edges == nil {
			return edgeRouteDecision{}, 0, errEdgeFullNodeUnavailable
		}
		decision, ok := pm.edges.nodeDecisionForGroupByID(site.EdgePinnedNodeID, pm.edges.lookupISPGroup(clientIP))
		if !ok {
			return edgeRouteDecision{}, 0, errEdgeFullNodeUnavailable
		}
		return decision, decision.NodeID, nil
	}
	if sessionEgressNodeID > 0 {
		if pm == nil || pm.edges == nil {
			return edgeRouteDecision{}, 0, errEdgeFullNodeUnavailable
		}
		decision, ok := pm.edges.nodeDecisionForGroupByID(sessionEgressNodeID, pm.edges.lookupISPGroup(clientIP))
		if !ok {
			return edgeRouteDecision{}, 0, errEdgeFullNodeUnavailable
		}
		return decision, decision.NodeID, nil
	}
	if sessionEgressNodeID < 0 {
		masterName := defaultMasterNodeName
		if pm != nil && pm.edges != nil {
			masterName = pm.edges.masterDisplayName()
		}
		return edgeRouteDecision{NodeID: 0, NodeName: masterName}, -1, nil
	}
	if pm == nil || pm.edges == nil {
		return edgeRouteDecision{NodeID: 0, NodeName: defaultMasterNodeName}, -1, nil
	}
	decision, lockedID := pm.edges.selectEgressDecision(clientIP, advanceRR)
	return decision, lockedID, nil
}

// resolveEdgeFullCleanupDecision resolves the bound old egress for control-plane
// playback retirement and upstream logout even when the node is quota-full or
// ISP-tripped, as long as the node is still online and reachable.
func resolveEdgeFullCleanupDecision(pm *ProxyManager, site Site, sessionEgressNodeID int64) (edgeRouteDecision, error) {
	if site.EdgeRoutingMode != edgeRoutingModeEdgeFull {
		return edgeRouteDecision{}, nil
	}
	if sessionEgressNodeID > 0 {
		if pm == nil || pm.edges == nil {
			return edgeRouteDecision{}, errEdgeFullNodeUnavailable
		}
		decision, ok := pm.edges.nodeCleanupDecisionByID(sessionEgressNodeID)
		if !ok {
			return edgeRouteDecision{}, errEdgeFullNodeUnavailable
		}
		return decision, nil
	}
	if sessionEgressNodeID < 0 {
		masterName := defaultMasterNodeName
		if pm != nil && pm.edges != nil {
			masterName = pm.edges.masterDisplayName()
		}
		return edgeRouteDecision{NodeID: 0, NodeName: masterName}, nil
	}
	return edgeRouteDecision{}, errEdgeFullNodeUnavailable
}

type edgeEgressTransport struct {
	base http.RoundTripper
}

func (t *edgeEgressTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	target, ok := edgeEgressTargetFrom(req.Context())
	if !ok {
		return t.base.RoundTrip(req)
	}
	return t.roundTripToEdge(req, target, nil, false)
}

// edgeManifestTransport owns a fixed, authenticated egress for the full
// manifest redirect chain, even when dynamic requests isolate their context.
type edgeManifestTransport struct {
	egress *edgeEgressTransport
	target edgeEgressTarget
	guard  *edgeDynamicGuardPolicy
}

func (t *edgeManifestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.egress.roundTripToEdge(req, t.target, t.guard, true)
}

func (*edgeManifestTransport) CloseIdleConnections() {}

func (t *edgeEgressTransport) roundTripToEdge(req *http.Request, target edgeEgressTarget, guard *edgeDynamicGuardPolicy, requireMarker bool) (*http.Response, error) {
	egressEndpoint := strings.TrimRight(target.PublicURL, "/") + edgeEgressPath
	egressURL, err := url.Parse(egressEndpoint)
	if err != nil || (egressURL.Scheme != "http" && egressURL.Scheme != "https") || egressURL.Host == "" {
		return nil, fmt.Errorf("invalid edge egress endpoint: %w", errEdgeFullNodeUnavailable)
	}
	hostHeader := req.Host
	if hostHeader == "" && req.URL != nil {
		hostHeader = req.URL.Host
	}
	ticket := edgeEgressTicket{
		NodeID:       target.NodeID,
		TargetURL:    req.URL.String(),
		Host:         hostHeader,
		DynamicGuard: guard,
		ExpiresAt:    time.Now().Add(edgeEgressTicketTTL).Unix(),
	}
	sealed, err := sealEdgeEgressTicket(target.Token, ticket)
	if err != nil {
		return nil, err
	}
	outReq := req.Clone(req.Context())
	outReq.URL = egressURL
	outReq.Host = egressURL.Host
	outReq.RequestURI = ""
	outReq.Header.Set(edgeEgressTicketHeader, sealed)

	resp, err := t.base.RoundTrip(outReq)
	if err != nil {
		return nil, err
	}
	missingMarker := resp.Header.Get(edgeEgressMarkerHeader) != "1" && (requireMarker || resp.StatusCode == http.StatusNotFound)
	guardUnsupported := guard != nil && resp.Header.Get(edgeAgentDynamicGuardHeader) != edgeAgentDynamicGuardVersion
	if missingMarker || guardUnsupported {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, errEdgeAgentEgressUnsupported
	}
	resp.Header.Del(edgeEgressMarkerHeader)
	resp.Header.Del(edgeAgentDynamicGuardHeader)
	ack := resp.Header.Get(edgeOrderSourceUnauthorizedHeader)
	resp.Header.Del(edgeOrderSourceUnauthorizedHeader)
	if req.Context().Value(edgeOrderStrictLogout{}) != nil && resp.StatusCode == http.StatusUnauthorized &&
		hmac.Equal([]byte(ack), []byte(edgeOrderSourceUnauthorizedAck(target.Token, sealed))) {
		resp.Header.Set(edgeOrderSourceUnauthorizedHeader, "1")
	}
	resp.Request = req
	return resp, nil
}

// isEdgeOffloadableMediaRequest returns true for video/audio playback streams
// that should be 307-redirected to the client's optimal edge node while
// control-plane APIs, metadata, posters, subtitles and WebSockets stay on master.
func isEdgeOffloadableMediaRequest(r *http.Request) bool {
	if r == nil || r.URL == nil || hasUpgradeIntent(r) {
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := strings.ToLower(r.URL.Path)
	if strings.Contains(p, "/images/") || strings.Contains(p, "/subtitles/") || strings.Contains(p, "/playbackinfo") {
		return false
	}
	for _, ext := range []string{".js", ".css", ".html", ".htm", ".png", ".jpg", ".jpeg", ".webp", ".gif", ".svg", ".ico", ".woff", ".woff2", ".ttf", ".json", ".vtt", ".srt", ".ass"} {
		if strings.HasSuffix(p, ext) {
			return false
		}
	}
	return isMainVideoStreamRequest(r) || isPlaybackRequest(r.URL.Path) || isPlaybackRedirectEndpoint(r.URL.Path)
}

func compactEdgeHeaders(src http.Header, extraHeaderKeys []string) map[string]string {
	keep := []string{
		"Authorization",
		"X-Emby-Authorization",
		"X-Emby-Token",
		"X-MediaBrowser-Token",
		"Cookie",
		"User-Agent",
		"Referer",
		"Origin",
		"X-Forwarded-For",
		"X-Real-IP",
		"X-Forwarded-Host",
		"X-Forwarded-Proto",
	}
	out := make(map[string]string, len(keep)+len(extraHeaderKeys))
	for _, name := range keep {
		if v := strings.TrimSpace(src.Get(name)); v != "" {
			out[name] = v
		}
	}
	for _, name := range extraHeaderKeys {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if v := strings.TrimSpace(src.Get(name)); v != "" {
			out[http.CanonicalHeaderKey(name)] = v
		}
	}
	return out
}

func sanitizeEdgeFilename(rawPath string) string {
	base := path.Base(rawPath)
	if base == "" || base == "." || base == "/" {
		return "stream"
	}
	var b strings.Builder
	b.Grow(len(base))
	for i := 0; i < len(base); i++ {
		c := base[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' {
			b.WriteByte(c)
		}
	}
	out := b.String()
	if out == "" || out == "." || out == ".." {
		return "stream"
	}
	if len(out) > 64 {
		out = out[len(out)-64:]
	}
	return out
}

func writeEdgePlaybackRedirect(w http.ResponseWriter, r *http.Request, pm *ProxyManager, site Site, decision edgeRouteDecision, targetURL *url.URL, headers map[string]string, clientIP string, shareUser *shareUserState, shareTokenHash string) bool {
	return writeEdgePlaybackRedirectWithGuard(w, r, pm, site, decision, targetURL, headers, clientIP, shareUser, shareTokenHash, true, nil)
}

func writeEdgePlaybackRedirectWithGuard(w http.ResponseWriter, r *http.Request, pm *ProxyManager, site Site, decision edgeRouteDecision, targetURL *url.URL, headers map[string]string, clientIP string, shareUser *shareUserState, shareTokenHash string, followRedir bool, dynamicGuard *edgeDynamicGuardPolicy) bool {
	if decision.NodeID <= 0 || decision.PublicURL == "" || decision.Token == "" || targetURL == nil {
		return false
	}
	// NEP Share: personal-route playback has no share session, so the
	// general shareUser is nil and the ticket would carry ShareUserID 0.
	// The edge node then reports the video bytes as unattributed and the
	// host drops them (ShareUserID > 0 gate), so only proxy-side traffic
	// (images/API) ever reached the user's counter. Resolve the route
	// owner here, for the ticket only, so edge playback bytes are
	// metered to the route owner. The general shareUser variable is
	// untouched, and no auth/session/quota handling changes.
	// Side effects of carrying the owner's ID in the ticket: the node
	// applies the owner's per-user speed limit (0 = unlimited, so no
	// limit when unset) and refuses playback when the owner is blocked
	// (disabled/expired/over quota) -- the same enforcement a session
	// login already gets, so a disabled/expired account can no longer
	// play through its personal route.
	ticketUser := shareUser
	if ticketUser == nil && r != nil && pm != nil && pm.shares != nil {
		if routeUserID, isPersonalRoute := shareRouteUserFromContext(r.Context()); isPersonalRoute {
			if routeUser := pm.shares.userStateByID(routeUserID); routeUser != nil {
				ticketUser = routeUser
			}
		}
	}
	speedMbps := site.SpeedLimit
	var shareUserID int64
	if ticketUser != nil {
		shareUserID = ticketUser.id
		if pm != nil && pm.shares != nil {
			if userSpeed := pm.shares.effectiveSpeedLimitMbps(ticketUser); userSpeed > 0 {
				if speedMbps == 0 || userSpeed < speedMbps {
					speedMbps = userSpeed
				}
			}
		}
	}
	var boundClientIP, ipCheckMode string
	if pm != nil && pm.edges != nil {
		mode := pm.edges.edgeClientIPCheckMode(decision.NodeID)
		if mode != "" {
			boundClientIP = normalizeEdgeBindIP(clientIP)
			if boundClientIP != "" && mode == edgeIPModeCompatible {
				ipCheckMode = mode
			}
		}
	}
	now := time.Now()
	ticket := edgePlaybackTicket{
		NodeID:       decision.NodeID,
		SiteID:       site.ID,
		ShareUserID:  shareUserID,
		TokenHash:    shareTokenHash,
		ClientIP:     boundClientIP,
		IPCheckMode:  ipCheckMode,
		TargetURL:    targetURL.String(),
		Headers:      headers,
		SpeedMbps:    speedMbps,
		FollowRedir:  followRedir,
		DynamicGuard: dynamicGuard,
		ExpiresAt:    now.Add(edgeTicketTTL).Unix(),
		IssuedAt:     now.UnixNano(),
	}
	sealed, err := sealEdgePlaybackTicket(decision.Token, ticket)
	if err != nil {
		return false
	}
	filename := sanitizeEdgeFilename(targetURL.Path)
	redirectURL := strings.TrimRight(decision.PublicURL, "/") + edgeTicketPathPrefix + sealed + "/" + filename
	if pm != nil && pm.shares != nil && shareTokenHash != "" {
		pm.shares.markEdgePlayback(shareTokenHash, decision.NodeID, decision.NodeName)
	}
	if tracker := requestLogAuditTrackerFromContext(r.Context()); tracker != nil {
		tracker.SetNodeID(decision.NodeID)
		if shareUserID > 0 {
			tracker.SetShareUserID(shareUserID)
		}
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Yundu-Edge-Node", decision.NodeName)
	http.Redirect(w, r, redirectURL, http.StatusTemporaryRedirect) // #nosec G710 -- redirectURL is built from admin-configured edge node public URL and an authenticated AES-GCM ticket.
	return true
}

func tryRedirectToEdgeNode(
	w http.ResponseWriter,
	r *http.Request,
	pm *ProxyManager,
	site Site,
	target, playbackTarget *url.URL,
	isRedirectMode bool,
	policy UAHeaderPolicy,
	configuredHeaders upstreamHeaderPolicy,
	trustedProxies []*net.IPNet,
	clientIP string,
	shareUser *shareUserState,
	shareTokenHash string,
) bool {
	if pm == nil || pm.edges == nil || site.MainVideoStreamMode == mainVideoStreamModeDirect || site.EdgeRoutingMode == edgeRoutingModeMaster {
		return false
	}
	if !isEdgeOffloadableMediaRequest(r) {
		return false
	}
	var decision edgeRouteDecision
	if site.EdgeRoutingMode == edgeRoutingModeEdgeFull {
		edgeCtx := edgeRequestContextFrom(r.Context())
		if !edgeCtx.edgeFullResolved {
			return false
		}
		decision = edgeCtx.edgeFullDecision
	} else {
		decision = pm.edges.selectNodeForSessionDispatch(clientIP, shareTokenHash)
	}
	if decision.NodeID <= 0 {
		if decision.NodeID == 0 && pm != nil && pm.shares != nil && shareTokenHash != "" {
			pm.shares.markMasterPlayback(shareTokenHash, decision.NodeName)
		}
		return false
	}
	upstream := target
	if !isRedirectMode {
		upstream = upstreamTargetForRequest(r, target, playbackTarget)
	}
	if upstream == nil {
		return false
	}
	upstreamURL := *r.URL
	applyUpstreamURL(&upstreamURL, upstream)

	headers := r.Header.Clone()
	prepareUpstreamHeadersWithClientIPMode(headers, r, policy, site.ClientIPMode, trustedProxies)
	if !sameRedirectAuthority(target, upstream) {
		headers = crossAuthorityRedirectHeadersWithClientIPMode(headers, site.ClientIPMode)
	}
	applySiteForwardedHost(headers, r, site)
	configuredHeaders.apply(headers, upstream)

	extraKeys := make([]string, 0, len(configuredHeaders.values))
	for k := range configuredHeaders.values {
		extraKeys = append(extraKeys, k)
	}
	compact := compactEdgeHeaders(headers, extraKeys)
	return writeEdgePlaybackRedirect(w, r, pm, site, decision, &upstreamURL, compact, clientIP, shareUser, shareTokenHash)
}

func buildEdgeDynamicGuardPolicy(claims dynamicCapabilityClaims, policy dynamicRedirectPolicy, selfTargets *dynamicSelfTargetPolicy) *edgeDynamicGuardPolicy {
	if claims.Trusted {
		return nil
	}
	var deniedHosts []string
	if selfTargets != nil && len(selfTargets.deniedHosts) > 0 {
		deniedHosts = make([]string, 0, len(selfTargets.deniedHosts))
		for h := range selfTargets.deniedHosts {
			deniedHosts = append(deniedHosts, h)
		}
	}
	var rulesCopy []DynamicDomainRule
	if len(policy.domainRules) > 0 {
		rulesCopy = append([]DynamicDomainRule(nil), policy.domainRules...)
	}
	return &edgeDynamicGuardPolicy{
		Profile:             policy.profile,
		AllowHTTPSDowngrade: policy.allowHTTPSDowngrade,
		DomainRules:         rulesCopy,
		PreviousScheme:      claims.PreviousScheme,
		AllowRedirects:      policy.sourceEnabled(dynamicDiscoverySourceRedirect),
		MaxRedirects:        policy.limits.MaxRedirects,
		DeniedHosts:         deniedHosts,
	}
}

func tryRedirectDynamicResourceToEdgeNode(
	w http.ResponseWriter,
	r *http.Request,
	pm *ProxyManager,
	site Site,
	target *url.URL,
	outboundHeaders http.Header,
	claims dynamicCapabilityClaims,
	policy dynamicRedirectPolicy,
	selfTargets *dynamicSelfTargetPolicy,
) (handled bool, deniedReason string) {
	if pm == nil || pm.edges == nil || site.MainVideoStreamMode == mainVideoStreamModeDirect || site.EdgeRoutingMode == edgeRoutingModeMaster {
		return false, ""
	}
	if r == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false, ""
	}
	edgeCtx := edgeRequestContextFrom(r.Context())
	var decision edgeRouteDecision
	if site.EdgeRoutingMode == edgeRoutingModeEdgeFull {
		if !edgeCtx.edgeFullResolved {
			if !claims.Trusted && site.EdgePinnedNodeID > 0 {
				return false, dynamicObservationReasonRuntimeUnavailable
			}
			return false, ""
		}
		decision = edgeCtx.edgeFullDecision
	} else {
		decision = pm.edges.selectNodeForSessionDispatch(edgeCtx.clientIP, edgeCtx.shareTokenHash)
	}
	if decision.NodeID <= 0 {
		if decision.NodeID == 0 && pm != nil && pm.shares != nil && edgeCtx.shareTokenHash != "" {
			pm.shares.markMasterPlayback(edgeCtx.shareTokenHash, decision.NodeName)
		}
		return false, ""
	}
	var guard *edgeDynamicGuardPolicy
	followRedir := true
	if !claims.Trusted {
		if !pm.edges.nodeSupportsDynamicGuard(decision.NodeID) {
			if site.EdgeRoutingMode == edgeRoutingModeEdgeFull {
				// Bound edge_full session must keep its egress constraint and fail closed
				// rather than falling back to Master direct dial.
				return false, dynamicObservationReasonRuntimeUnavailable
			}
			return false, ""
		}
		guard = buildEdgeDynamicGuardPolicy(claims, policy, selfTargets)
		followRedir = guard.AllowRedirects
	}
	extraKeys := make([]string, 0, len(claims.RequiredHeaders))
	for _, h := range claims.RequiredHeaders {
		extraKeys = append(extraKeys, h.Name)
	}
	compact := compactEdgeHeaders(outboundHeaders, extraKeys)
	if writeEdgePlaybackRedirectWithGuard(w, r, pm, site, decision, target, compact, edgeCtx.clientIP, edgeCtx.shareUser, edgeCtx.shareTokenHash, followRedir, guard) {
		return true, ""
	}
	if !claims.Trusted && site.EdgeRoutingMode == edgeRoutingModeEdgeFull {
		return false, dynamicObservationReasonRuntimeUnavailable
	}
	return false, ""
}
