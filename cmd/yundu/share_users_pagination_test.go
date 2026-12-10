package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// Server-side pagination for GET /api/share-users: the list endpoint only
// returns one page, search/status filtering happens server-side, and the
// totals (counts, online, traffic) still cover all users.
func createListTestUser(t *testing.T, app *App, siteID int64, username, extra string) int64 {
	t.Helper()
	body := fmt.Sprintf(`{"username":%q,"password":"pass1234","enabled":true,"sites":[{"site_id":%d,"site_account_id":0}]%s}`, username, siteID, extra)
	rec := httptest.NewRecorder()
	app.handleShareUsers(rec, httptest.NewRequest(http.MethodPost, "/api/share-users", strings.NewReader(body)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create %s: status=%d body=%s", username, rec.Code, rec.Body.String())
	}
	var created ShareUser
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created %s: %v", username, err)
	}
	return created.ID
}

func getListRaw(t *testing.T, app *App, query string) (int, []byte) {
	t.Helper()
	rec := httptest.NewRecorder()
	app.handleShareUsers(rec, httptest.NewRequest(http.MethodGet, "/api/share-users"+query, nil))
	return rec.Code, rec.Body.Bytes()
}

func getListPage(t *testing.T, app *App, query string) ShareUserListResponse {
	t.Helper()
	code, body := getListRaw(t, app, query)
	if code != http.StatusOK {
		t.Fatalf("GET %s: status=%d body=%s", query, code, body)
	}
	var resp ShareUserListResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode %s: %v body=%s", query, err, body)
	}
	if resp.Users == nil {
		t.Fatalf("GET %s: users must be [] not null", query)
	}
	return resp
}

func TestShareUserListLegacyBareArray(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{Name: "ListSite", TargetURL: "http://127.0.0.1:9/", ListenPort: 18301, IngressMode: ingressModePath, PathPrefix: "/listsite", Enabled: true, UAMode: "passthrough"})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	createListTestUser(t, app, site.ID, "legacy-a", "")
	createListTestUser(t, app, site.ID, "legacy-b", "")
	createListTestUser(t, app, site.ID, "legacy-c", "")

	// No pagination parameters: the old bare-array response, unchanged.
	code, body := getListRaw(t, app, "")
	if code != http.StatusOK {
		t.Fatalf("legacy list: status=%d body=%s", code, body)
	}
	var users []ShareUser
	if err := json.Unmarshal(body, &users); err != nil {
		t.Fatalf("legacy list must decode as an array: %v body=%s", err, body)
	}
	if len(users) != 3 {
		t.Fatalf("legacy list: got %d users, want 3", len(users))
	}
	if users[0].Username != "legacy-a" || users[2].Username != "legacy-c" {
		t.Fatalf("legacy list order wrong: %v", users)
	}
}

func TestShareUserListPagination(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{Name: "PageSite", TargetURL: "http://127.0.0.1:9/", ListenPort: 18302, IngressMode: ingressModePath, PathPrefix: "/pagesite", Enabled: true, UAMode: "passthrough"})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	for _, name := range []string{"pg-a", "pg-b", "pg-c", "pg-d", "pg-e", "pg-f", "pg-g"} {
		createListTestUser(t, app, site.ID, name, "")
	}

	first := getListPage(t, app, "?page=1&limit=3")
	if first.Total != 7 || len(first.Users) != 3 || first.Page != 1 || first.Limit != 3 {
		t.Fatalf("page 1: %+v", first)
	}
	if first.Counts.All != 7 || first.Counts.Active != 7 {
		t.Fatalf("page 1 counts: %+v", first.Counts)
	}
	if first.Users[0].Username != "pg-a" || first.Users[2].Username != "pg-c" {
		t.Fatalf("page 1 users wrong: %v", first.Users)
	}
	second := getListPage(t, app, "?page=2&limit=3")
	if len(second.Users) != 3 || second.Users[0].Username != "pg-d" || second.Users[2].Username != "pg-f" {
		t.Fatalf("page 2 users wrong: %v", second.Users)
	}
	third := getListPage(t, app, "?page=3&limit=3")
	if len(third.Users) != 1 || third.Users[0].Username != "pg-g" {
		t.Fatalf("page 3 users wrong: %v", third.Users)
	}
	empty := getListPage(t, app, "?page=4&limit=3")
	if len(empty.Users) != 0 || empty.Total != 7 {
		t.Fatalf("page past end: %+v", empty)
	}
	// No overlap between pages: every user appears exactly once.
	seen := make(map[int64]bool)
	for _, resp := range []ShareUserListResponse{first, second, third} {
		for _, user := range resp.Users {
			if seen[user.ID] {
				t.Fatalf("user %d appears on two pages", user.ID)
			}
			seen[user.ID] = true
		}
	}
	if len(seen) != 7 {
		t.Fatalf("pages cover %d users, want 7", len(seen))
	}
}

func TestShareUserListLimitClampAndAll(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{Name: "ClampSite", TargetURL: "http://127.0.0.1:9/", ListenPort: 18303, IngressMode: ingressModePath, PathPrefix: "/clampsite", Enabled: true, UAMode: "passthrough"})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	createListTestUser(t, app, site.ID, "clamp-a", "")
	createListTestUser(t, app, site.ID, "clamp-b", "")

	huge := getListPage(t, app, "?limit=500")
	if huge.Limit != 200 {
		t.Fatalf("limit=500: got limit %d, want 200", huge.Limit)
	}
	zero := getListPage(t, app, "?limit=0")
	if zero.Limit != 50 {
		t.Fatalf("limit=0: got limit %d, want 50", zero.Limit)
	}
	negative := getListPage(t, app, "?page=0&limit=2")
	if negative.Page != 1 || len(negative.Users) != 2 {
		t.Fatalf("page=0: %+v", negative)
	}
	all := getListPage(t, app, "?limit=all")
	if len(all.Users) != 2 || all.Total != 2 {
		t.Fatalf("limit=all: %+v", all)
	}
}

func TestShareUserListSearch(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{Name: "SearchSite", TargetURL: "http://127.0.0.1:9/", ListenPort: 18304, IngressMode: ingressModePath, PathPrefix: "/searchsite", Enabled: true, UAMode: "passthrough"})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	createListTestUser(t, app, site.ID, "alpha-one", `,"note":"red team"`)
	createListTestUser(t, app, site.ID, "beta-two", `,"note":"blue team"`)
	createListTestUser(t, app, site.ID, "gamma-three", `,"route_prefix":"/zzroute"`)

	byName := getListPage(t, app, "?q=beta")
	if byName.Total != 1 || byName.Users[0].Username != "beta-two" {
		t.Fatalf("q=beta: %+v", byName)
	}
	byNote := getListPage(t, app, "?q=RED")
	if byNote.Total != 1 || byNote.Users[0].Username != "alpha-one" {
		t.Fatalf("q=RED (case-insensitive note): %+v", byNote)
	}
	byRoute := getListPage(t, app, "?q=zzroute")
	if byRoute.Total != 1 || byRoute.Users[0].Username != "gamma-three" {
		t.Fatalf("q=zzroute: %+v", byRoute)
	}
	bySite := getListPage(t, app, "?q=searchsite")
	if bySite.Total != 3 {
		t.Fatalf("q=searchsite (site name): total=%d want 3", bySite.Total)
	}
	none := getListPage(t, app, "?q=does-not-exist")
	if none.Total != 0 || len(none.Users) != 0 {
		t.Fatalf("q=does-not-exist: %+v", none)
	}
	// Counts still cover all users even when searching.
	if byName.Counts.All != 3 {
		t.Fatalf("search counts.all=%d want 3", byName.Counts.All)
	}
}

func TestShareUserListStatusFilter(t *testing.T) {
	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{Name: "StatusSite", TargetURL: "http://127.0.0.1:9/", ListenPort: 18305, IngressMode: ingressModePath, PathPrefix: "/statussite", Enabled: true, UAMode: "passthrough"})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	createListTestUser(t, app, site.ID, "st-active", "")
	createListTestUser(t, app, site.ID, "st-disabled", `,"enabled":false`)
	createListTestUser(t, app, site.ID, "st-expired", `,"expires_at":"2020-01-01"`)
	quotaID := createListTestUser(t, app, site.ID, "st-quota", `,"traffic_quota":100`)
	if _, err := app.db.db.Exec(`UPDATE share_users SET traffic_used=100 WHERE id=?`, quotaID); err != nil {
		t.Fatalf("set traffic_used: %v", err)
	}

	full := getListPage(t, app, "?limit=50")
	if full.Counts.All != 4 || full.Counts.Active != 1 || full.Counts.Disabled != 1 || full.Counts.Expired != 1 || full.Counts.Quota != 1 {
		t.Fatalf("counts: %+v", full.Counts)
	}
	cases := map[string]string{
		"active":   "st-active",
		"disabled": "st-disabled",
		"expired":  "st-expired",
		"quota":    "st-quota",
	}
	for status, want := range cases {
		resp := getListPage(t, app, "?status="+status)
		if resp.Total != 1 || resp.Users[0].Username != want {
			t.Fatalf("status=%s: %+v", status, resp)
		}
	}
	all := getListPage(t, app, "?status=all")
	if all.Total != 4 {
		t.Fatalf("status=all: total=%d want 4", all.Total)
	}
	code, body := getListRaw(t, app, "?status=bogus")
	if code != http.StatusBadRequest {
		t.Fatalf("status=bogus: status=%d body=%s, want 400", code, body)
	}
}

func TestShareUserListHugePageDoesNotPanic(t *testing.T) {
	// page=math.MaxInt must not overflow (page-1)*limit into a negative
	// start and panic on filtered[start:end].
	params, err := parseShareUserListQuery(url.Values{"page": {"9223372036854775807"}, "limit": {"50"}})
	if err != nil {
		t.Fatalf("parse huge page: %v", err)
	}
	if start := (params.page - 1) * params.limit; start < 0 {
		t.Fatalf("clamped page still overflows: page=%d start=%d", params.page, start)
	}

	app := newTestApp(t)
	site, err := app.db.CreateSiteRecord(Site{Name: "HugePageSite", TargetURL: "http://127.0.0.1:9/", ListenPort: 18304, IngressMode: ingressModePath, PathPrefix: "/hugepage", Enabled: true, UAMode: "passthrough"})
	if err != nil {
		t.Fatalf("CreateSiteRecord: %v", err)
	}
	createListTestUser(t, app, site.ID, "huge-a", "")
	resp := getListPage(t, app, "?page=9223372036854775807&limit=50")
	if resp.Total != 1 || len(resp.Users) != 0 {
		t.Fatalf("huge page: %+v", resp)
	}
	// The same request without an explicit limit (default 50) is safe too.
	resp = getListPage(t, app, "?page=9223372036854775807")
	if resp.Total != 1 || len(resp.Users) != 0 {
		t.Fatalf("huge page, default limit: %+v", resp)
	}
}
