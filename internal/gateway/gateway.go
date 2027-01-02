// Package gateway implements the data-plane brain: candidate resolution,
// quota reservation, upstream API key decryption, upstream calls, fallback and
// usage accounting. Every route is served by the upstream API key pool: callers
// only hold a platform API token (ft_...).
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/316878750/freetoken/internal/alerts"
	"github.com/316878750/freetoken/internal/catalog"
	"github.com/316878750/freetoken/internal/egress"
	"github.com/316878750/freetoken/internal/metrics"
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
	// Detail is an optional human-readable root cause (e.g. which quota limit
	// was hit). Attempt carries the per-candidate trace when candidates were
	// tried, so aggregated errors never mask the underlying failure.
	Detail   string
	Attempts []Attempt
}

func (e *Error) Error() string { return e.Message }

// Candidate is one (provider, model, upstream API key) route option.
type Candidate struct {
	Provider       catalog.Provider
	Model          catalog.Model
	UpstreamAPIKey *store.UpstreamAPIKey
	// Pricing is the resolved price for this candidate. Free models resolve to
	// all-zero prices and never touch the wallet.
	Pricing store.Pricing
}

// Attempt describes one tried candidate.
type Attempt struct {
	ProviderID string `json:"provider_id"`
	ModelID    string `json:"model_id"`
	// Key is the upstream API key hint (e.g. "••••be3c") so multi-key pools
	// show which key was tried.
	Key       string `json:"key,omitempty"`
	ErrorCode string `json:"error_code,omitempty"`
	// Detail is the sanitized upstream response snippet when the failure came
	// from the upstream itself.
	Detail    string `json:"detail,omitempty"`
	LatencyMs int    `json:"latency_ms,omitempty"`
}

// Outcome is a successful upstream call ready to be relayed to the client.
type Outcome struct {
	Response         *upstream.Response
	Candidate        Candidate
	RequestID        uuid.UUID
	Started          time.Time
	MinuteStart      time.Time
	DayStart         time.Time
	PromptEstimate   int
	Attempts         []Attempt
	UpstreamAPIKeyID *uuid.UUID
	// Billing state.
	Pricing     store.Pricing
	HoldMicro   int64
	WalletHeld  bool
	CostMicro   int64
	DiscountBps int
	// QuirkNotes records request rewrites applied for this candidate's model
	// quirks (e.g. "temperature 0.7 -> 0.6"), surfaced to the caller so a
	// deviation from the sent parameters is never silent.
	QuirkNotes []string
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
	alerts          *alerts.Service
	logger          *slog.Logger
}

// SetAlerts attaches the alert service used to emit operational alerts.
func (g *Gateway) SetAlerts(s *alerts.Service) { g.alerts = s }

// SetLogger overrides the logger used for billing/operational error reporting.
func (g *Gateway) SetLogger(l *slog.Logger) {
	if l != nil {
		g.logger = l
	}
}

func (g *Gateway) fireAlert(rule, severity, message string, labels map[string]string, cooldown time.Duration) {
	if g.alerts != nil {
		g.alerts.Fire(rule, severity, message, labels, cooldown)
	}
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
		logger:          slog.Default(),
	}
}

// Candidates resolves the requested model against the upstream API key pool.
func (g *Gateway) Candidates(ctx context.Context, user store.User, requestedModel string, chat upstream.ChatRequest) ([]Candidate, error) {
	providers, err := g.store.ListProviders(ctx)
	if err != nil {
		return nil, err
	}
	models, err := g.store.ListModels(ctx)
	if err != nil {
		return nil, err
	}

	providerByID := make(map[string]catalog.Provider, len(providers))
	for _, p := range providers {
		providerByID[p.ID] = p
	}
	// Upstream API key pool: candidate keys per provider, only when the user's
	// plan allows platform usage.
	upstreamAPIKeys := make(map[string][]store.UpstreamAPIKey)
	platformAllowed := plans.For(user.Plan).PlatformAllowed()
	if platformAllowed {
		providerIDs, err := g.store.ListPlatformProviderIDs(ctx)
		if err != nil {
			return nil, err
		}
		for _, pid := range providerIDs {
			keys, err := g.store.ListUsableUpstreamAPIKeys(ctx, pid)
			if err != nil {
				return nil, err
			}
			if len(keys) > 0 {
				upstreamAPIKeys[pid] = keys
			}
		}
	}

	resolved := resolveModels(requestedModel, models)
	if len(resolved) == 0 {
		return nil, &Error{Status: http.StatusNotFound, Code: "model_not_found",
			Message: fmt.Sprintf("unknown model %q; list available models with GET /v1/models", requestedModel)}
	}

	var out []Candidate
	// skipReasons records why models were filtered out, so a no_candidates
	// rejection can name the real cause (capability mismatch vs no keys).
	var skipNoKeys, skipCapability, skipFiltered []string
	for _, m := range resolved {
		p, ok := providerByID[m.ProviderID]
		if !ok {
			continue
		}
		if !supportsRequest(m, chat) {
			skipCapability = append(skipCapability, m.QualifiedID())
			continue
		}
		// Every candidate is a upstream API key. Free models cost nothing; priced
		// models are held and settled against the user's wallet in
		// Execute/Finish.
		if platformAllowed && len(upstreamAPIKeys[m.ProviderID]) > 0 {
			// A key with a model_filter only serves the models it names; keys
			// without a filter serve every model of the channel.
			matched := 0
			for i := range upstreamAPIKeys[m.ProviderID] {
				if !KeyMatchesModel(upstreamAPIKeys[m.ProviderID][i].ModelFilter, m.ModelID) {
					continue
				}
				matched++
			}
			if matched == 0 {
				skipFiltered = append(skipFiltered, m.QualifiedID())
				continue
			}
			pricing, err := g.store.ResolvePricing(ctx, user.ID, m.ID)
			if err != nil {
				return nil, err
			}
			for i := range upstreamAPIKeys[m.ProviderID] {
				key := upstreamAPIKeys[m.ProviderID][i]
				if !KeyMatchesModel(key.ModelFilter, m.ModelID) {
					continue
				}
				out = append(out, Candidate{Provider: p, Model: m, UpstreamAPIKey: &key, Pricing: pricing})
			}
		} else {
			skipNoKeys = append(skipNoKeys, m.QualifiedID())
		}
	}
	if len(out) == 0 {
		msg := "no upstream API key is available for the requested model; pick a model listed by GET /v1/models"
		switch {
		case len(skipCapability) > 0 && (len(skipNoKeys) > 0 || len(skipFiltered) > 0):
			msg = fmt.Sprintf("models filtered out — capability mismatch: %v; no usable upstream API key: %v", skipCapability, append(append([]string{}, skipNoKeys...), skipFiltered...))
		case len(skipCapability) > 0:
			msg = fmt.Sprintf("model %v does not declare the capabilities this request needs (tools/vision); enable them on the model row or drop the feature from the request", skipCapability)
		case len(skipFiltered) > 0 && len(skipNoKeys) == 0:
			msg = fmt.Sprintf("models %v have no upstream API key scoped to serve them (check the key model_filter on the channel)", skipFiltered)
		case len(skipNoKeys) > 0 && len(skipFiltered) > 0:
			msg = fmt.Sprintf("models %v have no enabled upstream API key; and %v are not covered by any key's model_filter", skipNoKeys, skipFiltered)
		case len(skipNoKeys) > 0 && !platformAllowed:
			msg = "your plan does not allow platform model usage; upgrade your plan"
		case len(skipNoKeys) > 0:
			msg = fmt.Sprintf("models %v have no enabled upstream API key; add a key on the channel", skipNoKeys)
		}
		return nil, &Error{Status: http.StatusBadRequest, Code: "no_candidates", Message: msg}
	}
	return out, nil
}

// resolveModels maps a requested model name to candidate models. Resolution
// order:
//  1. "auto" (or empty) → every enabled model, in catalog order (priority).
//  2. exact `provider/model_id` → that single model (always works, even when
//     the model also has a public alias).
//  3. exact public alias (`models.public_id`) → every enabled model sharing
//     the alias, in catalog order, so one public name falls back across
//     channels.
//  4. bare `model_id` → every enabled model with that upstream key.
func resolveModels(requested string, models []catalog.Model) []catalog.Model {
	req := strings.TrimSpace(requested)
	if req == "" || strings.EqualFold(req, "auto") {
		return models
	}
	if i := strings.IndexByte(req, '/'); i > 0 {
		pid, key := req[:i], req[i+1:]
		for _, m := range models {
			if m.ProviderID == pid && m.ModelID == key {
				return []catalog.Model{m}
			}
		}
	}
	var aliased []catalog.Model
	for _, m := range models {
		if m.PublicID != "" && m.PublicID == req {
			aliased = append(aliased, m)
		}
	}
	if len(aliased) > 0 {
		return aliased
	}
	var out []catalog.Model
	for _, m := range models {
		if m.ModelID == req {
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
	return g.execute(ctx, user, token, raw, chat, nil)
}

// ExecuteEmbeddings routes an OpenAI-compatible /embeddings request through
// the same candidate pool, quota chain, wallet hold and settlement as chat.
func (g *Gateway) ExecuteEmbeddings(ctx context.Context, user store.User, token store.APIToken, raw map[string]json.RawMessage, emb upstream.EmbeddingsRequest) (outcome *Outcome, attempts []Attempt, err error) {
	chat := upstream.ChatRequest{Model: emb.Model}
	return g.execute(ctx, user, token, raw, chat, &emb)
}

func (g *Gateway) execute(ctx context.Context, user store.User, token store.APIToken, raw map[string]json.RawMessage, chat upstream.ChatRequest, emb *upstream.EmbeddingsRequest) (outcome *Outcome, attempts []Attempt, err error) {
	started := g.now().UTC()
	requestID := uuid.New()
	requestedModel := chat.Model
	if emb != nil {
		requestedModel = emb.Model
	}

	candidates, err := g.Candidates(ctx, user, requestedModel, chat)
	if err != nil {
		return nil, nil, err
	}
	if emb != nil {
		embeddingCandidates := make([]Candidate, 0, len(candidates))
		for _, cand := range candidates {
			if cand.Model.Capabilities.Embedding {
				embeddingCandidates = append(embeddingCandidates, cand)
			}
		}
		if len(embeddingCandidates) == 0 {
			return nil, nil, &Error{
				Status:  http.StatusBadRequest,
				Code:    "no_candidates",
				Message: fmt.Sprintf("model %q does not declare the embedding capability; enable it on the model row or pick an embedding model", requestedModel),
			}
		}
		candidates = embeddingCandidates
	}

	limits := plans.For(user.Plan)
	userPlatformConsumed := false
	userPlatformDenied := false
	insufficientBalance := false
	walletHeld := false
	heldMicro := int64(0)
	// quotaLimit names the platform limit that denied the request (e.g.
	// "RPM: 10 requests/min on the free plan"), surfaced to the client so a
	// quota rejection never reads as a generic failure.
	quotaLimit := ""

	// Any error path that never produced an Outcome must release the hold so
	// the user is not charged for a failed request.
	defer func() {
		if outcome == nil && (walletHeld || heldMicro > 0) {
			bg, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			if err := g.releaseHoldRetry(bg, requestID); err != nil {
				g.reportBillingError("release_hold_deferred", requestID, err)
			}
			cancel()
		}
	}()
	for _, cand := range candidates {
		if ctx.Err() != nil {
			return nil, attempts, ctx.Err()
		}
		if userPlatformDenied {
			attempts = append(attempts, attemptOf(cand, "platform_quota_exceeded"))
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
		promptEst := 0
		if emb != nil {
			promptEst = EstimateEmbeddingsTokens(emb.Input)
		} else {
			promptEst = EstimatePromptTokens(chat)
		}
		reserve := promptEst + 512
		if emb != nil {
			reserve = promptEst + 64
		} else if chat.MaxTokens != nil && *chat.MaxTokens > 0 {
			reserve = promptEst + *chat.MaxTokens
		}

		// The user's platform quota is consumed once per request, before the
		// first upstream API key is tried. The quota is a chain of checks
		// (RPM → RPD → TPM → TPD); record which link denied the request so
		// the client sees the real reason instead of a generic rejection.
		if !userPlatformConsumed {
			namedOK := func(ok bool, limit string) bool {
				if !ok && quotaLimit == "" {
					quotaLimit = limit
				}
				return ok
			}
			ok, err := g.store.ConsumeUserPlatformRequest(ctx, user.ID, "minute", minuteStart, limits.PlatformRPM)
			if err != nil {
				return nil, attempts, err
			}
			ok = namedOK(ok, fmt.Sprintf("RPM: %d requests/min on the %s plan", limits.PlatformRPM, user.Plan))
			if ok {
				ok, err = g.store.ConsumeUserPlatformRequest(ctx, user.ID, "day", dayStart, limits.PlatformRPD)
				if err != nil {
					return nil, attempts, err
				}
				ok = namedOK(ok, fmt.Sprintf("RPD: %d requests/day on the %s plan", limits.PlatformRPD, user.Plan))
			}
			if ok && limits.PlatformTPM > 0 {
				ok, err = g.store.ReserveUserPlatformTokens(ctx, user.ID, "minute", minuteStart, limits.PlatformTPM, reserve)
				if err != nil {
					return nil, attempts, err
				}
				ok = namedOK(ok, fmt.Sprintf("TPM: %d tokens/min on the %s plan", limits.PlatformTPM, user.Plan))
			}
			if ok && limits.PlatformTPD > 0 {
				ok, err = g.store.ReserveUserPlatformTokens(ctx, user.ID, "day", dayStart, limits.PlatformTPD, reserve)
				if err != nil {
					return nil, attempts, err
				}
				ok = namedOK(ok, fmt.Sprintf("TPD: %d tokens/day on the %s plan", limits.PlatformTPD, user.Plan))
			}
			if !ok {
				userPlatformDenied = true
				attempts = append(attempts, attemptOf(cand, "platform_quota_exceeded"))
				continue
			}
			userPlatformConsumed = true
		}

		// Per-key upstream quota windows.
		{
			ok, err := g.store.ConsumePlatformRequest(ctx, cand.UpstreamAPIKey.ID, cand.Model.ModelID, "minute", minuteStart, q.RPM)
			if err != nil {
				return nil, attempts, err
			}
			if ok {
				ok, err = g.store.ConsumePlatformRequest(ctx, cand.UpstreamAPIKey.ID, cand.Model.ModelID, "day", dayStart, q.RPD)
				if err != nil {
					return nil, attempts, err
				}
			}
			if !ok {
				attempts = append(attempts, attemptOf(cand, "rpm_exhausted"))
				continue
			}
			if q.TPM > 0 {
				ok, err = g.store.ReservePlatformTokens(ctx, cand.UpstreamAPIKey.ID, cand.Model.ModelID, "minute", minuteStart, q.TPM, reserve)
				if err != nil {
					return nil, attempts, err
				}
				if !ok {
					attempts = append(attempts, attemptOf(cand, "tpm_exhausted"))
					continue
				}
			}
			if q.TPD > 0 {
				ok, err = g.store.ReservePlatformTokens(ctx, cand.UpstreamAPIKey.ID, cand.Model.ModelID, "day", dayStart, q.TPD, reserve)
				if err != nil {
					return nil, attempts, err
				}
				if !ok {
					attempts = append(attempts, attemptOf(cand, "tpd_exhausted"))
					continue
				}
			}
		}

		apiKey, err := g.decryptUpstreamAPIKey(cand.UpstreamAPIKey)
		if err != nil {
			_ = g.store.UpdateUpstreamAPIKeyStatus(ctx, cand.UpstreamAPIKey.ID, "invalid", "decrypt_failed")
			g.cooldown.Set(key, 10*time.Minute)
			attempts = append(attempts, attemptOf(cand, "key_decrypt_failed"))
			continue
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

		// Declarative per-model adaptations (temperature whitelist etc.) run
		// right before the upstream call; the caller sees each rewrite through
		// Outcome.QuirkNotes instead of finding out from an upstream 400.
		// Embeddings requests carry no sampling parameters, so quirks are
		// skipped for them.
		candRaw, candChat, quirkNotes := raw, chat, []string(nil)
		if emb == nil {
			candRaw, candChat, quirkNotes = applyModelQuirks(raw, chat, cand.Model.Quirks)
		}

		upReq := upstream.Request{
			Provider: cand.Provider,
			Model:    cand.Model,
			APIKey:   apiKey,
			RawBody:  candRaw,
			Chat:     candChat,
			Stream:   candChat.Stream && emb == nil,
		}

		var embedder upstream.EmbeddingAdapter
		if emb != nil {
			var ok bool
			embedder, ok = adapter.(upstream.EmbeddingAdapter)
			if !ok {
				attempts = append(attempts, attemptOf(cand, "embeddings_unsupported"))
				continue
			}
		}

		// Reconcile the wallet hold to THIS candidate's pricing immediately
		// before calling upstream. Failover across free/paid tiers therefore
		// always holds for paid candidates and releases holds for free ones.
		// Insufficient balance only skips this candidate so cheaper or free
		// fallback candidates remain reachable.
		holdMaxTokens := maxTokensOf(chat)
		if emb != nil {
			holdMaxTokens = 0
		}
		wantHold := int64(0)
		if !cand.Pricing.Free() {
			wantHold = cand.Pricing.HoldMicro(int64(promptEst), holdMaxTokens)
			if wantHold <= 0 {
				wantHold = 1
			}
		}
		if wantHold != heldMicro {
			okHold, err := g.store.AdjustWalletHold(ctx, requestID, user.ID, wantHold)
			if err != nil {
				return nil, attempts, err
			}
			if !okHold {
				insufficientBalance = true
				attempts = append(attempts, attemptOf(cand, "insufficient_balance"))
				continue
			}
			heldMicro = wantHold
			walletHeld = wantHold > 0
		}

		var resp *upstream.Response
		var callErr error
		if emb != nil {
			callCtx, cancel := context.WithTimeout(ctx, g.upstreamTimeout)
			resp, callErr = embedder.Embeddings(callCtx, g.egress.Client(), upReq)
			cancel()
		} else if chat.Stream {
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
					_ = g.store.UpdateUpstreamAPIKeyStatus(ctx, cand.UpstreamAPIKey.ID, "invalid", fmt.Sprintf("http_%d", he.StatusCode))
					g.cooldown.Set(key, 10*time.Minute)
					g.recordFailure(user, token, cand, requestID, promptEst, latency, "invalid_key", fmt.Sprintf("http_%d", he.StatusCode))
					g.fireAlert(alerts.RuleUpstreamKeyInvalid, "critical",
						fmt.Sprintf("upstream API key %s (%s) on channel %s was rejected with HTTP %d and marked invalid",
							cand.UpstreamAPIKey.KeyHint, cand.UpstreamAPIKey.Label, cand.Provider.ID, he.StatusCode),
						map[string]string{
							"provider":    cand.Provider.ID,
							"key_id":      cand.UpstreamAPIKey.ID.String(),
							"http_status": strconv.Itoa(he.StatusCode),
						}, time.Hour)
					attempts = append(attempts, upstreamAttempt(cand, "invalid_key", latency, sanitizeUpstreamMessage(he.Body)))
					continue
				case he.StatusCode == http.StatusTooManyRequests:
					_ = g.store.UpdateUpstreamAPIKeyStatus(ctx, cand.UpstreamAPIKey.ID, "rate_limited", "http_429")
					g.cooldown.Set(key, 60*time.Second)
					g.recordFailure(user, token, cand, requestID, promptEst, latency, "rate_limited", "http_429")
					attempts = append(attempts, upstreamAttempt(cand, "rate_limited", latency, sanitizeUpstreamMessage(he.Body)))
					continue
				case he.StatusCode >= 500:
					g.cooldown.Set(key, 20*time.Second)
					g.recordFailure(user, token, cand, requestID, promptEst, latency, "upstream_error", fmt.Sprintf("http_%d", he.StatusCode))
					attempts = append(attempts, upstreamAttempt(cand, "upstream_error", latency, sanitizeUpstreamMessage(he.Body)))
					continue
				case he.StatusCode == http.StatusNotFound:
					g.cooldown.Set(key, 5*time.Minute)
					g.recordFailure(user, token, cand, requestID, promptEst, latency, "upstream_error", "http_404")
					attempts = append(attempts, upstreamAttempt(cand, "upstream_404", latency, sanitizeUpstreamMessage(he.Body)))
					continue
				default:
					g.recordFailure(user, token, cand, requestID, promptEst, latency, "upstream_bad_request", fmt.Sprintf("http_%d", he.StatusCode))
					return nil, attempts, &Error{
						Status:   http.StatusBadRequest,
						Code:     "upstream_bad_request",
						Message:  sanitizeUpstreamMessage(he.Body),
						Attempts: []Attempt{upstreamAttempt(cand, "upstream_bad_request", latency, sanitizeUpstreamMessage(he.Body))},
					}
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
			attempts = append(attempts, upstreamAttempt(cand, code, latency, redactUpstreamSecrets(callErr.Error())))
			continue
		}

		keyID := cand.UpstreamAPIKey.ID
		upstreamAPIKeyID := &keyID
		bg, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = g.store.TouchUpstreamAPIKeyUsed(bg, keyID)
		cancel()

		return &Outcome{
			Response:         resp,
			Candidate:        cand,
			RequestID:        requestID,
			Started:          started,
			MinuteStart:      minuteStart,
			DayStart:         dayStart,
			PromptEstimate:   promptEst,
			Attempts:         attempts,
			UpstreamAPIKeyID: upstreamAPIKeyID,
			Pricing:          cand.Pricing,
			HoldMicro:        heldMicro,
			WalletHeld:       walletHeld,
			QuirkNotes:       quirkNotes,
		}, attempts, nil
	}

	if insufficientBalance {
		g.fireAlert(alerts.RuleQuotaExhausted, "warning",
			fmt.Sprintf("wallet balance exhausted for user %d (%s) while requesting model %s", user.ID, user.Email, requestedModel),
			map[string]string{"kind": "wallet", "user_id": strconv.FormatInt(user.ID, 10)}, 15*time.Minute)
		return nil, attempts, &Error{
			Status:   http.StatusPaymentRequired,
			Code:     "insufficient_balance",
			Message:  "insufficient wallet balance for this paid model; top up in the console or pick a free model",
			Attempts: attempts,
		}
	}
	if userPlatformDenied {
		detail := quotaLimit
		if detail == "" {
			detail = "plan does not allow platform usage"
		}
		g.fireAlert(alerts.RuleQuotaExhausted, "warning",
			fmt.Sprintf("platform quota exhausted for user %d (%s): %s", user.ID, user.Email, detail),
			map[string]string{"kind": "platform", "user_id": strconv.FormatInt(user.ID, 10)}, 15*time.Minute)
		return nil, attempts, &Error{
			Status:   http.StatusTooManyRequests,
			Code:     "platform_quota_exceeded",
			Message:  "platform quota reached: " + detail + "; upgrade your plan or wait for the window to reset",
			Detail:   detail,
			Attempts: attempts,
		}
	}
	// Per-key upstream quota exhaustion: every candidate was skipped because
	// its RPM/RPD/TPM/TPD window is full.
	if len(attempts) > 0 {
		quotaDenied := true
		provider := ""
		modelID := ""
		for _, a := range attempts {
			if a.ErrorCode != "rpm_exhausted" && a.ErrorCode != "tpm_exhausted" && a.ErrorCode != "tpd_exhausted" && a.ErrorCode != "platform_quota_exceeded" {
				quotaDenied = false
				break
			}
			if provider == "" {
				provider, modelID = a.ProviderID, a.ModelID
			}
		}
		if quotaDenied {
			g.fireAlert(alerts.RuleQuotaExhausted, "warning",
				fmt.Sprintf("upstream API key quota exhausted for channel %s model %s", provider, modelID),
				map[string]string{"kind": "upstream_key", "provider": provider, "model": modelID}, 10*time.Minute)
		}
	}
	return nil, attempts, &Error{
		Status:   http.StatusTooManyRequests,
		Code:     "all_candidates_exhausted",
		Message:  "no eligible upstream API key could serve this model; see the attempts array for each candidate's real failure",
		Attempts: attempts,
	}
}

// Finish records the final usage of a successful request. It uses its own
// context so a disconnected client still gets accurate accounting. Wallet
// settlement/release and usage persistence are retried and surfaced through
// logs, metrics and the returned error instead of being silently dropped.
func (g *Gateway) Finish(user store.User, token store.APIToken, o *Outcome, usage upstream.Usage, status, errCode string) error {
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
	bg, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	modelKey := o.Candidate.Model.ModelID
	if o.UpstreamAPIKeyID != nil {
		for _, window := range []string{"minute", "day"} {
			start := o.MinuteStart
			if window == "day" {
				start = o.DayStart
			}
			if err := g.store.AddPlatformOutputTokens(bg, *o.UpstreamAPIKeyID, modelKey, window, start, usage.CompletionTokens); err != nil {
				g.logQuotaError("platform_output_tokens", o.RequestID, err)
			}
			if err := g.store.AddUserPlatformOutputTokens(bg, user.ID, window, start, usage.CompletionTokens); err != nil {
				g.logQuotaError("user_output_tokens", o.RequestID, err)
			}
		}
	}

	// Billing: paid models settle against the wallet hold; free models (all
	// four prices zero) never charge the wallet and release any leftover hold
	// from a previously attempted paid candidate.
	var costMicro int64
	var retErr error
	discountBps := o.Pricing.DiscountBps
	if discountBps <= 0 {
		discountBps = 10000
	}
	modelID := o.Candidate.Model.ID
	modelIDPtr := &modelID
	inPrice := o.Pricing.InputPriceMicro
	outPrice := o.Pricing.OutputPriceMicro
	cacheReadPrice := o.Pricing.CacheReadPriceMicro
	cacheWritePrice := o.Pricing.CacheWritePriceMicro
	if o.Pricing.Free() {
		if err := g.releaseHoldRetry(bg, o.RequestID); err != nil {
			g.reportBillingError("release_hold", o.RequestID, err)
			retErr = errors.Join(retErr, err)
		}
	} else {
		costMicro = o.Pricing.CostMicroWithCache(
			int64(usage.PromptTokens), int64(usage.CacheReadTokens), int64(usage.CacheWriteTokens), int64(usage.CompletionTokens))
		if status != "ok" && !hadUsage {
			// Upstream failed or the client went away before any usage
			// was reported: release the hold in full, no charge.
			costMicro = 0
			if err := g.releaseHoldRetry(bg, o.RequestID); err != nil {
				g.reportBillingError("release_hold", o.RequestID, err)
				retErr = errors.Join(retErr, err)
			}
		} else {
			err := g.billingRetry(bg, func(ctx context.Context) error {
				err := g.store.SettleWallet(ctx, o.RequestID, user.ID, costMicro, modelID)
				if errors.Is(err, store.ErrNotFound) {
					// Either a previous attempt committed (idempotent guard in
					// ChargeWallet catches that) or the hold was lost; charge
					// directly so a successful paid call is never free.
					_, err = g.store.ChargeWallet(ctx, o.RequestID, user.ID, costMicro, modelID)
				}
				return err
			})
			if err != nil {
				g.reportBillingError("settle_wallet", o.RequestID, err)
				retErr = errors.Join(retErr, err)
			}
		}
	}
	o.CostMicro = costMicro
	o.DiscountBps = discountBps

	providerID := o.Candidate.Provider.ID
	metrics.Default.Inc("freetoken_usage_events_total", map[string]string{"provider": providerID, "model": modelKey, "status": status})
	metrics.Default.Add("freetoken_tokens_total", float64(usage.PromptTokens), map[string]string{"provider": providerID, "model": modelKey, "kind": "input"})
	metrics.Default.Add("freetoken_tokens_total", float64(usage.CompletionTokens), map[string]string{"provider": providerID, "model": modelKey, "kind": "output"})
	if costMicro > 0 {
		metrics.Default.Add("freetoken_cost_micro_total", float64(costMicro), map[string]string{"provider": providerID, "model": modelKey})
	}
	if status != "ok" {
		metrics.Default.Inc("freetoken_upstream_errors_total", map[string]string{"provider": providerID, "code": errCodeOrStatus(errCode, status)})
	}

	tokenID := token.ID
	evt := store.UsageEvent{
		UserID:               user.ID,
		APITokenID:           &tokenID,
		UpstreamAPIKeyID:     o.UpstreamAPIKeyID,
		ProviderID:           o.Candidate.Provider.ID,
		ModelID:              modelKey,
		RequestID:            o.RequestID,
		InputTokens:          usage.PromptTokens,
		OutputTokens:         usage.CompletionTokens,
		LatencyMS:            int(g.now().Sub(o.Started).Milliseconds()),
		Status:               status,
		ErrorCode:            errCode,
		CatalogModelID:       modelIDPtr,
		CostMicro:            costMicro,
		DiscountBps:          discountBps,
		InputPriceMicro:      inPrice,
		OutputPriceMicro:     outPrice,
		CacheReadTokens:      usage.CacheReadTokens,
		CacheWriteTokens:     usage.CacheWriteTokens,
		CacheReadPriceMicro:  cacheReadPrice,
		CacheWritePriceMicro: cacheWritePrice,
	}
	if err := g.billingRetry(bg, func(ctx context.Context) error {
		return g.store.InsertUsageEvent(ctx, evt)
	}); err != nil {
		g.reportBillingError("insert_usage_event", o.RequestID, err)
		retErr = errors.Join(retErr, err)
	}
	return retErr
}

// billingRetry runs a wallet/usage DB operation up to 3 times with a short
// linear backoff. Callers are responsible for making fn safe to re-run.
func (g *Gateway) billingRetry(ctx context.Context, fn func(context.Context) error) error {
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		err = fn(ctx)
		if err == nil {
			return nil
		}
		if attempt < 3 {
			t := time.NewTimer(time.Duration(attempt) * 50 * time.Millisecond)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
			}
		}
	}
	return err
}

func (g *Gateway) releaseHoldRetry(ctx context.Context, requestID uuid.UUID) error {
	return g.billingRetry(ctx, func(ctx context.Context) error {
		err := g.store.ReleaseHold(ctx, requestID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	})
}

func (g *Gateway) reportBillingError(op string, requestID uuid.UUID, err error) {
	logger := g.logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Error("billing operation failed after retries", "op", op, "request_id", requestID.String(), "error", err)
	metrics.Default.Inc("freetoken_billing_errors_total", map[string]string{"op": op})
}

func (g *Gateway) logQuotaError(op string, requestID uuid.UUID, err error) {
	logger := g.logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Warn("post-request quota accounting failed", "op", op, "request_id", requestID.String(), "error", err)
}

func (g *Gateway) recordFailure(user store.User, token store.APIToken, cand Candidate, requestID uuid.UUID, promptEst, latency int, status, errCode string) {
	bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tokenID := token.ID
	var upstreamAPIKeyPtr *uuid.UUID
	if cand.UpstreamAPIKey != nil {
		id := cand.UpstreamAPIKey.ID
		upstreamAPIKeyPtr = &id
	}
	evt := store.UsageEvent{
		UserID:           user.ID,
		APITokenID:       &tokenID,
		UpstreamAPIKeyID: upstreamAPIKeyPtr,
		ProviderID:       cand.Provider.ID,
		ModelID:          cand.Model.ModelID,
		RequestID:        requestID,
		InputTokens:      promptEst,
		OutputTokens:     0,
		LatencyMS:        latency,
		Status:           status,
		ErrorCode:        errCode,
	}
	if err := g.billingRetry(bg, func(ctx context.Context) error {
		return g.store.InsertUsageEvent(ctx, evt)
	}); err != nil {
		g.reportBillingError("record_failure_event", requestID, err)
	}
	metrics.Default.Inc("freetoken_usage_events_total", map[string]string{"provider": cand.Provider.ID, "model": cand.Model.ModelID, "status": status})
	metrics.Default.Inc("freetoken_upstream_errors_total", map[string]string{"provider": cand.Provider.ID, "code": errCodeOrStatus(errCode, status)})
}

func errCodeOrStatus(errCode, status string) string {
	if errCode != "" {
		return errCode
	}
	return status
}

// decryptUpstreamAPIKey decrypts a platform-held upstream key (KEK-derived
// platform sub-key).
func (g *Gateway) decryptUpstreamAPIKey(k *store.UpstreamAPIKey) (string, error) {
	return g.vault.DecryptUpstreamAPIKey(k.ID.String(), k.ProviderID, k.KeyNonce, k.KeyCiphertext)
}

// TestUpstreamAPIKey probes the provider's /models endpoint with a upstream API key
// and updates the key status.
func (g *Gateway) TestUpstreamAPIKey(ctx context.Context, key store.UpstreamAPIKey) (string, string) {
	apiKey, err := g.decryptUpstreamAPIKey(&key)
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
		_ = g.store.UpdateUpstreamAPIKeyStatus(ctx, key.ID, key.Status, "unreachable")
		return key.Status, "unreachable"
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		_ = g.store.UpdateUpstreamAPIKeyStatus(ctx, key.ID, "ok", "")
		return "ok", ""
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		detail := upstreamErrorDetail(resp.StatusCode, body)
		_ = g.store.UpdateUpstreamAPIKeyStatus(ctx, key.ID, "invalid", detail)
		return "invalid", detail
	default:
		detail := upstreamErrorDetail(resp.StatusCode, body)
		_ = g.store.UpdateUpstreamAPIKeyStatus(ctx, key.ID, key.Status, detail)
		return key.Status, detail
	}
}

// upstreamErrorDetail turns an upstream error response into a short,
// non-secret diagnostic string such as `http_403: Not authenticated` or
// `http_403: error code: 1009`. Upstream keys never appear in error bodies,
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

// checkProviderURL enforces the outbound policy for a routing provider: the
// provider base URL must be on the global hostname allowlist and goes through
// the transport dialer's private/metadata IP blocking.
func (g *Gateway) checkProviderURL(p catalog.Provider) error {
	return g.egress.CheckURL(p.BaseURL)
}

// ValidateProviderBaseURL validates an administrator-supplied provider base
// URL (HTTPS, no embedded credentials, no query).
func (g *Gateway) ValidateProviderBaseURL(raw string) (string, error) {
	base, _, err := g.egress.ValidateCustomBaseURL(raw)
	return base, err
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

// probeImageURL is a 1x1 red PNG data URI used for the vision probe.
const probeImageURL = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR42mP8z8AAAwAC/AF+9I6CAAAAAElFTkSuQmCC"

// ProbeCheck is one capability probe result.
type ProbeCheck struct {
	OK        bool   `json:"ok"`
	Detail    string `json:"detail,omitempty"`
	LatencyMs int    `json:"latency_ms,omitempty"`
}

// ProbeReport is a live capability probe of one model: three micro requests
// (plain chat, chat + tools, chat + image) sent to the real upstream through
// the normal candidate path. It never bills the wallet or consumes quota.
type ProbeReport struct {
	Chat      ProbeCheck      `json:"chat"`
	Tools     ProbeCheck      `json:"tools"`
	Vision    ProbeCheck      `json:"vision"`
	Suggested map[string]bool `json:"suggested,omitempty"`
}

// ProbeModel live-tests the capabilities of one model against its channel's
// upstream API key pool. The chat probe picks the first usable key; tools and
// vision probes run on the same key so the report reflects one concrete route.
func (g *Gateway) ProbeModel(ctx context.Context, modelID int64) (*ProbeReport, error) {
	m, err := g.store.GetModelByID(ctx, modelID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, &Error{Status: http.StatusNotFound, Code: "model_not_found", Message: "model not found"}
		}
		return nil, err
	}
	providers, err := g.store.ListProviders(ctx)
	if err != nil {
		return nil, err
	}
	var provider *catalog.Provider
	for i := range providers {
		if providers[i].ID == m.ProviderID {
			provider = &providers[i]
			break
		}
	}
	if provider == nil {
		return nil, &Error{Status: http.StatusNotFound, Code: "provider_not_found", Message: "channel not found: " + m.ProviderID}
	}
	adapter := g.adapters[provider.Protocol]
	if adapter == nil {
		return nil, &Error{Status: http.StatusBadRequest, Code: "protocol_unsupported", Message: "protocol not supported: " + provider.Protocol}
	}
	if err := g.checkProviderURL(*provider); err != nil {
		return nil, &Error{Status: http.StatusBadRequest, Code: "egress_blocked", Message: err.Error()}
	}
	keys, err := g.store.ListUsableUpstreamAPIKeys(ctx, m.ProviderID)
	if err != nil {
		return nil, err
	}
	// Only keys whose model_filter permits this model can serve it; probe with
	// those so the report reflects the route a caller would actually take.
	usable := make([]store.UpstreamAPIKey, 0, len(keys))
	for i := range keys {
		if KeyMatchesModel(keys[i].ModelFilter, m.ModelID) {
			usable = append(usable, keys[i])
		}
	}
	if len(keys) == 0 {
		return nil, &Error{Status: http.StatusBadRequest, Code: "no_keys", Message: "channel has no enabled upstream API key; add one first"}
	}
	if len(usable) == 0 {
		return nil, &Error{Status: http.StatusBadRequest, Code: "no_keys",
			Message: fmt.Sprintf("no enabled upstream API key is scoped to serve %s (check the key model_filter on the channel)", m.QualifiedID())}
	}

	rep := &ProbeReport{}
	var workingKey string
	for i := range usable {
		plain, derr := g.decryptUpstreamAPIKey(&usable[i])
		if derr != nil {
			continue
		}
		chk := g.probeCall(ctx, adapter, provider, m, plain, "chat")
		if chk.OK {
			workingKey = plain
			rep.Chat = chk
			break
		}
		rep.Chat = chk
	}
	if workingKey == "" {
		return rep, nil
	}
	rep.Tools = g.probeCall(ctx, adapter, provider, m, workingKey, "tools")
	rep.Vision = g.probeCall(ctx, adapter, provider, m, workingKey, "vision")
	rep.Suggested = map[string]bool{
		"chat":      rep.Chat.OK,
		"tools":     rep.Tools.OK,
		"vision":    rep.Vision.OK,
		"embedding": false,
	}
	return rep, nil
}

// probeCall sends one micro chat request for the given probe kind through the
// normal adapter path (non-streaming), reporting upstream errors verbatim.
func (g *Gateway) probeCall(ctx context.Context, adapter upstream.Adapter, provider *catalog.Provider, m catalog.Model, apiKey, kind string) ProbeCheck {
	start := g.now()
	body := map[string]any{
		"model":      m.ModelID,
		"messages":   []any{map[string]any{"role": "user", "content": "ping"}},
		"max_tokens": 256,
	}
	switch kind {
	case "tools":
		body["tools"] = []any{map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        "ping",
				"description": "returns pong",
				"parameters":  map[string]any{"type": "object", "properties": map[string]any{}},
			},
		}}
	case "vision":
		body["messages"] = []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "what color is this image? answer with one word"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": probeImageURL}},
		}}}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return ProbeCheck{OK: false, Detail: err.Error()}
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		return ProbeCheck{OK: false, Detail: err.Error()}
	}
	rawMap["stream"] = json.RawMessage("false")
	chat := upstream.ChatRequest{}
	if err := json.Unmarshal(raw, &chat); err != nil {
		return ProbeCheck{OK: false, Detail: err.Error()}
	}
	chat.Stream = false

	callCtx, cancel := context.WithTimeout(ctx, g.upstreamTimeout)
	defer cancel()
	resp, err := adapter.Chat(callCtx, g.egress.Client(), upstream.Request{
		Provider: *provider,
		Model:    m,
		APIKey:   apiKey,
		RawBody:  rawMap,
		Chat:     chat,
		Stream:   false,
	})
	latency := int(g.now().Sub(start).Milliseconds())
	if err != nil {
		detail := err.Error()
		var he *upstream.HTTPError
		if errors.As(err, &he) && he.Body != "" {
			detail = sanitizeUpstreamMessage(he.Body)
		}
		return ProbeCheck{OK: false, Detail: detail, LatencyMs: latency}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	return ProbeCheck{OK: true, LatencyMs: latency}
}

// DiscoveredModel is one model reported by an upstream /models endpoint. Free
// is set when the endpoint exposes pricing (for example OpenRouter's
// pricing.prompt / pricing.completion): true when the upstream charges
// nothing, false when it charges. Tools/Vision are prefilled from upstream
// metadata when available (OpenRouter's supported_parameters and
// architecture.modality); nil means the endpoint does not say, in which case
// the capability probe should decide. They are omitted when the endpoint only
// returns model ids.
type DiscoveredModel struct {
	ID     string `json:"id"`
	Free   *bool  `json:"free,omitempty"`
	Tools  *bool  `json:"tools,omitempty"`
	Vision *bool  `json:"vision,omitempty"`
}

// DiscoverModels calls GET {baseURL}/models with the given key and returns the
// models advertised by an OpenAI-compatible endpoint, with an optional
// free/paid hint when the endpoint exposes pricing. It uses the guarded egress
// client: HTTPS only (plain HTTP only in development allow-private mode),
// private/metadata IPs blocked by the dialer, and redirects are not followed.
func (g *Gateway) DiscoverModels(ctx context.Context, rawBaseURL, apiKey string) ([]DiscoveredModel, error) {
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
	// Aggregators such as OpenRouter return rich /models payloads (pricing,
	// context, descriptions) that easily exceed 1 MiB, so allow 4 MiB.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := upstreamErrorDetail(resp.StatusCode, body)
		return nil, &Error{Status: http.StatusBadRequest, Code: "discovery_failed", Message: "endpoint returned " + detail}
	}
	var payload struct {
		Data   []json.RawMessage `json:"data"`
		Models []json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, &Error{Status: http.StatusBadRequest, Code: "discovery_failed", Message: "endpoint did not return an OpenAI-compatible model list"}
	}
	entries := make([]DiscoveredModel, 0, len(payload.Data)+len(payload.Models))
	for _, raw := range payload.Data {
		if m, ok := parseDiscoveredModel(raw, false); ok {
			entries = append(entries, m)
		}
	}
	for _, raw := range payload.Models {
		if m, ok := parseDiscoveredModel(raw, true); ok {
			entries = append(entries, m)
		}
	}
	models := normalizeDiscoveredModels(entries)
	if len(models) == 0 {
		return nil, &Error{Status: http.StatusBadRequest, Code: "discovery_failed", Message: "endpoint returned no models; enter the model names manually"}
	}
	return models, nil
}

// parseDiscoveredModel decodes one entry of a /models payload. allowString is
// set for the `models` array used by Gemini, whose entries may be plain names.
func parseDiscoveredModel(raw json.RawMessage, allowString bool) (DiscoveredModel, bool) {
	if allowString {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			id := strings.TrimSpace(s)
			if id == "" || utf8.RuneCountInString(id) > 200 {
				return DiscoveredModel{}, false
			}
			return DiscoveredModel{ID: id, Free: suffixFree(id)}, true
		}
	}
	var obj struct {
		ID      string          `json:"id"`
		Name    string          `json:"name"`
		Free    *bool           `json:"free"`
		Pricing json.RawMessage `json:"pricing"`
		// OpenRouter-style metadata used to prefill capabilities.
		Architecture json.RawMessage `json:"architecture"`
		Supported    json.RawMessage `json:"supported_parameters"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return DiscoveredModel{}, false
	}
	id := strings.TrimSpace(obj.ID)
	if id == "" {
		id = strings.TrimSpace(obj.Name)
	}
	if id == "" || utf8.RuneCountInString(id) > 200 {
		return DiscoveredModel{}, false
	}
	free := obj.Free
	if f, ok := pricingFree(obj.Pricing); ok {
		v := f
		free = &v
	} else if free == nil {
		free = suffixFree(id)
	}
	tools, vision := capabilityHints(obj.Architecture, obj.Supported)
	return DiscoveredModel{ID: id, Free: free, Tools: tools, Vision: vision}, true
}

// capabilityHints extracts tools/vision hints from OpenRouter-style metadata:
// supported_parameters containing "tools" and an input modality that includes
// images. Both return nil when the metadata is absent.
func capabilityHints(architecture, supported json.RawMessage) (*bool, *bool) {
	var tools, vision *bool
	if len(supported) > 0 {
		var params []string
		if json.Unmarshal(supported, &params) == nil {
			for _, p := range params {
				if strings.EqualFold(p, "tools") {
					t := true
					tools = &t
					break
				}
			}
		}
	}
	if len(architecture) > 0 {
		var arch struct {
			InputModality   string   `json:"input_modality"`
			InputModalities []string `json:"input_modalities"`
		}
		if json.Unmarshal(architecture, &arch) == nil {
			inputs := arch.InputModalities
			if len(inputs) == 0 && arch.InputModality != "" {
				inputs = strings.Split(strings.ToLower(arch.InputModality), ",")
			}
			for _, in := range inputs {
				if strings.Contains(strings.ToLower(in), "image") {
					v := true
					vision = &v
					break
				}
			}
		}
	}
	return tools, vision
}

// suffixFree recognises the OpenRouter-style ":free" model suffix.
func suffixFree(id string) *bool {
	if strings.HasSuffix(strings.ToLower(id), ":free") {
		t := true
		return &t
	}
	return nil
}

// pricingFree reads an upstream pricing object such as OpenRouter's
// {"prompt": "0", "completion": "0"} (USD per token) and reports whether the
// model is free. ok is false when the payload carries no usable pricing.
func pricingFree(raw json.RawMessage) (free, ok bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return false, false
	}
	var pricing map[string]json.RawMessage
	if err := json.Unmarshal(raw, &pricing); err != nil {
		return false, false
	}
	prompt, hasPrompt := priceValue(pricing["prompt"])
	completion, hasCompletion := priceValue(pricing["completion"])
	if hasPrompt || hasCompletion {
		return (!hasPrompt || prompt == 0) && (!hasCompletion || completion == 0), true
	}
	if request, hasRequest := priceValue(pricing["request"]); hasRequest {
		return request == 0, true
	}
	return false, false
}

// priceValue parses a price that may be encoded as a JSON number or a string.
func priceValue(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil {
		return f, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if v, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return v, true
		}
	}
	return 0, false
}

// normalizeDiscoveredModels trims, de-duplicates and bounds discovered models.
// When the same id appears twice, an entry carrying a free/paid or capability
// hint wins.
func normalizeDiscoveredModels(in []DiscoveredModel) []DiscoveredModel {
	seen := make(map[string]int, len(in))
	out := make([]DiscoveredModel, 0, len(in))
	for _, m := range in {
		id := strings.TrimSpace(m.ID)
		if id == "" || utf8.RuneCountInString(id) > 200 {
			continue
		}
		if i, dup := seen[id]; dup {
			if out[i].Free == nil && m.Free != nil {
				out[i].Free = m.Free
			}
			if out[i].Tools == nil && m.Tools != nil {
				out[i].Tools = m.Tools
			}
			if out[i].Vision == nil && m.Vision != nil {
				out[i].Vision = m.Vision
			}
			continue
		}
		seen[id] = len(out)
		out = append(out, DiscoveredModel{ID: id, Free: m.Free, Tools: m.Tools, Vision: m.Vision})
		if len(out) >= 100 {
			break
		}
	}
	return out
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

// EstimateEmbeddingsTokens returns a coarse token estimate for the input
// field of an embeddings request (a string or an array of strings/tokens).
func EstimateEmbeddingsTokens(input json.RawMessage) int {
	text := ""
	var s string
	if err := json.Unmarshal(input, &s); err == nil {
		text = s
	} else {
		var arr []json.RawMessage
		if err := json.Unmarshal(input, &arr); err == nil {
			var b strings.Builder
			for _, item := range arr {
				var is string
				if json.Unmarshal(item, &is) == nil {
					b.WriteString(is)
					continue
				}
				var nums []int
				if json.Unmarshal(item, &nums) == nil {
					b.WriteString(strings.Repeat("t", len(nums)*4))
				}
			}
			text = b.String()
		} else {
			text = string(input)
		}
	}
	runes := utf8.RuneCountInString(text)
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
	body = redactUpstreamSecrets(strings.Join(strings.Fields(body), " "))
	if r := []rune(body); len(r) > 240 {
		body = string(r[:240]) + "…"
	}
	return body
}

var upstreamSecretPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`sk-[A-Za-z0-9_\-]{6,}`), `sk-•••redacted`},
	{regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=\-]{8,}`), `${1}•••redacted`},
	{regexp.MustCompile(`(?i)([?&](?:key|api_key|apikey|token|access_token|client_secret)=)[^&\s"']+`), `${1}•••redacted`},
	{regexp.MustCompile(`(?i)("?(?:api[_-]?key|apikey|access_token|refresh_token|token|secret|client_secret|password)"?\s*[:=]\s*"?)[A-Za-z0-9._~+/=\-]{8,}`), `${1}•••redacted`},
	{regexp.MustCompile(`\b[A-Fa-f0-9]{40,}\b`), `•••redacted`},
}

// redactUpstreamSecrets masks API keys, bearer tokens, query-string keys and
// credential-like fields that an upstream error body or transport error might
// echo back, so end users never receive leaked credentials.
func redactUpstreamSecrets(s string) string {
	for _, p := range upstreamSecretPatterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}

func attemptOf(c Candidate, code string) Attempt {
	at := Attempt{ProviderID: c.Provider.ID, ModelID: c.Model.ModelID, ErrorCode: code}
	if c.UpstreamAPIKey != nil {
		at.Key = c.UpstreamAPIKey.KeyHint
	}
	return at
}

// upstreamAttempt builds an Attempt for a failure observed during the actual
// upstream call, attaching the sanitized upstream response and latency.
func upstreamAttempt(c Candidate, code string, latencyMs int, detail string) Attempt {
	at := attemptOf(c, code)
	at.LatencyMs = latencyMs
	at.Detail = detail
	return at
}

// cooldownKeyFor namespaces the in-memory cooldown by upstream API key and model.
func cooldownKeyFor(c Candidate) string {
	return "pk:" + c.UpstreamAPIKey.ID.String() + "|" + c.Model.ModelID
}

// Cooldown is an in-memory, per-(upstream API key, model) cool-down map. Single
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
