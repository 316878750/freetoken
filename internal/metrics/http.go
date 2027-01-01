package metrics

import (
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/316878750/freetoken/internal/httpx"
)

// statusRecorder captures status code and response size while preserving
// http.Flusher for streaming responses.
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	n, err := s.ResponseWriter.Write(b)
	s.bytes += int64(n)
	return n, err
}

// Flush forwards to the underlying writer so SSE streaming keeps working.
func (s *statusRecorder) Flush() {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// AccessMiddleware returns a chi-compatible middleware that records HTTP
// metrics and emits one structured access log line per request. Route labels
// use the chi route pattern (never the raw path) so cardinality stays bounded.
func AccessMiddleware(plane string, logger *slog.Logger, trustProxy bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w}
			next.ServeHTTP(rec, r)
			status := rec.status
			if status == 0 {
				status = http.StatusOK
			}
			dur := time.Since(start)
			route := "unmatched"
			if rctx := chi.RouteContext(r.Context()); rctx != nil {
				if p := rctx.RoutePattern(); p != "" {
					route = p
				}
			}
			statusStr := strconv.Itoa(status)
			Default.Inc("freetoken_http_requests_total", map[string]string{
				"plane": plane, "method": r.Method, "route": route, "status": statusStr,
			})
			Default.Add("freetoken_http_request_duration_seconds_sum", dur.Seconds(), map[string]string{"plane": plane, "route": route})
			Default.Inc("freetoken_http_request_duration_seconds_count", map[string]string{"plane": plane, "route": route})
			Default.Add("freetoken_http_response_bytes_total", float64(rec.bytes), map[string]string{"plane": plane})
			if logger != nil {
				logger.Info("http_request",
					"plane", plane,
					"method", r.Method,
					"path", r.URL.Path,
					"route", route,
					"status", status,
					"bytes", rec.bytes,
					"duration_ms", float64(dur.Microseconds())/1000.0,
					"ip", httpx.ClientIP(r, trustProxy),
					"request_id", middleware.GetReqID(r.Context()),
					"user_agent", r.UserAgent(),
				)
			}
		})
	}
}

// Handler writes the default registry in Prometheus text format. Callers may
// refresh DB-backed gauges before calling it.
func Handler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_ = Default.Write(w)
}
