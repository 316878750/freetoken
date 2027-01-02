// Package httpapi is the public data plane: /v1/models and
// /v1/chat/completions, authenticated with platform tokens (Bearer ft_...).
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/316878750/freetoken/internal/auth"
	"github.com/316878750/freetoken/internal/gateway"
	"github.com/316878750/freetoken/internal/httpx"
	"github.com/316878750/freetoken/internal/metrics"
	"github.com/316878750/freetoken/internal/store"
	"github.com/316878750/freetoken/internal/upstream"
)

type ctxKey struct{}

type callContext struct {
	user  store.User
	token store.APIToken
}

// Server serves the public API.
type Server struct {
	store             *store.Store
	gateway           *gateway.Gateway
	logger            *slog.Logger
	maxBody           int64
	metricsToken      string
	trustProxy        bool
	env               string
	streamIdleTimeout time.Duration
}

// New creates a public API server.
func New(st *store.Store, gw *gateway.Gateway, logger *slog.Logger, maxBody int64) *Server {
	return &Server{store: st, gateway: gw, logger: logger, maxBody: maxBody, streamIdleTimeout: 90 * time.Second}
}

// SetMetricsToken protects /metrics with a bearer token (empty leaves it open).
func (s *Server) SetMetricsToken(token string) { s.metricsToken = token }

// SetTrustProxy controls whether X-Forwarded-For may be trusted for client IP
// extraction in access logs. By default the socket peer address is used.
func (s *Server) SetTrustProxy(trust bool) { s.trustProxy = trust }

// SetEnv sets the deployment environment and stream idle timeout.
func (s *Server) SetEnv(env string) {
	s.env = env
	if env == "production" && os.Getenv("FREETOKEN_DEBUG_SSE") != "" {
		s.logger.Warn("FREETOKEN_DEBUG_SSE is ignored when FREETOKEN_ENV=production")
	}
}

// SetStreamIdleTimeout bounds how long a stream may go without receiving any
// bytes from upstream before it is terminated (<=0 disables the watchdog).
func (s *Server) SetStreamIdleTimeout(d time.Duration) { s.streamIdleTimeout = d }

// debugSSE reports whether temporary SSE diagnostics are enabled. Set
// FREETOKEN_DEBUG_SSE=1 to log request params, upstream stream headers and
// dump the relayed bytes to .workbuddy-ai/tmp/sse_dump_latest.txt.
// It is force-disabled in production to avoid leaking user content to disk.
func (s *Server) debugSSE() bool {
	return s.env != "production" && os.Getenv("FREETOKEN_DEBUG_SSE") == "1"
}

// Router builds the public HTTP handler.
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(middleware.RequestID)
	// Note: chi middleware.RealIP is intentionally not used. It rewrites
	// RemoteAddr from X-Forwarded-For unconditionally, allowing log IP spoofing
	// when not behind a trusted proxy. Client IP is resolved by ClientIP()
	// strictly according to cfg.TrustProxy.
	r.Use(metrics.AccessMiddlewareWithTrust("public", s.logger, func() bool { return s.trustProxy }))
	r.Use(securityHeaders)

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	r.Get("/metrics", s.metrics)

	r.Route("/v1", func(r chi.Router) {
		r.Use(s.authenticate)
		r.Get("/models", s.listModels)
		r.Post("/chat/completions", s.chatCompletions)
		r.Post("/embeddings", s.embeddings)
	})

	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		p := req.URL.Path
		s.logger.Warn("public api: unmatched route", "method", req.Method, "path", p)
		// Tolerate the common Base URL conventions so both
		// `http://host:8080` and `http://host:8080/v1` work regardless of
		// whether the client appends its own `/v1`:
		//   /v1/v1/chat/completions → client added /v1 twice
		//   /chat/completions       → Base URL had no /v1
		switch {
		case strings.HasPrefix(p, "/v1/v1/"):
			req.URL.Path = strings.TrimPrefix(p, "/v1")
		case p == "/chat/completions" || p == "/models" || p == "/embeddings":
			req.URL.Path = "/v1" + p
		default:
			httpx.WriteError(w, http.StatusNotFound, "not_found", "route not found")
			return
		}
		r.ServeHTTP(w, req)
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	})
	return r
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

// metrics refreshes DB-backed gauges and renders Prometheus text.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	if !metrics.Authorized(r, s.metricsToken) {
		httpx.WriteError(w, http.StatusUnauthorized, "metrics_unauthorized", "metrics requires a valid bearer token")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	metrics.CollectDB(ctx, s.store)
	metrics.Handler(w, r)
}

func (s *Server) authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		if !strings.HasPrefix(header, "Bearer ") {
			httpx.WriteError(w, http.StatusUnauthorized, "invalid_api_key", "missing Authorization: Bearer ft_... header")
			return
		}
		plain := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
		if !strings.HasPrefix(plain, "ft_") {
			httpx.WriteError(w, http.StatusUnauthorized, "invalid_api_key", "invalid API key")
			return
		}
		token, user, err := s.store.GetTokenByHash(r.Context(), auth.HashToken(plain))
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				httpx.WriteError(w, http.StatusUnauthorized, "invalid_api_key", "invalid or revoked API key")
				return
			}
			s.logger.Error("token lookup failed", "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		_ = s.store.TouchToken(r.Context(), token.ID)
		metrics.NoteRequest(r.Context(), user.ID, "", "", "")
		ctx := context.WithValue(r.Context(), ctxKey{}, &callContext{user: user, token: token})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func callFrom(ctx context.Context) *callContext {
	cc, _ := ctx.Value(ctxKey{}).(*callContext)
	return cc
}

func (s *Server) listModels(w http.ResponseWriter, r *http.Request) {
	models, err := s.store.ListModels(r.Context())
	if err != nil {
		s.logger.Error("list models failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	// Providers backed by the upstream API key pool expose their enabled models.
	// Priced models are billed to the wallet, free models cost nothing.
	// A model with a public alias (public_id) is listed under the alias, once
	// per alias even when several channels serve it; models without an alias
	// are listed as `provider/model_id`.
	pids, err := s.store.ListPlatformProviderIDs(r.Context())
	if err != nil {
		s.logger.Error("list platform providers failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	platformProviders := make(map[string]bool, len(pids))
	for _, pid := range pids {
		platformProviders[pid] = true
	}
	data := make([]map[string]any, 0)
	seen := make(map[string]bool)
	for _, m := range models {
		if !platformProviders[m.ProviderID] {
			continue
		}
		id, ownedBy, root := m.QualifiedID(), m.ProviderID, m.ModelID
		if m.PublicID != "" {
			id, ownedBy, root = m.PublicID, "freetoken", m.PublicID
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		data = append(data, map[string]any{
			"id":             id,
			"object":         "model",
			"created":        0,
			"owned_by":       ownedBy,
			"root":           root,
			"parent":         nil,
			"permission":     []any{},
			"context_window": m.ContextWindow,
			"capabilities": map[string]any{
				"chat":      m.Capabilities.Chat,
				"tools":     m.Capabilities.Tools,
				"vision":    m.Capabilities.Vision,
				"embedding": m.Capabilities.Embedding,
			},
			"pricing": map[string]any{
				"free":              m.IsFree,
				"input_micro":       m.PriceInputMicro,
				"output_micro":      m.PriceOutputMicro,
				"cache_read_micro":  m.PriceCacheReadMicro,
				"cache_write_micro": m.PriceCacheWriteMicro,
			},
		})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (s *Server) chatCompletions(w http.ResponseWriter, r *http.Request) {
	cc := callFrom(r.Context())

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.maxBody))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large")
			return
		}
		httpx.WriteError(w, http.StatusBadRequest, "invalid_request", "could not read request body")
		return
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_json", "request body is not valid JSON")
		return
	}
	var chat upstream.ChatRequest
	if err := json.Unmarshal(body, &chat); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_request", "request does not match the chat completions schema")
		return
	}
	if s.debugSSE() {
		reqParams := map[string]any{}
		for _, k := range []string{"stream", "temperature", "top_p", "stream_options", "tool_choice", "reasoning_effort", "max_tokens", "tools"} {
			if v, ok := raw[k]; ok {
				reqParams[k] = json.RawMessage(v)
			}
		}
		s.logger.Warn("debug: chat request", "ua", r.Header.Get("User-Agent"),
			"accept_enc", r.Header.Get("Accept-Encoding"), "body_bytes", len(body), "params", reqParams)
	}
	if len(chat.Messages) == 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_request", "messages is required")
		return
	}

	outcome, _, err := s.gateway.Execute(r.Context(), cc.user, cc.token, raw, chat)
	if err != nil {
		noteGatewayError(r, err)
		var ge *gateway.Error
		if errors.As(err, &ge) {
			if len(ge.Attempts) > 0 {
				httpx.WriteJSON(w, ge.Status, map[string]any{
					"error":    httpx.ErrorDetail{Message: ge.Message, Type: ge.Code, Code: ge.Code},
					"detail":   ge.Detail,
					"attempts": ge.Attempts,
				})
				return
			}
			httpx.WriteError(w, ge.Status, ge.Code, ge.Message)
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		s.logger.Error("chat execution failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	w.Header().Set("X-Request-Id", outcome.RequestID.String())
	w.Header().Set("X-Provider", outcome.Candidate.Provider.ID)
	w.Header().Set("X-Model", outcome.Candidate.Model.ModelID)
	w.Header().Set("X-Fallback-Count", itoa(len(outcome.Attempts)))
	metrics.NoteRequest(r.Context(), cc.user.ID, outcome.Candidate.Provider.ID, outcome.Candidate.Model.ModelID, "")
	if len(outcome.QuirkNotes) > 0 {
		// Rewrites applied to the caller's parameters (e.g. a temperature
		// snapped to the model's whitelist) are never silent.
		w.Header().Set("X-Freetoken-Quirks", strings.Join(outcome.QuirkNotes, "; "))
	}

	// The client may already be gone before we relay; release any wallet hold
	// so an aborted request never leaves money on hold.
	if r.Context().Err() != nil && outcome.WalletHeld {
		s.gateway.Finish(cc.user, cc.token, outcome, upstream.Usage{}, "aborted", "client_disconnected")
		return
	}

	if chat.Stream {
		s.relayStream(w, r, cc, outcome)
		return
	}
	s.relayJSON(w, cc, outcome)
}

// embeddings implements OpenAI-compatible POST /v1/embeddings.
func (s *Server) embeddings(w http.ResponseWriter, r *http.Request) {
	cc := callFrom(r.Context())
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.maxBody))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			httpx.WriteError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body too large")
			return
		}
		httpx.WriteError(w, http.StatusBadRequest, "invalid_request", "could not read request body")
		return
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_json", "request body is not valid JSON")
		return
	}
	var emb upstream.EmbeddingsRequest
	if err := json.Unmarshal(body, &emb); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_request", "request does not match the embeddings schema")
		return
	}
	if strings.TrimSpace(emb.Model) == "" {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_request", "model is required")
		return
	}
	input := strings.TrimSpace(string(emb.Input))
	if input == "" || input == "null" {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_request", "input is required")
		return
	}

	outcome, _, err := s.gateway.ExecuteEmbeddings(r.Context(), cc.user, cc.token, raw, emb)
	if err != nil {
		noteGatewayError(r, err)
		var ge *gateway.Error
		if errors.As(err, &ge) {
			if len(ge.Attempts) > 0 {
				httpx.WriteJSON(w, ge.Status, map[string]any{
					"error":    httpx.ErrorDetail{Message: ge.Message, Type: ge.Code, Code: ge.Code},
					"detail":   ge.Detail,
					"attempts": ge.Attempts,
				})
				return
			}
			httpx.WriteError(w, ge.Status, ge.Code, ge.Message)
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return
		}
		s.logger.Error("embeddings execution failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	w.Header().Set("X-Request-Id", outcome.RequestID.String())
	w.Header().Set("X-Provider", outcome.Candidate.Provider.ID)
	w.Header().Set("X-Model", outcome.Candidate.Model.ModelID)
	w.Header().Set("X-Fallback-Count", itoa(len(outcome.Attempts)))
	metrics.NoteRequest(r.Context(), cc.user.ID, outcome.Candidate.Provider.ID, outcome.Candidate.Model.ModelID, "")
	s.relayJSON(w, cc, outcome)
}

// noteGatewayError records the gateway error code on the persisted request log.
func noteGatewayError(r *http.Request, err error) {
	var ge *gateway.Error
	if errors.As(err, &ge) {
		metrics.NoteRequest(r.Context(), 0, "", "", ge.Code)
	}
}

var errStreamIdleTimeout = errors.New("upstream stream idle timeout")

// idleTimeoutBody closes the underlying body if a single Read blocks longer
// than d, unblocking slow-or-stalled upstream streams without imposing a hard
// wall-clock cap on healthy long streams.
type idleTimeoutBody struct {
	rc io.ReadCloser
	d  time.Duration
}

func (b *idleTimeoutBody) Read(p []byte) (int, error) {
	if b.d <= 0 {
		return b.rc.Read(p)
	}
	timedOut := atomic.Bool{}
	timer := time.AfterFunc(b.d, func() {
		timedOut.Store(true)
		_ = b.rc.Close()
	})
	n, err := b.rc.Read(p)
	timer.Stop()
	if timedOut.Load() && err != nil {
		return n, errStreamIdleTimeout
	}
	return n, err
}

func (b *idleTimeoutBody) Close() error { return b.rc.Close() }

func (s *Server) relayStream(w http.ResponseWriter, r *http.Request, cc *callContext, outcome *gateway.Outcome) {
	defer outcome.Response.Body.Close()

	debug := s.debugSSE()
	var dump []byte
	if debug {
		s.logger.Warn("debug: upstream stream response",
			"content_type", outcome.Response.ContentType,
			"upstream_status", outcome.Response.StatusCode)
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	body := &idleTimeoutBody{rc: outcome.Response.Body, d: s.streamIdleTimeout}
	status, errCode := "ok", ""
	buf := make([]byte, 32*1024)
	total := 0
	for {
		n, rerr := body.Read(buf)
		if n > 0 {
			total += n
			if debug && len(dump) < 256*1024 {
				dump = append(dump, buf[:n]...)
			}
			if _, werr := w.Write(buf[:n]); werr != nil {
				status, errCode = "aborted", "client_disconnected"
				if debug {
					s.logger.Warn("debug: client disconnected mid-stream", "relayed_bytes", total)
				}
				break
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			if errors.Is(rerr, errStreamIdleTimeout) && r.Context().Err() == nil {
				status, errCode = "stream_error", "upstream_stream_timeout"
				s.logger.Warn("upstream stream idle timeout", "request_id", outcome.RequestID, "idle_timeout", s.streamIdleTimeout.String())
			} else if r.Context().Err() != nil {
				status, errCode = "aborted", "client_disconnected"
			} else {
				status, errCode = "stream_error", "upstream_stream_error"
			}
			break
		}
	}
	if debug {
		dumpDir := ".workbuddy-ai/tmp"
		_ = os.MkdirAll(dumpDir, 0o700)
		dumpPath := dumpDir + "/sse_dump_latest.txt"
		_ = os.WriteFile(dumpPath, dump, 0o600)
		s.logger.Warn("debug: stream finished", "status", status, "err_code", errCode, "relayed_bytes", total)
	}

	usage := upstream.Usage{}
	if outcome.Response.Usage != nil {
		usage = *outcome.Response.Usage
	}
	if status != "ok" {
		metrics.NoteRequest(r.Context(), 0, "", "", errCodeOrStatus(errCode, status))
	}
	s.gateway.Finish(cc.user, cc.token, outcome, usage, status, errCode)
}

func errCodeOrStatus(errCode, status string) string {
	if errCode != "" {
		return errCode
	}
	return status
}

func (s *Server) relayJSON(w http.ResponseWriter, cc *callContext, outcome *gateway.Outcome) {
	defer outcome.Response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(outcome.Response.Body, 16<<20))
	if err != nil {
		s.gateway.Finish(cc.user, cc.token, outcome, upstream.Usage{}, "upstream_error", "read_failed")
		httpx.WriteError(w, http.StatusBadGateway, "upstream_read_failed", "failed to read upstream response")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)

	usage := upstream.Usage{}
	if outcome.Response.Usage != nil {
		usage = *outcome.Response.Usage
	}
	s.gateway.Finish(cc.user, cc.token, outcome, usage, "ok", "")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
