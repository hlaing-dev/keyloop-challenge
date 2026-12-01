package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// RequestTimeout bounds the work done for one request. It sits below the
// server WriteTimeout and above the database lock and statement timeouts, so
// the most specific limit fails first.
const RequestTimeout = 8 * time.Second

// safeRequestID accepts client request IDs that cannot inject into logs.
var safeRequestID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// middleware adds, in order: a request ID (from X-Request-ID if safe, else
// generated), a deadline, panic recovery, one structured access log line, and
// RED metrics labelled by route pattern (not raw path, to keep cardinality
// bounded).
func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		id := r.Header.Get("X-Request-ID")
		if !safeRequestID.MatchString(id) {
			id = uuid.NewString()
		}
		w.Header().Set("X-Request-ID", id)
		ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), ctxKey{}, id), RequestTimeout)
		defer cancel()
		r = r.WithContext(ctx)
		rec := &statusRecorder{ResponseWriter: w}

		defer func() {
			p := recover()
			// A response that already started, or a handler that asked to
			// abort, cannot be turned into a clean 500: net/http must drop the
			// connection, so the client sees a broken response, not a
			// truncated one under a 200.
			abort := p != nil && (rec.wrote || p == http.ErrAbortHandler)
			switch {
			case p == nil:
			case p == http.ErrAbortHandler:
			case abort:
				s.log.ErrorContext(ctx, "panic after the response started", "panic", p)
			default:
				s.log.ErrorContext(ctx, "panic", "panic", p)
				s.writeProblem(rec, r, http.StatusInternalServerError, "internal",
					"An unexpected error occurred. Quote the request_id when you report it.", nil)
			}
			s.observe(r, rec.statusCode(), time.Since(start))
			if abort {
				panic(http.ErrAbortHandler)
			}
		}()
		next.ServeHTTP(rec, r)
	})
}

// observe records the access log line and RED metrics for one request.
func (s *Server) observe(r *http.Request, status int, elapsed time.Duration) {
	route := r.Pattern // set by ServeMux after routing
	if route == "" {
		route = "unmatched"
	}
	s.metrics.requests.WithLabelValues(route, r.Method, strconv.Itoa(status)).Inc()
	s.metrics.latency.WithLabelValues(route).Observe(elapsed.Seconds())
	if route == "GET /metrics" || route == "GET /healthz" {
		return // probes and scrapes would drown the log
	}
	// request_id is added by ContextHandler from the context.
	s.log.LogAttrs(r.Context(), slog.LevelInfo, "http_request",
		slog.String("route", route),
		slog.String("method", r.Method),
		slog.Int("status", status),
		slog.Float64("duration_ms", float64(elapsed.Microseconds())/1000))
}

// statusRecorder remembers the status code and whether the response has
// started, so panic recovery never writes a second header.
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.wrote {
		return
	}
	r.status, r.wrote = code, true
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wrote {
		r.WriteHeader(http.StatusOK)
	}
	return r.ResponseWriter.Write(b)
}

func (r *statusRecorder) statusCode() int {
	if !r.wrote {
		return http.StatusOK
	}
	return r.status
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
