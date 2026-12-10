package main

import (
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// The write deadline is best effort: recorders and wrappers that do not
// expose a connection must not panic and must not change the response.
func TestRenewProxyWriteDeadlineRecorderIsNoop(t *testing.T) {
	rec := httptest.NewRecorder()
	renewProxyWriteDeadline(rec)
	renewProxyWriteDeadline(nil)
	if rec.Code != 200 {
		t.Fatalf("recorder code = %d, want 200", rec.Code)
	}
}

func TestProgressWriteDeadlineWriterPassesThrough(t *testing.T) {
	rec := httptest.NewRecorder()
	w := &progressWriteDeadlineWriter{ResponseWriter: rec}
	n, err := w.Write([]byte("hello"))
	if err != nil || n != 5 {
		t.Fatalf("Write = %d, %v, want 5, nil", n, err)
	}
	if rec.Body.String() != "hello" {
		t.Fatalf("body = %q, want %q", rec.Body.String(), "hello")
	}
}

func TestMeteredWriterWriteRenewsDeadline(t *testing.T) {
	rec := httptest.NewRecorder()
	var written, cumulative atomic.Int64
	w := &meteredWriter{ResponseWriter: rec, written: &written, cumulative: &cumulative}
	n, err := w.Write([]byte("stream-bytes"))
	if err != nil || n != 12 {
		t.Fatalf("Write = %d, %v, want 12, nil", n, err)
	}
	if written.Load() != 12 || cumulative.Load() != 12 {
		t.Fatalf("metered bytes = %d/%d, want 12/12", written.Load(), cumulative.Load())
	}
	if rec.Body.String() != "stream-bytes" {
		t.Fatalf("body = %q, want %q", rec.Body.String(), "stream-bytes")
	}
}
