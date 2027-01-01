package metrics

import (
	"context"

	"github.com/316878750/freetoken/internal/store"
)

// CollectDB refreshes the DB-backed gauges. Failures are ignored so /metrics
// keeps serving in-memory counters during a database outage.
func CollectDB(ctx context.Context, st *store.Store) {
	stats, err := st.ObservabilityStats(ctx)
	if err != nil {
		return
	}
	Default.Set("freetoken_users_total", float64(stats.Users), nil)
	Default.Set("freetoken_api_tokens_active", float64(stats.ActiveTokens), nil)
	Default.Set("freetoken_providers_enabled", float64(stats.ProvidersEnabled), nil)
	Default.Set("freetoken_models_enabled", float64(stats.ModelsEnabled), nil)
	Default.Set("freetoken_payment_orders_pending", float64(stats.PendingOrders), nil)
	Default.Set("freetoken_usage_requests_24h", float64(stats.Requests24h), nil)
	Default.Set("freetoken_usage_errors_24h", float64(stats.Errors24h), nil)
}
