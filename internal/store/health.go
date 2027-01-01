package store

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// UpstreamKeyCheck is one health-check result recorded for an upstream API key.
type UpstreamKeyCheck struct {
	ID         int64     `json:"id"`
	KeyID      uuid.UUID `json:"key_id"`
	ProviderID string    `json:"provider_id"`
	Status     string    `json:"status"`
	Detail     string    `json:"detail,omitempty"`
	LatencyMS  int       `json:"latency_ms"`
	CheckedAt  time.Time `json:"checked_at"`
}

// ListEnabledUpstreamAPIKeys returns every enabled, non-revoked upstream API
// key across all providers (used by the scheduled health checker).
func (s *Store) ListEnabledUpstreamAPIKeys(ctx context.Context) ([]UpstreamAPIKey, error) {
	rows, err := s.pool.Query(ctx, `select `+upstreamAPIKeyColumns+` from upstream_api_keys
		where enabled and revoked_at is null order by provider_id asc, created_at asc`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UpstreamAPIKey
	for rows.Next() {
		k, err := scanUpstreamAPIKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// InsertUpstreamKeyCheck appends one health-check result.
func (s *Store) InsertUpstreamKeyCheck(ctx context.Context, keyID uuid.UUID, providerID, status, detail string, latencyMS int) error {
	_, err := s.pool.Exec(ctx, `insert into upstream_key_checks (key_id, provider_id, status, detail, latency_ms) values ($1,$2,$3,$4,$5)`,
		keyID, providerID, status, detail, latencyMS)
	return err
}

// ListUpstreamKeyChecks returns the most recent health-check history rows.
func (s *Store) ListUpstreamKeyChecks(ctx context.Context, limit int) ([]UpstreamKeyCheck, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `select id, key_id, provider_id, status, detail, latency_ms, checked_at from upstream_key_checks order by checked_at desc, id desc limit $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UpstreamKeyCheck{}
	for rows.Next() {
		var c UpstreamKeyCheck
		if err := rows.Scan(&c.ID, &c.KeyID, &c.ProviderID, &c.Status, &c.Detail, &c.LatencyMS, &c.CheckedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
