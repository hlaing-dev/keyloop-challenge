package httpapi

import (
	"net/http"
	"net/url"
	"strings"
)

// CORS lets browser tools on other origins call the API, for example the
// Swagger preview of an editor or a local frontend. It is off unless origins
// are configured (CORS_ALLOWED_ORIGINS), and never "*": a booking API should
// only answer the frontends that are meant to use it. An entry is an exact
// origin ("https://portal.example.com") or a host on any port
// ("http://localhost:*"), which is what docker-compose allows for local work.

// ParseAllowedOrigins reads a comma-separated list; blanks are ignored.
func ParseAllowedOrigins(list string) []string {
	var out []string
	for _, o := range strings.Split(list, ",") {
		if o = strings.TrimSpace(o); o != "" {
			out = append(out, o)
		}
	}
	return out
}

// Option configures the HTTP handler.
type Option func(*Server)

// WithAllowedOrigins enables CORS for these origins.
func WithAllowedOrigins(origins []string) Option {
	return func(s *Server) { s.allowedOrigins = origins }
}

func (s *Server) originAllowed(origin string) bool {
	if origin == "" {
		return false
	}
	o, err := url.Parse(origin)
	if err != nil || o.Host == "" {
		return false
	}
	for _, allowed := range s.allowedOrigins {
		if allowed == origin {
			return true
		}
		if host, ok := strings.CutSuffix(allowed, ":*"); ok {
			a, err := url.Parse(host)
			if err == nil && a.Scheme == o.Scheme && a.Hostname() == o.Hostname() {
				return true
			}
		}
	}
	return false
}

// cors adds the CORS response headers for an allowed origin and answers
// preflight requests. Requests from other origins pass through unchanged;
// the browser then refuses to show the response to the calling page.
func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(s.allowedOrigins) > 0 {
			// The answer depends on these request headers, so caches must
			// not reuse it across origins, allowed or not.
			w.Header().Add("Vary", "Origin, Access-Control-Request-Method, Access-Control-Request-Headers")
		}
		origin := r.Header.Get("Origin")
		if !s.originAllowed(origin) {
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Expose-Headers", "Location, Idempotent-Replayed, Retry-After, X-Request-ID")
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			h.Set("Access-Control-Allow-Methods", "GET, POST")
			h.Set("Access-Control-Allow-Headers", "Content-Type, Idempotency-Key, X-Request-ID")
			h.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
