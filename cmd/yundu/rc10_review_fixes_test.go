package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// P1-6: panel install command must point at the fork, never upstream,
// and pin MERIDIAN_REPO so the fork script cannot fetch upstream
// releases. The node token rides in this command.
func TestEdgeNodeInstallCommandPointsAtFork(t *testing.T) {
	app := &App{}
	cmd := app.edgeNodeInstallCommand(11, 19090, "tok123", "https://api.example.com")
	if strings.Contains(cmd, "SonthyR") {
		t.Fatalf("install command still references upstream: %s", cmd)
	}
	if !strings.Contains(cmd, "raw.githubusercontent.com/MechanicF/nep-share/master/install.sh") {
		t.Fatalf("install command does not fetch fork install.sh: %s", cmd)
	}
	if !strings.Contains(cmd, "MERIDIAN_REPO=MechanicF/nep-share") {
		t.Fatalf("install command does not pin MERIDIAN_REPO to fork: %s", cmd)
	}
	if !strings.Contains(cmd, "--token tok123") {
		t.Fatalf("install command lost token: %s", cmd)
	}
	if uninstall := edgeNodeUninstallCommand(); strings.Contains(uninstall, "SonthyR") {
		t.Fatalf("uninstall command references upstream: %s", uninstall)
	}
}

// P2: a tripped ISP circuit must expire when probe reports stop
// arriving, instead of excluding the node forever.
func TestISPTripExpiresWithoutFreshProbeReports(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	fresh := map[string]*ispHealthState{
		ispGroupCM: {tripped: true, trippedAt: now.Add(-time.Hour), lastReportAt: now.Add(-time.Minute)},
	}
	if !isISPTrippedInMap(fresh, ispGroupCM, now) {
		t.Fatal("fresh trip should still exclude")
	}
	stale := map[string]*ispHealthState{
		ispGroupCM: {tripped: true, trippedAt: now.Add(-time.Hour), lastReportAt: now.Add(-ispTripExpiry - time.Minute)},
	}
	if isISPTrippedInMap(stale, ispGroupCM, now) {
		t.Fatal("stale trip should expire")
	}
	if anyISPTrippedInMap(stale, now) {
		t.Fatal("stale trip should not count as any-tripped")
	}
	// Legacy state without lastReportAt expires from trippedAt.
	legacy := map[string]*ispHealthState{
		ispGroupCM: {tripped: true, trippedAt: now.Add(-ispTripExpiry - time.Minute)},
	}
	if isISPTrippedInMap(legacy, ispGroupCM, now) {
		t.Fatal("legacy trip without report time should expire from trippedAt")
	}
	// "other" group needs all three tripped and active.
	other := map[string]*ispHealthState{}
	for _, g := range probeableISPGroups {
		other[g] = &ispHealthState{tripped: true, trippedAt: now, lastReportAt: now}
	}
	if !isISPTrippedInMap(other, ispGroupOther, now) {
		t.Fatal("all-tripped should exclude other group")
	}
	other[ispGroupCT].lastReportAt = now.Add(-ispTripExpiry - time.Minute)
	if isISPTrippedInMap(other, ispGroupOther, now) {
		t.Fatal("one expired trip should re-admit other group")
	}
}

// P2: Brutal rate is clamped to a sane cap.
func TestBrutalRateClamped(t *testing.T) {
	if got := clampBrutalUpMbps(910, "test"); got != 910 {
		t.Fatalf("normal rate changed: %d", got)
	}
	if got := clampBrutalUpMbps(91000, "test"); got != maxBrutalUpMbps {
		t.Fatalf("oversized rate not clamped: %d", got)
	}
	t.Setenv("MERIDIAN_BRUTAL_UP_MBPS", "99999")
	if cfg := loadBrutalConfig(); cfg == nil || cfg.upMbps != maxBrutalUpMbps {
		t.Fatalf("env rate not clamped: %+v", cfg)
	}
}

// P2: balance load counts agent-reported streams, not only share
// watching sessions.
func TestBalanceLoadCountsAgentStreams(t *testing.T) {
	candidates := []balanceCandidate{
		{nodeID: 1, maxBalanceStreams: 2, fallbackStreams: 5}, // busy with uncounted streams
		{nodeID: 2, maxBalanceStreams: 2, fallbackStreams: 0},
	}
	watching := map[int64]int{1: 0, 2: 1}
	chosen := pickBalanceCandidateLocked(candidates, watching, true, 0, false)
	if chosen == nil || chosen.nodeID != 2 {
		t.Fatalf("expected node 2 (node 1 busy via agent streams), got %+v", chosen)
	}
	// Watching count above agent count still wins (no double count).
	candidates[0].fallbackStreams = 1
	watching[1] = 3
	watching[2] = 0
	chosen = pickBalanceCandidateLocked(candidates, watching, true, 0, false)
	if chosen == nil || chosen.nodeID != 2 {
		t.Fatalf("expected node 2 (node 1 at watching cap), got %+v", chosen)
	}
}

// P2: share-login failures feed both IP and account limiter keys;
// success clears them.
func TestShareLoginLimiterDualKey(t *testing.T) {
	rt := &shareUserRuntime{}
	pending := &shareLoginPending{
		rt:             rt,
		limiterIPKey:   "share-login-ip:203.0.113.9",
		limiterAcctKey: "share-login-acct:1:alice",
	}
	for i := 0; i < maxLoginFailures; i++ {
		capture := newShareLoginCapture(httptest.NewRecorder())
		capture.status = http.StatusUnauthorized
		capture.passthrough = true // body already streamed; still counts
		capture.finish(pending)
	}
	now := time.Now()
	if allowed, _ := rt.shareLoginLimiter().allow(pending.limiterIPKey, now); allowed {
		t.Fatal("IP key should be blocked after repeated failures")
	}
	if allowed, _ := rt.shareLoginLimiter().allow(pending.limiterAcctKey, now); allowed {
		t.Fatal("account key should be blocked after repeated failures")
	}
	// A different account from a different IP is unaffected.
	if allowed, _ := rt.shareLoginLimiter().allow("share-login-acct:1:bob", now); !allowed {
		t.Fatal("unrelated account should not be blocked")
	}
}

// P2: failed heartbeat authentication is rate limited per IP+node.
func TestHeartbeatAuthFailureRateLimited(t *testing.T) {
	app := &App{pm: &ProxyManager{edges: &edgeNodeRuntime{nodes: map[int64]*edgeNodeLiveState{}}}}
	doHeartbeat := func() int {
		req := httptest.NewRequest(http.MethodPost, "/api/agent/heartbeat", strings.NewReader(`{}`))
		req.Header.Set("X-Yundu-Node-ID", "7")
		req.Header.Set("X-Yundu-Node-Token", "wrong-token")
		req.RemoteAddr = "203.0.113.9:12345"
		rec := httptest.NewRecorder()
		app.handleAgentHeartbeat(rec, req)
		return rec.Code
	}
	for i := 0; i < maxLoginFailures; i++ {
		if code := doHeartbeat(); code != http.StatusUnauthorized {
			t.Fatalf("attempt %d status=%d, want 401", i, code)
		}
	}
	if code := doHeartbeat(); code != http.StatusTooManyRequests {
		t.Fatalf("after %d failures status=%d, want 429", maxLoginFailures, code)
	}
}

// P1-9: fallback-switch diagnostics are distinguishable from
// rejections in the tracker.
func TestFallbackSwitchDiagnosticPrefix(t *testing.T) {
	tracker := &requestLogAuditTracker{}
	tracker.SetDiagnostic("fallback_switch:url_target_host", "aa4c5a55")
	diagnostic, _ := tracker.GetDiagnostic()
	if !strings.HasPrefix(diagnostic, "fallback_switch:") {
		t.Fatalf("diagnostic=%q", diagnostic)
	}
}
