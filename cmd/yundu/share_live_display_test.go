package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func liveDisplayInt64Ptr(v int64) *int64 { return &v }

func liveDisplayLiveView(t *testing.T, app *App) liveShareSessionView {
	t.Helper()
	sessions, err := app.pm.shares.listAllLiveSessions()
	if err != nil || len(sessions) != 1 {
		t.Fatalf("live sessions = %d, err=%v", len(sessions), err)
	}
	return sessions[0]
}

func TestFreshNodeName(t *testing.T) {
	now := time.Now()
	act := &shareSessionActivity{lastNodeName: "移动-01", lastNodeAt: now}
	if name, ok := act.freshNodeName(now); !ok || name != "移动-01" {
		t.Fatalf("fresh observation rejected: name=%q ok=%t", name, ok)
	}
	if _, ok := act.freshNodeName(now.Add(5 * time.Minute)); !ok {
		t.Fatal("observation exactly at the 5-minute bound expired too early")
	}
	if _, ok := act.freshNodeName(now.Add(6 * time.Minute)); ok {
		t.Fatal("6-minute-old node observation still shown as current")
	}
	act.lastNodeAt = time.Time{}
	if _, ok := act.freshNodeName(now); ok {
		t.Fatal("node name without any timestamp shown as current")
	}
	act.lastNodeName = ""
	act.lastNodeAt = now
	if _, ok := act.freshNodeName(now); ok {
		t.Fatal("empty node name shown as current")
	}
	var nilAct *shareSessionActivity
	if _, ok := nilAct.freshNodeName(now); ok {
		t.Fatal("nil activity reported a fresh node")
	}
}

// TestLiveNodeNameExpiresAfterFiveMinutes covers the dashboard regression:
// a playing session keeps its last node name only while the observation is
// fresh; once it ages out the row shows no node instead of a stale one,
// while the session still counts as playing and keeps its playback time.
func TestLiveNodeNameExpiresAfterFiveMinutes(t *testing.T) {
	app := newTestApp(t)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"AccessToken":"upstream-token-1","User":{"Id":"real-user","Name":"real-user"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()
	site, base := startShareTestSite(t, app, origin.URL)
	_ = createShareUserForTest(t, app, site.ID, 0)
	if resp, body := doShareLogin(t, base, "friend", "friend-pass"); resp.StatusCode != http.StatusOK {
		t.Fatalf("login status=%d body=%s", resp.StatusCode, body)
	}
	var tokenHash string
	for hash := range app.pm.shares.sessions {
		tokenHash = hash
	}
	if tokenHash == "" {
		t.Fatal("no session after login")
	}

	app.pm.shares.markEdgePlayback(tokenHash, 7, "移动-01")
	view := liveDisplayLiveView(t, app)
	if !view.Playing {
		t.Fatalf("session not playing after markEdgePlayback: %+v", view)
	}
	if view.NodeName != "移动-01" {
		t.Fatalf("node name = %q, want 移动-01", view.NodeName)
	}
	if view.LastPlaybackAt == "" {
		t.Fatalf("last_playback_at empty on a playing session: %+v", view)
	}

	// Age only the node observation past the 5-minute bound. Playback
	// itself is still fresh, so the row must stay "playing" with its
	// playback time, but must no longer claim a node.
	app.pm.shares.mu.Lock()
	act := app.pm.shares.activity[tokenHash]
	act.lastNodeAt = time.Now().Add(-6 * time.Minute)
	app.pm.shares.mu.Unlock()
	stale := liveDisplayLiveView(t, app)
	if !stale.Playing {
		t.Fatalf("aged node observation stopped the session playing: %+v", stale)
	}
	if stale.NodeName != "" {
		t.Fatalf("stale node name still shown: %q", stale.NodeName)
	}
	if stale.LastPlaybackAt == "" {
		t.Fatalf("last_playback_at lost when the node expired: %+v", stale)
	}
}

func TestPlaybackTitleReportQueryFallback(t *testing.T) {
	// Query-only progress: empty body, fields in the URL.
	req := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Progress?ItemId=ep-9&PlaySessionId=p9&PositionTicks=14580000000&IsPaused=true", strings.NewReader(""))
	report, ok := readPlaybackTitleReport(req)
	if !ok {
		t.Fatal("query-only progress report dropped")
	}
	if report.identity.itemID != "ep-9" || report.identity.playID != "p9" {
		t.Fatalf("query identity lost: %+v", report.identity)
	}
	if report.positionSeconds == nil || *report.positionSeconds != 1458 {
		t.Fatalf("query position lost: %+v", report.positionSeconds)
	}
	if report.paused == nil || !*report.paused {
		t.Fatalf("query pause flag lost: %+v", report.paused)
	}

	// Body wins over query for fields it provides; query fills the rest.
	req = httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Progress?ItemId=ep-query&PlaySessionId=pq&PositionTicks=100000000", strings.NewReader(`{"ItemId":"ep-body","PositionTicks":6000000000}`))
	report, ok = readPlaybackTitleReport(req)
	if !ok {
		t.Fatal("mixed body/query progress report dropped")
	}
	if report.identity.itemID != "ep-body" || report.identity.playID != "pq" {
		t.Fatalf("body/query merge wrong: %+v", report.identity)
	}
	if report.positionSeconds == nil || *report.positionSeconds != 600 {
		t.Fatalf("body position should win: %+v", report.positionSeconds)
	}

	// Unparseable body without query data is still dropped (except stop).
	req = httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Progress", strings.NewReader(`{broken`))
	if _, ok := readPlaybackTitleReport(req); ok {
		t.Fatal("garbage progress report accepted")
	}
	req = httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Stopped", strings.NewReader(`{broken`))
	report, ok = readPlaybackTitleReport(req)
	if !ok || !report.stop {
		t.Fatal("stop report with garbage body dropped")
	}
}

func TestPlaybackTitlePositionOnlyProgressBorrowsCurrent(t *testing.T) {
	rt := newShareUserRuntime(nil, nil)
	entry := shareSessionEntry{userID: 1, siteID: 1, upstreamUID: "u1", upstreamToken: "t1"}
	rt.sessions["tok"] = entry
	now := time.Now()
	rt.activity["tok"] = &shareSessionActivity{
		playing:        true,
		lastPlaybackAt: now,
		mediaTitle: sharePlaybackTitleState{
			current:   &sharePlaybackTitle{identity: playbackTitleIdentity{itemID: "ep-4", playID: "p4"}, positionSeconds: liveDisplayInt64Ptr(0)},
			updatedAt: now,
		},
	}
	inst := &ProxyInstance{Site: Site{ID: 1}, ctx: context.Background(), fetchPlaybackTitle: func(context.Context, string, string, string, string) playbackItemMetadata {
		return playbackItemMetadata{title: "三体 S01E04", durationSeconds: 2762}
	}}
	// Progress heartbeat with a position but no item ID, and a rotated
	// PlaySessionId the current title has never seen.
	report := playbackTitleReport{positionSeconds: liveDisplayInt64Ptr(600)}
	report.identity.playID = "rotated-play-id"
	report.at = now
	rt.trackPlaybackTitle(context.Background(), inst, "tok", entry, report, "", now)
	// The title lookup runs in a goroutine spawned above and writes
	// current.metadata under rt.mu; read the shared title state under the
	// same lock so -race does not flag the unsynchronized access.
	// (len(playbackTitleSlots) polling below is not a happens-before edge.)
	rt.mu.RLock()
	act := rt.activity["tok"]
	positionOK := act.mediaTitle.current != nil && act.mediaTitle.current.positionSeconds != nil && *act.mediaTitle.current.positionSeconds == 600
	current := act.mediaTitle.current
	rt.mu.RUnlock()
	if !positionOK {
		t.Fatalf("position-only progress did not update current title: %+v", current)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(rt.playbackTitleSlots) > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	rt.mu.RLock()
	title := act.mediaTitle.current.metadata.title
	rt.mu.RUnlock()
	if title != "三体 S01E04" {
		t.Fatalf("title lookup did not apply: %q", title)
	}
}

// TestRecordExternalTrafficDropKeepsStaleNode documents the by-design drop
// in recordExternalTraffic: after a rebalance the stored egress node no
// longer matches the reporting node, so the report is dropped and must not
// rewrite the node observation. The debug log added to the drop path is
// what will prove or disprove this as the stale-node cause next time.
func TestRecordExternalTrafficDropKeepsStaleNode(t *testing.T) {
	rt := newShareUserRuntime(nil, nil)
	hash := shareTokenHash("tok-drop-1")
	rt.sessions[hash] = shareSessionEntry{userID: 1, siteID: 1, egressNodeID: 5, balanceOrderRevision: 1}
	rt.activity[hash] = &shareSessionActivity{
		playing: true, lastPlaybackAt: time.Now(),
		lastNodeID: 5, hasNode: true,
		lastNodeName: "通用线路", lastNodeAt: time.Now().Add(-10 * time.Minute),
	}
	rt.recordExternalTraffic(1, hash, 0, true, 7, "移动-01", time.Now(), "traffic-direct")
	act := rt.activity[hash]
	if act.lastNodeName != "通用线路" {
		t.Fatalf("dropped report rewrote node name to %q", act.lastNodeName)
	}
	if !act.lastNodeAt.Before(time.Now().Add(-9 * time.Minute)) {
		t.Fatal("dropped report refreshed the node timestamp")
	}
	// A report from the stored node does refresh the observation.
	rt.recordExternalTraffic(1, hash, 0, true, 5, "通用线路", time.Now(), "traffic-direct")
	if time.Since(act.lastNodeAt) > time.Minute {
		t.Fatal("matching report did not refresh the node timestamp")
	}
}

// TestMarkMasterPlaybackDoesNotStampNodeName is the regression test for
// the reported bug: a session whose playback was only ever marked on
// Master must not claim a node name on the dashboard. The master name
// is a guess, not a confirmed observation, so the row shows no node.
func TestMarkMasterPlaybackDoesNotStampNodeName(t *testing.T) {
	rt := newShareUserRuntime(nil, nil)
	hash := shareTokenHash("tok-master-1")
	rt.markMasterPlayback(hash, "通用线路")
	act := rt.activity[hash]
	if act == nil || !act.playing {
		t.Fatal("master playback did not mark the session playing")
	}
	if act.lastNodeName != "" {
		t.Fatalf("master playback stamped node name %q", act.lastNodeName)
	}
	if name, ok := act.freshNodeName(time.Now()); ok {
		t.Fatalf("fresh node name %q from an unconfirmed master mark", name)
	}
	if act.playingSince.IsZero() {
		t.Fatal("master playback did not stamp playingSince")
	}
}

// TestPlayingSinceOnlyMovesOnTransition: progress heartbeats and seeks
// must not move the episode start; only the false->true transition of
// playing does, so the dashboard elapsed time counts from the real start.
func TestPlayingSinceOnlyMovesOnTransition(t *testing.T) {
	act := &shareSessionActivity{}
	start := time.Now().Add(-90 * time.Second)
	act.markPlayingStarted(start)
	if !act.playingSince.Equal(start) {
		t.Fatalf("playingSince = %v, want %v", act.playingSince, start)
	}
	act.markPlayingStarted(time.Now())
	if !act.playingSince.Equal(start) {
		t.Fatalf("second mark moved playingSince to %v, want %v", act.playingSince, start)
	}
}

// TestLivePlayingSinceAndBlankMasterNode: end-to-end dashboard view for a
// session that only ever played via Master: no node name is shown, and
// playing_since is present so the dashboard can show elapsed time
// instead of the media position.
func TestLivePlayingSinceAndBlankMasterNode(t *testing.T) {
	app := newTestApp(t)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users/AuthenticateByName":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"AccessToken":"upstream-token-1","User":{"Id":"real-user","Name":"real-user"}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer origin.Close()
	site, base := startShareTestSite(t, app, origin.URL)
	_ = createShareUserForTest(t, app, site.ID, 0)
	if resp, body := doShareLogin(t, base, "friend", "friend-pass"); resp.StatusCode != http.StatusOK {
		t.Fatalf("login status=%d body=%s", resp.StatusCode, body)
	}
	var tokenHash string
	for hash := range app.pm.shares.sessions {
		tokenHash = hash
	}
	if tokenHash == "" {
		t.Fatal("no session after login")
	}
	app.pm.shares.markMasterPlayback(tokenHash, "通用线路")
	view := liveDisplayLiveView(t, app)
	if !view.Playing {
		t.Fatalf("session not playing after markMasterPlayback: %+v", view)
	}
	if view.NodeName != "" {
		t.Fatalf("unconfirmed master playback shows node name %q", view.NodeName)
	}
	if view.PlayingSince == "" {
		t.Fatalf("playing_since empty on a playing session: %+v", view)
	}
	if parsed, err := time.Parse("2006-01-02 15:04:05", view.PlayingSince); err != nil || time.Since(parsed) > time.Minute {
		t.Fatalf("playing_since = %q, err=%v", view.PlayingSince, err)
	}
}
