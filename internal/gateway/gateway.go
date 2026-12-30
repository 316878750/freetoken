// Package gateway implements the data-plane brain: candidate resolution,
// quota reservation, credential decryption, upstream calls, fallback and
// usage accounting.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/316878750/freetoken/internal/catalog"
	"github.com/316878750/freetoken/internal/egress"
	"github.com/316878750/freetoken/internal/plans"
	"github.com/316878750/freetoken/internal/store"
	"github.com/316878750/freetoken/internal/upstream"
	"github.com/316878750/freetoken/internal/vault"
)

// Error is a client-facing gateway error with an HTTP status.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

// Candidate is one (provider, model, credential or platform key) route option.
type Candidate struct {
	Provider    catalog.Provider
	Model       catalog.Model
	Credential  store.Credential
	PlatformKey *store.PlatformKey
	Source      string // "byok" | "platform" | "custom"
	// Pricing is the resolved price for platform-pool candidates. It is the
	// zero value (free) for BYOK/custom routes, which are never billed.
	Pricing store.Pricing
}

// Attempt describes one tried candidate.
type Attempt struct {
	ProviderID   string    `json:"provider_id"`
	ModelKey     string    `json:"model_key"`
	CredentialID uuid.UUID `json:"credential_id"`
	ErrorCode    string    `json:"error_code,omitempty"`
}

// Outcome is a successful upstream call ready to be relayed to the client.
type Outcome struct {
	Response       *upstream.Response
	Candidate      Candidate
	RequestID      uuid.UUID
	Started        time.Time
	MinuteStart    time.Time
	DayStart       time.Time
	PromptEstimate int
	Attempts       []Attempt
	PlatformKeyID  *uuid.UUID
	Source         string
	// Billing state. Pricing is meaningful only for platform-pool outcomes.
	Pricing     store.Pricing
	HoldMicro   int64
	WalletHeld  bool
	CostMicro   int64
	DiscountBps int
}

// Gateway coordinates the data plane.
type Gateway struct {
	store           *store.Store
	vault           *vault.Vault
	egress          *egress.Guard
	adapters        upstream.Registry
	cooldown        *Cooldown
	upstreamTimeout time.Duration
	now             func() time.Time
	allowCustom     bool
	platformPool    bool
	allowBYOK       bool
}

// New constructs a Gateway.
func New(st *store.Store, v *vault.Vault, eg *egress.Guard, adapters upstream.Registry, upstreamTimeout time.Duration) *Gateway {
	return &Gateway{
		store:           st,
		vault:           v,
		egress:          eg,
		adapters:        adapters,
		cooldown:        NewCooldown(),
		upstreamTimeout: upstreamTimeout,
		now:             time.Now,
	}
}

// SetCustomProvidersEnabled toggles user-owned OpenAI-compatible endpoints
// (FREETOKEN_ALLOW_CUSTOM_PROVIDERS). When disabled, stored custom endpoints
// are neither listed by /v1/models nor routed.
func (g *Gateway) SetCustomProvidersEnabled(enabled bool) { g.allowCustom = enabled }

// CustomProvidersEnabled reports whether custom endpoints are enabled.
func (g *Gateway) CustomProvidersEnabled() bool { return g.allowCustom }

// SetPlatformPoolEnabled toggles the platform key pool
// (FREETOKEN_PLATFORM_POOL_ENABLED). When disabled, platform keys are neither
// listed nor routed.
func (g *Gateway) SetPlatformPoolEnabled(enabled bool) { g.platformPool = enabled }

// PlatformPoolEnabled reports whether the platform key pool is enabled.
func (g *Gateway) PlatformPoolEnabled() bool { return g.platformPool }

// SetBYOKEnabled toggles user-owned provider keys (FREETOKEN_ALLOW_BYOK).
// When disabled, users cannot bring their own provider keys: BYOK credentials
// are neither listed nor routed, and only the platform key pool serves
// requests. Custom endpoints are gated separately by allowCustom.
func (g *Gateway) SetBYOKEnabled(enabled bool) { g.allowBYOK = enabled }

// BYOKEnabled reports whether user-owned provider keys are enabled.
func (g *Gateway) BYOKEnabled() bool { return g.allowBYOK }

const customProviderPrefix = "custom:"

func customProviderID(id uuid.UUID) string { return customProviderPrefix + id.String() }

func isCustomProviderID(id string) bool { return strings.HasPrefix(id, customProviderPrefix) }

// providerForEndpoint turns a stored custom endpoint into a routing provider.
func providerForEndpoint(ep store.UserEndpoint) catalog.Provider {
	return catalog.Provider{
		ID:        customProviderID(ep.ID),
		Name:      ep.Name,
		Protocol:  "openai",
		BaseURL:   ep.BaseURL,
		TosStatus: "allowed",
		Enabled:   true,
	}
}

// modelsForEndpoint synthesizes catalog models for a custom endpoint. They get
// a priority far below official catalog entries so "auto" prefers official
// free-tier providers and only falls back to custom endpoints when needed.
func modelsForEndpoint(ep store.UserEndpoint) []catalog.Model {
	out := make([]catalog.Model, 0, len(ep.Models))
	for i, key := range ep.Models {
		out = append(out, catalog.Model{
			ProviderID:   customProviderID(ep.ID),
			ModelKey:     key,
			DisplayName:  key,
			Capabilities: catalog.Capabilities{Chat: true, Tools: true, Vision: true},
			IsFree:       true,
			Priority:     1000 + i,
			Enabled:      true,
		})
	}
	return out
}

// Candidates resolves the requested model against the user's credentials.
func (g *Gateway) Candidates(ctx context.Context, user store.User, requestedModel string, chat upstream.ChatRequest) ([]Candidate, error) {
	providers, err := g.store.ListProviders(ctx)
	if err != nil {
		return nil, err
	}
	models, err := g.store.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	creds, err := g.store.ListCredentials(ctx, user.ID)
	if err != nil {
		return nil, err
	}

	providerByID := make(map[string]catalog.Provider, len(providers))
	for _, p := range providers {
		providerByID[p.ID] = p
	}
	type credCand struct {
		cred   store.Credential
		source string
	}
	credsByProvider := make(map[string][]credCand)
	for _, c := range creds {
		if !c.Enabled || c.Status == "invalid" || c.Status == "revoked" {
			continue
		}
		if c.EndpointID != nil {
			if g.allowCustom {
				pid := customProviderID(*c.EndpointID)
				credsByProvider[pid] = append(credsByProvider[pid], credCand{cred: c, source: "custom"})
			}
			continue
		}
		if !g.allowBYOK {
			continue
		}
		credsByProvider[c.ProviderID] = append(credsByProvider[c.ProviderID], credCand{cred: c, source: "byok"})
	}
	if g.allowCustom {
		endpoints, err := g.store.ListUserEndpoints(ctx, user.ID)
		if err != nil {
			return nil, err
		}
		for _, ep := range endpoints {
			p := providerForEndpoint(ep)
			providerByID[p.ID] = p
			models = append(models, modelsForEndpoint(ep)...)
		}
	}
	// Platform key pool: candidate keys per provider, only when the pool is on
	// and the user's plan allows platform usage.
	platformKeys := make(map[string][]store.PlatformKey)
	platformAllowed := g.platformPool && plans.For(user.Plan).PlatformAllowed()
	if platformAllowed {
		providerIDs, err := g.store.ListPlatformProviderIDs(ctx)
		if err != nil {
			return nil, err
		}
		for _, pid := range providerIDs {
			keys, err := g.store.ListUsablePlatformKeys(ctx, pid)
			if err != nil {
				return nil, err
			}
			if len(keys) > 0 {
				platformKeys[pid] = keys
			}
		}
	}

	resolved := resolveModels(requestedModel, models)
	if len(resolved) == 0 {
		return nil, &Error{Status: http.StatusNotFound, Code: "model_not_found",
			Message: fmt.Sprintf("unknown model %q; list available models with GET /v1/models", requestedModel)}
	}

	var out []Candidate
	for _, m := range resolved {
		p, ok := providerByID[m.ProviderID]
		if !ok || p.TosStatus == "forbidden" {
			continue
		}
		if !supportsRequest(m, chat) {
			continue
		}
		for _, cc := range credsByProvider[m.ProviderID] {
			out = append(out, Candidate{Provider: p, Model: m, Credential: cc.cred, Source: cc.source})
		}
		// Platform pool candidates come after the user's own credentials for the
		// same model. Eligibility is controlled by platform_servable (decoupled
		// from is_free): free models cost nothing, priced models are held and
		// settled against the user's wallet in Execute/Finish.
		if platformAllowed && m.PlatformServable && len(platformKeys[m.ProviderID]) > 0 {
			pricing, err := g.store.ResolvePricing(ctx, user.ID, m.ID)
			if err != nil {
				return nil, err
			}
			for i := range platformKeys[m.ProviderID] {
				key := platformKeys[m.ProviderID][i]
				out = append(out, Candidate{Provider: p, Model: m, PlatformKey: &key, Source: "platform", Pricing: pricing})
			}
		}
	}
	if len(out) == 0 {
		return nil, &Error{Status: http.StatusBadRequest, Code: "no_candidates",
			Message: "no usable credential for the requested model; add your own provider key in the console or use a model available on the platform"}
	}
	return out, nil
}

func resolveModels(requested string, models []catalog.Model) []catalog.Model {
	req := strings.TrimSpace(requested)
	if req == "" || strings.EqualFold(req, "auto") {
		return models
	}
	if i := strings.IndexByte(req, '/'); i > 0 {
		pid, key := req[:i], req[i+1:]
		for _, m := range models {
			if m.ProviderID == pid && m.ModelKey == key {
				return []catalog.Model{m}
			}
		}
	}
	var out []catalog.Model
	for _, m := range models {
		if m.ModelKey == req {
			out = append(out, m)
		}
	}
	return out
}

func supportsRequest(m catalog.Model, chat upstream.ChatRequest) bool {
	if hasTools(chat) && !m.Capabilities.Tools {
		return false
	}
	if hasImage(chat) && !m.Capabilities.Vision {
		return false
	}
	return true
}

func hasTools(chat upstream.ChatRequest) bool {
	raw := strings.TrimSpace(string(chat.Tools))
	return raw != "" && raw != "null" && raw != "[]"
}

func hasImage(chat upstream.ChatRequest) bool {
	for _, m := range chat.Messages {
		if strings.Contains(string(m.Content), `"image_url"`) {
			return true
		}
	}
	return false
}

// Execute tries candidates in order until one returns a successful response.
// Errors returned with a *Error type are safe to show to the client. A
// context.Canceled/DeadlineExceeded error means the client went away.
func (g *Gateway) Execute(ctx context.Context, user store.User, token store.APIToken, raw map[string]json.RawMessage, chat upstream.ChatRequest) (outcome *Outcome, attempts []Attempt, err error) {
	started := g.now().UTC()
	requestID := uuid.New()

	candidates, err := g.Candidates(ctx, user, chat.Model, chat)
	if err != nil {
		return nil, nil, err
	}

	limits := plans.For(user.Plan)
	userPlatformConsumed := false
	userPlatformDenied := false
	insufficientBalance := false
	walletHeld := false

	// Any error path that never produced an Outcome must release the hold so
	// the user is not charged for a failed request.
	defer func() {
		if walletHeld && outcome == nil {
			bg, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = g.store.ReleaseHold(bg, requestID)
			cancel()
		}
	}()
	for _, cand := range candidates {
		if ctx.Err() != nil {
			return nil, attempts, ctx.Err()
		}
		isPlatform := cand.PlatformKey != nil
		if isPlatform && userPlatformDenied {
			attempts = append(attempts, attemptOf(cand, "platform_quota_exceeded"))
			continue
		}
		if isPlatform && insufficientBalance {
			attempts = append(attempts, attemptOf(cand, "insufficient_balance"))
			continue
		}
		key := cooldownKeyFor(cand)
		if g.cooldown.Active(key) {
			attempts = append(attempts, attemptOf(cand, "cooldown"))
			continue
		}

		now := g.now().UTC()
		minuteStart := now.Truncate(time.Minute)
		dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		q := cand.Model.Quota
		promptEst := EstimatePromptTokens(chat)
		reserve := promptEst + 512
		if chat.MaxTokens != nil && *chat.MaxTokens > 0 {
			reserve = promptEst + *chat.MaxTokens
		}

		// The user's platform pool quota is consumed once per request, before
		// the first platform key is tried.
		if isPlatform && !userPlatformConsumed {
			ok, err := g.store.ConsumeUserPlatformRequest(ctx, user.ID, "minute", minuteStart, limits.PlatformRPM)
			if err != nil {
				return nil, attempts, err
			}
			if ok {
				ok, err = g.store.ConsumeUserPlatformRequest(ctx, user.ID, "day", dayStart, limits.PlatformRPD)
				if err != nil {
					return nil, attempts, err
				}
			}
			if ok && limits.PlatformTPM > 0 {
				ok, err = g.store.ReserveUserPlatformTokens(ctx, user.ID, "minute", minuteStart, limits.PlatformTPM, reserve)
				if err != nil {
					return nil, attempts, err
				}
			}
			if ok && limits.PlatformTPD > 0 {
				ok, err = g.store.ReserveUserPlatformTokens(ctx, user.ID, "day", dayStart, limits.PlatformTPD, reserve)
				if err != nil {
					return nil, attempts, err
				}
			}
			if !ok {
				userPlatformDenied = true
				attempts = append(attempts, attemptOf(cand, "platform_quota_exceeded"))
				continue
			}
			userPlatformConsumed = true

			// Billable platform models hold a conservative amount from the
			// user's wallet before the first upstream call. The hold is reused
			// for subsequent candidates of the same request.
			if !walletHeld && !cand.Pricing.Free() {
				hold := cand.Pricing.HoldMicro(int64(promptEst), maxTokensOf(chat))
				if hold > 0 {
					okHold, err := g.store.HoldWallet(ctx, requestID, user.ID, hold)
					if err != nil {
						return nil, attempts, err
					}
					if !okHold {
						insufficientBalance = true
						attempts = append(attempts, attemptOf(cand, "insufficient_balance"))
						continue
					}
					walletHeld = true
				}
			}
		}

		// Per-key (platform) or per-credential (BYOK) upstream quota windows.
		if isPlatform {
			ok, err := g.store.ConsumePlatformRequest(ctx, cand.PlatformKey.ID, cand.Model.ModelKey, "minute", minuteStart, q.RPM)
			if err != nil {
				return nil, attempts, err
			}
			if ok {
				ok, err = g.store.ConsumePlatformRequest(ctx, cand.PlatformKey.ID, cand.Model.ModelKey, "day", dayStart, q.RPD)
				if err != nil {
					return nil, attempts, err
				}
			}
			if !ok {
				attempts = append(attempts, attemptOf(cand, "rpm_exhausted"))
				continue
			}
			if q.TPM > 0 {
				ok, err = g.store.ReservePlatformTokens(ctx, cand.PlatformKey.ID, cand.Model.ModelKey, "minute", minuteStart, q.TPM, reserve)
				if err != nil {
					return nil, attempts, err
				}
				if !ok {
					attempts = append(attempts, attemptOf(cand, "tpm_exhausted"))
					continue
				}
			}
			if q.TPD > 0 {
				ok, err = g.store.ReservePlatformTokens(ctx, cand.PlatformKey.ID, cand.Model.ModelKey, "day", dayStart, q.TPD, reserve)
				if err != nil {
					return nil, attempts, err
				}
				if !ok {
					attempts = append(attempts, attemptOf(cand, "tpd_exhausted"))
					continue
				}
			}
		} else {
			ok, err := g.store.ConsumeRequest(ctx, cand.Credential.ID, cand.Model.ModelKey, "minute", minuteStart, q.RPM)
			if err != nil {
				return nil, attempts, err
			}
			if !ok {
				attempts = append(attempts, attemptOf(cand, "rpm_exhausted"))
				continue
			}
			ok, err = g.store.ConsumeRequest(ctx, cand.Credential.ID, cand.Model.ModelKey, "day", dayStart, q.RPD)
			if err != nil {
				return nil, attempts, err
			}
			if !ok {
				attempts = append(attempts, attemptOf(cand, "rpd_exhausted"))
				continue
			}
			if q.TPM > 0 {
				ok, err = g.store.ReserveTokens(ctx, cand.Credential.ID, cand.Model.ModelKey, "minute", minuteStart, q.TPM, reserve)
				if err != nil {
					return nil, attempts, err
				}
				if !ok {
					attempts = append(attempts, attemptOf(cand, "tpm_exhausted"))
					continue
				}
			}
			if q.TPD > 0 {
				ok, err = g.store.ReserveTokens(ctx, cand.Credential.ID, cand.Model.ModelKey, "day", dayStart, q.TPD, reserve)
				if err != nil {
					return nil, attempts, err
				}
				if !ok {
					attempts = append(attempts, attemptOf(cand, "tpd_exhausted"))
					continue
				}
			}
		}

		var apiKey string
		if isPlatform {
			apiKey, err = g.decryptPlatformKey(cand.PlatformKey)
			if err != nil {
				_ = g.store.UpdatePlatformKeyStatus(ctx, cand.PlatformKey.ID, "invalid", "decrypt_failed")
				g.cooldown.Set(key, 10*time.Minute)
				attempts = append(attempts, attemptOf(cand, "key_decrypt_failed"))
				continue
			}
		} else {
			apiKey, err = g.decryptCredential(ctx, user.ID, cand.Credential)
			if err != nil {
				return nil, attempts, fmt.Errorf("decrypt credential: %w", err)
			}
		}
		adapter := g.adapters[cand.Provider.Protocol]
		if adapter == nil {
			attempts = append(attempts, attemptOf(cand, "protocol_unsupported"))
			continue
		}
		if err := g.checkProviderURL(cand.Provider); err != nil {
			attempts = append(attempts, attemptOf(cand, "egress_blocked"))
			continue
		}

		upReq := upstream.Request{
			Provider: cand.Provider,
			Model:    cand.Model,
			APIKey:   apiKey,
			RawBody:  raw,
			Chat:     chat,
			Stream:   chat.Stream,
		}

		var resp *upstream.Response
		var callErr error
		if chat.Stream {
			resp, callErr = adapter.Chat(ctx, g.egress.Client(), upReq)
		} else {
			callCtx, cancel := context.WithTimeout(ctx, g.upstreamTimeout)
			resp, callErr = adapter.Chat(callCtx, g.egress.Client(), upReq)
			cancel()
		}
		latency := int(g.now().Sub(now).Milliseconds())

		if callErr != nil {
			if errors.Is(callErr, upstream.ErrUnsupported) {
				return nil, attempts, &Error{Status: http.StatusBadRequest, Code: "unsupported_feature", Message: callErr.Error()}
			}
			var he *upstream.HTTPError
			if errors.As(callErr, &he) {
				switch {
				case he.StatusCode == http.StatusUnauthorized || he.StatusCode == http.StatusForbidden:
					if isPlatform {
						_ = g.store.UpdatePlatformKeyStatus(ctx, cand.PlatformKey.ID, "invalid", fmt.Sprintf("http_%d", he.StatusCode))
					} else {
						_ = g.store.UpdateCredentialStatus(ctx, cand.Credential.ID, "invalid", fmt.Sprintf("http_%d", he.StatusCode))
					}
					g.cooldown.Set(key, 10*time.Minute)
					g.recordFailure(user, token, cand, requestID, promptEst, latency, "invalid_key", fmt.Sprintf("http_%d", he.StatusCode))
					attempts = append(attempts, attemptOf(cand, "invalid_key"))
					continue
				case he.StatusCode == http.StatusTooManyRequests:
					if isPlatform {
						_ = g.store.UpdatePlatformKeyStatus(ctx, cand.PlatformKey.ID, "rate_limited", "http_429")
					} else {
						_ = g.store.UpdateCredentialStatus(ctx, cand.Credential.ID, "rate_limited", "http_429")
					}
					g.cooldown.Set(key, 60*time.Second)
					g.recordFailure(user, token, cand, requestID, promptEst, latency, "rate_limited", "http_429")
					attempts = append(attempts, attemptOf(cand, "rate_limited"))
					continue
				case he.StatusCode >= 500:
					g.cooldown.Set(key, 20*time.Second)
					g.recordFailure(user, token, cand, requestID, promptEst, latency, "upstream_error", fmt.Sprintf("http_%d", he.StatusCode))
					attempts = append(attempts, attemptOf(cand, "upstream_error"))
					continue
				case he.StatusCode == http.StatusNotFound:
					g.cooldown.Set(key, 5*time.Minute)
					g.recordFailure(user, token, cand, requestID, promptEst, latency, "upstream_error", "http_404")
					attempts = append(attempts, attemptOf(cand, "upstream_404"))
					continue
				default:
					g.recordFailure(user, token, cand, requestID, promptEst, latency, "upstream_bad_request", fmt.Sprintf("http_%d", he.StatusCode))
					return nil, attempts, &Error{Status: http.StatusBadRequest, Code: "upstream_bad_request", Message: sanitizeUpstreamMessage(he.Body)}
				}
			}
			if ctx.Err() != nil {
				return nil, attempts, ctx.Err()
			}
			code := "upstream_unreachable"
			if errors.Is(callErr, context.DeadlineExceeded) {
				code = "upstream_timeout"
			}
			g.cooldown.Set(key, 15*time.Second)
			g.recordFailure(user, token, cand, requestID, promptEst, latency, code, "")
			attempts = append(attempts, attemptOf(cand, code))
			continue
		}

		var platformKeyID *uuid.UUID
		if isPlatform {
			id := cand.PlatformKey.ID
			platformKeyID = &id
			bg, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = g.store.TouchPlatformKeyUsed(bg, id)
			cancel()
		}

		return &Outcome{
			Response:       resp,
			Candidate:      cand,
			RequestID:      requestID,
			Started:        started,
			MinuteStart:    minuteStart,
			DayStart:       dayStart,
			PromptEstimate: promptEst,
			Attempts:       attempts,
			PlatformKeyID:  platformKeyID,
			Source:         cand.Source,
			Pricing:        cand.Pricing,
			WalletHeld:     walletHeld,
		}, attempts, nil
	}

	if insufficientBalance {
		return nil, attempts, &Error{
			Status:  http.StatusPaymentRequired,
			Code:    "insufficient_balance",
			Message: "insufficient wallet balance for this platform model; top up in the console or pick a free model",
		}
	}
	if userPlatformDenied {
		return nil, attempts, &Error{
			Status:  http.StatusTooManyRequests,
			Code:    "platform_quota_exceeded",
			Message: "platform pool quota reached for your plan (requests or tokens); add your own provider key in the console or upgrade your plan",
		}
	}
	return nil, attempts, &Error{
		Status:  http.StatusTooManyRequests,
		Code:    "all_candidates_exhausted",
		Message: "every eligible provider is cooling down, rate-limited, or out of free quota; try again later or add another provider key",
	}
}

// Finish records the final usage of a successful request. It uses its own
// context so a disconnected client still gets accurate accounting.
func (g *Gateway) Finish(user store.User, token store.APIToken, o *Outcome, usage upstream.Usage, status, errCode string) {
	hadUsage := usage.PromptTokens > 0 || usage.CompletionTokens > 0
	if usage.PromptTokens == 0 {
		usage.PromptTokens = o.PromptEstimate
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	// Cache tokens are a subset of the prompt; clamp defensively so the ledger
	// never records more cache tokens than prompt tokens.
	if usage.CacheReadTokens < 0 {
		usage.CacheReadTokens = 0
	}
	if usage.CacheWriteTokens < 0 {
		usage.CacheWriteTokens = 0
	}
	if usage.CacheReadTokens > usage.PromptTokens {
		usage.CacheReadTokens = usage.PromptTokens
	}
	if usage.CacheReadTokens+usage.CacheWriteTokens > usage.PromptTokens {
		usage.CacheWriteTokens = usage.PromptTokens - usage.CacheReadTokens
	}
	bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	credID := o.Candidate.Credential.ID
	modelKey := o.Candidate.Model.ModelKey
	var credIDPtr *uuid.UUID
	if o.PlatformKeyID == nil {
		_ = g.store.AddOutputTokens(bg, credID, modelKey, "minute", o.MinuteStart, usage.CompletionTokens)
		_ = g.store.AddOutputTokens(bg, credID, modelKey, "day", o.DayStart, usage.CompletionTokens)
		id := credID
		credIDPtr = &id
	} else {
		_ = g.store.AddPlatformOutputTokens(bg, *o.PlatformKeyID, modelKey, "minute", o.MinuteStart, usage.CompletionTokens)
		_ = g.store.AddPlatformOutputTokens(bg, *o.PlatformKeyID, modelKey, "day", o.DayStart, usage.CompletionTokens)
		_ = g.store.AddUserPlatformOutputTokens(bg, user.ID, "minute", o.MinuteStart, usage.CompletionTokens)
		_ = g.store.AddUserPlatformOutputTokens(bg, user.ID, "day", o.DayStart, usage.CompletionTokens)
	}

	// Billing: platform-pool requests with a non-zero price settle against the
	// wallet hold. BYOK/custom routes and free models never touch the wallet.
	var costMicro int64
	discountBps := 10000
	var modelIDPtr *int64
	var inPrice, outPrice, cacheReadPrice, cacheWritePrice int64
	if o.PlatformKeyID != nil {
		modelID := o.Candidate.Model.ID
		modelIDPtr = &modelID
		discountBps = o.Pricing.DiscountBps
		inPrice = o.Pricing.InputPriceMicro
		outPrice = o.Pricing.OutputPriceMicro
		cacheReadPrice = o.Pricing.CacheReadPriceMicro
		cacheWritePrice = o.Pricing.CacheWritePriceMicro
		if !o.Pricing.Free() {
			costMicro = o.Pricing.CostMicroWithCache(
				int64(usage.PromptTokens), int64(usage.CacheReadTokens), int64(usage.CacheWriteTokens), int64(usage.CompletionTokens))
			if o.WalletHeld {
				if status != "ok" && !hadUsage {
					// Upstream failed or the client went away before any usage
					// was reported: release the hold in full, no charge.
					_ = g.store.ReleaseHold(bg, o.RequestID)
					costMicro = 0
				} else {
					_ = g.store.SettleWallet(bg, o.RequestID, user.ID, costMicro, modelID)
				}
			}
		}
	}
	o.CostMicro = costMicro
	o.DiscountBps = discountBps

	tokenID := token.ID
	_ = g.store.InsertUsageEvent(bg, store.UsageEvent{
		UserID:               user.ID,
		APITokenID:           &tokenID,
		CredentialID:         credIDPtr,
		PlatformKeyID:        o.PlatformKeyID,
		ProviderID:           o.Candidate.Provider.ID,
		ModelKey:             modelKey,
		RequestID:            o.RequestID,
		InputTokens:          usage.PromptTokens,
		OutputTokens:         usage.CompletionTokens,
		LatencyMS:            int(g.now().Sub(o.Started).Milliseconds()),
		Status:               status,
		ErrorCode:            errCode,
		RouteSource:          o.Source,
		ModelID:              modelIDPtr,
		CostMicro:            costMicro,
		DiscountBps:          discountBps,
		InputPriceMicro:      inPrice,
		OutputPriceMicro:     outPrice,
		CacheReadTokens:      usage.CacheReadTokens,
		CacheWriteTokens:     usage.CacheWriteTokens,
		CacheReadPriceMicro:  cacheReadPrice,
		CacheWritePriceMicro: cacheWritePrice,
	})
}

func (g *Gateway) recordFailure(user store.User, token store.APIToken, cand Candidate, requestID uuid.UUID, promptEst, latency int, status, errCode string) {
	bg, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	tokenID := token.ID
	var credIDPtr *uuid.UUID
	if cand.PlatformKey == nil {
		id := cand.Credential.ID
		credIDPtr = &id
	}
	var platformKeyPtr *uuid.UUID
	if cand.PlatformKey != nil {
		id := cand.PlatformKey.ID
		platformKeyPtr = &id
	}
	_ = g.store.InsertUsageEvent(bg, store.UsageEvent{
		UserID:        user.ID,
		APITokenID:    &tokenID,
		CredentialID:  credIDPtr,
		PlatformKeyID: platformKeyPtr,
		ProviderID:    cand.Provider.ID,
		ModelKey:      cand.Model.ModelKey,
		RequestID:     requestID,
		InputTokens:   promptEst,
		OutputTokens:  0,
		LatencyMS:     latency,
		Status:        status,
		ErrorCode:     errCode,
		RouteSource:   cand.Source,
	})
}

// decryptPlatformKey decrypts a platform-held upstream key (KEK-derived
// platform sub-key; no user DEK involved).
func (g *Gateway) decryptPlatformKey(k *store.PlatformKey) (string, error) {
	return g.vault.DecryptPlatformKey(k.ID.String(), k.ProviderID, k.KeyNonce, k.KeyCiphertext)
}

func (g *Gateway) decryptCredential(ctx context.Context, userID int64, c store.Credential) (string, error) {
	wrapped, _, err := g.store.GetUserDEK(ctx, userID)
	if err != nil {
		return "", fmt.Errorf("load user dek: %w", err)
	}
	dek, err := g.vault.UnwrapDEK(userID, wrapped)
	if err != nil {
		return "", err
	}
	return g.vault.DecryptCredential(dek, userID, c.ID.String(), c.ProviderID, c.KeyNonce, c.KeyCiphertext)
}

// TestCredential probes the provider's /models endpoint with the stored key
// and updates the credential status. It returns the resulting status and an
// optional non-secret detail code.
func (g *Gateway) TestCredential(ctx context.Context, user store.User, cred store.Credential) (string, string) {
	apiKey, err := g.decryptCredential(ctx, user.ID, cred)
	if err != nil {
		return cred.Status, "decrypt_failed"
	}
	var provider catalog.Provider
	if cred.EndpointID != nil {
		if !g.allowCustom {
			return cred.Status, "custom_providers_disabled"
		}
		ep, err := g.store.GetUserEndpoint(ctx, user.ID, *cred.EndpointID)
		if err != nil {
			return cred.Status, "endpoint_unavailable"
		}
		provider = providerForEndpoint(ep)
	} else {
		provider, err = g.store.GetProvider(ctx, cred.ProviderID)
		if err != nil {
			return cred.Status, "provider_unavailable"
		}
	}
	if err := g.checkProviderURL(provider); err != nil {
		return cred.Status, "egress_blocked"
	}
	endpoint := strings.TrimRight(provider.BaseURL, "/") + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return cred.Status, "invalid_request"
	}
	if provider.Protocol == "gemini" {
		req.Header.Set("x-goog-api-key", apiKey)
	} else {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := g.egress.Client().Do(req)
	if err != nil {
		_ = g.store.UpdateCredentialStatus(ctx, cred.ID, cred.Status, "unreachable")
		return cred.Status, "unreachable"
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		_ = g.store.UpdateCredentialStatus(ctx, cred.ID, "ok", "")
		return "ok", ""
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		detail := upstreamErrorDetail(resp.StatusCode, body)
		_ = g.store.UpdateCredentialStatus(ctx, cred.ID, "invalid", detail)
		return "invalid", detail
	default:
		detail := upstreamErrorDetail(resp.StatusCode, body)
		_ = g.store.UpdateCredentialStatus(ctx, cred.ID, cred.Status, detail)
		return cred.Status, detail
	}
}

// TestPlatformKey probes the provider's /models endpoint with a platform key
// and updates the key status. Same protected egress path as user keys.
func (g *Gateway) TestPlatformKey(ctx context.Context, key store.PlatformKey) (string, string) {
	apiKey, err := g.decryptPlatformKey(&key)
	if err != nil {
		return key.Status, "decrypt_failed"
	}
	provider, err := g.store.GetProviderAny(ctx, key.ProviderID)
	if err != nil {
		return key.Status, "provider_unavailable"
	}
	if err := g.checkProviderURL(provider); err != nil {
		return key.Status, "egress_blocked"
	}
	endpoint := strings.TrimRight(provider.BaseURL, "/") + "/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return key.Status, "invalid_request"
	}
	if provider.Protocol == "gemini" {
		req.Header.Set("x-goog-api-key", apiKey)
	} else {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := g.egress.Client().Do(req)
	if err != nil {
		_ = g.store.UpdatePlatformKeyStatus(ctx, key.ID, key.Status, "unreachable")
		return key.Status, "unreachable"
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		_ = g.store.UpdatePlatformKeyStatus(ctx, key.ID, "ok", "")
		return "ok", ""
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		detail := upstreamErrorDetail(resp.StatusCode, body)
		_ = g.store.UpdatePlatformKeyStatus(ctx, key.ID, "invalid", detail)
		return "invalid", detail
	default:
		detail := upstreamErrorDetail(resp.StatusCode, body)
		_ = g.store.UpdatePlatformKeyStatus(ctx, key.ID, key.Status, detail)
		return key.Status, detail
	}
}

// upstreamErrorDetail turns an upstream error response into a short,
// non-secret diagnostic string such as `http_403: Not authenticated` or
// `http_403: error code: 1009`. Provider keys never appear in error bodies,
// and the result is truncated before it is stored or shown.
func upstreamErrorDetail(status int, body []byte) string {
	code := fmt.Sprintf("http_%d", status)
	msg := extractUpstreamMessage(body)
	if msg == "" {
		return code
	}
	detail := code + ": " + msg
	if utf8.RuneCountInString(detail) > 160 {
		detail = string([]rune(detail)[:160]) + "…"
	}
	return detail
}

func extractUpstreamMessage(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "{") {
		var env struct {
			Error   json.RawMessage `json:"error"`
			Detail  string          `json:"detail"`
			Message string          `json:"message"`
		}
		if err := json.Unmarshal([]byte(trimmed), &env); err == nil {
			if len(env.Error) > 0 {
				var obj struct {
					Message string `json:"message"`
					Code    any    `json:"code"`
				}
				if err := json.Unmarshal(env.Error, &obj); err == nil && obj.Message != "" {
					if obj.Code != nil {
						if s, ok := obj.Code.(string); ok && s != "" {
							return collapseSpace(obj.Message) + " (" + s + ")"
						}
					}
					return collapseSpace(obj.Message)
				}
				var s string
				if err := json.Unmarshal(env.Error, &s); err == nil && s != "" {
					return collapseSpace(s)
				}
			}
			if env.Detail != "" {
				return collapseSpace(env.Detail)
			}
			if env.Message != "" {
				return collapseSpace(env.Message)
			}
		}
	}
	// Cloudflare and other HTML/proxy errors: keep the first line only.
	line := trimmed
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = line[:i]
	}
	line = collapseSpace(line)
	if strings.HasPrefix(strings.ToLower(line), "<") {
		return "non-JSON error response"
	}
	if utf8.RuneCountInString(line) > 100 {
		line = string([]rune(line)[:100]) + "…"
	}
	return line
}

func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// checkProviderURL enforces the outbound policy for a routing provider:
// catalog providers must be on the global hostname allowlist, while custom
// endpoints must be a valid HTTPS (or dev-mode HTTP) URL; both go through the
// transport dialer's private/metadata IP blocking.
func (g *Gateway) checkProviderURL(p catalog.Provider) error {
	if isCustomProviderID(p.ID) {
		_, _, err := g.egress.ValidateCustomBaseURL(p.BaseURL)
		return err
	}
	return g.egress.CheckURL(p.BaseURL)
}

// ValidateCustomBaseURL validates and normalizes a user-supplied custom
// endpoint base URL using the same rules as routing.
func (g *Gateway) ValidateCustomBaseURL(raw string) (string, error) {
	base, _, err := g.egress.ValidateCustomBaseURL(raw)
	return base, err
}

// ValidateProviderBaseURL validates an administrator-supplied provider base
// URL with the same HTTPS/no-credentials/no-query rules as custom endpoints.
func (g *Gateway) ValidateProviderBaseURL(raw string) (string, error) {
	return g.ValidateCustomBaseURL(raw)
}

// RefreshEgressAllowlist rebuilds the outbound hostname allowlist from the
// currently enabled catalog providers. Call it after an administrator creates,
// edits, enables or disables a provider.
func (g *Gateway) RefreshEgressAllowlist(ctx context.Context) error {
	providers, err := g.store.ListProviders(ctx)
	if err != nil {
		return err
	}
	urls := make([]string, 0, len(providers))
	for _, p := range providers {
		urls = append(urls, p.BaseURL)
	}
	return g.egress.SetAllowedBaseURLs(urls)
}

// DiscoverModels calls GET {baseURL}/models with the given key and returns the
// model ids advertised by an OpenAI-compatible endpoint. It uses the guarded
// egress client: HTTPS only (plain HTTP only in development allow-private
// mode), private/metadata IPs blocked by the dialer, and redirects are not
// followed.
func (g *Gateway) DiscoverModels(ctx context.Context, rawBaseURL, apiKey string) ([]string, error) {
	base, _, err := g.egress.ValidateCustomBaseURL(rawBaseURL)
	if err != nil {
		return nil, &Error{Status: http.StatusBadRequest, Code: "invalid_base_url", Message: err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/models", nil)
	if err != nil {
		return nil, &Error{Status: http.StatusBadRequest, Code: "invalid_base_url", Message: "could not build request for base url"}
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")
	resp, err := g.egress.Client().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &Error{Status: http.StatusGatewayTimeout, Code: "timeout", Message: "endpoint did not respond in time"}
		}
		return nil, &Error{Status: http.StatusBadGateway, Code: "unreachable", Message: "could not reach the endpoint; check the base URL and network"}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := upstreamErrorDetail(resp.StatusCode, body)
		return nil, &Error{Status: http.StatusBadRequest, Code: "discovery_failed", Message: "endpoint returned " + detail}
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
		Models []json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, &Error{Status: http.StatusBadRequest, Code: "discovery_failed", Message: "endpoint did not return an OpenAI-compatible model list"}
	}
	ids := make([]string, 0, len(payload.Data)+len(payload.Models))
	for _, m := range payload.Data {
		ids = append(ids, m.ID)
	}
	for _, raw := range payload.Models {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			ids = append(ids, s)
			continue
		}
		var obj struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &obj); err == nil {
			if obj.ID != "" {
				ids = append(ids, obj.ID)
			} else {
				ids = append(ids, obj.Name)
			}
		}
	}
	models := NormalizeModelList(ids)
	if len(models) == 0 {
		return nil, &Error{Status: http.StatusBadRequest, Code: "discovery_failed", Message: "endpoint returned no models; enter the model names manually"}
	}
	return models, nil
}

// NormalizeModelList trims, de-duplicates and bounds a list of model names.
func NormalizeModelList(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		for _, part := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' || r == '\t' }) {
			name := strings.TrimSpace(part)
			if name == "" || utf8.RuneCountInString(name) > 200 {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			out = append(out, name)
			if len(out) >= 100 {
				return out
			}
		}
	}
	return out
}

// EstimatePromptTokens returns a coarse token estimate from the request JSON.
func EstimatePromptTokens(chat upstream.ChatRequest) int {
	raw, err := json.Marshal(chat.Messages)
	if err != nil {
		return 1
	}
	runes := utf8.RuneCount(raw)
	if runes == 0 {
		return 1
	}
	return runes/4 + 1
}

func sanitizeUpstreamMessage(body string) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return "upstream rejected the request"
	}
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err == nil && parsed.Error.Message != "" {
		body = parsed.Error.Message
	}
	body = strings.Join(strings.Fields(body), " ")
	if r := []rune(body); len(r) > 240 {
		body = string(r[:240]) + "…"
	}
	return body
}

func attemptOf(c Candidate, code string) Attempt {
	return Attempt{ProviderID: c.Provider.ID, ModelKey: c.Model.ModelKey, CredentialID: c.Credential.ID, ErrorCode: code}
}

func cooldownKey(credID uuid.UUID, modelKey string) string {
	return credID.String() + "|" + modelKey
}

// cooldownKeyFor namespaces the in-memory cooldown by candidate source so a
// platform key and a user credential never collide.
func cooldownKeyFor(c Candidate) string {
	if c.PlatformKey != nil {
		return "pk:" + c.PlatformKey.ID.String() + "|" + c.Model.ModelKey
	}
	return cooldownKey(c.Credential.ID, c.Model.ModelKey)
}

// Cooldown is an in-memory, per-(credential, model) cool-down map. Single
// instance deployments do not need to share it; a restart merely clears it.
type Cooldown struct {
	mu    sync.Mutex
	until map[string]time.Time
}

// NewCooldown creates an empty Cooldown.
func NewCooldown() *Cooldown { return &Cooldown{until: make(map[string]time.Time)} }

// Active reports whether key is still cooling down.
func (c *Cooldown) Active(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.until[key]
	if !ok {
		return false
	}
	if time.Now().After(until) {
		delete(c.until, key)
		return false
	}
	return true
}

// Set puts key on cool-down for d.
func (c *Cooldown) Set(key string, d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.until) > 100000 {
		now := time.Now()
		for k, v := range c.until {
			if now.After(v) {
				delete(c.until, k)
			}
		}
	}
	c.until[key] = time.Now().Add(d)
}

// maxTokensOf returns the request's max_tokens when set, else 0 so the caller
// can fall back to the default hold budget.
func maxTokensOf(chat upstream.ChatRequest) int {
	if chat.MaxTokens != nil && *chat.MaxTokens > 0 {
		return *chat.MaxTokens
	}
	return 0
}
