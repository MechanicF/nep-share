package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// NEP Share: personal-route playback has no share session, so the general
// shareUser is nil. The edge playback ticket must still carry the route
// owner's ID, otherwise the node reports the video bytes as unattributed
// (ShareUserID 0) and the host drops them, so only proxy-side traffic
// (images/API) ever reaches the user's counter.
func TestEdgePlaybackTicketCarriesPersonalRouteUser(t *testing.T) {
	const userID int64 = 42
	const token = "test-edge-token"
	rt := &shareUserRuntime{users: map[int64]*shareUserState{
		userID: {id: userID, enabled: true},
	}}
	pm := &ProxyManager{shares: rt}
	target, err := url.Parse("https://video.emos.best/emby/emya/video?x=1")
	if err != nil {
		t.Fatal(err)
	}
	decision := edgeRouteDecision{NodeID: 7, NodeName: "test-node", PublicURL: "https://node-7.1e.lol:19090", Token: token}
	site := Site{ID: 1, Name: "EMOS"}

	req := httptest.NewRequest(http.MethodGet, "/emby/emya/video", nil)
	req = req.WithContext(context.WithValue(req.Context(), shareRouteUserContextKey{}, userID))
	rec := httptest.NewRecorder()
	if ok := writeEdgePlaybackRedirectWithGuard(rec, req, pm, site, decision, target, nil, "1.2.3.4", nil, "", true, nil); !ok {
		t.Fatal("expected redirect to be written")
	}
	if rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d, want 307", rec.Code)
	}
	ticket := openTicketFromRedirect(t, rec.Header().Get("Location"), token)
	if ticket.ShareUserID != userID {
		t.Fatalf("ticket ShareUserID = %d, want %d (route owner)", ticket.ShareUserID, userID)
	}
	if ticket.SiteID != 1 || ticket.NodeID != 7 {
		t.Fatalf("ticket site/node = %d/%d, want 1/7", ticket.SiteID, ticket.NodeID)
	}
}

// Without a personal route (and no share session) the ticket keeps
// ShareUserID 0, exactly as before.
func TestEdgePlaybackTicketNoRouteUserStaysZero(t *testing.T) {
	const token = "test-edge-token"
	rt := &shareUserRuntime{users: map[int64]*shareUserState{}}
	pm := &ProxyManager{shares: rt}
	target, err := url.Parse("https://video.emos.best/emby/emya/video?x=1")
	if err != nil {
		t.Fatal(err)
	}
	decision := edgeRouteDecision{NodeID: 7, NodeName: "test-node", PublicURL: "https://node-7.1e.lol:19090", Token: token}
	site := Site{ID: 1, Name: "EMOS"}

	req := httptest.NewRequest(http.MethodGet, "/emby/emya/video", nil)
	rec := httptest.NewRecorder()
	if ok := writeEdgePlaybackRedirectWithGuard(rec, req, pm, site, decision, target, nil, "1.2.3.4", nil, "", true, nil); !ok {
		t.Fatal("expected redirect to be written")
	}
	ticket := openTicketFromRedirect(t, rec.Header().Get("Location"), token)
	if ticket.ShareUserID != 0 {
		t.Fatalf("ticket ShareUserID = %d, want 0 (no route, no session)", ticket.ShareUserID)
	}
}

// A real share session still wins over the route owner.
func TestEdgePlaybackTicketSessionUserWinsOverRouteUser(t *testing.T) {
	const sessionUserID int64 = 7
	const routeUserID int64 = 42
	const token = "test-edge-token"
	rt := &shareUserRuntime{users: map[int64]*shareUserState{
		sessionUserID: {id: sessionUserID, enabled: true},
		routeUserID:   {id: routeUserID, enabled: true},
	}}
	pm := &ProxyManager{shares: rt}
	target, err := url.Parse("https://video.emos.best/emby/emya/video?x=1")
	if err != nil {
		t.Fatal(err)
	}
	decision := edgeRouteDecision{NodeID: 7, NodeName: "test-node", PublicURL: "https://node-7.1e.lol:19090", Token: token}
	site := Site{ID: 1, Name: "EMOS"}

	req := httptest.NewRequest(http.MethodGet, "/emby/emya/video", nil)
	req = req.WithContext(context.WithValue(req.Context(), shareRouteUserContextKey{}, routeUserID))
	rec := httptest.NewRecorder()
	sessionUser := rt.users[sessionUserID]
	if ok := writeEdgePlaybackRedirectWithGuard(rec, req, pm, site, decision, target, nil, "1.2.3.4", sessionUser, "", true, nil); !ok {
		t.Fatal("expected redirect to be written")
	}
	ticket := openTicketFromRedirect(t, rec.Header().Get("Location"), token)
	if ticket.ShareUserID != sessionUserID {
		t.Fatalf("ticket ShareUserID = %d, want %d (session user)", ticket.ShareUserID, sessionUserID)
	}
}

func openTicketFromRedirect(t *testing.T, location, token string) edgePlaybackTicket {
	t.Helper()
	idx := strings.Index(location, edgeTicketPathPrefix)
	if idx < 0 {
		t.Fatalf("location %q has no ticket prefix %q", location, edgeTicketPathPrefix)
	}
	rest := location[idx+len(edgeTicketPathPrefix):]
	sealed := strings.SplitN(rest, "/", 2)[0]
	ticket, err := openEdgePlaybackTicket(token, sealed)
	if err != nil {
		t.Fatalf("open ticket: %v", err)
	}
	return ticket
}
