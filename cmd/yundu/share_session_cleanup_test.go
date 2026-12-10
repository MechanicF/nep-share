package main

import (
	"testing"
	"time"
)

// registerCleanupTestSession registers a session for userID on siteID with
// the given token and device, like a login that produced a fresh upstream
// token.
func registerCleanupTestSession(t *testing.T, app *App, userID, siteID int64, token, deviceID string) {
	t.Helper()
	app.pm.shares.mu.RLock()
	userState := app.pm.shares.users[userID]
	app.pm.shares.mu.RUnlock()
	if userState == nil {
		t.Fatalf("share user %d not loaded", userID)
	}
	pending := &shareLoginPending{
		rt: app.pm.shares, user: userState, siteID: siteID,
		deviceID: deviceID, device: "TestDevice", client: "TestClient", clientIP: "1.2.3.4",
	}
	if err := app.pm.shares.registerSession(pending, token, "uid-cleanup"); err != nil {
		t.Fatalf("registerSession(%s, %s): %v", token, deviceID, err)
	}
}

func cleanupTestSessionHashes(t *testing.T, app *App, userID int64) map[string]bool {
	t.Helper()
	sessions, err := app.pm.shares.listSessions(userID)
	if err != nil {
		t.Fatalf("listSessions: %v", err)
	}
	hashes := make(map[string]bool, len(sessions))
	for _, session := range sessions {
		hashes[session.TokenHash] = true
	}
	return hashes
}

func TestSameDeviceReloginReplacesOldSession(t *testing.T) {
	app := newTestApp(t)
	fake := newFakeShareUpstream(t)
	site, _ := startShareTestSite(t, app, fake.server.URL)
	userID := createShareUserWithRouteForTest(t, app, site.ID, 0, "friend")

	registerCleanupTestSession(t, app, userID, site.ID, "upstream-token-old", "dev-1")
	registerCleanupTestSession(t, app, userID, site.ID, "upstream-token-other", "dev-2")
	if got := app.pm.shares.deviceCount(userID); got != 2 {
		t.Fatalf("devices = %d, want 2", got)
	}

	// Same device signs in again with a fresh upstream token: the old
	// session of that device on the same site is replaced, the other
	// device is untouched, and there is still no device count limit.
	registerCleanupTestSession(t, app, userID, site.ID, "upstream-token-new", "dev-1")
	hashes := cleanupTestSessionHashes(t, app, userID)
	if len(hashes) != 2 {
		t.Fatalf("sessions = %d, want 2", len(hashes))
	}
	if hashes[shareTokenHash("upstream-token-old")] {
		t.Fatalf("old same-device session was not replaced")
	}
	if !hashes[shareTokenHash("upstream-token-new")] {
		t.Fatalf("new same-device session missing")
	}
	if !hashes[shareTokenHash("upstream-token-other")] {
		t.Fatalf("other device session was wrongly revoked")
	}
	if got := app.pm.shares.deviceCount(userID); got != 2 {
		t.Fatalf("devices after re-login = %d, want 2", got)
	}
	// The replaced token was logged out upstream (async, poll briefly).
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, loggedOut := fake.snapshot()
		for _, tok := range loggedOut {
			if tok == "upstream-token-old" {
				return
			}
		}
		if time.Now().After(deadline) {
			_, loggedOut := fake.snapshot()
			t.Fatalf("old token was not logged out upstream, loggedOut=%v", loggedOut)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Same-device re-login while the old session is still streaming must
// replace the session locally but NOT log the old token out upstream,
// or the in-flight video is cut mid-playback.
func TestSameDeviceReloginSkipsUpstreamLogoutWhileWatching(t *testing.T) {
	app := newTestApp(t)
	fake := newFakeShareUpstream(t)
	site, _ := startShareTestSite(t, app, fake.server.URL)
	userID := createShareUserWithRouteForTest(t, app, site.ID, 0, "friend")

	registerCleanupTestSession(t, app, userID, site.ID, "upstream-token-old", "dev-1")
	registerCleanupTestSession(t, app, userID, site.ID, "upstream-token-other", "dev-2")

	// The old session is mid-playback: one active stream.
	oldHash := shareTokenHash("upstream-token-old")
	app.pm.shares.mu.Lock()
	app.pm.shares.activity[oldHash] = &shareSessionActivity{activeStreams: 1, playing: true, lastPlaybackAt: time.Now()}
	app.pm.shares.mu.Unlock()

	registerCleanupTestSession(t, app, userID, site.ID, "upstream-token-new", "dev-1")
	hashes := cleanupTestSessionHashes(t, app, userID)
	if hashes[oldHash] {
		t.Fatalf("old same-device session was not replaced")
	}
	if !hashes[shareTokenHash("upstream-token-new")] {
		t.Fatalf("new same-device session missing")
	}
	if !hashes[shareTokenHash("upstream-token-other")] {
		t.Fatalf("other device session was wrongly revoked")
	}

	// The replaced token must NOT be logged out upstream while it is
	// still streaming (logout is async, so wait briefly first).
	time.Sleep(300 * time.Millisecond)
	_, loggedOut := fake.snapshot()
	for _, tok := range loggedOut {
		if tok == "upstream-token-old" {
			t.Fatalf("watching token was logged out upstream, loggedOut=%v", loggedOut)
		}
	}
}

func TestPruneStaleShareSessions(t *testing.T) {
	app := newTestApp(t)
	fake := newFakeShareUpstream(t)
	site, _ := startShareTestSite(t, app, fake.server.URL)
	userID := createShareUserWithRouteForTest(t, app, site.ID, 0, "friend")

	registerCleanupTestSession(t, app, userID, site.ID, "upstream-token-stale", "dev-1")
	registerCleanupTestSession(t, app, userID, site.ID, "upstream-token-recent", "dev-2")
	registerCleanupTestSession(t, app, userID, site.ID, "upstream-token-almost", "dev-3")
	now := time.Now()
	backdate := func(token string, age time.Duration) {
		t.Helper()
		at := now.Add(-age).UTC().Format("2006-01-02 15:04:05")
		if _, err := app.db.db.Exec(`UPDATE share_user_sessions SET last_seen_at=? WHERE token_hash=?`, at, shareTokenHash(token)); err != nil {
			t.Fatalf("backdate %s: %v", token, err)
		}
	}
	backdate("upstream-token-stale", 31*24*time.Hour)
	backdate("upstream-token-almost", 29*24*time.Hour)
	// The stale session also looks untouched in memory, like a session
	// reloaded from disk at startup.
	app.pm.shares.mu.Lock()
	app.pm.shares.lastSeen[shareTokenHash("upstream-token-stale")] = now.Add(-31 * 24 * time.Hour)
	app.pm.shares.mu.Unlock()

	pruned, err := app.pm.shares.pruneStaleSessions(now)
	if err != nil {
		t.Fatalf("pruneStaleSessions: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("pruned = %d, want 1", pruned)
	}
	hashes := cleanupTestSessionHashes(t, app, userID)
	if hashes[shareTokenHash("upstream-token-stale")] {
		t.Fatalf("stale session was not pruned")
	}
	if !hashes[shareTokenHash("upstream-token-recent")] || !hashes[shareTokenHash("upstream-token-almost")] {
		t.Fatalf("fresh sessions were wrongly pruned, hashes=%v", hashes)
	}
	// Memory dropped the stale entry too.
	app.pm.shares.mu.RLock()
	_, inMemory := app.pm.shares.sessions[shareTokenHash("upstream-token-stale")]
	app.pm.shares.mu.RUnlock()
	if inMemory {
		t.Fatalf("stale session still in memory")
	}

	// Second run is a no-op.
	pruned, err = app.pm.shares.pruneStaleSessions(now)
	if err != nil {
		t.Fatalf("pruneStaleSessions again: %v", err)
	}
	if pruned != 0 {
		t.Fatalf("second prune = %d, want 0", pruned)
	}
}

func TestSameDeviceReloginLogsOutUpstreamWhenNotWatching(t *testing.T) {
	app := newTestApp(t)
	fake := newFakeShareUpstream(t)
	site, _ := startShareTestSite(t, app, fake.server.URL)
	userID := createShareUserWithRouteForTest(t, app, site.ID, 0, "friend")

	registerCleanupTestSession(t, app, userID, site.ID, "upstream-token-old", "dev-1")
	registerCleanupTestSession(t, app, userID, site.ID, "upstream-token-other", "dev-2")

	// The old session is idle: no activity record at all, so the
	// replacement must log it out upstream (unlike the watching case).
	registerCleanupTestSession(t, app, userID, site.ID, "upstream-token-new", "dev-1")
	hashes := cleanupTestSessionHashes(t, app, userID)
	if hashes[shareTokenHash("upstream-token-old")] {
		t.Fatalf("old same-device session was not replaced")
	}

	// Logout is async: poll briefly instead of a fixed sleep.
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, loggedOut := fake.snapshot()
		for _, tok := range loggedOut {
			if tok == "upstream-token-old" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("idle token was not logged out upstream, loggedOut=%v", loggedOut)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
