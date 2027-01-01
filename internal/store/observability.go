package store

import (
	"context"
	"time"
)

// ObservabilityStats are the database-backed gauges exported on /metrics.
type ObservabilityStats struct {
	Users            int64
	ActiveTokens     int64
	ProvidersEnabled int64
	ModelsEnabled    int64
	PendingOrders    int64
	Requests24h      int64
	Errors24h        int64
}

// ObservabilityStats collects current platform counters for /metrics.
func (s *Store) ObservabilityStats(ctx context.Context) (ObservabilityStats, error) {
	var st ObservabilityStats
	since := time.Now().UTC().Add(-24 * time.Hour)
	err := s.pool.QueryRow(ctx, `select
		(select count(*) from users),
		(select count(*) from api_tokens where revoked_at is null and (expires_at is null or expires_at > now())),
		(select count(*) from providers where enabled),
		(select count(*) from models m join providers p on p.id = m.provider_id where m.enabled and p.enabled),
		(select count(*) from payment_orders where status = 'pending'),
		(select count(*) from usage_events where created_at >= $1),
		(select count(*) from usage_events where created_at >= $1 and status <> 'ok')`, since).
		Scan(&st.Users, &st.ActiveTokens, &st.ProvidersEnabled, &st.ModelsEnabled, &st.PendingOrders, &st.Requests24h, &st.Errors24h)
	return st, err
}

// ProviderErrorRate is the per-channel request/error count in a window, used
// by the upstream 5xx spike alert rule.
type ProviderErrorRate struct {
	ProviderID string
	Total      int64
	Errors5xx  int64
	Errors     int64
}

// ProviderErrorRatesSince aggregates usage_events per provider since the given
// time.
func (s *Store) ProviderErrorRatesSince(ctx context.Context, since time.Time) ([]ProviderErrorRate, error) {
	rows, err := s.pool.Query(ctx, `select provider_id,
			count(*),
			count(*) filter (where status = 'upstream_error' and error_code like 'http_5%'),
			count(*) filter (where status <> 'ok')
		from usage_events where created_at >= $1
		group by provider_id order by provider_id`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProviderErrorRate
	for rows.Next() {
		var r ProviderErrorRate
		if err := rows.Scan(&r.ProviderID, &r.Total, &r.Errors5xx, &r.Errors); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
