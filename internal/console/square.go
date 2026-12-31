package console

import (
	"errors"
	"net/http"
	"time"

	"github.com/316878750/freetoken/internal/httpx"
	"github.com/316878750/freetoken/internal/plans"
	"github.com/316878750/freetoken/internal/store"
)

// squareModel is one entry on the user-facing model square. It exposes only
// what callers need to pick and call a model: the callable name, display
// name, group, effective prices and discount, and the balance state. Upstream
// routing details (channel, upstream model ID, qualified id) are never
// included.
type squareModel struct {
	ID          int64         `json:"id"`
	CallID      string        `json:"call_id"`
	DisplayName string        `json:"display_name"`
	PublicID    string        `json:"public_id,omitempty"`
	GroupID     *int64        `json:"group_id,omitempty"`
	GroupName   string        `json:"group_name,omitempty"`
	Effective   squarePricing `json:"effective"`
	Balance     string        `json:"balance_state"` // ok | insufficient | free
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

// handleSquare returns the model square: every enabled model on a platform
// channel, mirroring the admin model list. Aliased models are published under
// their public id; models without an alias use their qualified
// `provider/model_id` id — the same id the public /v1/models endpoint already
// lists for them. Each entry carries the user's effective pricing and discount
// source. Upstream channel details (keys, upstream API key labels) stay
// server-side.
func (s *Server) handleSquare(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	providers, err := s.store.ListProviders(r.Context())
	if err != nil {
		s.logger.Error("square: list providers", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	providerEnabled := make(map[string]bool, len(providers))
	for _, p := range providers {
		providerEnabled[p.ID] = p.Enabled
	}
	models, err := s.store.ListModels(r.Context())
	if err != nil {
		s.logger.Error("square: list models", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	platformProviders := make(map[string]bool)
	if plans.For(u.Plan).PlatformAllowed() {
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
		if !providerEnabled[m.ProviderID] {
			continue
		}
		// The square mirrors the admin model list: aliased models are
		// published under their public id, unaliased ones under the same
		// qualified `provider/model_id` id /v1/models already lists.
		pricing, err := s.store.ResolvePricing(r.Context(), u.ID, m.ID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			s.logger.Error("square: resolve pricing", "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		canPlatform := plans.For(u.Plan).PlatformAllowed() && platformProviders[m.ProviderID] && m.Enabled
		if !canPlatform {
			continue
		}
		balanceState := "ok"
		if pricing.Free() {
			balanceState = "free"
		} else if wallet.BalanceMicro < pricing.HoldMicro(0, 0) {
			balanceState = "insufficient"
		}
		item := squareModel{
			ID:          m.ID,
			CallID:      m.CallID(),
			DisplayName: m.DisplayName,
			PublicID:    m.PublicID,
			GroupID:     m.GroupID,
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
			Balance: balanceState,
		}
		if m.GroupID != nil {
			item.GroupName = groupName[*m.GroupID]
		}
		out = append(out, item)
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"models": out,
		"groups": groupOut,
		"wallet": walletView(wallet, 0),
		"plan":   u.Plan,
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
