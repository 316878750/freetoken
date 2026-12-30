// Package store is the PostgreSQL persistence layer. Every tenant-scoped query
// takes the owning user id explicitly so cross-tenant access is a compile-time
// visible choice rather than an accident.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/316878750/freetoken/internal/catalog"
)

var (
	ErrNotFound = errors.New("store: not found")
	ErrConflict = errors.New("store: conflict")
)

// Store wraps a pgx pool.
type Store struct{ pool *pgxpool.Pool }

// New returns a Store backed by pool.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Pool exposes the underlying pool for migrations and seeding.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// User is a registered account.
type User struct {
	ID           int64      `json:"id"`
	Email        string     `json:"email"`
	PasswordHash string     `json:"-"`
	DisplayName  string     `json:"display_name"`
	Role         string     `json:"role"`
	Status       string     `json:"status"`
	Region       string     `json:"region"`
	Plan         string     `json:"plan"`
	CreatedAt    time.Time  `json:"created_at"`
	LastLoginAt  *time.Time `json:"last_login_at,omitempty"`
}

// Credential is an encrypted upstream provider key owned by a user.
type Credential struct {
	ID             uuid.UUID  `json:"id"`
	UserID         int64      `json:"-"`
	ProviderID     string     `json:"provider_id"`
	Label          string     `json:"label"`
	KeyCiphertext  []byte     `json:"-"`
	KeyNonce       []byte     `json:"-"`
	KeyFingerprint []byte     `json:"-"`
	KeyHint        string     `json:"key_hint"`
	Status         string     `json:"status"`
	Enabled        bool       `json:"enabled"`
	LastCheckedAt  *time.Time `json:"last_checked_at,omitempty"`
	LastErrorCode  *string    `json:"last_error_code,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	RevokedAt      *time.Time `json:"revoked_at,omitempty"`
	EndpointID     *uuid.UUID `json:"endpoint_id,omitempty"`
}

// UserEndpoint is a user-owned OpenAI-compatible endpoint (a third-party relay
// or a self-hosted gateway). Its API key is stored as an ordinary encrypted
// credential whose provider_id is "custom" and whose endpoint_id points here.
type UserEndpoint struct {
	ID        uuid.UUID `json:"id"`
	UserID    int64     `json:"-"`
	Name      string    `json:"name"`
	BaseURL   string    `json:"base_url"`
	Models    []string  `json:"models"`
	CreatedAt time.Time `json:"created_at"`
}

// APIToken is a platform token used against the public /v1 API.
type APIToken struct {
	ID          uuid.UUID  `json:"id"`
	UserID      int64      `json:"-"`
	Name        string     `json:"name"`
	TokenPrefix string     `json:"token_prefix"`
	TokenHash   []byte     `json:"-"`
	RPMLimit    *int       `json:"rpm_limit,omitempty"`
	DailyLimit  *int       `json:"daily_limit,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

// UsageEvent is one completed or failed upstream attempt.
type UsageEvent struct {
	ID            int64      `json:"id"`
	UserID        int64      `json:"-"`
	APITokenID    *uuid.UUID `json:"api_token_id,omitempty"`
	CredentialID  *uuid.UUID `json:"credential_id,omitempty"`
	PlatformKeyID *uuid.UUID `json:"-"`
	ProviderID    string     `json:"provider_id"`
	ModelKey      string     `json:"model_key"`
	RequestID     uuid.UUID  `json:"request_id"`
	InputTokens   int        `json:"input_tokens"`
	OutputTokens  int        `json:"output_tokens"`
	LatencyMS     int        `json:"latency_ms"`
	Status        string     `json:"status"`
	ErrorCode     string     `json:"error_code,omitempty"`
	RouteSource   string     `json:"route_source,omitempty"`
	// Billing snapshot (platform-pool requests only; BYOK/custom cost zero).
	ModelID          *int64 `json:"-"`
	CostMicro        int64  `json:"cost_micro,omitempty"`
	DiscountBps      int    `json:"discount_bps,omitempty"`
	InputPriceMicro  int64  `json:"input_price_micro,omitempty"`
	OutputPriceMicro int64  `json:"output_price_micro,omitempty"`
	// Cache token accounting and price snapshot. CacheReadTokens is a subset
	// of InputTokens; CacheWriteTokens is also counted inside InputTokens.
	CacheReadTokens      int       `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens     int       `json:"cache_write_tokens,omitempty"`
	CacheReadPriceMicro  int64     `json:"cache_read_price_micro,omitempty"`
	CacheWritePriceMicro int64     `json:"cache_write_price_micro,omitempty"`
	CreatedAt            time.Time `json:"created_at"`
}

// UsageSummary aggregates usage for a time window.
type UsageSummary struct {
	Requests     int64 `json:"requests"`
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	Errors       int64 `json:"errors"`
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// ---------------------------------------------------------------- users

const userColumns = `id, email, password_hash, display_name, role, status, region, plan, created_at, last_login_at`

func scanUser(row pgx.Row) (User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Email, &u.PasswordHash, &u.DisplayName, &u.Role, &u.Status, &u.Region, &u.Plan, &u.CreatedAt, &u.LastLoginAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	return u, nil
}

// CreateUser inserts a user. Duplicate email returns ErrConflict.
func (s *Store) CreateUser(ctx context.Context, email, passwordHash, displayName, region string) (User, error) {
	row := s.pool.QueryRow(ctx, `insert into users (email, password_hash, display_name, region) values ($1, $2, $3, $4) returning `+userColumns,
		email, passwordHash, displayName, region)
	u, err := scanUser(row)
	if isUniqueViolation(err) {
		return User{}, ErrConflict
	}
	return u, err
}

// GetUserByEmail looks a user up by case-insensitive email.
func (s *Store) GetUserByEmail(ctx context.Context, email string) (User, error) {
	return scanUser(s.pool.QueryRow(ctx, `select `+userColumns+` from users where lower(email) = lower($1)`, email))
}

// GetUserByID looks a user up by id.
func (s *Store) GetUserByID(ctx context.Context, id int64) (User, error) {
	return scanUser(s.pool.QueryRow(ctx, `select `+userColumns+` from users where id = $1`, id))
}

// SetUserRole updates a user's role (used by the admin CLI).
func (s *Store) SetUserRole(ctx context.Context, id int64, role string) error {
	_, err := s.pool.Exec(ctx, `update users set role = $2 where id = $1`, id, role)
	return err
}

// TouchLastLogin records a successful login.
func (s *Store) TouchLastLogin(ctx context.Context, id int64) error {
	_, err := s.pool.Exec(ctx, `update users set last_login_at = now() where id = $1`, id)
	return err
}

// ---------------------------------------------------------------- sessions

// CreateSession stores a hashed session token.
func (s *Store) CreateSession(ctx context.Context, tokenHash []byte, userID int64, ip, userAgent string, expiresAt time.Time) error {
	_, err := s.pool.Exec(ctx, `insert into sessions (token_hash, user_id, ip, user_agent, expires_at) values ($1, $2, nullif($3, '')::inet, $4, $5)`,
		tokenHash, userID, ip, userAgent, expiresAt)
	return err
}

// GetSessionUser resolves an active session to its user.
func (s *Store) GetSessionUser(ctx context.Context, tokenHash []byte) (User, error) {
	return scanUser(s.pool.QueryRow(ctx, `select u.id, u.email, u.password_hash, u.display_name, u.role, u.status, u.region, u.plan, u.created_at, u.last_login_at
		from sessions s join users u on u.id = s.user_id
		where s.token_hash = $1 and s.revoked_at is null and s.expires_at > now() and u.status = 'active'`, tokenHash))
}

// RevokeSession marks a session as revoked.
func (s *Store) RevokeSession(ctx context.Context, tokenHash []byte) error {
	_, err := s.pool.Exec(ctx, `update sessions set revoked_at = now() where token_hash = $1 and revoked_at is null`, tokenHash)
	return err
}

// ---------------------------------------------------------------- DEKs

// EnsureUserDEK stores a wrapped DEK if the user has none yet.
func (s *Store) EnsureUserDEK(ctx context.Context, userID int64, wrapped []byte, kekVersion int) error {
	_, err := s.pool.Exec(ctx, `insert into user_deks (user_id, wrapped_dek, kek_version) values ($1, $2, $3) on conflict (user_id) do nothing`, userID, wrapped, kekVersion)
	return err
}

// GetUserDEK returns the user's wrapped DEK.
func (s *Store) GetUserDEK(ctx context.Context, userID int64) (wrapped []byte, kekVersion int, err error) {
	err = s.pool.QueryRow(ctx, `select wrapped_dek, kek_version from user_deks where user_id = $1`, userID).Scan(&wrapped, &kekVersion)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, ErrNotFound
	}
	return wrapped, kekVersion, err
}

// ---------------------------------------------------------------- catalog

const providerColumns = `id, name, protocol, base_url, coalesce(docs_url, ''), coalesce(tos_url, ''), tos_status, free_tier_note, enabled, origin, admin_locked`

func scanProvider(row pgx.Row) (catalog.Provider, error) {
	var p catalog.Provider
	err := row.Scan(&p.ID, &p.Name, &p.Protocol, &p.BaseURL, &p.DocsURL, &p.TosURL, &p.TosStatus, &p.FreeTierNote, &p.Enabled, &p.Origin, &p.AdminLocked)
	if errors.Is(err, pgx.ErrNoRows) {
		return catalog.Provider{}, ErrNotFound
	}
	return p, err
}

func (s *Store) queryProviders(ctx context.Context, where string, args ...any) ([]catalog.Provider, error) {
	rows, err := s.pool.Query(ctx, `select `+providerColumns+` from providers `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []catalog.Provider
	for rows.Next() {
		p, err := scanProvider(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListProviders returns enabled providers.
func (s *Store) ListProviders(ctx context.Context) ([]catalog.Provider, error) {
	return s.queryProviders(ctx, `where enabled order by id`)
}

// ListAllProviders returns every provider including disabled ones (admin view).
func (s *Store) ListAllProviders(ctx context.Context) ([]catalog.Provider, error) {
	return s.queryProviders(ctx, `order by id`)
}

// GetProvider returns one enabled provider.
func (s *Store) GetProvider(ctx context.Context, id string) (catalog.Provider, error) {
	return scanProvider(s.pool.QueryRow(ctx, `select `+providerColumns+` from providers where id = $1 and enabled`, id))
}

// GetProviderAny returns one provider regardless of its enabled flag.
func (s *Store) GetProviderAny(ctx context.Context, id string) (catalog.Provider, error) {
	return scanProvider(s.pool.QueryRow(ctx, `select `+providerColumns+` from providers where id = $1`, id))
}

// CreateProvider inserts an administrator-created provider.
func (s *Store) CreateProvider(ctx context.Context, p catalog.Provider) (catalog.Provider, error) {
	row := s.pool.QueryRow(ctx, `insert into providers (id, name, protocol, base_url, docs_url, tos_url, tos_status, free_tier_note, enabled, origin, admin_locked)
		values ($1, $2, $3, $4, nullif($5, ''), nullif($6, ''), $7, $8, $9, 'admin', true)
		returning `+providerColumns,
		p.ID, p.Name, p.Protocol, p.BaseURL, p.DocsURL, p.TosURL, p.TosStatus, p.FreeTierNote, p.Enabled)
	out, err := scanProvider(row)
	if isUniqueViolation(err) {
		return catalog.Provider{}, ErrConflict
	}
	return out, err
}

// UpdateProvider updates an administrator-editable provider and locks it so the
// boot seed stops overwriting it. The placeholder "custom" provider cannot be
// edited through this path.
func (s *Store) UpdateProvider(ctx context.Context, p catalog.Provider) (catalog.Provider, error) {
	row := s.pool.QueryRow(ctx, `update providers set
			name = $2, protocol = $3, base_url = $4, docs_url = nullif($5, ''), tos_url = nullif($6, ''),
			tos_status = $7, free_tier_note = $8, enabled = $9, admin_locked = true, updated_at = now()
		where id = $1 and id <> 'custom'
		returning `+providerColumns,
		p.ID, p.Name, p.Protocol, p.BaseURL, p.DocsURL, p.TosURL, p.TosStatus, p.FreeTierNote, p.Enabled)
	return scanProvider(row)
}

const modelSelect = `select m.id, m.provider_id, m.model_key, m.display_name, m.capabilities, coalesce(m.context_window, 0), m.is_free, m.platform_servable, m.quota, m.quirks, m.priority, m.enabled, m.group_id, m.price_input_micro, m.price_output_micro, m.price_cache_read_micro, m.price_cache_write_micro, m.discount_bps, m.origin, m.admin_locked
	from models m join providers p on p.id = m.provider_id`

func scanModel(row pgx.Row) (catalog.Model, error) {
	var m catalog.Model
	var caps, quota, quirks []byte
	err := row.Scan(&m.ID, &m.ProviderID, &m.ModelKey, &m.DisplayName, &caps, &m.ContextWindow, &m.IsFree, &m.PlatformServable, &quota, &quirks, &m.Priority, &m.Enabled, &m.GroupID, &m.PriceInputMicro, &m.PriceOutputMicro, &m.PriceCacheReadMicro, &m.PriceCacheWriteMicro, &m.DiscountBps, &m.Origin, &m.AdminLocked)
	if errors.Is(err, pgx.ErrNoRows) {
		return catalog.Model{}, ErrNotFound
	}
	if err != nil {
		return catalog.Model{}, err
	}
	if err := json.Unmarshal(caps, &m.Capabilities); err != nil {
		return catalog.Model{}, fmt.Errorf("decode capabilities: %w", err)
	}
	if err := json.Unmarshal(quota, &m.Quota); err != nil {
		return catalog.Model{}, fmt.Errorf("decode quota: %w", err)
	}
	if len(quirks) > 0 {
		_ = json.Unmarshal(quirks, &m.Quirks)
	}
	return m, nil
}

// ListModels returns every enabled model whose provider is enabled.
func (s *Store) ListModels(ctx context.Context) ([]catalog.Model, error) {
	rows, err := s.pool.Query(ctx, modelSelect+` where m.enabled and p.enabled order by m.priority asc, m.provider_id asc, m.model_key asc`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []catalog.Model
	for rows.Next() {
		m, err := scanModel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListAllModels returns every model including disabled ones and models of
// disabled providers (admin view).
func (s *Store) ListAllModels(ctx context.Context) ([]catalog.Model, error) {
	rows, err := s.pool.Query(ctx, modelSelect+` order by m.provider_id asc, m.priority asc, m.model_key asc`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []catalog.Model
	for rows.Next() {
		m, err := scanModel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListModelsByProvider returns every model of one provider including disabled
// ones (admin view).
func (s *Store) ListModelsByProvider(ctx context.Context, providerID string) ([]catalog.Model, error) {
	rows, err := s.pool.Query(ctx, modelSelect+` where m.provider_id = $1 order by m.priority asc, m.model_key asc`, providerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []catalog.Model
	for rows.Next() {
		m, err := scanModel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetModel returns one enabled model by provider and key.
func (s *Store) GetModel(ctx context.Context, providerID, modelKey string) (catalog.Model, error) {
	return scanModel(s.pool.QueryRow(ctx, modelSelect+` where m.provider_id = $1 and m.model_key = $2 and m.enabled and p.enabled`, providerID, modelKey))
}

// GetModelByID returns one model regardless of enabled flags (admin view).
func (s *Store) GetModelByID(ctx context.Context, id int64) (catalog.Model, error) {
	return scanModel(s.pool.QueryRow(ctx, modelSelect+` where m.id = $1`, id))
}

func marshalModelJSON(m catalog.Model) (caps, quota, quirks string, err error) {
	capsRaw, err := json.Marshal(m.Capabilities)
	if err != nil {
		return "", "", "", err
	}
	quotaRaw, err := json.Marshal(m.Quota)
	if err != nil {
		return "", "", "", err
	}
	q := m.Quirks
	if q == nil {
		q = map[string]any{}
	}
	quirksRaw, err := json.Marshal(q)
	if err != nil {
		return "", "", "", err
	}
	return string(capsRaw), string(quotaRaw), string(quirksRaw), nil
}

// CreateModel inserts an administrator-created model.
func (s *Store) CreateModel(ctx context.Context, m catalog.Model) (catalog.Model, error) {
	if m.DiscountBps <= 0 || m.DiscountBps > 10000 {
		m.DiscountBps = 10000
	}
	if m.PriceInputMicro < 0 {
		m.PriceInputMicro = 0
	}
	if m.PriceOutputMicro < 0 {
		m.PriceOutputMicro = 0
	}
	if m.PriceCacheReadMicro < 0 {
		m.PriceCacheReadMicro = 0
	}
	if m.PriceCacheWriteMicro < 0 {
		m.PriceCacheWriteMicro = 0
	}
	caps, quota, quirks, err := marshalModelJSON(m)
	if err != nil {
		return catalog.Model{}, err
	}
	var id int64
	err = s.pool.QueryRow(ctx, `insert into models (provider_id, model_key, display_name, capabilities, context_window, is_free, platform_servable, quota, quirks, priority, enabled, group_id, price_input_micro, price_output_micro, price_cache_read_micro, price_cache_write_micro, discount_bps, origin, admin_locked)
		values ($1, $2, $3, $4::jsonb, $5, $6, $7, $8::jsonb, $9::jsonb, $10, $11, $12, $13, $14, $15, $16, $17, 'admin', true)
		returning id`,
		m.ProviderID, m.ModelKey, m.DisplayName, caps, m.ContextWindow, m.IsFree, m.PlatformServable, quota, quirks, m.Priority, m.Enabled, m.GroupID, m.PriceInputMicro, m.PriceOutputMicro, m.PriceCacheReadMicro, m.PriceCacheWriteMicro, m.DiscountBps).Scan(&id)
	if isUniqueViolation(err) {
		return catalog.Model{}, ErrConflict
	}
	if err != nil {
		return catalog.Model{}, err
	}
	m.ID = id
	m.Origin = "admin"
	m.AdminLocked = true
	return m, nil
}

// UpdateModel updates an administrator-editable model and locks it so the boot
// seed stops overwriting it. Provider and model_key are immutable.
func (s *Store) UpdateModel(ctx context.Context, m catalog.Model) (catalog.Model, error) {
	if m.DiscountBps <= 0 || m.DiscountBps > 10000 {
		m.DiscountBps = 10000
	}
	if m.PriceInputMicro < 0 {
		m.PriceInputMicro = 0
	}
	if m.PriceOutputMicro < 0 {
		m.PriceOutputMicro = 0
	}
	if m.PriceCacheReadMicro < 0 {
		m.PriceCacheReadMicro = 0
	}
	if m.PriceCacheWriteMicro < 0 {
		m.PriceCacheWriteMicro = 0
	}
	caps, quota, quirks, err := marshalModelJSON(m)
	if err != nil {
		return catalog.Model{}, err
	}
	row := s.pool.QueryRow(ctx, `update models set
			display_name = $2, capabilities = $3::jsonb, context_window = $4, is_free = $5,
			quota = $6::jsonb, quirks = $7::jsonb, priority = $8, enabled = $9,
			group_id = $10, price_input_micro = $11, price_output_micro = $12,
			price_cache_read_micro = $13, price_cache_write_micro = $14, discount_bps = $15,
			platform_servable = $16,
			admin_locked = true
		where id = $1
		returning id, provider_id, model_key, display_name, capabilities, coalesce(context_window, 0), is_free, platform_servable, quota, quirks, priority, enabled, group_id, price_input_micro, price_output_micro, price_cache_read_micro, price_cache_write_micro, discount_bps, origin, admin_locked`,
		m.ID, m.DisplayName, caps, m.ContextWindow, m.IsFree, quota, quirks, m.Priority, m.Enabled, m.GroupID, m.PriceInputMicro, m.PriceOutputMicro, m.PriceCacheReadMicro, m.PriceCacheWriteMicro, m.DiscountBps, m.PlatformServable)
	out, err := scanModel(row)
	if err != nil {
		return catalog.Model{}, err
	}
	out.ProviderID = m.ProviderID
	out.ModelKey = m.ModelKey
	return out, nil
}

// FindModelsByKey returns enabled models matching model_key across providers.
func (s *Store) FindModelsByKey(ctx context.Context, modelKey string) ([]catalog.Model, error) {
	rows, err := s.pool.Query(ctx, modelSelect+` where m.model_key = $1 and m.enabled and p.enabled order by m.priority asc, m.provider_id asc`, modelKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []catalog.Model
	for rows.Next() {
		m, err := scanModel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------- credentials

const credentialColumns = `id, user_id, provider_id, label, key_ciphertext, key_nonce, key_fingerprint, key_hint, status, enabled, last_checked_at, last_error_code, created_at, revoked_at, endpoint_id`

func scanCredential(row pgx.Row) (Credential, error) {
	var c Credential
	err := row.Scan(&c.ID, &c.UserID, &c.ProviderID, &c.Label, &c.KeyCiphertext, &c.KeyNonce, &c.KeyFingerprint, &c.KeyHint, &c.Status, &c.Enabled, &c.LastCheckedAt, &c.LastErrorCode, &c.CreatedAt, &c.RevokedAt, &c.EndpointID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Credential{}, ErrNotFound
	}
	return c, err
}

// CreateCredential inserts an encrypted credential. Duplicate fingerprint
// returns ErrConflict.
func (s *Store) CreateCredential(ctx context.Context, c Credential) (Credential, error) {
	row := s.pool.QueryRow(ctx, `insert into credentials (id, user_id, provider_id, label, key_ciphertext, key_nonce, key_fingerprint, key_hint, status, enabled, endpoint_id)
		values ($1, $2, $3, $4, $5, $6, $7, $8, 'unknown', true, $9) returning `+credentialColumns,
		c.ID, c.UserID, c.ProviderID, c.Label, c.KeyCiphertext, c.KeyNonce, c.KeyFingerprint, c.KeyHint, c.EndpointID)
	out, err := scanCredential(row)
	if isUniqueViolation(err) {
		return Credential{}, ErrConflict
	}
	return out, err
}

// ListCredentials returns active (non-revoked) credentials for a user.
func (s *Store) ListCredentials(ctx context.Context, userID int64) ([]Credential, error) {
	rows, err := s.pool.Query(ctx, `select `+credentialColumns+` from credentials where user_id = $1 and revoked_at is null order by created_at desc`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Credential
	for rows.Next() {
		c, err := scanCredential(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetCredential returns one active credential owned by userID.
func (s *Store) GetCredential(ctx context.Context, userID int64, id uuid.UUID) (Credential, error) {
	return scanCredential(s.pool.QueryRow(ctx, `select `+credentialColumns+` from credentials where id = $1 and user_id = $2 and revoked_at is null`, id, userID))
}

// CountActiveCredentials counts non-revoked credentials for plan enforcement.
func (s *Store) CountActiveCredentials(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `select count(*) from credentials where user_id = $1 and revoked_at is null`, userID).Scan(&n)
	return n, err
}

// RevokeCredential soft-deletes a credential owned by userID.
func (s *Store) RevokeCredential(ctx context.Context, userID int64, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `update credentials set revoked_at = now(), enabled = false, status = 'revoked' where id = $1 and user_id = $2 and revoked_at is null`, id, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateCredentialStatus records the outcome of a test or upstream call.
func (s *Store) UpdateCredentialStatus(ctx context.Context, id uuid.UUID, status, errCode string) error {
	_, err := s.pool.Exec(ctx, `update credentials set status = $2, last_error_code = nullif($3, ''), last_checked_at = now() where id = $1`, id, status, errCode)
	return err
}

// GetCredentialByEndpoint returns the active credential attached to one of
// userID's custom endpoints.
func (s *Store) GetCredentialByEndpoint(ctx context.Context, userID int64, endpointID uuid.UUID) (Credential, error) {
	return scanCredential(s.pool.QueryRow(ctx, `select `+credentialColumns+` from credentials where endpoint_id = $1 and user_id = $2 and revoked_at is null order by created_at desc limit 1`, endpointID, userID))
}

// ---------------------------------------------------------------- custom endpoints

const endpointColumns = `id, user_id, name, base_url, models, created_at`

func scanEndpoint(row pgx.Row) (UserEndpoint, error) {
	var e UserEndpoint
	var models []byte
	err := row.Scan(&e.ID, &e.UserID, &e.Name, &e.BaseURL, &models, &e.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return UserEndpoint{}, ErrNotFound
	}
	if err != nil {
		return UserEndpoint{}, err
	}
	if len(models) > 0 {
		if err := json.Unmarshal(models, &e.Models); err != nil {
			return UserEndpoint{}, fmt.Errorf("decode endpoint models: %w", err)
		}
	}
	if e.Models == nil {
		e.Models = []string{}
	}
	return e, nil
}

// CreateUserEndpointWithCredential inserts a custom endpoint and its encrypted
// credential in one transaction.
func (s *Store) CreateUserEndpointWithCredential(ctx context.Context, ep UserEndpoint, c Credential) error {
	models, err := json.Marshal(ep.Models)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `insert into user_endpoints (id, user_id, name, base_url, models) values ($1, $2, $3, $4, $5)`,
		ep.ID, ep.UserID, ep.Name, ep.BaseURL, models); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `insert into credentials (id, user_id, provider_id, label, key_ciphertext, key_nonce, key_fingerprint, key_hint, status, enabled, endpoint_id)
		values ($1, $2, $3, $4, $5, $6, $7, $8, 'unknown', true, $9)`,
		c.ID, c.UserID, c.ProviderID, c.Label, c.KeyCiphertext, c.KeyNonce, c.KeyFingerprint, c.KeyHint, ep.ID); err != nil {
		if isUniqueViolation(err) {
			return ErrConflict
		}
		return err
	}
	return tx.Commit(ctx)
}

// ListUserEndpoints returns all custom endpoints owned by userID.
func (s *Store) ListUserEndpoints(ctx context.Context, userID int64) ([]UserEndpoint, error) {
	rows, err := s.pool.Query(ctx, `select `+endpointColumns+` from user_endpoints where user_id = $1 order by created_at desc`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserEndpoint
	for rows.Next() {
		e, err := scanEndpoint(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// GetUserEndpoint returns one custom endpoint owned by userID.
func (s *Store) GetUserEndpoint(ctx context.Context, userID int64, id uuid.UUID) (UserEndpoint, error) {
	return scanEndpoint(s.pool.QueryRow(ctx, `select `+endpointColumns+` from user_endpoints where id = $1 and user_id = $2`, id, userID))
}

// DeleteUserEndpoint removes a custom endpoint owned by userID. Credentials
// pointing at it are removed by the foreign key cascade.
func (s *Store) DeleteUserEndpoint(ctx context.Context, userID int64, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `delete from user_endpoints where id = $1 and user_id = $2`, id, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------------------------------------------------------------- API tokens

const tokenColumns = `id, user_id, name, token_prefix, token_hash, rpm_limit, daily_limit, expires_at, last_used_at, revoked_at, created_at`

func scanToken(row pgx.Row) (APIToken, error) {
	var t APIToken
	err := row.Scan(&t.ID, &t.UserID, &t.Name, &t.TokenPrefix, &t.TokenHash, &t.RPMLimit, &t.DailyLimit, &t.ExpiresAt, &t.LastUsedAt, &t.RevokedAt, &t.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return APIToken{}, ErrNotFound
	}
	return t, err
}

// CreateAPIToken stores a hashed platform token.
func (s *Store) CreateAPIToken(ctx context.Context, t APIToken) (APIToken, error) {
	row := s.pool.QueryRow(ctx, `insert into api_tokens (id, user_id, name, token_prefix, token_hash) values ($1, $2, $3, $4, $5) returning `+tokenColumns,
		t.ID, t.UserID, t.Name, t.TokenPrefix, t.TokenHash)
	return scanToken(row)
}

// ListAPITokens returns active tokens for a user.
func (s *Store) ListAPITokens(ctx context.Context, userID int64) ([]APIToken, error) {
	rows, err := s.pool.Query(ctx, `select `+tokenColumns+` from api_tokens where user_id = $1 and revoked_at is null order by created_at desc`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIToken
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// CountActiveTokens counts non-revoked tokens for plan enforcement.
func (s *Store) CountActiveTokens(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `select count(*) from api_tokens where user_id = $1 and revoked_at is null`, userID).Scan(&n)
	return n, err
}

// GetTokenByHash resolves an active platform token and its owner.
func (s *Store) GetTokenByHash(ctx context.Context, hash []byte) (APIToken, User, error) {
	var t APIToken
	var u User
	err := s.pool.QueryRow(ctx, `select t.id, t.user_id, t.name, t.token_prefix, t.token_hash, t.rpm_limit, t.daily_limit, t.expires_at, t.last_used_at, t.revoked_at, t.created_at,
			u.id, u.email, u.password_hash, u.display_name, u.role, u.status, u.region, u.plan, u.created_at, u.last_login_at
		from api_tokens t join users u on u.id = t.user_id
		where t.token_hash = $1 and t.revoked_at is null and (t.expires_at is null or t.expires_at > now()) and u.status = 'active'`, hash).
		Scan(&t.ID, &t.UserID, &t.Name, &t.TokenPrefix, &t.TokenHash, &t.RPMLimit, &t.DailyLimit, &t.ExpiresAt, &t.LastUsedAt, &t.RevokedAt, &t.CreatedAt,
			&u.ID, &u.Email, &u.PasswordHash, &u.DisplayName, &u.Role, &u.Status, &u.Region, &u.Plan, &u.CreatedAt, &u.LastLoginAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return APIToken{}, User{}, ErrNotFound
	}
	return t, u, err
}

// RevokeToken soft-deletes a token owned by userID.
func (s *Store) RevokeToken(ctx context.Context, userID int64, id uuid.UUID) error {
	tag, err := s.pool.Exec(ctx, `update api_tokens set revoked_at = now() where id = $1 and user_id = $2 and revoked_at is null`, id, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// TouchToken records token usage.
func (s *Store) TouchToken(ctx context.Context, id uuid.UUID) error {
	_, err := s.pool.Exec(ctx, `update api_tokens set last_used_at = now() where id = $1`, id)
	return err
}

// ---------------------------------------------------------------- quota

// ConsumeRequest atomically consumes one request in a fixed window. A limit of
// zero means unlimited. It returns false when the window is exhausted.
func (s *Store) ConsumeRequest(ctx context.Context, credentialID uuid.UUID, modelKey, kind string, windowStart time.Time, limit int) (bool, error) {
	var n int
	err := s.pool.QueryRow(ctx, `
		insert into quota_windows (credential_id, model_key, window_kind, window_start, requests)
		values ($1, $2, $3, $4, 1)
		on conflict (credential_id, model_key, window_kind, window_start)
		do update set requests = quota_windows.requests + 1
		where $5::int = 0 or quota_windows.requests < $5
		returning requests`, credentialID, modelKey, kind, windowStart, limit).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ReserveTokens atomically reserves input tokens against a token window. A
// limit of zero means unlimited.
func (s *Store) ReserveTokens(ctx context.Context, credentialID uuid.UUID, modelKey, kind string, windowStart time.Time, limit, tokens int) (bool, error) {
	var n int64
	err := s.pool.QueryRow(ctx, `
		insert into quota_windows (credential_id, model_key, window_kind, window_start, input_tokens)
		values ($1, $2, $3, $4, $5)
		on conflict (credential_id, model_key, window_kind, window_start)
		do update set input_tokens = quota_windows.input_tokens + $5
		where $6::int = 0 or quota_windows.input_tokens + quota_windows.output_tokens + $5 <= $6
		returning input_tokens`, credentialID, modelKey, kind, windowStart, tokens, limit).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// AddOutputTokens records actual completion tokens after a response.
func (s *Store) AddOutputTokens(ctx context.Context, credentialID uuid.UUID, modelKey, kind string, windowStart time.Time, tokens int) error {
	_, err := s.pool.Exec(ctx, `update quota_windows set output_tokens = output_tokens + $5 where credential_id = $1 and model_key = $2 and window_kind = $3 and window_start = $4`,
		credentialID, modelKey, kind, windowStart, tokens)
	return err
}

// ---------------------------------------------------------------- usage

// InsertUsageEvent appends one usage record.
func (s *Store) InsertUsageEvent(ctx context.Context, e UsageEvent) error {
	_, err := s.pool.Exec(ctx, `insert into usage_events (user_id, api_token_id, credential_id, platform_key_id, provider_id, model_key, request_id, input_tokens, output_tokens, latency_ms, status, error_code, route_source, model_id, cost_micro, discount_bps, input_price_micro, output_price_micro, cache_read_tokens, cache_write_tokens, cache_read_price_micro, cache_write_price_micro)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, nullif($12, ''), nullif($13, ''), $14, $15, $16, $17, $18, $19, $20, $21, $22)`,
		e.UserID, e.APITokenID, e.CredentialID, e.PlatformKeyID, e.ProviderID, e.ModelKey, e.RequestID, e.InputTokens, e.OutputTokens, e.LatencyMS, e.Status, e.ErrorCode, e.RouteSource, e.ModelID, e.CostMicro, e.DiscountBps, e.InputPriceMicro, e.OutputPriceMicro, e.CacheReadTokens, e.CacheWriteTokens, e.CacheReadPriceMicro, e.CacheWritePriceMicro)
	return err
}

// ListUsageEvents returns recent usage events for a user. The platform key id
// is intentionally not returned to end users.
func (s *Store) ListUsageEvents(ctx context.Context, userID int64, since time.Time, limit int) ([]UsageEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `select id, user_id, api_token_id, credential_id, provider_id, model_key, request_id, input_tokens, output_tokens, latency_ms, status, coalesce(error_code, ''), coalesce(route_source, ''), model_id, cost_micro, discount_bps, input_price_micro, output_price_micro, cache_read_tokens, cache_write_tokens, cache_read_price_micro, cache_write_price_micro, created_at
		from usage_events where user_id = $1 and created_at >= $2 order by created_at desc limit $3`, userID, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageEvent
	for rows.Next() {
		var e UsageEvent
		if err := rows.Scan(&e.ID, &e.UserID, &e.APITokenID, &e.CredentialID, &e.ProviderID, &e.ModelKey, &e.RequestID, &e.InputTokens, &e.OutputTokens, &e.LatencyMS, &e.Status, &e.ErrorCode, &e.RouteSource, &e.ModelID, &e.CostMicro, &e.DiscountBps, &e.InputPriceMicro, &e.OutputPriceMicro, &e.CacheReadTokens, &e.CacheWriteTokens, &e.CacheReadPriceMicro, &e.CacheWritePriceMicro, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// UsageSummary aggregates usage since the given time.
func (s *Store) UsageSummary(ctx context.Context, userID int64, since time.Time) (UsageSummary, error) {
	var sum UsageSummary
	err := s.pool.QueryRow(ctx, `select count(*), coalesce(sum(input_tokens), 0), coalesce(sum(output_tokens), 0), count(*) filter (where status <> 'ok')
		from usage_events where user_id = $1 and created_at >= $2`, userID, since).Scan(&sum.Requests, &sum.InputTokens, &sum.OutputTokens, &sum.Errors)
	return sum, err
}

// ---------------------------------------------------------------- audit

// InsertAudit appends an audit record. Failures are the caller's to log.
func (s *Store) InsertAudit(ctx context.Context, actor int64, action, targetType, targetID, ip string, metadata map[string]any) error {
	if metadata == nil {
		metadata = map[string]any{}
	}
	raw, _ := json.Marshal(metadata)
	_, err := s.pool.Exec(ctx, `insert into audit_logs (actor_user_id, action, target_type, target_id, ip, metadata) values ($1, $2, $3, $4, nullif($5, '')::inet, $6::jsonb)`,
		actor, action, targetType, targetID, ip, string(raw))
	return err
}
