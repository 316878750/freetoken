package console

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/316878750/freetoken/internal/catalog"
	"github.com/316878750/freetoken/internal/gateway"
	"github.com/316878750/freetoken/internal/httpx"
	"github.com/316878750/freetoken/internal/store"
	"github.com/316878750/freetoken/internal/vault"
)

// ---------------------------------------------------------------- admin middleware & routes

func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := userFrom(r.Context())
		if u.Role != "admin" {
			httpx.WriteError(w, http.StatusForbidden, "admin_required", "administrator role required")
			return
		}
		if s.cfg.AdminRequire2FA {
			if !u.TOTPEnabled {
				httpx.WriteError(w, http.StatusForbidden, "admin_2fa_required", "administrator two-factor authentication is required; enable 2FA in Account first")
				return
			}
			if !sessionTOTPFrom(r.Context()) {
				httpx.WriteError(w, http.StatusForbidden, "admin_2fa_required", "this session was not authenticated with 2FA; sign in again with your authenticator code")
				return
			}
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
		r.Get("/usage", s.handleAdminUsage)
		r.Get("/alerts", s.handleAdminListAlerts)
		r.Get("/providers", s.handleAdminListProviders)
		r.Post("/providers", s.handleAdminCreateProvider)
		r.Patch("/providers/{id}", s.handleAdminUpdateProvider)
		r.Post("/providers/{id}/discover", s.handleAdminDiscoverModels)
		r.Get("/providers/{id}/keys", s.handleAdminListUpstreamAPIKeys)
		r.Post("/providers/{id}/keys", s.handleAdminCreateUpstreamAPIKey)
		r.Get("/keys/{keyId}", s.handleAdminGetUpstreamAPIKey)
		r.Patch("/keys/{keyId}", s.handleAdminUpdateUpstreamAPIKey)
		r.Delete("/keys/{keyId}", s.handleAdminRevokeUpstreamAPIKey)
		r.Post("/keys/{keyId}/test", s.handleAdminTestUpstreamAPIKey)
		r.Get("/models", s.handleAdminListModels)
		r.Post("/models", s.handleAdminCreateModel)
		r.Patch("/models/{id}", s.handleAdminUpdateModel)
		r.Delete("/models/{id}", s.handleAdminDeleteModel)
		r.Post("/models/{id}/probe", s.handleAdminProbeModel)
		r.Get("/models/{id}/selfcheck", s.handleAdminSelfCheckModel)
		r.Get("/model-groups", s.handleAdminListModelGroups)
		r.Post("/model-groups", s.handleAdminCreateModelGroup)
		r.Patch("/model-groups/{id}", s.handleAdminUpdateModelGroup)
		r.Delete("/model-groups/{id}", s.handleAdminDeleteModelGroup)
		r.Get("/discounts", s.handleAdminListDiscounts)
		r.Post("/discounts", s.handleAdminUpsertDiscount)
		r.Delete("/discounts/{userId}/{modelId}", s.handleAdminDeleteDiscount)
		r.Get("/users", s.handleAdminListUsers)
		r.Get("/users/{id}", s.handleAdminGetUser)
		r.Patch("/users/{id}", s.handleAdminUpdateUser)
		r.Post("/users/{id}/wallet", s.handleAdminWallet)
		r.Get("/orders", s.handleAdminListOrders)
		r.Get("/orders/export", s.handleAdminOrdersExport)
		r.Post("/orders/{id}/mark-paid", s.handleAdminMarkOrderPaid)
		r.Get("/invoices", s.handleAdminListInvoices)
		r.Post("/invoices/{id}/void", s.handleAdminVoidInvoice)
		r.Get("/health", s.handleAdminHealth)
		r.Post("/health/check", s.handleAdminHealthCheck)
		r.Get("/request-logs", s.handleAdminRequestLogs)
		r.Get("/usage/export", s.handleAdminUsageExport)
		r.Get("/audit", s.handleAdminAudit)
	})
}

// ---------------------------------------------------------------- validation helpers

var providerIDPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,31}$`)

func validateProviderID(id string) string {
	if id == "auto" {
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

// validateModelID checks an upstream model ID.
func validateModelID(key string) string {
	if key == "" || utf8.RuneCountInString(key) > 200 {
		return "model_id is required and must be at most 200 characters"
	}
	for _, r := range key {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "model_id must not contain whitespace or control characters"
		}
	}
	return ""
}

// validatePublicID checks a caller-facing model alias. Empty is allowed: the
// model is then addressed as `provider/model_id`. "auto" is reserved for
// automatic model selection.
func validatePublicID(alias string) string {
	if alias == "" {
		return ""
	}
	if utf8.RuneCountInString(alias) > 128 {
		return "public_id must be at most 128 characters"
	}
	if strings.EqualFold(alias, "auto") {
		return `public_id "auto" is reserved for automatic model selection`
	}
	for _, r := range alias {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "public_id must not contain whitespace or control characters"
		}
	}
	return ""
}

// normalizeModelFilter canonicalizes an upstream API key model scope: a
// comma-separated list of model IDs (prefix* allowed). Empty clears the scope
// (the key serves every model of its channel).
func normalizeModelFilter(raw string) (string, string) {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if len(p) > 200 {
			return "", "each model_filter entry must be at most 200 characters"
		}
		for _, r := range p {
			if unicode.IsSpace(r) || unicode.IsControl(r) {
				return "", "model_filter entries must not contain whitespace or control characters"
			}
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	joined := strings.Join(out, ",")
	if len(joined) > 500 {
		return "", "model_filter must be at most 500 characters"
	}
	return joined, ""
}

// normalizeTemperatureAllowed validates a model's temperature whitelist: each
// value must be a finite number between 0 and 2 (OpenAI's accepted range).
// Empty means "no whitelist" (temperature passes through untouched).
func normalizeTemperatureAllowed(in []float64) ([]float64, string) {
	if len(in) == 0 {
		return nil, ""
	}
	if len(in) > 20 {
		return nil, "temperature_allowed must have at most 20 values"
	}
	out := make([]float64, 0, len(in))
	seen := make(map[float64]bool, len(in))
	for _, v := range in {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 2 {
			return nil, "each temperature_allowed value must be a number between 0 and 2"
		}
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Float64s(out)
	return out, ""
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
	ModelCount      int                          `json:"model_count"`
	Models          []catalog.Model              `json:"models"`
	UpstreamAPIKeys *store.UpstreamAPIKeySummary `json:"upstream_api_keys,omitempty"`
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
	keySums, err := s.store.UpstreamAPIKeySummaries(r.Context())
	if err != nil {
		s.logger.Error("upstream API key summaries failed", "error", err)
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
		v := adminProviderView{Provider: p, ModelCount: len(ms), Models: ms}
		if sum, ok := keySums[p.ID]; ok {
			s := sum
			v.UpstreamAPIKeys = &s
		}
		views = append(views, v)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"providers": views})
}

type providerPatch struct {
	Name         *string `json:"name"`
	Protocol     *string `json:"protocol"`
	BaseURL      *string `json:"base_url"`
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
	s.audit(r, u.ID, "admin.provider.update", "provider", updated.ID, map[string]any{"enabled": updated.Enabled})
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
	if apiKey == "" {
		// No key supplied: fall back to the first usable upstream API key.
		keys, kerr := s.store.ListUsableUpstreamAPIKeys(r.Context(), provider.ID)
		if kerr != nil {
			s.logger.Error("list upstream API keys failed", "error", kerr)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		if len(keys) == 0 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_api_key", "api_key is required (or add an upstream API key for this provider first)")
			return
		}
		apiKey, kerr = s.vault.DecryptUpstreamAPIKey(keys[0].ID.String(), keys[0].ProviderID, keys[0].KeyNonce, keys[0].KeyCiphertext)
		if kerr != nil {
			s.logger.Error("decrypt upstream API key failed", "error", kerr)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
	} else if len(apiKey) < 8 || len(apiKey) > 512 {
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
	groupFilter := strings.TrimSpace(r.URL.Query().Get("group_id"))
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("query")))
	out := make([]catalog.Model, 0, len(models))
	for _, m := range models {
		if providerID != "" && m.ProviderID != providerID {
			continue
		}
		if groupFilter != "" {
			// "none" selects ungrouped models; otherwise match the id.
			if groupFilter == "none" {
				if m.GroupID != nil {
					continue
				}
			} else if m.GroupID == nil || strconv.FormatInt(*m.GroupID, 10) != groupFilter {
				continue
			}
		}
		if q != "" && !strings.Contains(strings.ToLower(m.ModelID), q) && !strings.Contains(strings.ToLower(m.DisplayName), q) && !strings.Contains(strings.ToLower(m.PublicID), q) {
			continue
		}
		out = append(out, m)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"models": out})
}

type modelPatch struct {
	DisplayName   *string               `json:"display_name"`
	PublicID      *string               `json:"public_id"`
	Capabilities  *catalog.Capabilities `json:"capabilities"`
	ContextWindow *int                  `json:"context_window"`
	IsFree        *bool                 `json:"is_free"`
	Quota         *catalog.Quota        `json:"quota"`
	Priority      *int                  `json:"priority"`
	Enabled       *bool                 `json:"enabled"`
	GroupID       *int64                `json:"group_id"`
	// Price fields are micro-USD per million tokens.
	PriceInputMicro      *int64 `json:"price_input_micro"`
	PriceOutputMicro     *int64 `json:"price_output_micro"`
	PriceCacheReadMicro  *int64 `json:"price_cache_read_micro"`
	PriceCacheWriteMicro *int64 `json:"price_cache_write_micro"`
	// DiscountBps is the model-level discount (10000 = list price).
	DiscountBps *int `json:"discount_bps"`
	// TemperatureAllowed sets (or clears, with []) the model's temperature
	// whitelist; nil leaves the existing whitelist untouched.
	TemperatureAllowed *[]float64 `json:"temperature_allowed"`
}

// maxPriceMicro caps a model price at $100,000 per million tokens.
const maxPriceMicro int64 = 100_000 * 1_000_000

// validatePricing checks model price and discount bounds.
func validatePricing(m catalog.Model) (code, msg string) {
	if m.PriceInputMicro < 0 || m.PriceInputMicro > maxPriceMicro ||
		m.PriceOutputMicro < 0 || m.PriceOutputMicro > maxPriceMicro ||
		m.PriceCacheReadMicro < 0 || m.PriceCacheReadMicro > maxPriceMicro ||
		m.PriceCacheWriteMicro < 0 || m.PriceCacheWriteMicro > maxPriceMicro {
		return "invalid_price", "price per million tokens must be between 0 and 100000000000 micro-USD ($100,000)"
	}
	if m.DiscountBps < 1 || m.DiscountBps > 10000 {
		return "invalid_discount", "discount_bps must be between 1 and 10000 (0.0001–1.0000)"
	}
	return "", ""
}

func normalizeModel(m *catalog.Model) (code, msg string) {
	if e := validateModelID(m.ModelID); e != "" {
		return "invalid_model_id", e
	}
	m.PublicID = strings.TrimSpace(m.PublicID)
	if e := validatePublicID(m.PublicID); e != "" {
		return "invalid_public_id", e
	}
	m.DisplayName = strings.TrimSpace(m.DisplayName)
	if m.DisplayName == "" {
		m.DisplayName = m.ModelID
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
		ProviderID           string                `json:"provider_id"`
		ModelID              string                `json:"model_id"`
		PublicID             *string               `json:"public_id"`
		DisplayName          string                `json:"display_name"`
		Capabilities         *catalog.Capabilities `json:"capabilities"`
		ContextWindow        *int                  `json:"context_window"`
		IsFree               *bool                 `json:"is_free"`
		Quota                *catalog.Quota        `json:"quota"`
		Priority             *int                  `json:"priority"`
		Enabled              *bool                 `json:"enabled"`
		GroupID              *int64                `json:"group_id"`
		PriceInputMicro      *int64                `json:"price_input_micro"`
		PriceOutputMicro     *int64                `json:"price_output_micro"`
		PriceCacheReadMicro  *int64                `json:"price_cache_read_micro"`
		PriceCacheWriteMicro *int64                `json:"price_cache_write_micro"`
		DiscountBps          *int                  `json:"discount_bps"`
		TemperatureAllowed   *[]float64            `json:"temperature_allowed"`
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
		ModelID:      strings.TrimSpace(req.ModelID),
		DisplayName:  req.DisplayName,
		IsFree:       true,
		Priority:     100,
		Enabled:      true,
		Capabilities: catalog.Capabilities{Chat: true},
	}
	if req.Capabilities != nil {
		m.Capabilities = *req.Capabilities
	}
	if req.PublicID != nil {
		m.PublicID = *req.PublicID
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
	if req.PriceInputMicro != nil {
		m.PriceInputMicro = *req.PriceInputMicro
	}
	if req.PriceOutputMicro != nil {
		m.PriceOutputMicro = *req.PriceOutputMicro
	}
	if req.PriceCacheReadMicro != nil {
		m.PriceCacheReadMicro = *req.PriceCacheReadMicro
	}
	if req.PriceCacheWriteMicro != nil {
		m.PriceCacheWriteMicro = *req.PriceCacheWriteMicro
	}
	m.DiscountBps = 10000
	if req.DiscountBps != nil {
		m.DiscountBps = *req.DiscountBps
	}
	if req.GroupID != nil {
		m.GroupID = req.GroupID
	}
	if req.GroupID != nil && *req.GroupID > 0 {
		if _, gerr := s.store.GetModelGroup(r.Context(), *req.GroupID); gerr != nil {
			if errors.Is(gerr, store.ErrNotFound) {
				httpx.WriteError(w, http.StatusBadRequest, "unknown_group", "model group not found")
				return
			}
			s.logger.Error("load model group failed", "error", gerr)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
	} else {
		m.GroupID = nil
	}
	if req.TemperatureAllowed != nil {
		allowed, terr := normalizeTemperatureAllowed(*req.TemperatureAllowed)
		if terr != "" {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_temperature_allowed", terr)
			return
		}
		m.TemperatureAllowed = allowed
	}
	if code, msg := normalizeModel(&m); msg != "" {
		httpx.WriteError(w, http.StatusBadRequest, code, msg)
		return
	}
	if code, msg := validatePricing(m); msg != "" {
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
	s.audit(r, u.ID, "admin.model.create", "model", strconv.FormatInt(created.ID, 10), map[string]any{"provider_id": created.ProviderID, "model_id": created.ModelID, "public_id": created.PublicID})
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
	if patch.PublicID != nil {
		existing.PublicID = *patch.PublicID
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
	if patch.PriceInputMicro != nil {
		existing.PriceInputMicro = *patch.PriceInputMicro
	}
	if patch.PriceOutputMicro != nil {
		existing.PriceOutputMicro = *patch.PriceOutputMicro
	}
	if patch.PriceCacheReadMicro != nil {
		existing.PriceCacheReadMicro = *patch.PriceCacheReadMicro
	}
	if patch.PriceCacheWriteMicro != nil {
		existing.PriceCacheWriteMicro = *patch.PriceCacheWriteMicro
	}
	if patch.DiscountBps != nil {
		if *patch.DiscountBps < 1 || *patch.DiscountBps > 10000 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_discount", "discount_bps must be between 1 and 10000 (0.0001–1.0000)")
			return
		}
		existing.DiscountBps = *patch.DiscountBps
	}
	if patch.GroupID != nil {
		if *patch.GroupID > 0 {
			if _, gerr := s.store.GetModelGroup(r.Context(), *patch.GroupID); gerr != nil {
				if errors.Is(gerr, store.ErrNotFound) {
					httpx.WriteError(w, http.StatusBadRequest, "unknown_group", "model group not found")
					return
				}
				s.logger.Error("load model group failed", "error", gerr)
				httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
				return
			}
			gid := *patch.GroupID
			existing.GroupID = &gid
		} else {
			existing.GroupID = nil
		}
	}
	if patch.TemperatureAllowed != nil {
		allowed, terr := normalizeTemperatureAllowed(*patch.TemperatureAllowed)
		if terr != "" {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_temperature_allowed", terr)
			return
		}
		existing.TemperatureAllowed = allowed
	}
	if existing.DiscountBps <= 0 {
		existing.DiscountBps = 10000
	}
	if code, msg := normalizeModel(&existing); msg != "" {
		httpx.WriteError(w, http.StatusBadRequest, code, msg)
		return
	}
	if code, msg := validatePricing(existing); msg != "" {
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
	s.audit(r, u.ID, "admin.model.update", "model", strconv.FormatInt(updated.ID, 10), map[string]any{"provider_id": updated.ProviderID, "model_id": updated.ModelID, "public_id": updated.PublicID, "enabled": updated.Enabled})
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"model": updated})
}

// handleAdminDeleteModel permanently removes a model. Its special discounts
// are removed with it (ON DELETE CASCADE); usage and wallet history keep
// their numeric catalog_model_id references.
func (s *Server) handleAdminDeleteModel(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "model id must be a positive integer")
		return
	}
	m, err := s.store.GetModelByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "model not found")
			return
		}
		s.logger.Error("load model failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if err := s.store.DeleteModel(r.Context(), id); err != nil {
		s.logger.Error("delete model failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	u := userFrom(r.Context())
	s.audit(r, u.ID, "admin.model.delete", "model", strconv.FormatInt(id, 10), map[string]any{"provider_id": m.ProviderID, "model_id": m.ModelID})
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminSelfCheckModel runs the onboarding self-check wizard for one
// model: static configuration checks + live capability probes + declared vs
// probed capability consistency, returned as an ordered checklist.
func (s *Server) handleAdminSelfCheckModel(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "model id must be a positive integer")
		return
	}
	report, err := s.gateway.SelfCheck(r.Context(), id)
	if err != nil {
		var ge *gateway.Error
		if errors.As(err, &ge) {
			httpx.WriteError(w, ge.Status, ge.Code, ge.Message)
			return
		}
		s.logger.Error("selfcheck model failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, report)
}

// handleAdminProbeModel live-tests one model's capabilities against its
// channel's upstream keys (chat / tools / vision micro requests). With
// {"apply": true} the probed result is written back onto the model row, so
// onboarding stops relying on manual capability guesses.
func (s *Server) handleAdminProbeModel(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "model id must be a positive integer")
		return
	}
	var req struct {
		Apply bool `json:"apply"`
	}
	if r.Body != nil {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if len(raw) > 0 {
			_ = json.Unmarshal(raw, &req)
		}
	}

	report, err := s.gateway.ProbeModel(r.Context(), id)
	if err != nil {
		var ge *gateway.Error
		if errors.As(err, &ge) {
			httpx.WriteError(w, ge.Status, ge.Code, ge.Message)
			return
		}
		s.logger.Error("probe model failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if req.Apply && report.Suggested != nil {
		// Only write back when the chat probe itself succeeded: a failed probe
		// (network blip, upstream hiccup) must never downgrade what the
		// operator already configured.
		if report.Chat.OK {
			caps := catalog.Capabilities{
				Chat:      report.Suggested["chat"],
				Tools:     report.Suggested["tools"],
				Vision:    report.Suggested["vision"],
				Embedding: report.Suggested["embedding"],
			}
			if err := s.store.SetModelCapabilities(r.Context(), id, caps); err != nil {
				s.logger.Error("apply probe capabilities failed", "error", err)
				httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
				return
			}
		}
	}
	u := userFrom(r.Context())
	s.audit(r, u.ID, "admin.model.probe", "model", strconv.FormatInt(id, 10), map[string]any{
		"apply":  req.Apply,
		"chat":   report.Chat.OK,
		"tools":  report.Tools.OK,
		"vision": report.Vision.OK,
	})
	httpx.WriteJSON(w, http.StatusOK, report)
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

// ---------------------------------------------------------------- upstream API keys

func (s *Server) handleAdminListUpstreamAPIKeys(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(chi.URLParam(r, "id"))
	if _, err := s.store.GetProviderAny(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "provider not found")
			return
		}
		s.logger.Error("load provider failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	keys, err := s.store.ListUpstreamAPIKeys(r.Context(), id)
	if err != nil {
		s.logger.Error("list upstream API keys failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if keys == nil {
		keys = []store.UpstreamAPIKey{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

func (s *Server) handleAdminCreateUpstreamAPIKey(w http.ResponseWriter, r *http.Request) {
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
	var req struct {
		APIKey      string `json:"api_key"`
		Label       string `json:"label"`
		ModelFilter string `json:"model_filter"`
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
	label := strings.TrimSpace(req.Label)
	if label == "" {
		label = "upstream API key"
	}
	if utf8.RuneCountInString(label) > 60 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_label", "label must be at most 60 characters")
		return
	}
	modelFilter, ferr := normalizeModelFilter(req.ModelFilter)
	if ferr != "" {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_model_filter", ferr)
		return
	}
	keyID := uuid.New()
	nonce, ciphertext, err := s.vault.EncryptUpstreamAPIKey(keyID.String(), provider.ID, apiKey)
	if err != nil {
		s.logger.Error("encrypt upstream API key failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	created, err := s.store.CreateUpstreamAPIKey(r.Context(), store.UpstreamAPIKey{
		ID:             keyID,
		ProviderID:     provider.ID,
		Label:          label,
		KeyCiphertext:  ciphertext,
		KeyNonce:       nonce,
		KeyFingerprint: s.vault.Fingerprint("platform:"+provider.ID, apiKey),
		KeyHint:        vault.KeyHint(apiKey),
		ModelFilter:    modelFilter,
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			httpx.WriteError(w, http.StatusConflict, "key_exists", "an identical upstream API key already exists for this provider")
			return
		}
		s.logger.Error("create upstream API key failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, u.ID, "admin.key.create", "upstream_api_key", keyID.String(), map[string]any{"provider_id": provider.ID, "label": label, "model_filter": modelFilter})
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"key": created})
}

func (s *Server) handleAdminGetUpstreamAPIKey(w http.ResponseWriter, r *http.Request) {
	key, ok := s.loadUpstreamAPIKey(w, r)
	if !ok {
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"key": key})
}

// loadUpstreamAPIKey parses the {keyId} route param and fetches the active key,
// writing the error response itself when it fails.
func (s *Server) loadUpstreamAPIKey(w http.ResponseWriter, r *http.Request) (store.UpstreamAPIKey, bool) {
	keyID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "keyId")))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "key id is not a valid UUID")
		return store.UpstreamAPIKey{}, false
	}
	key, err := s.store.GetUpstreamAPIKey(r.Context(), keyID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "upstream API key not found")
			return store.UpstreamAPIKey{}, false
		}
		s.logger.Error("get upstream API key failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return store.UpstreamAPIKey{}, false
	}
	return key, true
}

func (s *Server) handleAdminUpdateUpstreamAPIKey(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	key, ok := s.loadUpstreamAPIKey(w, r)
	if !ok {
		return
	}
	var patch struct {
		Label       *string `json:"label"`
		Enabled     *bool   `json:"enabled"`
		ModelFilter *string `json:"model_filter"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &patch, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	updated := key
	var err error
	if patch.Label != nil {
		label := strings.TrimSpace(*patch.Label)
		if label == "" || utf8.RuneCountInString(label) > 60 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_label", "label must be non-empty and at most 60 characters")
			return
		}
		updated, err = s.store.UpdateUpstreamAPIKeyLabel(r.Context(), key.ID, label)
		if err != nil {
			s.logger.Error("update upstream API key label failed", "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
	}
	if patch.Enabled != nil {
		updated, err = s.store.SetUpstreamAPIKeyEnabled(r.Context(), key.ID, *patch.Enabled)
		if err != nil {
			s.logger.Error("set upstream API key enabled failed", "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
	}
	if patch.ModelFilter != nil {
		filter, ferr := normalizeModelFilter(*patch.ModelFilter)
		if ferr != "" {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_model_filter", ferr)
			return
		}
		updated, err = s.store.UpdateUpstreamAPIKeyModelFilter(r.Context(), key.ID, filter)
		if err != nil {
			s.logger.Error("update upstream API key model filter failed", "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
	}
	s.audit(r, u.ID, "admin.key.update", "upstream_api_key", key.ID.String(), map[string]any{"provider_id": key.ProviderID, "enabled": updated.Enabled, "status": updated.Status, "model_filter": updated.ModelFilter})
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"key": updated})
}

func (s *Server) handleAdminRevokeUpstreamAPIKey(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	key, ok := s.loadUpstreamAPIKey(w, r)
	if !ok {
		return
	}
	if err := s.store.RevokeUpstreamAPIKey(r.Context(), key.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "upstream API key not found")
			return
		}
		s.logger.Error("revoke upstream API key failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, u.ID, "admin.key.revoke", "upstream_api_key", key.ID.String(), map[string]any{"provider_id": key.ProviderID, "label": key.Label})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAdminTestUpstreamAPIKey(w http.ResponseWriter, r *http.Request) {
	key, ok := s.loadUpstreamAPIKey(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	status, detail := s.gateway.TestUpstreamAPIKey(ctx, key)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": status, "detail": detail})
}
