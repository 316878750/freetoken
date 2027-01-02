package metrics

import (
	"context"
	"crypto/subtle"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/316878750/freetoken/internal/httpx"
)

// RequestLog is one persisted HTTP access record emitted by AccessMiddleware.
type RequestLog struct {
	RequestID  string    `json:"request_id"`
	Plane      string    `json:"plane"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Route      string    `json:"route"`
	Status     int       `json:"status"`
	DurationMS float64   `json:"duration_ms"`
	Bytes      int64     `json:"bytes"`
	IP         string    `json:"ip"`
	UserAgent  string    `json:"user_agent"`
	UserID     int64     `json:"user_id,omitempty"`
	ProviderID string    `json:"provider_id,omitempty"`
	ModelID    string    `json:"model_id,omitempty"`
	ErrorCode  string    `json:"error_code,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

type requestMeta struct {
	UserID     int64
	ProviderID string
	ModelID    string
	ErrorCode  string
}

type requestMetaKey struct{}

var (
	sinkMu         sync.RWMutex
	requestLogSink func(RequestLog)
)

// SetRequestLogSink installs the destination for persisted request logs.
// Passing nil disables persistence.
func SetRequestLogSink(fn func(RequestLog)) {
	sinkMu.Lock()
	requestLogSink = fn
	sinkMu.Unlock()
}

func currentRequestLogSink() func(RequestLog) {
	sinkMu.RLock()
	defer sinkMu.RUnlock()
	return requestLogSink
}

// NoteRequest attaches business context (user, provider, model, error code) to
// the persisted access log entry of the current request.
func NoteRequest(ctx context.Context, userID int64, providerID, modelID, errorCode string) {
	m, _ := ctx.Value(requestMetaKey{}).(*requestMeta)
	if m == nil {
		return
	}
	if userID > 0 {
		m.UserID = userID
	}
	if providerID != "" {
		m.ProviderID = providerID
	}
	if modelID != "" {
		m.ModelID = modelID
	}
	if errorCode != "" {
		m.ErrorCode = errorCode
	}
}

// Authorized reports whether a /metrics request may proceed. An empty token
// leaves /metrics open; otherwise the caller must present the token as
// `Authorization: Bearer <token>` or `?token=<token>`.
func Authorized(r *http.Request, token string) bool {
	if token == "" {
		return true
	}
	provided := ""
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		provided = strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	if provided == "" {
		provided = r.URL.Query().Get("token")
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(token)) == 1
}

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
	return AccessMiddlewareWithTrust(plane, logger, func() bool { return trustProxy })
}

// AccessMiddlewareWithTrust is like AccessMiddleware but resolves trustProxy
// per request (useful when runtime settings are adjusted after Router build).
func AccessMiddlewareWithTrust(plane string, logger *slog.Logger, trustFn func() bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			meta := &requestMeta{}
			r = r.WithContext(context.WithValue(r.Context(), requestMetaKey{}, meta))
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
			ip := httpx.ClientIP(r, trustFn())
			requestID := middleware.GetReqID(r.Context())
			if logger != nil {
				logger.Info("http_request",
					"plane", plane,
					"method", r.Method,
					"path", r.URL.Path,
					"route", route,
					"status", status,
					"bytes", rec.bytes,
					"duration_ms", float64(dur.Microseconds())/1000.0,
					"ip", ip,
					"request_id", requestID,
					"user_agent", r.UserAgent(),
				)
			}
			if sink := currentRequestLogSink(); sink != nil {
				sink(RequestLog{
					RequestID:  requestID,
					Plane:      plane,
					Method:     r.Method,
					Path:       r.URL.Path,
					Route:      route,
					Status:     status,
					DurationMS: float64(dur.Microseconds()) / 1000.0,
					Bytes:      rec.bytes,
					IP:         ip,
					UserAgent:  r.UserAgent(),
					UserID:     meta.UserID,
					ProviderID: meta.ProviderID,
					ModelID:    meta.ModelID,
					ErrorCode:  meta.ErrorCode,
					CreatedAt:  start.UTC(),
				})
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
