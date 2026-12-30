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
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/316878750/freetoken/internal/auth"
	"github.com/316878750/freetoken/internal/gateway"
	"github.com/316878750/freetoken/internal/httpx"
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
	store   *store.Store
	gateway *gateway.Gateway
	logger  *slog.Logger
	maxBody int64
}

// New creates a public API server.
func New(st *store.Store, gw *gateway.Gateway, logger *slog.Logger, maxBody int64) *Server {
	return &Server{store: st, gateway: gw, logger: logger, maxBody: maxBody}
}

// Router builds the public HTTP handler.
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(securityHeaders)

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	r.Route("/v1", func(r chi.Router) {
		r.Use(s.authenticate)
		r.Get("/models", s.listModels)
		r.Post("/chat/completions", s.chatCompletions)
	})

	r.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteError(w, http.StatusNotFound, "not_found", "route not found")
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
		next.ServeHTTP(w, r)
	})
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
		ctx := context.WithValue(r.Context(), ctxKey{}, &callContext{user: user, token: token})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func callFrom(ctx context.Context) *callContext {
	cc, _ := ctx.Value(ctxKey{}).(*callContext)
	return cc
}

func (s *Server) listModels(w http.ResponseWriter, r *http.Request) {
	cc := callFrom(r.Context())
	models, err := s.store.ListModels(r.Context())
	if err != nil {
		s.logger.Error("list models failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	creds, err := s.store.ListCredentials(r.Context(), cc.user.ID)
	if err != nil {
		s.logger.Error("list credentials failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	usable := make(map[string]bool)
	usableEndpoints := make(map[string]bool)
	if s.gateway.BYOKEnabled() {
		for _, c := range creds {
			if c.Enabled && c.Status != "invalid" && c.Status != "revoked" && c.EndpointID == nil {
				usable[c.ProviderID] = true
			}
		}
	}
	if s.gateway.CustomProvidersEnabled() && s.gateway.BYOKEnabled() {
		for _, c := range creds {
			if c.Enabled && c.Status != "invalid" && c.Status != "revoked" && c.EndpointID != nil {
				usableEndpoints[c.EndpointID.String()] = true
			}
		}
	}
	// Providers backed by the platform key pool expose their platform-servable
	// models even without a personal credential. Eligibility is platform_servable,
	// not is_free: priced models are billed to the wallet.
	platformProviders := make(map[string]bool)
	if s.gateway.PlatformPoolEnabled() {
		pids, err := s.store.ListPlatformProviderIDs(r.Context())
		if err != nil {
			s.logger.Error("list platform providers failed", "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		for _, pid := range pids {
			platformProviders[pid] = true
		}
	}
	data := make([]map[string]any, 0)
	for _, m := range models {
		source := ""
		if usable[m.ProviderID] {
			source = "byok"
		} else if platformProviders[m.ProviderID] && m.PlatformServable {
			source = "platform"
		} else {
			continue
		}
		data = append(data, map[string]any{
			"id":                 m.QualifiedID(),
			"object":             "model",
			"created":            0,
			"owned_by":           m.ProviderID,
			"root":               m.ModelKey,
			"x_freetoken_source": source,
		})
	}
	// Custom endpoints are BYOK as well: when BYOK is disabled on this server
	// (FREETOKEN_ALLOW_BYOK=false, the default), stored endpoints must not show
	// up in /v1/models even if FREETOKEN_ALLOW_CUSTOM_PROVIDERS=true.
	if s.gateway.CustomProvidersEnabled() && s.gateway.BYOKEnabled() {
		endpoints, err := s.store.ListUserEndpoints(r.Context(), cc.user.ID)
		if err != nil {
			s.logger.Error("list endpoints failed", "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		for _, ep := range endpoints {
			if !usableEndpoints[ep.ID.String()] {
				continue
			}
			pid := "custom:" + ep.ID.String()
			for _, mk := range ep.Models {
				data = append(data, map[string]any{
					"id":       pid + "/" + mk,
					"object":   "model",
					"created":  0,
					"owned_by": pid,
					"root":     mk,
				})
			}
		}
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
	if len(chat.Messages) == 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_request", "messages is required")
		return
	}

	outcome, _, err := s.gateway.Execute(r.Context(), cc.user, cc.token, raw, chat)
	if err != nil {
		var ge *gateway.Error
		if errors.As(err, &ge) {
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
	w.Header().Set("X-Model", outcome.Candidate.Model.ModelKey)
	w.Header().Set("X-Fallback-Count", itoa(len(outcome.Attempts)))
	w.Header().Set("X-Route-Source", outcome.Source)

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

func (s *Server) relayStream(w http.ResponseWriter, r *http.Request, cc *callContext, outcome *gateway.Outcome) {
	defer outcome.Response.Body.Close()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	status, errCode := "ok", ""
	buf := make([]byte, 32*1024)
	for {
		n, rerr := outcome.Response.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				status, errCode = "aborted", "client_disconnected"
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
			if r.Context().Err() != nil {
				status, errCode = "aborted", "client_disconnected"
			} else {
				status, errCode = "stream_error", "upstream_stream_error"
			}
			break
		}
	}

	usage := upstream.Usage{}
	if outcome.Response.Usage != nil {
		usage = *outcome.Response.Usage
	}
	s.gateway.Finish(cc.user, cc.token, outcome, usage, status, errCode)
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
