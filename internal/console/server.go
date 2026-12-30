// Package console serves the control-plane API: registration, login, provider
// credentials, platform tokens and usage. It is meant to listen on loopback
// (or a private network / reverse proxy) and never shares a listener with the
// public data plane.
package console

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"

	"github.com/316878750/freetoken/internal/auth"
	"github.com/316878750/freetoken/internal/config"
	"github.com/316878750/freetoken/internal/gateway"
	"github.com/316878750/freetoken/internal/httpx"
	"github.com/316878750/freetoken/internal/plans"
	"github.com/316878750/freetoken/internal/ratelimit"
	"github.com/316878750/freetoken/internal/store"
	"github.com/316878750/freetoken/internal/vault"
)

const sessionCookieName = "ft_session"

type userKey struct{}

// Server serves the console API and optional embedded web console.
type Server struct {
	store           *store.Store
	vault           *vault.Vault
	gateway         *gateway.Gateway
	cfg             *config.Config
	logger          *slog.Logger
	loginLimiter    *ratelimit.Limiter
	registerLimiter *ratelimit.Limiter
	discoverLimiter *ratelimit.Limiter
	dummyHash       string
	webFS           fs.FS
}

// New creates a console server. webFS may be nil when no web console is built.
func New(st *store.Store, v *vault.Vault, gw *gateway.Gateway, cfg *config.Config, logger *slog.Logger, webFS fs.FS) *Server {
	dummy, _ := auth.HashPassword("freetoken-dummy-password-for-timing")
	return &Server{
		store:           st,
		vault:           v,
		gateway:         gw,
		cfg:             cfg,
		logger:          logger,
		loginLimiter:    ratelimit.New(20, 15*time.Minute),
		registerLimiter: ratelimit.New(10, time.Hour),
		discoverLimiter: ratelimit.New(30, time.Hour),
		dummyHash:       dummy,
		webFS:           webFS,
	}
}

// Router builds the console HTTP handler.
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(middleware.RequestID)
	r.Use(securityHeaders)

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	r.Route("/api", func(r chi.Router) {
		r.Use(noStore)
		r.Post("/auth/register", s.handleRegister)
		r.Post("/auth/login", s.handleLogin)

		r.Group(func(r chi.Router) {
			r.Use(s.sessionAuth)
			r.Use(s.csrf)
			r.Post("/auth/logout", s.handleLogout)
			r.Get("/me", s.handleMe)
			r.Get("/catalog", s.handleCatalog)

			r.Get("/credentials", s.handleListCredentials)
			r.Post("/credentials", s.handleCreateCredential)
			r.Delete("/credentials/{id}", s.handleDeleteCredential)
			r.Post("/credentials/{id}/test", s.handleTestCredential)

			r.Get("/endpoints", s.handleListEndpoints)
			r.Post("/endpoints", s.handleCreateEndpoint)
			r.Post("/endpoints/discover", s.handleDiscoverModels)
			r.Delete("/endpoints/{id}", s.handleDeleteEndpoint)
			r.Post("/endpoints/{id}/test", s.handleTestEndpoint)

			r.Get("/tokens", s.handleListTokens)
			r.Post("/tokens", s.handleCreateToken)
			r.Delete("/tokens/{id}", s.handleDeleteToken)

			r.Get("/usage", s.handleUsage)
			r.Get("/summary", s.handleSummary)
			r.Get("/square", s.handleSquare)
			r.Get("/wallet", s.handleWallet)

			s.mountAdminRoutes(r)
		})
	})

	r.Get("/*", s.serveWeb)
	return r
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// ---------------------------------------------------------------- middleware

func (s *Server) sessionAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookieName)
		if err != nil || cookie.Value == "" {
			httpx.WriteError(w, http.StatusUnauthorized, "unauthenticated", "sign in first")
			return
		}
		u, err := s.store.GetSessionUser(r.Context(), auth.HashToken(cookie.Value))
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				s.clearSessionCookie(w)
				httpx.WriteError(w, http.StatusUnauthorized, "unauthenticated", "session expired; sign in again")
				return
			}
			s.logger.Error("session lookup failed", "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		ctx := context.WithValue(r.Context(), userKey{}, u)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// csrf defends cookie-authenticated mutations with a custom header plus an
// Origin check. Browsers cannot attach the custom header cross-origin without
// a CORS preflight, and the Origin check rejects mismatched origins even when
// a proxy forwards cookies.
func (s *Server) csrf(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("X-Requested-With") != "freetoken" {
			httpx.WriteError(w, http.StatusForbidden, "csrf_failed", "missing X-Requested-With: freetoken header")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != "null" {
			u, err := url.Parse(origin)
			if err != nil || u.Host == "" || (!strings.EqualFold(u.Host, r.Host) && !s.originAllowed(origin)) {
				httpx.WriteError(w, http.StatusForbidden, "csrf_failed", "origin is not allowed")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) originAllowed(origin string) bool {
	for _, o := range s.cfg.AllowedOrigins {
		if strings.EqualFold(o, origin) {
			return true
		}
	}
	return false
}

func userFrom(ctx context.Context) store.User {
	u, _ := ctx.Value(userKey{}).(store.User)
	return u
}

func (s *Server) setSessionCookie(w http.ResponseWriter, token string, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		Expires:  expires,
		MaxAge:   int(time.Until(expires).Seconds()),
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   s.cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	})
}

func (s *Server) audit(r *http.Request, actor int64, action, targetType, targetID string, metadata map[string]any) {
	_ = s.store.InsertAudit(r.Context(), actor, action, targetType, targetID, httpx.ClientIP(r, s.cfg.TrustProxy), metadata)
}

// ---------------------------------------------------------------- auth handlers

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	ip := httpx.ClientIP(r, s.cfg.TrustProxy)
	if !s.registerLimiter.Allow(ip) {
		httpx.WriteError(w, http.StatusTooManyRequests, "too_many_requests", "too many registrations from this address; try again later")
		return
	}
	var req struct {
		Email       string `json:"email"`
		Password    string `json:"password"`
		DisplayName string `json:"display_name"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 16<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	email := auth.NormalizeEmail(req.Email)
	if err := auth.ValidateEmail(email); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_email", err.Error())
		return
	}
	if err := auth.ValidatePassword(req.Password); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "weak_password", err.Error())
		return
	}
	name := strings.TrimSpace(req.DisplayName)
	if name == "" {
		name = strings.SplitN(email, "@", 2)[0]
	}
	if utf8.RuneCountInString(name) > 60 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_display_name", "display_name must be at most 60 characters")
		return
	}
	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		s.logger.Error("password hashing failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	u, err := s.store.CreateUser(r.Context(), email, hash, name, s.cfg.Region)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			httpx.WriteError(w, http.StatusConflict, "email_taken", "email is already registered")
			return
		}
		s.logger.Error("create user failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if err := s.startSession(w, r, u, ip); err != nil {
		s.logger.Error("create session failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, u.ID, "auth.register", "user", strconv.FormatInt(u.ID, 10), nil)
	// Credit the signup bonus (when configured) inside the same request so the
	// ledger always shows the bonus before any spend.
	if s.cfg.SignupBonusMicro > 0 {
		if _, werr := s.store.CreditSignupBonus(r.Context(), u.ID, s.cfg.SignupBonusMicro); werr != nil {
			s.logger.Error("signup bonus failed", "user_id", u.ID, "error", werr)
		}
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"user": u})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := httpx.ClientIP(r, s.cfg.TrustProxy)
	if !s.loginLimiter.Allow(ip) {
		httpx.WriteError(w, http.StatusTooManyRequests, "too_many_attempts", "too many login attempts; wait 15 minutes and try again")
		return
	}
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	email := auth.NormalizeEmail(req.Email)
	u, err := s.store.GetUserByEmail(r.Context(), email)
	valid := false
	if err == nil {
		valid, _ = auth.VerifyPassword(req.Password, u.PasswordHash)
	} else {
		// Equalize timing for unknown accounts.
		_, _ = auth.VerifyPassword(req.Password, s.dummyHash)
	}
	if err != nil || !valid || u.Status != "active" {
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.logger.Error("login lookup failed", "error", err)
		}
		httpx.WriteError(w, http.StatusUnauthorized, "invalid_credentials", "invalid email or password")
		return
	}
	s.loginLimiter.Reset(ip)
	if err := s.startSession(w, r, u, ip); err != nil {
		s.logger.Error("create session failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	_ = s.store.TouchLastLogin(r.Context(), u.ID)
	s.audit(r, u.ID, "auth.login", "user", strconv.FormatInt(u.ID, 10), nil)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"user": u})
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u store.User, ip string) error {
	plain, hash := auth.NewToken("", 32)
	expires := time.Now().Add(s.cfg.SessionTTL)
	if err := s.store.CreateSession(r.Context(), hash, u.ID, ip, r.UserAgent(), expires); err != nil {
		return err
	}
	s.setSessionCookie(w, plain, expires)
	return nil
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(sessionCookieName); err == nil && cookie.Value != "" {
		_ = s.store.RevokeSession(r.Context(), auth.HashToken(cookie.Value))
	}
	s.clearSessionCookie(w)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"user": u, "limits": plans.For(u.Plan), "features": s.customFeatures()})
}

// ---------------------------------------------------------------- catalog

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	providers, err := s.store.ListProviders(r.Context())
	if err != nil {
		s.logger.Error("list providers failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	models, err := s.store.ListModels(r.Context())
	if err != nil {
		s.logger.Error("list models failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"providers": providers, "models": models})
}

// ---------------------------------------------------------------- credentials

func (s *Server) handleListCredentials(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	creds, err := s.store.ListCredentials(r.Context(), u.ID)
	if err != nil {
		s.logger.Error("list credentials failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if creds == nil {
		creds = []store.Credential{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"credentials": creds})
}

func (s *Server) handleCreateCredential(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	if !s.requireBYOK(w) {
		return
	}
	var req struct {
		ProviderID string `json:"provider_id"`
		APIKey     string `json:"api_key"`
		Label      string `json:"label"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	providerID := strings.TrimSpace(req.ProviderID)
	apiKey := strings.TrimSpace(req.APIKey)
	label := strings.TrimSpace(req.Label)
	if providerID == "custom" {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_provider", "use POST /api/endpoints to add a custom OpenAI-compatible endpoint")
		return
	}
	if len(apiKey) < 8 || len(apiKey) > 512 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_api_key", "api_key must be between 8 and 512 characters")
		return
	}
	if utf8.RuneCountInString(label) > 60 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_label", "label must be at most 60 characters")
		return
	}
	provider, err := s.store.GetProvider(r.Context(), providerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusBadRequest, "unknown_provider", "unknown or disabled provider")
			return
		}
		s.logger.Error("get provider failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if provider.TosStatus == "forbidden" {
		httpx.WriteError(w, http.StatusForbidden, "provider_not_allowed", "this provider is not available on the platform")
		return
	}
	if !s.gateway.BYOKEnabled() {
		httpx.WriteError(w, http.StatusForbidden, "byok_disabled",
			"user-owned provider keys are disabled on this server; create an API token and use the platform key pool instead")
		return
	}

	limits := plans.For(u.Plan)
	count, err := s.store.CountActiveCredentials(r.Context(), u.ID)
	if err != nil {
		s.logger.Error("count credentials failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if count >= limits.Credentials {
		httpx.WriteError(w, http.StatusForbidden, "plan_limit", "credential limit reached for your plan; remove a key or upgrade")
		return
	}

	dek, err := s.userDEK(r.Context(), u.ID)
	if err != nil {
		s.logger.Error("user dek failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	credID := uuid.New()
	nonce, ciphertext, err := s.vault.EncryptCredential(dek, u.ID, credID.String(), providerID, apiKey)
	if err != nil {
		s.logger.Error("encrypt credential failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	cred, err := s.store.CreateCredential(r.Context(), store.Credential{
		ID:             credID,
		UserID:         u.ID,
		ProviderID:     providerID,
		Label:          label,
		KeyCiphertext:  ciphertext,
		KeyNonce:       nonce,
		KeyFingerprint: s.vault.Fingerprint(providerID, apiKey),
		KeyHint:        vault.KeyHint(apiKey),
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			httpx.WriteError(w, http.StatusConflict, "credential_exists", "this key is already added for this provider")
			return
		}
		s.logger.Error("create credential failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, u.ID, "credential.create", "credential", cred.ID.String(), map[string]any{"provider_id": providerID})
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"credential": cred})
}

func (s *Server) userDEK(ctx context.Context, userID int64) ([]byte, error) {
	wrapped, _, err := s.store.GetUserDEK(ctx, userID)
	if errors.Is(err, store.ErrNotFound) {
		dek, gerr := s.vault.GenerateDEK()
		if gerr != nil {
			return nil, gerr
		}
		w, werr := s.vault.WrapDEK(userID, dek)
		if werr != nil {
			return nil, werr
		}
		if eerr := s.store.EnsureUserDEK(ctx, userID, w, s.vault.KEKVersion()); eerr != nil {
			return nil, eerr
		}
		// Re-read so a concurrent first insert converges on the stored DEK.
		wrapped, _, err = s.store.GetUserDEK(ctx, userID)
	}
	if err != nil {
		return nil, err
	}
	return s.vault.UnwrapDEK(userID, wrapped)
}

func (s *Server) handleDeleteCredential(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "credential id is not a valid UUID")
		return
	}
	if err := s.store.RevokeCredential(r.Context(), u.ID, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "credential not found")
			return
		}
		s.logger.Error("revoke credential failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, u.ID, "credential.revoke", "credential", id.String(), nil)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTestCredential(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "credential id is not a valid UUID")
		return
	}
	cred, err := s.store.GetCredential(r.Context(), u.ID, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "credential not found")
			return
		}
		s.logger.Error("get credential failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	status, detail := s.gateway.TestCredential(ctx, u, cred)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": status, "detail": detail})
}

// ---------------------------------------------------------------- tokens

func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	tokens, err := s.store.ListAPITokens(r.Context(), u.ID)
	if err != nil {
		s.logger.Error("list tokens failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if tokens == nil {
		tokens = []store.APIToken{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"tokens": tokens})
}

func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	var req struct {
		Name string `json:"name"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 4<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "default"
	}
	if utf8.RuneCountInString(name) > 60 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_name", "name must be at most 60 characters")
		return
	}
	limits := plans.For(u.Plan)
	count, err := s.store.CountActiveTokens(r.Context(), u.ID)
	if err != nil {
		s.logger.Error("count tokens failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if count >= limits.Tokens {
		httpx.WriteError(w, http.StatusForbidden, "plan_limit", "token limit reached for your plan; revoke a token or upgrade")
		return
	}
	plain, hash := auth.NewToken("ft_", 24)
	t, err := s.store.CreateAPIToken(r.Context(), store.APIToken{
		ID:          uuid.New(),
		UserID:      u.ID,
		Name:        name,
		TokenPrefix: plain[:11],
		TokenHash:   hash,
	})
	if err != nil {
		s.logger.Error("create token failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, u.ID, "token.create", "api_token", t.ID.String(), map[string]any{"name": name})
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{
		"token":     plain,
		"api_token": t,
		"warning":   "store this token now; it will not be shown again",
	})
}

func (s *Server) handleDeleteToken(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "token id is not a valid UUID")
		return
	}
	if err := s.store.RevokeToken(r.Context(), u.ID, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "token not found")
			return
		}
		s.logger.Error("revoke token failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, u.ID, "token.revoke", "api_token", id.String(), nil)
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------- usage

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	days := 7
	if raw := r.URL.Query().Get("days"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 90 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_days", "days must be an integer between 1 and 90")
			return
		}
		days = n
	}
	since := time.Now().UTC().AddDate(0, 0, -days)
	events, err := s.store.ListUsageEvents(r.Context(), u.ID, since, 100)
	if err != nil {
		s.logger.Error("list usage failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if events == nil {
		events = []store.UsageEvent{}
	}
	sum, err := s.store.UsageSummary(r.Context(), u.ID, since)
	if err != nil {
		s.logger.Error("usage summary failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"days": days, "summary": sum, "events": events})
}

func (s *Server) handleSummary(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	credCount, err := s.store.CountActiveCredentials(r.Context(), u.ID)
	if err != nil {
		s.logger.Error("count credentials failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	tokenCount, err := s.store.CountActiveTokens(r.Context(), u.ID)
	if err != nil {
		s.logger.Error("count tokens failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	sum, err := s.store.UsageSummary(r.Context(), u.ID, time.Now().UTC().AddDate(0, 0, -7))
	if err != nil {
		s.logger.Error("usage summary failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	limits := plans.For(u.Plan)
	wallet, err := s.store.GetWallet(r.Context(), u.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.logger.Error("wallet lookup failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	dayStart := time.Now().UTC().Truncate(24 * time.Hour)
	todaySpent, err := s.store.SpentSince(r.Context(), u.ID, dayStart)
	if err != nil {
		s.logger.Error("today spent failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	platformUsage, err := s.store.PlatformUsageDay(r.Context(), u.ID, dayStart)
	if err != nil {
		s.logger.Error("platform usage failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"user":          u,
		"limits":        limits,
		"features":      s.customFeatures(),
		"credentials":   credCount,
		"tokens":        tokenCount,
		"usage_last_7d": sum,
		"wallet":        walletView(wallet, todaySpent),
		"platform_usage": map[string]any{
			"requests":      platformUsage.Requests,
			"input_tokens":  platformUsage.InputTokens,
			"output_tokens": platformUsage.OutputTokens,
			"limits": map[string]int{
				"rpm": limits.PlatformRPM,
				"rpd": limits.PlatformRPD,
				"tpm": limits.PlatformTPM,
				"tpd": limits.PlatformTPD,
			},
		},
	})
}

// ---------------------------------------------------------------- custom endpoints

type endpointView struct {
	store.UserEndpoint
	Credential *store.Credential `json:"credential,omitempty"`
}

func (s *Server) customFeatures() map[string]bool {
	return map[string]bool{
		"custom_providers": s.cfg.AllowCustomProviders,
		"platform_pool":    s.cfg.PlatformPoolEnabled,
		"byok":             s.cfg.AllowBYOK,
	}
}

// requireBYOK rejects user-owned provider key management when BYOK is off.
func (s *Server) requireBYOK(w http.ResponseWriter) bool {
	if !s.cfg.AllowBYOK {
		httpx.WriteError(w, http.StatusForbidden, "byok_disabled",
			"user-owned provider keys are disabled on this server; create an API token and use the platform key pool instead")
		return false
	}
	return true
}

func (s *Server) requireCustomProviders(w http.ResponseWriter) bool {
	if !s.cfg.AllowCustomProviders {
		httpx.WriteError(w, http.StatusForbidden, "custom_providers_disabled",
			"custom OpenAI-compatible endpoints are disabled on this server; set FREETOKEN_ALLOW_CUSTOM_PROVIDERS=true to enable them")
		return false
	}
	return true
}

func (s *Server) writeGatewayError(w http.ResponseWriter, err error) {
	var ge *gateway.Error
	if errors.As(err, &ge) {
		httpx.WriteError(w, ge.Status, ge.Code, ge.Message)
		return
	}
	s.logger.Error("gateway request failed", "error", err)
	httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
}

func (s *Server) handleListEndpoints(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	endpoints, err := s.store.ListUserEndpoints(r.Context(), u.ID)
	if err != nil {
		s.logger.Error("list endpoints failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	creds, err := s.store.ListCredentials(r.Context(), u.ID)
	if err != nil {
		s.logger.Error("list credentials failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	byEndpoint := make(map[string]store.Credential)
	for _, c := range creds {
		if c.EndpointID != nil {
			byEndpoint[c.EndpointID.String()] = c
		}
	}
	views := make([]endpointView, 0, len(endpoints))
	for _, ep := range endpoints {
		v := endpointView{UserEndpoint: ep}
		if c, ok := byEndpoint[ep.ID.String()]; ok {
			cc := c
			v.Credential = &cc
		}
		views = append(views, v)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"endpoints": views, "enabled": s.cfg.AllowCustomProviders && s.cfg.AllowBYOK})
}

func (s *Server) handleDiscoverModels(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	if !s.requireCustomProviders(w) {
		return
	}
	if !s.requireBYOK(w) {
		return
	}
	if !s.discoverLimiter.Allow(strconv.FormatInt(u.ID, 10)) {
		httpx.WriteError(w, http.StatusTooManyRequests, "too_many_requests", "too many model discovery attempts; try again later")
		return
	}
	var req struct {
		BaseURL string `json:"base_url"`
		APIKey  string `json:"api_key"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if len(apiKey) < 8 || len(apiKey) > 512 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_api_key", "api_key must be between 8 and 512 characters")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	models, err := s.gateway.DiscoverModels(ctx, req.BaseURL, apiKey)
	if err != nil {
		s.writeGatewayError(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"models": models})
}

func (s *Server) handleCreateEndpoint(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	if !s.requireCustomProviders(w) {
		return
	}
	if !s.requireBYOK(w) {
		return
	}
	var req struct {
		Name    string   `json:"name"`
		BaseURL string   `json:"base_url"`
		APIKey  string   `json:"api_key"`
		Models  []string `json:"models"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 32<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || utf8.RuneCountInString(name) > 60 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_name", "name is required and must be at most 60 characters")
		return
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if len(apiKey) < 8 || len(apiKey) > 512 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_api_key", "api_key must be between 8 and 512 characters")
		return
	}
	baseURL, err := s.gateway.ValidateCustomBaseURL(req.BaseURL)
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_base_url", err.Error())
		return
	}
	models := gateway.NormalizeModelList(req.Models)
	if len(models) == 0 {
		// No model list supplied: discover it from the endpoint's /models.
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		discovered, derr := s.gateway.DiscoverModels(ctx, baseURL, apiKey)
		cancel()
		if derr != nil {
			s.writeGatewayError(w, derr)
			return
		}
		models = discovered
	}

	// BYOK (bring your own provider key) is off by default: platform users
	// cannot add provider keys; they create platform API tokens and consume
	// platform-pool models (free or wallet-billed).
	if !s.gateway.BYOKEnabled() {
		httpx.WriteError(w, http.StatusForbidden, "byok_disabled",
			"user-owned provider keys are disabled on this server; create an API token and use the platform key pool instead")
		return
	}

	limits := plans.For(u.Plan)
	count, err := s.store.CountActiveCredentials(r.Context(), u.ID)
	if err != nil {
		s.logger.Error("count credentials failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if count >= limits.Credentials {
		httpx.WriteError(w, http.StatusForbidden, "plan_limit", "credential limit reached for your plan; remove a key or upgrade")
		return
	}

	dek, err := s.userDEK(r.Context(), u.ID)
	if err != nil {
		s.logger.Error("user dek failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	epID := uuid.New()
	credID := uuid.New()
	nonce, ciphertext, err := s.vault.EncryptCredential(dek, u.ID, credID.String(), "custom", apiKey)
	if err != nil {
		s.logger.Error("encrypt credential failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	ep := store.UserEndpoint{ID: epID, UserID: u.ID, Name: name, BaseURL: baseURL, Models: models}
	cred := store.Credential{
		ID:             credID,
		UserID:         u.ID,
		ProviderID:     "custom",
		Label:          name,
		KeyCiphertext:  ciphertext,
		KeyNonce:       nonce,
		KeyFingerprint: s.vault.Fingerprint("custom:"+epID.String(), apiKey),
		KeyHint:        vault.KeyHint(apiKey),
		EndpointID:     &epID,
	}
	if err := s.store.CreateUserEndpointWithCredential(r.Context(), ep, cred); err != nil {
		if errors.Is(err, store.ErrConflict) {
			httpx.WriteError(w, http.StatusConflict, "endpoint_exists", "this endpoint or key is already registered")
			return
		}
		s.logger.Error("create endpoint failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, u.ID, "endpoint.create", "endpoint", epID.String(), map[string]any{"models": len(models)})
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"endpoint": endpointView{UserEndpoint: ep, Credential: &cred}})
}

func (s *Server) handleDeleteEndpoint(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "endpoint id is not a valid UUID")
		return
	}
	if err := s.store.DeleteUserEndpoint(r.Context(), u.ID, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "endpoint not found")
			return
		}
		s.logger.Error("delete endpoint failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, u.ID, "endpoint.delete", "endpoint", id.String(), nil)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTestEndpoint(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	if !s.requireCustomProviders(w) {
		return
	}
	if !s.requireBYOK(w) {
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "endpoint id is not a valid UUID")
		return
	}
	if _, err := s.store.GetUserEndpoint(r.Context(), u.ID, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "endpoint not found")
			return
		}
		s.logger.Error("load endpoint failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	cred, err := s.store.GetCredentialByEndpoint(r.Context(), u.ID, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "endpoint has no active credential")
			return
		}
		s.logger.Error("load endpoint credential failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	status, detail := s.gateway.TestCredential(ctx, u, cred)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": status, "detail": detail})
}

// ---------------------------------------------------------------- web console

func (s *Server) serveWeb(w http.ResponseWriter, r *http.Request) {
	if s.webFS == nil {
		if r.URL.Path == "/" {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"name":    "freetoken",
				"console": "API only in this build; see README for endpoints",
			})
			return
		}
		httpx.WriteError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		path = "index.html"
	}
	data, err := fs.ReadFile(s.webFS, path)
	if err != nil {
		data, err = fs.ReadFile(s.webFS, "index.html")
		if err != nil {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "not found")
			return
		}
		path = "index.html"
	}
	contentType := "application/octet-stream"
	switch {
	case strings.HasSuffix(path, ".html"):
		contentType = "text/html; charset=utf-8"
	case strings.HasSuffix(path, ".js"):
		contentType = "text/javascript; charset=utf-8"
	case strings.HasSuffix(path, ".css"):
		contentType = "text/css; charset=utf-8"
	case strings.HasSuffix(path, ".svg"):
		contentType = "image/svg+xml"
	case strings.HasSuffix(path, ".json"):
		contentType = "application/json"
	case strings.HasSuffix(path, ".png"):
		contentType = "image/png"
	case strings.HasSuffix(path, ".ico"):
		contentType = "image/x-icon"
	}
	w.Header().Set("Content-Type", contentType)
	http.ServeContent(w, r, path, time.Time{}, bytes.NewReader(data))
}

// jsonUnused keeps encoding/json imported for future handlers that decode
// manually; it is compiled away.
var _ = json.Valid
var _ = io.EOF
