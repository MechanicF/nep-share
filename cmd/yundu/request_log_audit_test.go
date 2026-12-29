package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestRequestLogAuditColumnsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.db")
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	site, err := db.CreateSite("audit-node", freePort(t), "http://127.0.0.1:8096", "", "direct", "[]", "infuse", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	db.EnqueueRequestLog(requestLogEvent{
		SiteID: site.ID, ShareUserID: 353, NodeID: 5, BytesOut: 12345, DurationMS: 678,
		Diagnostic: "required_headers_invalid", Fingerprint: "deadbeef",
		SiteName: site.Name, ResourceCategory: requestLogCategoryStream,
		StatusCode: 307, ClientIP: "203.0.113.9", Method: http.MethodGet,
		Path: "/Videos/abc/stream",
	})
	// Anonymous/master row: zeros are valid and preserved.
	db.EnqueueRequestLog(requestLogEvent{
		SiteID: site.ID, SiteName: site.Name, ResourceCategory: requestLogCategoryAPI,
		StatusCode: 200, Method: http.MethodGet, Path: "/System/Info",
	})
	logs, err := db.ListRequestLogs(RequestLogFilter{Limit: 10})
	if err != nil || len(logs) != 2 {
		t.Fatalf("logs=%#v err=%v", logs, err)
	}
	var audited *RequestLog
	for i := range logs {
		if logs[i].ResourceCategory == requestLogCategoryStream {
			audited = &logs[i]
		}
	}
	if audited == nil || audited.ShareUserID != 353 || audited.NodeID != 5 || audited.BytesOut != 12345 || audited.DurationMS != 678 || audited.Diagnostic != "required_headers_invalid" || audited.Fingerprint != "deadbeef" {
		t.Fatalf("audit columns not round-tripped: %#v", audited)
	}
	byDiag, err := db.ListRequestLogs(RequestLogFilter{Query: "required_headers"})
	if err != nil || len(byDiag) != 1 {
		t.Fatalf("search by diagnostic logs=%#v err=%v", byDiag, err)
	}
	byUser, err := db.ListRequestLogs(RequestLogFilter{Query: "353"})
	if err != nil || len(byUser) != 1 {
		t.Fatalf("search by share_user_id logs=%#v err=%v", byUser, err)
	}
	db.Close()
	// Reopen: additive migration must be idempotent.
	db2, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	for _, column := range []string{"share_user_id", "node_id", "bytes_out", "duration_ms", "diagnostic", "fingerprint"} {
		var exists int
		if err := db2.db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('request_logs') WHERE name=?", column).Scan(&exists); err != nil || exists != 1 {
			t.Fatalf("column %s exists=%d err=%v", column, exists, err)
		}
	}
}

func TestRequestLogWriterCountsBytesAndTracker(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := &requestLogResponseWriter{ResponseWriter: recorder}
	if _, err := writer.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte(" world")); err != nil {
		t.Fatal(err)
	}
	if writer.BytesOut() != 11 || writer.StatusCode() != http.StatusOK {
		t.Fatalf("bytes=%d status=%d", writer.BytesOut(), writer.StatusCode())
	}
	tracker := &requestLogAuditTracker{}
	ctx := context.WithValue(context.Background(), requestLogAuditContextKey{}, tracker)
	got := requestLogAuditTrackerFromContext(ctx)
	got.SetShareUserID(42)
	got.SetNodeID(1)
	got.SetShareUserID(0) // zero must not erase attribution
	got.SetNodeID(-1)
	got.SetDiagnostic("url_target_host", "aa4c5a55")
	got.SetDiagnostic("", "") // empty must not erase diagnostic
	diagnostic, fingerprint := tracker.GetDiagnostic()
	if diagnostic != "url_target_host" || fingerprint != "aa4c5a55" {
		t.Fatalf("tracker diagnostic=%q fingerprint=%q", diagnostic, fingerprint)
	}
	userID, nodeID := tracker.Get()
	if userID != 42 || nodeID != 1 {
		t.Fatalf("tracker user=%d node=%d", userID, nodeID)
	}
}
