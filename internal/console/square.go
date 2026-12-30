package console

import (
	"errors"
	"net/http"
	"time"

	"github.com/316878750/freetoken/internal/httpx"
	"github.com/316878750/freetoken/internal/plans"
	"github.com/316878750/freetoken/internal/store"
)

// squareModel is one model card on the user-facing model square.
type squareModel struct {
	ID            int64         `json:"id"`
	ProviderID    string        `json:"provider_id"`
	ProviderName  string        `json:"provider_name"`
	ModelKey      string        `json:"model_key"`
	QualifiedID   string        `json:"qualified_id"`
	DisplayName   string        `json:"display_name"`
	Capabilities  any           `json:"capabilities"`
	ContextWindow int           `json:"context_window,omitempty"`
	IsFree        bool          `json:"is_free"`
	GroupID       *int64        `json:"group_id,omitempty"`
	GroupName     string        `json:"group_name,omitempty"`
	Pricing       store.Pricing `json:"pricing"`
	Effective     squarePricing `json:"effective"`
	Sources       []string      `json:"sources"`
	Balance       string        `json:"balance_state"` // ok | insufficient | free
}

type squarePricing struct {
	InputPriceMicro          int64  `json:"input_price_micro"`
	OutputPriceMicro         int64  `json:"output_price_micro"`
	CacheReadPriceMicro      int64  `json:"cache_read_price_micro"`
	CacheWritePriceMicro     int64  `json:"cache_write_price_micro"`
	EffectiveInputMicro      int64  `json:"effective_input_micro"`
	EffectiveOutputMicro     int64  `json:"effective_output_micro"`
	EffectiveCacheReadMicro  int64  `json:"effective_cache_read_micro"`
	EffectiveCacheWriteMicro int64  `json:"effective_cache_write_micro"`
	DiscountBps              int    `json:"discount_bps"`
	DiscountSource           string `json:"discount_source"`
	Free                     bool   `json:"free"`
}

// handleSquare returns the model square: every enabled model with the user's
// effective pricing, discount source and the routes available to them.
func (s *Server) handleSquare(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	providers, err := s.store.ListProviders(r.Context())
	if err != nil {
		s.logger.Error("square: list providers", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	providerByID := make(map[string]string, len(providers))
	providerEnabled := make(map[string]bool, len(providers))
	for _, p := range providers {
		if p.TosStatus == "forbidden" {
			continue
		}
		providerByID[p.ID] = p.Name
		providerEnabled[p.ID] = p.Enabled
	}
	models, err := s.store.ListModels(r.Context())
	if err != nil {
		s.logger.Error("square: list models", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	creds, err := s.store.ListCredentials(r.Context(), u.ID)
	if err != nil {
		s.logger.Error("square: list credentials", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	byok := make(map[string]bool)
	if s.gateway.BYOKEnabled() {
		for _, c := range creds {
			if c.Enabled && c.Status != "invalid" && c.Status != "revoked" && c.EndpointID == nil {
				byok[c.ProviderID] = true
			}
		}
	}
	platformProviders := make(map[string]bool)
	if s.gateway.PlatformPoolEnabled() && plans.For(u.Plan).PlatformAllowed() {
		pids, err := s.store.ListPlatformProviderIDs(r.Context())
		if err != nil {
			s.logger.Error("square: platform providers", "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		for _, pid := range pids {
			platformProviders[pid] = true
		}
	}
	groups, err := s.store.ListModelGroups(r.Context())
	if err != nil {
		s.logger.Error("square: list groups", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	groupName := make(map[int64]string, len(groups))
	groupOut := make([]store.ModelGroup, 0, len(groups))
	for _, g := range groups {
		groupName[g.ID] = g.Name
		if g.Enabled {
			groupOut = append(groupOut, g)
		}
	}

	wallet, err := s.store.GetWallet(r.Context(), u.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.logger.Error("square: get wallet", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	out := make([]squareModel, 0, len(models))
	for _, m := range models {
		name, ok := providerByID[m.ProviderID]
		if !ok || !providerEnabled[m.ProviderID] {
			continue
		}
		pricing, err := s.store.ResolvePricing(r.Context(), u.ID, m.ID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			s.logger.Error("square: resolve pricing", "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		sources := make([]string, 0, 2)
		if byok[m.ProviderID] {
			sources = append(sources, "byok")
		}
		canPlatform := s.gateway.PlatformPoolEnabled() && plans.For(u.Plan).PlatformAllowed() && m.PlatformServable && platformProviders[m.ProviderID] && m.Enabled
		if canPlatform {
			sources = append(sources, "platform")
		}
		balanceState := "free"
		if canPlatform && !pricing.Free() && wallet.BalanceMicro < pricing.HoldMicro(0, 0) {
			balanceState = "insufficient"
		} else if canPlatform {
			balanceState = "ok"
		}
		if len(sources) == 0 {
			continue
		}
		item := squareModel{
			ID:            m.ID,
			ProviderID:    m.ProviderID,
			ProviderName:  name,
			ModelKey:      m.ModelKey,
			QualifiedID:   m.QualifiedID(),
			DisplayName:   m.DisplayName,
			Capabilities:  m.Capabilities,
			ContextWindow: m.ContextWindow,
			IsFree:        m.IsFree,
			GroupID:       m.GroupID,
			Pricing:       pricing,
			Effective: squarePricing{
				InputPriceMicro:          pricing.InputPriceMicro,
				OutputPriceMicro:         pricing.OutputPriceMicro,
				CacheReadPriceMicro:      pricing.CacheReadPriceMicro,
				CacheWritePriceMicro:     pricing.CacheWritePriceMicro,
				EffectiveInputMicro:      pricing.EffectiveInputMicro(),
				EffectiveOutputMicro:     pricing.EffectiveOutputMicro(),
				EffectiveCacheReadMicro:  pricing.EffectiveCacheReadMicro(),
				EffectiveCacheWriteMicro: pricing.EffectiveCacheWriteMicro(),
				DiscountBps:              pricing.DiscountBps,
				DiscountSource:           pricing.DiscountSource,
				Free:                     pricing.Free(),
			},
			Sources: sources,
			Balance: balanceState,
		}
		if m.GroupID != nil {
			item.GroupName = groupName[*m.GroupID]
		}
		out = append(out, item)
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"models":        out,
		"groups":        groupOut,
		"wallet":        walletView(wallet, 0),
		"platform_pool": s.gateway.PlatformPoolEnabled(),
		"plan":          u.Plan,
		"platform_limits": map[string]int{
			"rpm": plans.For(u.Plan).PlatformRPM,
			"rpd": plans.For(u.Plan).PlatformRPD,
			"tpm": plans.For(u.Plan).PlatformTPM,
			"tpd": plans.For(u.Plan).PlatformTPD,
		},
	})
}

// walletSummary is the user-facing wallet shape (micro-CNY integers).
type walletSummary struct {
	BalanceMicro        int64      `json:"balance_micro"`
	TotalRechargedMicro int64      `json:"total_recharged_micro"`
	TotalSpentMicro     int64      `json:"total_spent_micro"`
	TodaySpentMicro     int64      `json:"today_spent_micro"`
	UpdatedAt           *time.Time `json:"updated_at,omitempty"`
}

func walletView(w store.Wallet, todaySpent int64) walletSummary {
	return walletSummary{
		BalanceMicro:        w.BalanceMicro,
		TotalRechargedMicro: w.TotalRechargedMicro,
		TotalSpentMicro:     w.TotalSpentMicro,
		TodaySpentMicro:     todaySpent,
		UpdatedAt:           w.UpdatedAt,
	}
}

// handleWallet returns the user's wallet plus recent ledger entries.
func (s *Server) handleWallet(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	wallet, err := s.store.GetWallet(r.Context(), u.ID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.logger.Error("wallet: get wallet", "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		wallet = store.Wallet{UserID: u.ID}
	}
	dayStart := time.Now().UTC().Truncate(24 * time.Hour)
	todaySpent, err := s.store.SpentSince(r.Context(), u.ID, dayStart)
	if err != nil {
		s.logger.Error("wallet: today spent", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	limit := 100
	ledger, err := s.store.ListWalletLedger(r.Context(), u.ID, limit)
	if err != nil {
		s.logger.Error("wallet: ledger", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if ledger == nil {
		ledger = []store.WalletLedgerEntry{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"wallet": walletView(wallet, todaySpent),
		"ledger": ledger,
	})
}
