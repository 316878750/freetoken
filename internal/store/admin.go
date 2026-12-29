package store

import (
	"context"
	"encoding/json"
	"time"
)

// AdminStats is the overview payload of the admin console.
type AdminStats struct {
	Providers        int64 `json:"providers"`
	EnabledProviders int64 `json:"enabled_providers"`
	Models           int64 `json:"models"`
	EnabledModels    int64 `json:"enabled_models"`
	Users            int64 `json:"users"`
	ActiveUsers      int64 `json:"active_users"`
}

// AdminStats collects high-level counters for the admin overview page.
func (s *Store) AdminStats(ctx context.Context) (AdminStats, error) {
	var st AdminStats
	err := s.pool.QueryRow(ctx, `select
		(select count(*) from providers),
		(select count(*) from providers where enabled),
		(select count(*) from models),
		(select count(*) from models m join providers p on p.id = m.provider_id where m.enabled and p.enabled),
		(select count(*) from users),
		(select count(*) from users where status = 'active')`).
		Scan(&st.Providers, &st.EnabledProviders, &st.Models, &st.EnabledModels, &st.Users, &st.ActiveUsers)
	return st, err
}

// AuditLog is one administrator action record.
type AuditLog struct {
	ID          int64           `json:"id"`
	ActorUserID *int64          `json:"actor_user_id,omitempty"`
	Action      string          `json:"action"`
	TargetType  string          `json:"target_type,omitempty"`
	TargetID    string          `json:"target_id,omitempty"`
	IP          string          `json:"ip,omitempty"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
}

// ListAudit returns the most recent audit records, newest first.
func (s *Store) ListAudit(ctx context.Context, limit int) ([]AuditLog, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `select id, actor_user_id, action, coalesce(target_type, ''), coalesce(target_id, ''), coalesce(host(ip), ''), metadata, created_at
		from audit_logs order by created_at desc, id desc limit $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditLog
	for rows.Next() {
		var a AuditLog
		if err := rows.Scan(&a.ID, &a.ActorUserID, &a.Action, &a.TargetType, &a.TargetID, &a.IP, &a.Metadata, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
