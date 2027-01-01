package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// UpstreamAPIKey is one encrypted upstream API key owned by the platform and
// shared across users through the platform pool. It never belongs to a user.
type UpstreamAPIKey struct {
	ID             uuid.UUID `json:"id"`
	ProviderID     string    `json:"provider_id"`
	Label          string    `json:"label"`
	KeyCiphertext  []byte    `json:"-"`
	KeyNonce       []byte    `json:"-"`
	KeyFingerprint []byte    `json:"-"`
	KeyHint        string    `json:"key_hint"`
	Status         string    `json:"status"`
	Enabled        bool      `json:"enabled"`
	// ModelFilter scopes the key to a subset of the channel's models: a
	// comma-separated list of upstream model IDs, `prefix*` allowed. Empty
	// means the key serves every model of the channel.
	ModelFilter   string     `json:"model_filter,omitempty"`
	LastCheckedAt *time.Time `json:"last_checked_at,omitempty"`
	LastErrorCode *string    `json:"last_error_code,omitempty"`
	LastUsedAt    *time.Time `json:"last_used_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	RevokedAt     *time.Time `json:"revoked_at,omitempty"`
}

const upstreamAPIKeyColumns = `id, provider_id, label, key_ciphertext, key_nonce, key_fingerprint, key_hint, status, enabled, model_filter, last_checked_at, last_error_code, last_used_at, created_at, revoked_at`

func scanUpstreamAPIKey(row pgx.Row) (UpstreamAPIKey, error) {
	var k UpstreamAPIKey
	err := row.Scan(&k.ID, &k.ProviderID, &k.Label, &k.KeyCiphertext, &k.KeyNonce, &k.KeyFingerprint, &k.KeyHint, &k.Status, &k.Enabled, &k.ModelFilter, &k.LastCheckedAt, &k.LastErrorCode, &k.LastUsedAt, &k.CreatedAt, &k.RevokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return UpstreamAPIKey{}, ErrNotFound
	}
	return k, err
}

// CreateUpstreamAPIKey inserts an encrypted upstream API key. Duplicate fingerprint
// for the same provider returns ErrConflict.
func (s *Store) CreateUpstreamAPIKey(ctx context.Context, k UpstreamAPIKey) (UpstreamAPIKey, error) {
	row := s.pool.QueryRow(ctx, `insert into upstream_api_keys (id, provider_id, label, key_ciphertext, key_nonce, key_fingerprint, key_hint, status, enabled, model_filter)
		values ($1, $2, $3, $4, $5, $6, $7, 'unknown', true, $8) returning `+upstreamAPIKeyColumns,
		k.ID, k.ProviderID, k.Label, k.KeyCiphertext, k.KeyNonce, k.KeyFingerprint, k.KeyHint, k.ModelFilter)
	out, err := scanUpstreamAPIKey(row)
	if isUniqueViolation(err) {
		return UpstreamAPIKey{}, ErrConflict
	}
	return out, err
}

// ListUpstreamAPIKeys returns active (non-revoked) upstream API keys of one provider.
func (s *Store) ListUpstreamAPIKeys(ctx context.Context, providerID string) ([]UpstreamAPIKey, error) {
	rows, err := s.pool.Query(ctx, `select `+upstreamAPIKeyColumns+` from upstream_api_keys where provider_id = $1 and revoked_at is null order by created_at asc`, providerID)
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

// GetUpstreamAPIKey returns one active upstream API key by id.
func (s *Store) GetUpstreamAPIKey(ctx context.Context, id uuid.UUID) (UpstreamAPIKey, error) {
	return scanUpstreamAPIKey(s.pool.QueryRow(ctx, `select `+upstreamAPIKeyColumns+` from upstream_api_keys where id = $1 and revoked_at is null`, id))
}

// SetUpstreamAPIKeyEnabled enables or disables a upstream API key. Disabling marks it
// 'disabled'; re-enabling clears 'invalid'/'disabled' back to 'unknown' so the
// key gets a fresh chance (and must pass Test to become 'ok').
func (s *Store) SetUpstreamAPIKeyEnabled(ctx context.Context, id uuid.UUID, enabled bool) (UpstreamAPIKey, error) {
	row := s.pool.QueryRow(ctx, `update upstream_api_keys set
			enabled = $2,
			status = case
				when $2 and status in ('invalid', 'disabled') then 'unknown'
				when not $2 then 'disabled'
				else status
			end
		where id = $1 and revoked_at is null
		returning `+upstreamAPIKeyColumns, id, enabled)
	return scanUpstreamAPIKey(row)
}

// UpdateUpstreamAPIKeyLabel renames a upstream API key.
func (s *Store) UpdateUpstreamAPIKeyLabel(ctx context.Context, id uuid.UUID, label string) (UpstreamAPIKey, error) {
	row := s.pool.QueryRow(ctx, `update upstream_api_keys set label = $2 where id = $1 and revoked_at is null returning `+upstreamAPIKeyColumns, id, label)
	return scanUpstreamAPIKey(row)
}

// UpdateUpstreamAPIKeyModelFilter sets (or clears, with "") the model scope of
// a upstream API key.
func (s *Store) UpdateUpstreamAPIKeyModelFilter(ctx context.Context, id uuid.UUID, filter string) (UpstreamAPIKey, error) {
	row := s.pool.QueryRow(ctx, `update upstream_api_keys set model_filter = $2 where id = $1 and revoked_at is null returning `+upstreamAPIKeyColumns, id, filter)
	return scanUpstreamAPIKey(row)
}

// RevokeUpstreamAPIKey soft-deletes a upstream API key.
func (s *Store) RevokeUpstreamAPIKey(ctx context.Context, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `update upstream_api_keys set revoked_at = now(), enabled = false, status = 'disabled' where id = $1 and revoked_at is null`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateUpstreamAPIKeyStatus records the outcome of a test or upstream call.
func (s *Store) UpdateUpstreamAPIKeyStatus(ctx context.Context, id uuid.UUID, status, errCode string) error {
	_, err := s.pool.Exec(ctx, `update upstream_api_keys set status = $2, last_error_code = nullif($3, ''), last_checked_at = now() where id = $1`, id, status, errCode)
	return err
}

// TouchUpstreamAPIKeyUsed marks a upstream API key as just used (round-robin hint).
func (s *Store) TouchUpstreamAPIKeyUsed(ctx context.Context, id uuid.UUID) error {
	_, err := s.pool.Exec(ctx, `update upstream_api_keys set last_used_at = now() where id = $1`, id)
	return err
}

// ListUsableUpstreamAPIKeys returns keys eligible for routing, least recently
// used first so traffic rotates across the pool.
func (s *Store) ListUsableUpstreamAPIKeys(ctx context.Context, providerID string) ([]UpstreamAPIKey, error) {
	rows, err := s.pool.Query(ctx, `select `+upstreamAPIKeyColumns+` from upstream_api_keys
		where provider_id = $1 and enabled and revoked_at is null and status not in ('invalid', 'disabled')
		order by last_used_at asc nulls first, created_at asc`, providerID)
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

// ListPlatformProviderIDs returns providers that currently have at least one
// usable upstream API key.
func (s *Store) ListPlatformProviderIDs(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `select distinct provider_id from upstream_api_keys
		where enabled and revoked_at is null and status not in ('invalid', 'disabled') order by provider_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// UpstreamAPIKeySummary is a per-provider upstream API key counter for the admin UI.
type UpstreamAPIKeySummary struct {
	Total  int `json:"total"`
	Usable int `json:"usable"`
}

// UpstreamAPIKeySummaries returns total/usable upstream API key counts per provider.
func (s *Store) UpstreamAPIKeySummaries(ctx context.Context) (map[string]UpstreamAPIKeySummary, error) {
	rows, err := s.pool.Query(ctx, `select provider_id,
			count(*) as total,
			count(*) filter (where enabled and status not in ('invalid', 'disabled')) as usable
		from upstream_api_keys where revoked_at is null group by provider_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]UpstreamAPIKeySummary)
	for rows.Next() {
		var pid string
		var sum UpstreamAPIKeySummary
		if err := rows.Scan(&pid, &sum.Total, &sum.Usable); err != nil {
			return nil, err
		}
		out[pid] = sum
	}
	return out, rows.Err()
}

// CountUpstreamAPIKeys returns total and usable key counts for one provider.
func (s *Store) CountUpstreamAPIKeys(ctx context.Context, providerID string) (total, usable int, err error) {
	err = s.pool.QueryRow(ctx, `select count(*), count(*) filter (where enabled and status not in ('invalid', 'disabled'))
		from upstream_api_keys where provider_id = $1 and revoked_at is null`, providerID).Scan(&total, &usable)
	return total, usable, err
}

// ---------------------------------------------------------------- platform quotas

// ConsumePlatformRequest atomically consumes one request from a upstream API key's
// per-model window. A limit of zero means unlimited.
func (s *Store) ConsumePlatformRequest(ctx context.Context, keyID uuid.UUID, modelKey, kind string, windowStart time.Time, limit int) (bool, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		insert into upstream_api_key_quota_windows (upstream_api_key_id, model_id, window_kind, window_start, requests)
		values ($1, $2, $3, $4, 1)
		on conflict (upstream_api_key_id, model_id, window_kind, window_start)
		do update set requests = upstream_api_key_quota_windows.requests + 1
		where $5::int = 0 or upstream_api_key_quota_windows.requests < $5
		returning requests`, keyID, modelKey, kind, windowStart, limit).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ReservePlatformTokens reserves input tokens against a upstream API key window.
func (s *Store) ReservePlatformTokens(ctx context.Context, keyID uuid.UUID, modelKey, kind string, windowStart time.Time, limit, tokens int) (bool, error) {
	var n int64
	err := s.pool.QueryRow(ctx, `
		insert into upstream_api_key_quota_windows (upstream_api_key_id, model_id, window_kind, window_start, input_tokens)
		values ($1, $2, $3, $4, $5)
		on conflict (upstream_api_key_id, model_id, window_kind, window_start)
		do update set input_tokens = upstream_api_key_quota_windows.input_tokens + $5
		where $6::int = 0 or upstream_api_key_quota_windows.input_tokens + upstream_api_key_quota_windows.output_tokens + $5 <= $6
		returning input_tokens`, keyID, modelKey, kind, windowStart, tokens, limit).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// AddPlatformOutputTokens records actual completion tokens for a upstream API key.
func (s *Store) AddPlatformOutputTokens(ctx context.Context, keyID uuid.UUID, modelKey, kind string, windowStart time.Time, tokens int) error {
	_, err := s.pool.Exec(ctx, `update upstream_api_key_quota_windows set output_tokens = output_tokens + $5
		where upstream_api_key_id = $1 and model_id = $2 and window_kind = $3 and window_start = $4`,
		keyID, modelKey, kind, windowStart, tokens)
	return err
}

// ConsumeUserPlatformRequest atomically consumes one request from a user's
// platform quota window. A limit <= 0 means the window is exhausted.
func (s *Store) ConsumeUserPlatformRequest(ctx context.Context, userID int64, kind string, windowStart time.Time, limit int) (bool, error) {
	if limit <= 0 {
		return false, nil
	}
	var n int
	err := s.pool.QueryRow(ctx, `
		insert into user_platform_windows (user_id, window_kind, window_start, requests)
		values ($1, $2, $3, 1)
		on conflict (user_id, window_kind, window_start)
		do update set requests = user_platform_windows.requests + 1
		where user_platform_windows.requests < $4
		returning requests`, userID, kind, windowStart, limit).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ReserveUserPlatformTokens reserves input tokens against a user's platform
// window. A limit <= 0 means unlimited.
func (s *Store) ReserveUserPlatformTokens(ctx context.Context, userID int64, kind string, windowStart time.Time, limit, tokens int) (bool, error) {
	var n int64
	err := s.pool.QueryRow(ctx, `
		insert into user_platform_windows (user_id, window_kind, window_start, input_tokens)
		values ($1, $2, $3, $4)
		on conflict (user_id, window_kind, window_start)
		do update set input_tokens = user_platform_windows.input_tokens + $4
		where $5::int = 0 or user_platform_windows.input_tokens + user_platform_windows.output_tokens + $4 <= $5
		returning input_tokens`, userID, kind, windowStart, tokens, limit).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// AddUserPlatformOutputTokens records actual completion tokens for a user.
func (s *Store) AddUserPlatformOutputTokens(ctx context.Context, userID int64, kind string, windowStart time.Time, tokens int) error {
	_, err := s.pool.Exec(ctx, `update user_platform_windows set output_tokens = output_tokens + $4
		where user_id = $1 and window_kind = $2 and window_start = $3`, userID, kind, windowStart, tokens)
	return err
}

// PlatformUsageDay returns the user's platform pool usage for one UTC day.
func (s *Store) PlatformUsageDay(ctx context.Context, userID int64, dayStart time.Time) (UsageSummary, error) {
	var sum UsageSummary
	err := s.pool.QueryRow(ctx, `select coalesce(requests, 0), coalesce(input_tokens, 0), coalesce(output_tokens, 0)
		from user_platform_windows where user_id = $1 and window_kind = 'day' and window_start = $2`, userID, dayStart).
		Scan(&sum.Requests, &sum.InputTokens, &sum.OutputTokens)
	if errors.Is(err, pgx.ErrNoRows) {
		return UsageSummary{}, nil
	}
	return sum, err
}
