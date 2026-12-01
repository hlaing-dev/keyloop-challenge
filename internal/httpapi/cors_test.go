package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCORS(t *testing.T) {
	h := New(nil, nil, testServer().log, NewMetrics(),
		WithAllowedOrigins(ParseAllowedOrigins(" http://localhost:* , https://portal.example.com ")))
	send := func(method, origin string, preflight bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/openapi.yaml", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if preflight {
			req.Header.Set("Access-Control-Request-Method", "POST")
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for _, origin := range []string{"http://localhost:18512", "http://localhost:3000", "https://portal.example.com"} {
		if got := send("GET", origin, false).Header().Get("Access-Control-Allow-Origin"); got != origin {
			t.Errorf("%s: Access-Control-Allow-Origin = %q", origin, got)
		}
	}
	for _, origin := range []string{"https://evil.example", "https://localhost:3000", "http://localhost.evil.example:80", "http://portal.example.com", ""} {
		if got := send("GET", origin, false).Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%q must not be allowed, got %q", origin, got)
		}
	}

	pre := send("OPTIONS", "http://localhost:18512", true)
	if pre.Code != http.StatusNoContent || pre.Header().Get("Access-Control-Allow-Headers") == "" {
		t.Errorf("preflight: %d %v", pre.Code, pre.Header())
	}
	if got := send("OPTIONS", "https://evil.example", true).Code; got == http.StatusNoContent {
		t.Error("a preflight from a disallowed origin must not succeed")
	}

	off := New(nil, nil, testServer().log, NewMetrics())
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/openapi.yaml", nil)
	req.Header.Set("Origin", "http://localhost:18512")
	off.ServeHTTP(rec, req)
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Error("CORS must be off unless origins are configured")
	}
}
