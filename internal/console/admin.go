package console

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/316878750/freetoken/internal/catalog"
	"github.com/316878750/freetoken/internal/httpx"
	"github.com/316878750/freetoken/internal/store"
)

// ---------------------------------------------------------------- admin middleware & routes

func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := userFrom(r.Context())
		if u.Role != "admin" {
			httpx.WriteError(w, http.StatusForbidden, "admin_required", "administrator role required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// mountAdminRoutes registers /api/admin/* inside the authenticated console
// group. Every route requires role=admin.
func (s *Server) mountAdminRoutes(r chi.Router) {
	r.Route("/admin", func(r chi.Router) {
		r.Use(s.requireAdmin)

		r.Get("/overview", s.handleAdminOverview)
		r.Get("/providers", s.handleAdminListProviders)
		r.Post("/providers", s.handleAdminCreateProvider)
		r.Patch("/providers/{id}", s.handleAdminUpdateProvider)
		r.Post("/providers/{id}/discover", s.handleAdminDiscoverModels)
		r.Get("/models", s.handleAdminListModels)
		r.Post("/models", s.handleAdminCreateModel)
		r.Patch("/models/{id}", s.handleAdminUpdateModel)
		r.Get("/audit", s.handleAdminAudit)
	})
}

// ---------------------------------------------------------------- validation helpers

var providerIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,31}$`)

func validateProviderID(id string) string {
	if id == "custom" || id == "auto" || strings.HasPrefix(id, "custom:") {
		return "provider id is reserved"
	}
	if !providerIDPattern.MatchString(id) {
		return "provider id must match ^[a-z][a-z0-9_-]{1,31}$"
	}
	return ""
}

func validProtocol(p string) bool {
	return p == "openai" || p == "anthropic" || p == "gemini"
}

func validTosStatus(s string) bool {
	return s == "allowed" || s == "caution" || s == "forbidden"
}

func validateOptionalURL(raw string) string {
	if raw == "" {
		return ""
	}
	if utf8.RuneCountInString(raw) > 300 {
		return "url must be at most 300 characters"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "must be an http(s) URL"
	}
	return ""
}

func validateModelKey(key string) string {
	if key == "" || utf8.RuneCountInString(key) > 200 {
		return "model_key is required and must be at most 200 characters"
	}
	for _, r := range key {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "model_key must not contain whitespace or control characters"
		}
	}
	return ""
}

// ---------------------------------------------------------------- overview

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	stats, err := s.store.AdminStats(r.Context())
	if err != nil {
		s.logger.Error("admin stats failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"stats": stats})
}

// ---------------------------------------------------------------- providers

type adminProviderView struct {
	catalog.Provider
	ModelCount int             `json:"model_count"`
	Models     []catalog.Model `json:"models"`
}

func (s *Server) handleAdminListProviders(w http.ResponseWriter, r *http.Request) {
	providers, err := s.store.ListAllProviders(r.Context())
	if err != nil {
		s.logger.Error("list all providers failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	models, err := s.store.ListAllModels(r.Context())
	if err != nil {
		s.logger.Error("list all models failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	byProvider := make(map[string][]catalog.Model)
	for _, m := range models {
		byProvider[m.ProviderID] = append(byProvider[m.ProviderID], m)
	}
	views := make([]adminProviderView, 0, len(providers))
	for _, p := range providers {
		ms := byProvider[p.ID]
		if ms == nil {
			ms = []catalog.Model{}
		}
		views = append(views, adminProviderView{Provider: p, ModelCount: len(ms), Models: ms})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"providers": views})
}

type providerPatch struct {
	Name         *string `json:"name"`
	Protocol     *string `json:"protocol"`
	BaseURL      *string `json:"base_url"`
	DocsURL      *string `json:"docs_url"`
	TosURL       *string `json:"tos_url"`
	TosStatus    *string `json:"tos_status"`
	FreeTierNote *string `json:"free_tier_note"`
	Enabled      *bool   `json:"enabled"`
}

func (s *Server) normalizeProvider(p *catalog.Provider) (code, msg string) {
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" || utf8.RuneCountInString(p.Name) > 80 {
		return "invalid_name", "name is required and must be at most 80 characters"
	}
	p.Protocol = strings.ToLower(strings.TrimSpace(p.Protocol))
	if !validProtocol(p.Protocol) {
		return "invalid_protocol", "protocol must be openai, anthropic or gemini"
	}
	base, err := s.gateway.ValidateProviderBaseURL(p.BaseURL)
	if err != nil {
		return "invalid_base_url", err.Error()
	}
	p.BaseURL = base
	p.DocsURL = strings.TrimSpace(p.DocsURL)
	if e := validateOptionalURL(p.DocsURL); e != "" {
		return "invalid_docs_url", "docs_url " + e
	}
	p.TosURL = strings.TrimSpace(p.TosURL)
	if e := validateOptionalURL(p.TosURL); e != "" {
		return "invalid_tos_url", "tos_url " + e
	}
	p.TosStatus = strings.ToLower(strings.TrimSpace(p.TosStatus))
	if p.TosStatus == "" {
		p.TosStatus = "caution"
	}
	if !validTosStatus(p.TosStatus) {
		return "invalid_tos_status", "tos_status must be allowed, caution or forbidden"
	}
	p.FreeTierNote = strings.TrimSpace(p.FreeTierNote)
	if utf8.RuneCountInString(p.FreeTierNote) > 500 {
		return "invalid_free_tier_note", "free_tier_note must be at most 500 characters"
	}
	return "", ""
}

func (s *Server) refreshEgress(ctx context.Context) error {
	return s.gateway.RefreshEgressAllowlist(ctx)
}

func (s *Server) handleAdminCreateProvider(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		Protocol     string `json:"protocol"`
		BaseURL      string `json:"base_url"`
		DocsURL      string `json:"docs_url"`
		TosURL       string `json:"tos_url"`
		TosStatus    string `json:"tos_status"`
		FreeTierNote string `json:"free_tier_note"`
		Enabled      *bool  `json:"enabled"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 16<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	p := catalog.Provider{
		ID:           strings.ToLower(strings.TrimSpace(req.ID)),
		Name:         req.Name,
		Protocol:     req.Protocol,
		BaseURL:      req.BaseURL,
		DocsURL:      req.DocsURL,
		TosURL:       req.TosURL,
		TosStatus:    req.TosStatus,
		FreeTierNote: req.FreeTierNote,
		Enabled:      true,
	}
	if req.Enabled != nil {
		p.Enabled = *req.Enabled
	}
	if msg := validateProviderID(p.ID); msg != "" {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_provider_id", msg)
		return
	}
	if code, msg := s.normalizeProvider(&p); msg != "" {
		httpx.WriteError(w, http.StatusBadRequest, code, msg)
		return
	}
	created, err := s.store.CreateProvider(r.Context(), p)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			httpx.WriteError(w, http.StatusConflict, "provider_exists", "a provider with this id already exists")
			return
		}
		s.logger.Error("create provider failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if err := s.refreshEgress(r.Context()); err != nil {
		s.logger.Error("egress allowlist refresh failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "egress_refresh_failed", "provider saved but the egress allowlist could not be refreshed")
		return
	}
	u := userFrom(r.Context())
	s.audit(r, u.ID, "admin.provider.create", "provider", created.ID, map[string]any{"protocol": created.Protocol, "enabled": created.Enabled})
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"provider": created})
}

func (s *Server) handleAdminUpdateProvider(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if id == "custom" {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_provider", "the placeholder custom provider cannot be edited")
		return
	}
	existing, err := s.store.GetProviderAny(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "provider not found")
			return
		}
		s.logger.Error("load provider failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	var patch providerPatch
	if status, msg, err := httpx.DecodeJSON(w, r, &patch, 16<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	if patch.Name != nil {
		existing.Name = *patch.Name
	}
	if patch.Protocol != nil {
		existing.Protocol = *patch.Protocol
	}
	if patch.BaseURL != nil {
		existing.BaseURL = *patch.BaseURL
	}
	if patch.DocsURL != nil {
		existing.DocsURL = *patch.DocsURL
	}
	if patch.TosURL != nil {
		existing.TosURL = *patch.TosURL
	}
	if patch.TosStatus != nil {
		existing.TosStatus = *patch.TosStatus
	}
	if patch.FreeTierNote != nil {
		existing.FreeTierNote = *patch.FreeTierNote
	}
	if patch.Enabled != nil {
		existing.Enabled = *patch.Enabled
	}
	if code, msg := s.normalizeProvider(&existing); msg != "" {
		httpx.WriteError(w, http.StatusBadRequest, code, msg)
		return
	}
	updated, err := s.store.UpdateProvider(r.Context(), existing)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "provider not found")
			return
		}
		s.logger.Error("update provider failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if err := s.refreshEgress(r.Context()); err != nil {
		s.logger.Error("egress allowlist refresh failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "egress_refresh_failed", "provider saved but the egress allowlist could not be refreshed")
		return
	}
	u := userFrom(r.Context())
	s.audit(r, u.ID, "admin.provider.update", "provider", updated.ID, map[string]any{"enabled": updated.Enabled, "tos_status": updated.TosStatus})
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"provider": updated})
}

func (s *Server) handleAdminDiscoverModels(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	provider, err := s.store.GetProviderAny(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "provider not found")
			return
		}
		s.logger.Error("load provider failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if !s.discoverLimiter.Allow("admin:" + strconv.FormatInt(u.ID, 10)) {
		httpx.WriteError(w, http.StatusTooManyRequests, "too_many_requests", "too many model discovery attempts; try again later")
		return
	}
	var req struct {
		APIKey string `json:"api_key"`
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
	models, err := s.gateway.DiscoverModels(ctx, provider.BaseURL, apiKey)
	if err != nil {
		s.writeGatewayError(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"models": models})
}

// ---------------------------------------------------------------- models

func (s *Server) handleAdminListModels(w http.ResponseWriter, r *http.Request) {
	models, err := s.store.ListAllModels(r.Context())
	if err != nil {
		s.logger.Error("list all models failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	providerID := strings.TrimSpace(r.URL.Query().Get("provider_id"))
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("query")))
	out := make([]catalog.Model, 0, len(models))
	for _, m := range models {
		if providerID != "" && m.ProviderID != providerID {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(m.ModelKey), q) && !strings.Contains(strings.ToLower(m.DisplayName), q) {
			continue
		}
		out = append(out, m)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"models": out})
}

type modelPatch struct {
	DisplayName   *string               `json:"display_name"`
	Capabilities  *catalog.Capabilities `json:"capabilities"`
	ContextWindow *int                  `json:"context_window"`
	IsFree        *bool                 `json:"is_free"`
	Quota         *catalog.Quota        `json:"quota"`
	Priority      *int                  `json:"priority"`
	Enabled       *bool                 `json:"enabled"`
}

func normalizeModel(m *catalog.Model) (code, msg string) {
	if e := validateModelKey(m.ModelKey); e != "" {
		return "invalid_model_key", e
	}
	m.DisplayName = strings.TrimSpace(m.DisplayName)
	if m.DisplayName == "" {
		m.DisplayName = m.ModelKey
	}
	if utf8.RuneCountInString(m.DisplayName) > 120 {
		return "invalid_display_name", "display_name must be at most 120 characters"
	}
	if m.ContextWindow < 0 || m.ContextWindow > 10_000_000 {
		return "invalid_context_window", "context_window must be between 0 and 10000000"
	}
	if m.Priority < -100000 || m.Priority > 100000 {
		return "invalid_priority", "priority must be between -100000 and 100000"
	}
	q := m.Quota
	if q.RPM < 0 || q.RPD < 0 || q.TPM < 0 || q.TPD < 0 || q.RPM > 100_000_000 || q.RPD > 100_000_000 || q.TPM > 100_000_000 || q.TPD > 100_000_000 {
		return "invalid_quota", "quota values must be between 0 and 100000000"
	}
	return "", ""
}

func (s *Server) handleAdminCreateModel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ProviderID    string                `json:"provider_id"`
		ModelKey      string                `json:"model_key"`
		DisplayName   string                `json:"display_name"`
		Capabilities  *catalog.Capabilities `json:"capabilities"`
		ContextWindow *int                  `json:"context_window"`
		IsFree        *bool                 `json:"is_free"`
		Quota         *catalog.Quota        `json:"quota"`
		Priority      *int                  `json:"priority"`
		Enabled       *bool                 `json:"enabled"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 16<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	providerID := strings.TrimSpace(req.ProviderID)
	if providerID == "" {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_provider", "provider_id is required")
		return
	}
	if _, err := s.store.GetProviderAny(r.Context(), providerID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusBadRequest, "unknown_provider", "unknown provider")
			return
		}
		s.logger.Error("load provider failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	m := catalog.Model{
		ProviderID:   providerID,
		ModelKey:     strings.TrimSpace(req.ModelKey),
		DisplayName:  req.DisplayName,
		IsFree:       true,
		Priority:     100,
		Enabled:      true,
		Capabilities: catalog.Capabilities{Chat: true},
	}
	if req.Capabilities != nil {
		m.Capabilities = *req.Capabilities
	}
	if req.ContextWindow != nil {
		m.ContextWindow = *req.ContextWindow
	}
	if req.IsFree != nil {
		m.IsFree = *req.IsFree
	}
	if req.Quota != nil {
		m.Quota = *req.Quota
	}
	if req.Priority != nil {
		m.Priority = *req.Priority
	}
	if req.Enabled != nil {
		m.Enabled = *req.Enabled
	}
	if code, msg := normalizeModel(&m); msg != "" {
		httpx.WriteError(w, http.StatusBadRequest, code, msg)
		return
	}
	created, err := s.store.CreateModel(r.Context(), m)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			httpx.WriteError(w, http.StatusConflict, "model_exists", "this model already exists for the provider")
			return
		}
		s.logger.Error("create model failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	u := userFrom(r.Context())
	s.audit(r, u.ID, "admin.model.create", "model", strconv.FormatInt(created.ID, 10), map[string]any{"provider_id": created.ProviderID, "model_key": created.ModelKey})
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"model": created})
}

func (s *Server) handleAdminUpdateModel(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "model id must be a positive integer")
		return
	}
	existing, err := s.store.GetModelByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "model not found")
			return
		}
		s.logger.Error("load model failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	var patch modelPatch
	if status, msg, err := httpx.DecodeJSON(w, r, &patch, 16<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	if patch.DisplayName != nil {
		existing.DisplayName = *patch.DisplayName
	}
	if patch.Capabilities != nil {
		existing.Capabilities = *patch.Capabilities
	}
	if patch.ContextWindow != nil {
		existing.ContextWindow = *patch.ContextWindow
	}
	if patch.IsFree != nil {
		existing.IsFree = *patch.IsFree
	}
	if patch.Quota != nil {
		existing.Quota = *patch.Quota
	}
	if patch.Priority != nil {
		existing.Priority = *patch.Priority
	}
	if patch.Enabled != nil {
		existing.Enabled = *patch.Enabled
	}
	if code, msg := normalizeModel(&existing); msg != "" {
		httpx.WriteError(w, http.StatusBadRequest, code, msg)
		return
	}
	updated, err := s.store.UpdateModel(r.Context(), existing)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "model not found")
			return
		}
		s.logger.Error("update model failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	u := userFrom(r.Context())
	s.audit(r, u.ID, "admin.model.update", "model", strconv.FormatInt(updated.ID, 10), map[string]any{"provider_id": updated.ProviderID, "model_key": updated.ModelKey, "enabled": updated.Enabled})
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"model": updated})
}

// ---------------------------------------------------------------- audit

func (s *Server) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 500 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_limit", "limit must be an integer between 1 and 500")
			return
		}
		limit = n
	}
	entries, err := s.store.ListAudit(r.Context(), limit)
	if err != nil {
		s.logger.Error("list audit failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if entries == nil {
		entries = []store.AuditLog{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"entries": entries})
}
