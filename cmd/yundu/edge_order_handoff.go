package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"
)

const edgeOrderUnavailable = "线路切换暂未完成，请稍后重试"

const (
	edgeOrderLogoutPending = 1
	edgeOrderOldLoggedOut  = 2
)

type edgeOrderStrictLogout struct{}

type edgeOrderLogoutIdentity struct{ client, device, deviceID string }

type edgeOrderAttempt struct {
	NodeID        int64  `json:"node"`
	Revision      int64  `json:"revision"`
	CleanupCipher string `json:"cleanup,omitempty"`
	Unconfirmed   bool   `json:"unconfirmed,omitempty"`
}

type edgeOrderLoginFailure struct {
	err              error
	uncertain        bool
	cleanupCipher    string
	identityMismatch bool
}

type edgeFullSocket struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Called with the same session lock as the handoff. A request gets one
// snapshot for both the egress and the outgoing Emby identity.
func (rt *shareUserRuntime) admitEdgeFullRequest(r *http.Request, tokenHash string, siteID int64) (*http.Request, shareSessionEntry, bool, func()) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	entry, exists := rt.sessions[tokenHash]
	if !exists || entry.siteID != siteID {
		return r, entry, false, func() {}
	}
	act := rt.activity[tokenHash]
	if act == nil {
		act = &shareSessionActivity{}
		rt.activity[tokenHash] = act
	}
	if hasUpgradeIntent(r) {
		ctx, cancel := context.WithCancel(r.Context())
		socket := edgeFullSocket{cancel: cancel, done: make(chan struct{})}
		if act.edgeFullSockets == nil {
			act.edgeFullSockets = make(map[*http.Request]edgeFullSocket)
		}
		r = r.WithContext(ctx)
		act.edgeFullSockets[r] = socket
		return r, entry, true, func() {
			cancel()
			rt.mu.Lock()
			delete(act.edgeFullSockets, r)
			rt.mu.Unlock()
			close(socket.done)
		}
	}
	if act.edgeFullRequests == 0 {
		act.edgeFullIdle = make(chan struct{})
	}
	stopping := isSharePlaybackStoppedRequest(r)
	if stopping {
		act.edgeFullStops++
	}
	act.edgeFullRequests++
	return r, entry, true, func() {
		rt.mu.Lock()
		act.edgeFullRequests--
		if stopping {
			act.edgeFullStops--
		}
		if act.edgeFullRequests == 0 {
			close(act.edgeFullIdle)
			act.edgeFullIdle = nil
		}
		rt.mu.Unlock()
	}
}

func (rt *shareUserRuntime) closeEdgeFullSockets(ctx context.Context, hash string) bool {
	rt.mu.RLock()
	var closing []<-chan struct{}
	if act := rt.activity[hash]; act != nil {
		for _, socket := range act.edgeFullSockets {
			socket.cancel()
			closing = append(closing, socket.done)
		}
	}
	rt.mu.RUnlock()
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for _, done := range closing {
		select {
		case <-done:
		case <-wait.Done():
			return false
		}
	}
	return true
}

func (rt *shareUserRuntime) recordEdgeOrderState(hash string, entry shareSessionEntry) (int, string) {
	rt.sessionStoreMu.Lock()
	defer rt.sessionStoreMu.Unlock()
	rt.mu.RLock()
	cur, exists := rt.sessions[hash]
	rt.mu.RUnlock()
	if !exists || !cur.sameHandoffSource(entry) {
		return http.StatusServiceUnavailable, edgeOrderUnavailable
	}
	var attempt []byte
	if entry.edgeOrderAttempt.NodeID != 0 {
		var err error
		attempt, err = json.Marshal(entry.edgeOrderAttempt)
		if err != nil {
			return http.StatusServiceUnavailable, edgeOrderUnavailable
		}
	}
	res, err := rt.db.db.Exec(`UPDATE share_user_sessions SET balance_order_revision=?, edge_order_recovery=?, edge_order_attempt=?, client_ip=? WHERE token_hash=? AND site_id=?`, entry.balanceOrderRevision, entry.edgeOrderRecovery, string(attempt), entry.clientIP, hash, entry.siteID)
	if err != nil {
		log.Printf("share session #%d: save route order transition: %v", entry.userID, err)
		return http.StatusServiceUnavailable, edgeOrderUnavailable
	}
	if affected, err := res.RowsAffected(); err != nil || affected != 1 {
		return http.StatusServiceUnavailable, edgeOrderUnavailable
	}
	rt.mu.Lock()
	cur = rt.sessions[hash]
	cur.balanceOrderRevision = entry.balanceOrderRevision
	cur.edgeOrderRecovery = entry.edgeOrderRecovery
	cur.edgeOrderAttempt = entry.edgeOrderAttempt
	cur.ispGroup = entry.ispGroup
	if cur.clientIP == entry.clientIP {
		delete(rt.dirtyClientIP, hash)
	}
	rt.sessions[hash] = cur
	rt.mu.Unlock()
	return 0, ""
}

func (rt *shareUserRuntime) deferEdgeOrderRetry(hash string) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if entry, exists := rt.sessions[hash]; exists {
		entry.edgeOrderRetryAt = time.Now().Add(shareHandoffCooldown)
		rt.sessions[hash] = entry
	}
}

func (rt *shareUserRuntime) recordEdgeFullStopResult(hash string, status int) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if act := rt.activity[hash]; act != nil {
		if act.playing {
			return
		}
		act.edgeFullStopped = status >= 200 && status < 300
		if act.edgeFullStopped {
			if act.activeStreams == 0 {
				act.lastPlaybackAt = time.Time{}
			}
			act.edgeFullStopUnconfirmedUntil = time.Time{}
		} else {
			act.edgeFullStopUnconfirmedUntil = time.Now().Add(sharePlayingIdleTimeout)
		}
	}
}

func (rt *shareUserRuntime) handoffEdgeBalanceOrder(ctx context.Context, inst *ProxyInstance, r *http.Request, hash, clientIP string, entry shareSessionEntry, eval edgeHandoffEval, wasWatching bool) (int, string) {
	if time.Now().Before(entry.edgeOrderRetryAt) {
		if entry.edgeOrderRecovery != 0 {
			return http.StatusServiceUnavailable, edgeOrderUnavailable
		}
		return 0, ""
	}
	starting := isSharePlaybackStartRequest(r) || isShareActiveMediaRequest(r) || isPlaybackInfoRequest(r.URL.Path)
	if entry.edgeOrderRecovery == 0 {
		if isSharePlaybackStoppedRequest(r) || isSharePlaybackProgressRequest(r) {
			return 0, ""
		}
		rt.mu.RLock()
		var idle <-chan struct{}
		var stopUnconfirmed, stopping bool
		if act := rt.activity[hash]; act != nil {
			idle = act.edgeFullIdle
			stopping = act.edgeFullStops > 0
			stopUnconfirmed = time.Now().Before(act.edgeFullStopUnconfirmedUntil)
		}
		rt.mu.RUnlock()
		if stopUnconfirmed || (wasWatching && !(starting && stopping)) {
			return 0, ""
		}
		if !eval.shouldHandoff {
			entry.balanceOrderRevision = eval.targetDecision.balanceOrderRevision
			return rt.recordEdgeOrderState(hash, entry)
		}
		if idle != nil {
			wait, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			select {
			case <-idle:
			case <-wait.Done():
				if starting {
					return http.StatusServiceUnavailable, edgeOrderUnavailable
				}
				return 0, ""
			}
			rt.mu.RLock()
			act := rt.activity[hash]
			stillWatching := act.isWatching(time.Now())
			stopUnconfirmed = act != nil && time.Now().Before(act.edgeFullStopUnconfirmedUntil)
			rt.mu.RUnlock()
			if stillWatching || stopUnconfirmed {
				return 0, ""
			}
		}
	}

	cred, hasCred := rt.handoffCredentials(inst.Site.ID, entry.siteAccountID)
	if !hasCred || inst.shareLogout == nil || entry.upstreamToken == "" {
		if entry.edgeOrderRecovery != 0 {
			return http.StatusServiceUnavailable, edgeOrderUnavailable
		}
		return 0, ""
	}
	oldDecision, _, oldErr := resolveEdgeFullDecision(rt.pm, inst.Site, clientIP, entry.egressNodeID, false)
	if entry.edgeOrderRecovery == 0 {
		if oldErr != nil {
			return 0, ""
		}
		if oldDecision.NodeID > 0 {
			status := retireEdgeOrderPlayback(ctx, oldDecision, inst.Site.ID, hash)
			if status == http.StatusConflict && starting {
				// Stopped can arrive just before the last Range connection closes.
				// Hold a new playback briefly instead of starting it on B.
				wait, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				ticker := time.NewTicker(150 * time.Millisecond)
				defer ticker.Stop()
				for status == http.StatusConflict {
					select {
					case <-ticker.C:
						status = retireEdgeOrderPlayback(wait, oldDecision, inst.Site.ID, hash)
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
					rt.deferEdgeOrderRetry(hash)
					log.Printf("[%s] edge_full route order: cannot retire playback on %s (HTTP %d)", inst.Site.Name, oldDecision.NodeName, status)
				}
				return 0, ""
			}
		}
		if !rt.closeEdgeFullSockets(ctx, hash) {
			return http.StatusServiceUnavailable, edgeOrderUnavailable
		}
		entry.edgeOrderRecovery = edgeOrderLogoutPending
		if status, message := rt.recordEdgeOrderState(hash, entry); status != 0 {
			return status, message
		}
		ctx = context.WithoutCancel(ctx)
		if err := edgeOrderLogout(ctx, inst, r, oldDecision, entry, entry.upstreamToken); err == nil {
			entry.edgeOrderRecovery = edgeOrderOldLoggedOut
			if status, _ := rt.recordEdgeOrderState(hash, entry); status != 0 {
				entry.edgeOrderRecovery = edgeOrderLogoutPending
			}
		} else {
			log.Printf("[%s] edge_full route order old logout failed: %v", inst.Site.Name, err)
		}
	}

	ctx = context.WithoutCancel(ctx)
	if entry.edgeOrderRecovery == edgeOrderLogoutPending && entry.edgeOrderAttempt.NodeID == 0 && eval.shouldHandoff {
		oldCleanupDecision, oldCleanupErr := resolveEdgeFullCleanupDecision(rt.pm, inst.Site, entry.egressNodeID)
		if oldCleanupErr == nil {
			if err := edgeOrderLogout(ctx, inst, r, oldCleanupDecision, entry, entry.upstreamToken); err == nil {
				entry.edgeOrderRecovery = edgeOrderOldLoggedOut
				if status, _ := rt.recordEdgeOrderState(hash, entry); status != 0 {
					entry.edgeOrderRecovery = edgeOrderLogoutPending
				}
			} else {
				log.Printf("[%s] edge_full recovery old logout retry failed: %v", inst.Site.Name, err)
				if oldErr != nil {
					rt.deferEdgeOrderRetry(hash)
					return http.StatusServiceUnavailable, edgeOrderUnavailable
				}
			}
		}
	}
	if attempt := entry.edgeOrderAttempt; attempt.NodeID != 0 {
		decision, _, err := resolveEdgeFullDecision(rt.pm, inst.Site, clientIP, attempt.NodeID, false)
		if err != nil {
			rt.deferEdgeOrderRetry(hash)
			return http.StatusServiceUnavailable, edgeOrderUnavailable
		}
		if attempt.CleanupCipher != "" {
			token, err := decryptSiteAccountSecret(attempt.CleanupCipher)
			if err != nil || edgeOrderLogout(ctx, inst, r, decision, entry, token) != nil {
				rt.deferEdgeOrderRetry(hash)
				return http.StatusServiceUnavailable, edgeOrderUnavailable
			}
			if !attempt.Unconfirmed {
				entry.edgeOrderAttempt = edgeOrderAttempt{}
				eval.shouldHandoff = false // Recovery on B follows confirmed cleanup on A.
			} else {
				entry.edgeOrderAttempt.CleanupCipher = ""
			}
			if status, message := rt.recordEdgeOrderState(hash, entry); status != 0 {
				return status, message
			}
		}
		if entry.edgeOrderAttempt.NodeID != 0 {
			ok, _, identityMismatch := rt.tryEdgeOrderLogin(ctx, inst, r, hash, &entry, cred, decision, attempt.NodeID, clientIP, eval.clientISPGroup, attempt.Revision)
			if ok {
				if attempt.NodeID == entry.egressNodeID {
					rt.deferEdgeOrderRetry(hash)
				}
				return 0, ""
			}
			if identityMismatch {
				rt.dropLocalSession(hash, entry)
				return http.StatusUnauthorized, "源站账号信息已变更，请重新登录"
			}
			rt.deferEdgeOrderRetry(hash)
			return http.StatusServiceUnavailable, edgeOrderUnavailable
		}
	}
	if entry.edgeOrderRecovery == edgeOrderOldLoggedOut && eval.shouldHandoff {
		targetDecision := eval.targetDecision
		if eval.targetLockedID > 0 {
			resolvedTarget, _, targetErr := resolveEdgeFullDecision(rt.pm, inst.Site, clientIP, eval.targetLockedID, false)
			if targetErr != nil {
				rt.deferEdgeOrderRetry(hash)
				return http.StatusServiceUnavailable, edgeOrderUnavailable
			}
			targetDecision = resolvedTarget
		}
		ok, safeToRestore, identityMismatch := rt.tryEdgeOrderLogin(ctx, inst, r, hash, &entry, cred, targetDecision, eval.targetLockedID,
			clientIP, eval.clientISPGroup, eval.targetDecision.balanceOrderRevision)
		if ok {
			log.Printf("[%s] edge_full route order switched to %s", inst.Site.Name, targetDecision.NodeName)
			return 0, ""
		}
		if identityMismatch {
			rt.dropLocalSession(hash, entry)
			return http.StatusUnauthorized, "源站账号信息已变更，请重新登录"
		}
		if !safeToRestore {
			rt.deferEdgeOrderRetry(hash)
			return http.StatusServiceUnavailable, edgeOrderUnavailable
		}
	}
	// Recover the same account on the old egress. Keep the client session
	// available for a retry even when source authentication fails on both nodes.
	if oldErr != nil {
		rt.deferEdgeOrderRetry(hash)
		return http.StatusServiceUnavailable, edgeOrderUnavailable
	}
	ok, _, identityMismatch := rt.tryEdgeOrderLogin(ctx, inst, r, hash, &entry, cred, oldDecision, entry.egressNodeID,
		"", entry.ispGroup, entry.balanceOrderRevision)
	if identityMismatch {
		rt.dropLocalSession(hash, entry)
		return http.StatusUnauthorized, "源站账号信息已变更，请重新登录"
	}
	rt.deferEdgeOrderRetry(hash)
	if !ok {
		return http.StatusServiceUnavailable, edgeOrderUnavailable
	}
	return 0, ""
}

func (rt *shareUserRuntime) logoutStoredOrderAttempt(ctx context.Context, siteID int64, attempt edgeOrderAttempt) {
	if rt.pm == nil || attempt.NodeID == 0 {
		return
	}
	rt.pm.mu.RLock()
	inst := rt.pm.proxies[siteID]
	rt.pm.mu.RUnlock()
	if inst == nil || inst.shareLogout == nil {
		return
	}
	var decision edgeRouteDecision
	if attempt.NodeID > 0 {
		if rt.pm.edges == nil {
			return
		}
		var ok bool
		decision, ok = rt.pm.edges.nodeDecisionByID(attempt.NodeID)
		if !ok {
			return
		}
	}
	token, err := decryptSiteAccountSecret(attempt.CleanupCipher)
	if err != nil || token == "" {
		return
	}
	go func() {
		cleanup, cancel := context.WithTimeout(edgeOrderEgressContext(context.WithoutCancel(ctx), nil, decision), shareLogoutTimeout)
		defer cancel()
		if err := inst.shareLogout(cleanup, token); err != nil {
			log.Printf("[%s] edge_full route order revoked token cleanup failed: %v", inst.Site.Name, err)
		}
	}()
}

// Journal the destination before contacting Emby. A failed or interrupted
// attempt with an ambiguous result pins retries to that egress until a token
// is committed or the known uncommitted token is confirmed logged out.
func (rt *shareUserRuntime) tryEdgeOrderLogin(ctx context.Context, inst *ProxyInstance, r *http.Request, hash string, entry *shareSessionEntry, cred shareUpstreamCandidate,
	decision edgeRouteDecision, nodeID int64, clientIP, group string, revision int64) (ok, safeToRestore, identityMismatch bool) {
	retrying := entry.edgeOrderAttempt.NodeID != 0
	if !retrying {
		entry.edgeOrderAttempt = edgeOrderAttempt{NodeID: nodeID, Revision: revision}
		if status, _ := rt.recordEdgeOrderState(hash, *entry); status != 0 {
			return false, false, false
		}
	} else if entry.edgeOrderAttempt.CleanupCipher == "" && !entry.edgeOrderAttempt.Unconfirmed {
		// A restart may have occurred after Emby accepted the previously
		// journaled login but before the response or token was recorded.
		entry.edgeOrderAttempt.Unconfirmed = true
		if status, _ := rt.recordEdgeOrderState(hash, *entry); status != 0 {
			return false, false, false
		}
	}
	failure := rt.edgeOrderLogin(ctx, inst, r, hash, *entry, cred, decision, nodeID, clientIP, group, revision)
	if failure == nil {
		return true, false, false
	}
	log.Printf("[%s] edge_full route order authentication on %s: %v", inst.Site.Name, decision.NodeName, failure.err)
	if !retrying && !failure.uncertain {
		entry.edgeOrderAttempt = edgeOrderAttempt{}
		status, _ := rt.recordEdgeOrderState(hash, *entry)
		return false, status == 0, failure.identityMismatch
	}
	if failure.cleanupCipher != "" {
		entry.edgeOrderAttempt.CleanupCipher = failure.cleanupCipher
	}
	if (retrying || failure.uncertain) && failure.cleanupCipher == "" {
		entry.edgeOrderAttempt.Unconfirmed = true
	}
	_, _ = rt.recordEdgeOrderState(hash, *entry)
	return false, false, false
}

func edgeOrderEgressContext(ctx context.Context, r *http.Request, decision edgeRouteDecision) context.Context {
	ctx = withShareHandoffClientHeaders(ctx, r)
	if decision.NodeID > 0 {
		ctx = withEdgeEgressTarget(ctx, edgeEgressTarget{
			NodeID: decision.NodeID, NodeName: decision.NodeName, PublicURL: decision.PublicURL, Token: decision.Token,
		})
	}
	return ctx
}

func edgeOrderLogout(ctx context.Context, inst *ProxyInstance, r *http.Request, decision edgeRouteDecision, entry shareSessionEntry, token string) error {
	ctx = context.WithValue(ctx, edgeOrderStrictLogout{}, edgeOrderLogoutIdentity{entry.clientName, entry.deviceName, entry.deviceID})
	ctx, cancel := context.WithTimeout(edgeOrderEgressContext(ctx, r, decision), shareLogoutTimeout)
	defer cancel()
	return inst.shareLogout(ctx, token)
}

func (rt *shareUserRuntime) edgeOrderLogin(ctx context.Context, inst *ProxyInstance, r *http.Request, hash string, entry shareSessionEntry, cred shareUpstreamCandidate,
	decision edgeRouteDecision, nodeID int64, clientIP, group string, revision int64) *edgeOrderLoginFailure {
	rt.mu.RLock()
	cur, active := rt.sessions[hash]
	rt.mu.RUnlock()
	if !active || !cur.sameHandoffSource(entry) {
		return &edgeOrderLoginFailure{err: fmt.Errorf("client session changed")}
	}
	loginCtx, cancel := context.WithTimeout(edgeOrderEgressContext(ctx, r, decision), shareHandoffLoginTimeout)
	token, uid, status, err := inst.shareLogin(loginCtx, cred.username, cred.password, entry.deviceID, entry.deviceName, entry.clientName)
	cancel()
	if err != nil || status != http.StatusOK || token == "" {
		return &edgeOrderLoginFailure{
			err: fmt.Errorf("source sign-in status %d: %v", status, err), uncertain: status < 400 || status >= 500,
		}
	}
	var commitErr error
	identityMismatch := false
	if entry.upstreamUID != "" && uid != "" && uid != entry.upstreamUID {
		commitErr = fmt.Errorf("source user identity changed")
		identityMismatch = true
	} else if encrypted, err := encryptSiteAccountSecret(token); err != nil {
		commitErr = err
	} else if status, _ := rt.commitEdgeFullHandoff(hash, entry, token, uid, encrypted, clientIP, group, nodeID, decision.NodeName, revision); status != 0 {
		commitErr = fmt.Errorf("save source session status %d", status)
	}
	if commitErr != nil {
		if err := edgeOrderLogout(ctx, inst, r, decision, entry, token); err != nil {
			log.Printf("[%s] edge_full route order uncommitted token logout failed: %v", inst.Site.Name, err)
			cipher, _ := encryptSiteAccountSecret(token)
			return &edgeOrderLoginFailure{err: commitErr, uncertain: true, cleanupCipher: cipher, identityMismatch: identityMismatch}
		}
		return &edgeOrderLoginFailure{err: commitErr, identityMismatch: identityMismatch}
	}
	return nil
}
