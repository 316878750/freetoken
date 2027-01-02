// Package console serves the control-plane API: registration, login, platform
// tokens, usage and the admin console. It is meant to listen on loopback
// (or a private network / reverse proxy) and never shares a listener with the
// public data plane.
package console

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"

	"github.com/316878750/freetoken/internal/alerts"
	"github.com/316878750/freetoken/internal/auth"
	"github.com/316878750/freetoken/internal/config"
	"github.com/316878750/freetoken/internal/gateway"
	"github.com/316878750/freetoken/internal/health"
	"github.com/316878750/freetoken/internal/httpx"
	"github.com/316878750/freetoken/internal/mailer"
	"github.com/316878750/freetoken/internal/metrics"
	"github.com/316878750/freetoken/internal/payments"
	"github.com/316878750/freetoken/internal/plans"
	"github.com/316878750/freetoken/internal/ratelimit"
	"github.com/316878750/freetoken/internal/store"
	"github.com/316878750/freetoken/internal/vault"
)

const sessionCookieName = "ft_session"

type userKey struct{}
type sessionTOTPKey struct{}

// Server serves the console API and optional embedded web console.
type Server struct {
	store            *store.Store
	vault            *vault.Vault
	gateway          *gateway.Gateway
	cfg              *config.Config
	logger           *slog.Logger
	loginLimiter     *ratelimit.Limiter
	registerLimiter  *ratelimit.Limiter
	discoverLimiter  *ratelimit.Limiter
	orderLimiter     *ratelimit.Limiter
	forgotLimiter    *ratelimit.Limiter
	emailLimiter     *ratelimit.Limiter
	twofaLimiter     *ratelimit.Limiter
	twofaMgmtLimiter *ratelimit.Limiter
	payments         *payments.Service
	mailer           *mailer.Mailer
	alerts           *alerts.Service
	health           *health.Checker
	dummyHash        string
	webFS            fs.FS
	csp              string
	prod             bool
}

// Alerts returns the console's alert service so the gateway and background
// monitors can fire into the same feed.
func (s *Server) Alerts() *alerts.Service { return s.alerts }

// Health returns the upstream API key health checker.
func (s *Server) Health() *health.Checker { return s.health }

// New creates a console server. webFS may be nil when no web console is built.
func New(st *store.Store, v *vault.Vault, gw *gateway.Gateway, cfg *config.Config, logger *slog.Logger, webFS fs.FS) *Server {
	dummy, _ := auth.HashPassword("freetoken-dummy-password-for-timing")
	s := &Server{
		store:            st,
		vault:            v,
		gateway:          gw,
		cfg:              cfg,
		logger:           logger,
		loginLimiter:     ratelimit.New(20, 15*time.Minute),
		registerLimiter:  ratelimit.New(10, time.Hour),
		discoverLimiter:  ratelimit.New(30, time.Hour),
		orderLimiter:     ratelimit.New(30, time.Hour),
		forgotLimiter:    ratelimit.New(10, time.Hour),
		emailLimiter:     ratelimit.New(5, time.Hour),
		twofaLimiter:     ratelimit.New(30, 15*time.Minute),
		twofaMgmtLimiter: ratelimit.New(20, 10*time.Minute),
		payments:         payments.New(st, cfg, logger),
		mailer:           mailer.New(cfg, logger),
		alerts:           alerts.New(logger, cfg.AlertWebhookURL),
		dummyHash:        dummy,
		webFS:            webFS,
		csp:              buildCSP(webFS),
		prod:             cfg != nil && cfg.Env == "production",
	}
	s.health = health.New(st, gw, s.alerts, logger, cfg.HealthInterval)
	// Alert email delivery: fired alerts are emailed through the configured
	// SMTP relay to every address in FREETOKEN_ALERT_EMAILS.
	if len(cfg.AlertEmails) > 0 && s.mailer.Enabled() {
		recipients := append([]string(nil), cfg.AlertEmails...)
		m := s.mailer
		s.alerts.SetNotifier(func(a alerts.Alert) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			subject := fmt.Sprintf("[freetoken][%s] %s", a.Severity, a.Rule)
			var b strings.Builder
			b.WriteString(a.Message + "\n\n")
			b.WriteString("Severity: " + a.Severity + "\nRule: " + a.Rule + "\nFired at: " + a.FiredAt.UTC().Format(time.RFC3339) + "\n")
			if len(a.Labels) > 0 {
				keys := make([]string, 0, len(a.Labels))
				for k := range a.Labels {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				b.WriteString("\nLabels:\n")
				for _, k := range keys {
					b.WriteString("  " + k + ": " + a.Labels[k] + "\n")
				}
			}
			body := b.String()
			for _, to := range recipients {
				if err := m.Send(ctx, mailer.Message{To: to, Subject: subject, Text: body}); err != nil && s.logger != nil {
					s.logger.Warn("alert email delivery failed", "to", to, "error", err)
				}
			}
		})
	}
	return s
}

// Router builds the console HTTP handler.
func (s *Server) Router() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(middleware.RequestID)
	r.Use(metrics.AccessMiddleware("console", s.logger, s.cfg.TrustProxy))
	r.Use(s.securityHeaders)

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	r.Get("/metrics", s.handleMetrics)

	r.Route("/api", func(r chi.Router) {
		r.Use(noStore)
		r.Post("/auth/register", s.handleRegister)
		r.Post("/auth/login", s.handleLogin)
		r.Get("/auth/features", s.handleAuthFeatures)
		r.Post("/auth/password/forgot", s.handleForgotPassword)
		r.Post("/auth/password/reset", s.handleResetPassword)
		r.Post("/auth/email/verify", s.handleVerifyEmail)
		r.Post("/auth/2fa/verify", s.handle2FAVerify)
		r.Post("/payments/wechat/notify", s.handleWeChatNotify)

		r.Group(func(r chi.Router) {
			r.Use(s.sessionAuth)
			r.Use(s.csrf)
			r.Post("/auth/logout", s.handleLogout)
			r.Post("/auth/password/change", s.handleChangePassword)
			r.Post("/auth/email/verify/send", s.handleSendVerifyEmail)
			r.Post("/auth/2fa/setup", s.handle2FASetup)
			r.Post("/auth/2fa/enable", s.handle2FAEnable)
			r.Post("/auth/2fa/disable", s.handle2FADisable)
			r.Get("/me", s.handleMe)
			r.Get("/catalog", s.handleCatalog)

			r.Get("/tokens", s.handleListTokens)
			r.Post("/tokens", s.handleCreateToken)
			r.Delete("/tokens/{id}", s.handleDeleteToken)

			r.Get("/usage", s.handleUsage)
			r.Get("/usage/export", s.handleUsageExport)
			r.Get("/summary", s.handleSummary)
			r.Get("/square", s.handleSquare)
			r.Get("/wallet", s.handleWallet)
			r.Get("/wallet/export", s.handleWalletExport)

			r.Get("/plans", s.handlePlans)
			r.Post("/orders", s.handleCreateOrder)
			r.Get("/orders", s.handleListOrders)
			r.Get("/orders/export", s.handleOrdersExport)
			r.Get("/orders/{id}", s.handleGetOrder)
			r.Post("/orders/{id}/check", s.handleCheckOrder)
			r.Post("/orders/{id}/cancel", s.handleCancelOrder)
			r.Post("/orders/{id}/invoice", s.handleCreateInvoice)
			r.Get("/invoices", s.handleListInvoices)
			r.Get("/invoices/{id}", s.handleGetInvoice)
			r.Get("/invoices/{id}/download", s.handleDownloadInvoice)

			s.mountAdminRoutes(r)
		})
	})

	r.Get("/*", s.serveWeb)
	return r
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if s.csp != "" {
			w.Header().Set("Content-Security-Policy", s.csp)
		}
		if r.TLS != nil || s.prod {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		next.ServeHTTP(w, r)
	})
}

var scriptBlockRe = regexp.MustCompile(`(?s)<script([^>]*)>(.*?)</script>`)

// buildCSP computes a Content-Security-Policy that only allows inline scripts
// whose exact SHA-256 hash matches the embedded console bundle (no
// 'unsafe-inline' for scripts).
func buildCSP(webFS fs.FS) string {
	policy := "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; " +
		"connect-src 'self'; font-src 'self' data:; object-src 'none'; base-uri 'self'; " +
		"frame-ancestors 'none'; form-action 'self'"
	if webFS == nil {
		return policy + "; script-src 'self'"
	}
	data, err := fs.ReadFile(webFS, "index.html")
	if err != nil {
		return policy + "; script-src 'self'"
	}
	scriptSrc := "'self'"
	for _, m := range scriptBlockRe.FindAllSubmatch(data, -1) {
		attrs, body := string(m[1]), m[2]
		if strings.Contains(strings.ToLower(attrs), "src=") || len(body) == 0 {
			continue
		}
		sum := sha256.Sum256(body)
		scriptSrc += " 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	}
	return policy + "; script-src " + scriptSrc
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
		u, totpVerified, err := s.store.GetSessionUser(r.Context(), auth.HashToken(cookie.Value))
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
		ctx = context.WithValue(ctx, sessionTOTPKey{}, totpVerified)
		metrics.NoteRequest(ctx, u.ID, "", "", "")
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

func sessionTOTPFrom(ctx context.Context) bool {
	v, _ := ctx.Value(sessionTOTPKey{}).(bool)
	return v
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
	if err := s.startSession(w, r, u, ip, false); err != nil {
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
	if u.TOTPEnabled {
		// Password verified, but a TOTP or recovery code is still required
		// before a session is issued.
		challenge, hash := auth.NewToken("", 32)
		if err := s.store.CreateTwoFAChallenge(r.Context(), hash, u.ID, time.Now().Add(twoFAChallengeTTL)); err != nil {
			s.logger.Error("create twofa challenge failed", "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"twofa_required": true,
			"challenge":      challenge,
			"expires_in":     int(twoFAChallengeTTL.Seconds()),
		})
		return
	}
	if err := s.startSession(w, r, u, ip, false); err != nil {
		s.logger.Error("create session failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	_ = s.store.TouchLastLogin(r.Context(), u.ID)
	s.audit(r, u.ID, "auth.login", "user", strconv.FormatInt(u.ID, 10), nil)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"user": u})
}

func (s *Server) startSession(w http.ResponseWriter, r *http.Request, u store.User, ip string, totpVerified bool) error {
	plain, hash := auth.NewToken("", 32)
	expires := time.Now().Add(s.cfg.SessionTTL)
	if err := s.store.CreateSession(r.Context(), hash, u.ID, ip, r.UserAgent(), expires, totpVerified); err != nil {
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
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"user": u, "limits": plans.For(u.Plan), "admin_2fa_required": s.cfg.AdminRequire2FA, "session_totp_verified": sessionTOTPFrom(r.Context())})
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
	// API keys are not capped: a user may create as many as they need.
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
		"warning":   "store this API key now; it will not be shown again",
	})
}

func (s *Server) handleDeleteToken(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "API key id is not a valid UUID")
		return
	}
	if err := s.store.RevokeToken(r.Context(), u.ID, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "API key not found")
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
		"user":                  u,
		"session_totp_verified": sessionTOTPFrom(r.Context()),
		"limits":                limits,
		"tokens":                tokenCount,
		"usage_last_7d":         sum,
		"wallet":                walletView(wallet, todaySpent),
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

// ---------------------------------------------------------------- shared helpers

func (s *Server) writeGatewayError(w http.ResponseWriter, err error) {
	var ge *gateway.Error
	if errors.As(err, &ge) {
		httpx.WriteError(w, ge.Status, ge.Code, ge.Message)
		return
	}
	s.logger.Error("gateway request failed", "error", err)
	httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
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
