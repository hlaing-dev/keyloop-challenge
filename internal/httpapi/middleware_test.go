package httpapi

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testServer() *Server {
	return &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil)), metrics: NewMetrics()}
}

func TestPanicBeforeWritingReturnsJSON500(t *testing.T) {
	s := testServer()
	h := s.middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/x", nil))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"code":"internal"`) {
		t.Errorf("got %d %s", rec.Code, rec.Body)
	}
}

// After the response has started, a clean 500 is impossible: the middleware
// re-panics with http.ErrAbortHandler so net/http drops the connection.
func TestPanicAfterWritingAbortsTheConnection(t *testing.T) {
	s := testServer()
	h := s.middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"ok":true}`))
		panic("boom")
	}))
	rec := httptest.NewRecorder()
	defer func() {
		if p := recover(); p != http.ErrAbortHandler {
			t.Errorf("recovered %v, want http.ErrAbortHandler", p)
		}
		if rec.Body.String() != `{"ok":true}` {
			t.Errorf("body = %q, want no second response written", rec.Body)
		}
	}()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/x", nil))
}

func TestClientThatWentAwayIsNotA500(t *testing.T) {
	s := testServer()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest("GET", "/x", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	s.writeDomainError(rec, req, fmt.Errorf("query: %w", context.Canceled))
	if rec.Code != statusClientClosedRequest {
		t.Errorf("status = %d, want %d", rec.Code, statusClientClosedRequest)
	}
}
