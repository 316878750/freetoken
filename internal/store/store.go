// Package store is the PostgreSQL persistence layer. Every tenant-scoped query
// takes the owning user id explicitly so cross-tenant access is a compile-time
// visible choice rather than an accident.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/316878750/freetoken/internal/catalog"
	"github.com/316878750/freetoken/internal/vault"
)

var (
	ErrNotFound = errors.New("store: not found")
	ErrConflict = errors.New("store: conflict")
)

// Store wraps a pgx pool.
type Store struct {
	pool      *pgxpool.Pool
	totpVault *vault.Vault
}

// New returns a Store backed by pool.
func New(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// SetTOTPVault enables AES-256-GCM encryption at rest for TOTP secrets. When
// unset, secrets are stored as-is (used by bare unit tests).
func (s *Store) SetTOTPVault(v *vault.Vault) { s.totpVault = v }

// Pool exposes the underlying pool for migrations and seeding.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// User is a registered account.
type User struct {
	ID           int64  `json:"id"`
	Email        string `json:"email"`
	PasswordHash string `json:"-"`
	DisplayName  string `json:"display_name"`
	Role         string `json:"role"`
	Status       string `json:"status"`
	Region       string `json:"region"`
	Plan         string `json:"plan"`
	// PlanExpiresAt is set when the plan was purchased through a self-service
	// order; nil means no expiry (free plan or admin-granted). Once it has
	// passed the effective plan falls back to free (see effectivePlan).
	PlanExpiresAt *time.Time `json:"plan_expires_at,omitempty"`
	// EmailVerifiedAt is nil until the user confirms ownership of the email.
	EmailVerifiedAt *time.Time `json:"email_verified_at,omitempty"`
	// TOTPEnabled reports whether TOTP two-factor authentication is active.
	TOTPEnabled bool `json:"totp_enabled"`
	// TOTPSecret is the base32 TOTP secret (pending or active); never serialized.
	TOTPSecret  string     `json:"-"`
	CreatedAt   time.Time  `json:"created_at"`
	LastLoginAt *time.Time `json:"last_login_at,omitempty"`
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
	ID               int64      `json:"id"`
	UserID           int64      `json:"-"`
	APITokenID       *uuid.UUID `json:"api_token_id,omitempty"`
	UpstreamAPIKeyID *uuid.UUID `json:"-"`
	ProviderID       string     `json:"provider_id"`
	ModelID          string     `json:"model_id"`
	RequestID        uuid.UUID  `json:"request_id"`
	InputTokens      int        `json:"input_tokens"`
	OutputTokens     int        `json:"output_tokens"`
	LatencyMS        int        `json:"latency_ms"`
	Status           string     `json:"status"`
	ErrorCode        string     `json:"error_code,omitempty"`
	// Billing snapshot (free models have all prices and cost at zero).
	CatalogModelID   *int64 `json:"-"`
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

// IsUniqueViolation reports whether err is a PostgreSQL unique violation.
func IsUniqueViolation(err error) bool { return isUniqueViolation(err) }

// ---------------------------------------------------------------- users

const userColumns = `id, email, password_hash, display_name, role, status, region, plan, plan_expires_at, email_verified_at, totp_enabled, totp_secret, created_at, last_login_at`

func scanUser(row pgx.Row) (User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Email, &u.PasswordHash, &u.DisplayName, &u.Role, &u.Status, &u.Region, &u.Plan, &u.PlanExpiresAt, &u.EmailVerifiedAt, &u.TOTPEnabled, &u.TOTPSecret, &u.CreatedAt, &u.LastLoginAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	u.Plan = effectivePlan(u.Plan, u.PlanExpiresAt)
	return u, nil
}

// effectivePlan downgrades an expired paid plan to free without mutating the
// stored row, so quota/billing checks always see the plan the user can use.
func effectivePlan(plan string, expires *time.Time) string {
	if plan != "free" && expires != nil && !time.Now().Before(*expires) {
		return "free"
	}
	return plan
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

// CreateSession stores a hashed session token and whether it completed 2FA.
func (s *Store) CreateSession(ctx context.Context, tokenHash []byte, userID int64, ip, userAgent string, expiresAt time.Time, totpVerified bool) error {
	_, err := s.pool.Exec(ctx, `insert into sessions (token_hash, user_id, ip, user_agent, expires_at, totp_verified) values ($1, $2, nullif($3, '')::inet, $4, $5, $6)`,
		tokenHash, userID, ip, userAgent, expiresAt, totpVerified)
	return err
}

// GetSessionUser resolves an active session to its user and reports whether
// the session itself completed a 2FA challenge.
func (s *Store) GetSessionUser(ctx context.Context, tokenHash []byte) (user User, totpVerified bool, err error) {
	err = s.pool.QueryRow(ctx, `select u.id, u.email, u.password_hash, u.display_name, u.role, u.status, u.region, u.plan, u.plan_expires_at, u.email_verified_at, u.totp_enabled, u.totp_secret, u.created_at, u.last_login_at, s.totp_verified
		from sessions s join users u on u.id = s.user_id
		where s.token_hash = $1 and s.revoked_at is null and s.expires_at > now() and u.status = 'active'`, tokenHash).
		Scan(&user.ID, &user.Email, &user.PasswordHash, &user.DisplayName, &user.Role, &user.Status, &user.Region, &user.Plan, &user.PlanExpiresAt, &user.EmailVerifiedAt, &user.TOTPEnabled, &user.TOTPSecret, &user.CreatedAt, &user.LastLoginAt, &totpVerified)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, false, ErrNotFound
	}
	if err != nil {
		return User{}, false, err
	}
	user.Plan = effectivePlan(user.Plan, user.PlanExpiresAt)
	return user, totpVerified, nil
}

// SetSessionTOTPVerified marks a session as having completed 2FA (used right
// after the user enrols 2FA on that session).
func (s *Store) SetSessionTOTPVerified(ctx context.Context, tokenHash []byte) error {
	_, err := s.pool.Exec(ctx, `update sessions set totp_verified = true where token_hash = $1`, tokenHash)
	return err
}

// RevokeSession marks a session as revoked.
func (s *Store) RevokeSession(ctx context.Context, tokenHash []byte) error {
	_, err := s.pool.Exec(ctx, `update sessions set revoked_at = now() where token_hash = $1 and revoked_at is null`, tokenHash)
	return err
}

// ---------------------------------------------------------------- catalog

const providerColumns = `id, name, protocol, base_url, free_tier_note, enabled, origin, admin_locked`

func scanProvider(row pgx.Row) (catalog.Provider, error) {
	var p catalog.Provider
	err := row.Scan(&p.ID, &p.Name, &p.Protocol, &p.BaseURL, &p.FreeTierNote, &p.Enabled, &p.Origin, &p.AdminLocked)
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
	row := s.pool.QueryRow(ctx, `insert into providers (id, name, protocol, base_url, free_tier_note, enabled, origin, admin_locked)
		values ($1, $2, $3, $4, $5, $6, 'admin', true)
		returning `+providerColumns,
		p.ID, p.Name, p.Protocol, p.BaseURL, p.FreeTierNote, p.Enabled)
	out, err := scanProvider(row)
	if isUniqueViolation(err) {
		return catalog.Provider{}, ErrConflict
	}
	return out, err
}

// UpdateProvider updates an administrator-editable provider and locks it so the
// boot seed stops overwriting it.
func (s *Store) UpdateProvider(ctx context.Context, p catalog.Provider) (catalog.Provider, error) {
	row := s.pool.QueryRow(ctx, `update providers set
			name = $2, protocol = $3, base_url = $4, free_tier_note = $5, enabled = $6,
			admin_locked = true, updated_at = now()
		where id = $1
		returning `+providerColumns,
		p.ID, p.Name, p.Protocol, p.BaseURL, p.FreeTierNote, p.Enabled)
	return scanProvider(row)
}

const modelSelect = `select m.id, m.provider_id, m.model_id, m.public_id, m.display_name, m.capabilities, coalesce(m.context_window, 0), m.is_free, m.quota, m.quirks, m.priority, m.enabled, m.group_id, m.price_input_micro, m.price_output_micro, m.price_cache_read_micro, m.price_cache_write_micro, m.discount_bps, m.origin, m.admin_locked
	from models m join providers p on p.id = m.provider_id`

func scanModel(row pgx.Row) (catalog.Model, error) {
	var m catalog.Model
	var caps, quota, quirks []byte
	err := row.Scan(&m.ID, &m.ProviderID, &m.ModelID, &m.PublicID, &m.DisplayName, &caps, &m.ContextWindow, &m.IsFree, &quota, &quirks, &m.Priority, &m.Enabled, &m.GroupID, &m.PriceInputMicro, &m.PriceOutputMicro, &m.PriceCacheReadMicro, &m.PriceCacheWriteMicro, &m.DiscountBps, &m.Origin, &m.AdminLocked)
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
	m.TemperatureAllowed = deriveTemperatureAllowed(m.Quirks)
	return m, nil
}

// deriveTemperatureAllowed projects quirks.temperature.allowed into the
// serialized TemperatureAllowed slice (sorted ascending, deduplicated).
func deriveTemperatureAllowed(quirks map[string]any) []float64 {
	if quirks == nil {
		return nil
	}
	tq, ok := quirks["temperature"].(map[string]any)
	if !ok {
		return nil
	}
	raw, ok := tq["allowed"].([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make([]float64, 0, len(raw))
	for _, v := range raw {
		switch n := v.(type) {
		case float64:
			out = append(out, n)
		case int:
			out = append(out, float64(n))
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Float64s(out)
	// Deduplicate after sorting.
	uniq := out[:0]
	for _, v := range out {
		if len(uniq) == 0 || uniq[len(uniq)-1] != v {
			uniq = append(uniq, v)
		}
	}
	return uniq
}

// applyTemperatureAllowed merges the serialized TemperatureAllowed field back
// into the quirks map before persisting, so the admin API can edit only the
// whitelist without knowing the raw quirks structure.
func applyTemperatureAllowed(quirks map[string]any, allowed []float64) map[string]any {
	if allowed == nil {
		return quirks
	}
	q := make(map[string]any, len(quirks)+1)
	for k, v := range quirks {
		q[k] = v
	}
	if len(allowed) == 0 {
		delete(q, "temperature")
		return q
	}
	list := make([]any, 0, len(allowed))
	for _, v := range allowed {
		list = append(list, v)
	}
	q["temperature"] = map[string]any{"allowed": list}
	return q
}

// ListModels returns every enabled model whose provider is enabled.
func (s *Store) ListModels(ctx context.Context) ([]catalog.Model, error) {
	rows, err := s.pool.Query(ctx, modelSelect+` where m.enabled and p.enabled order by m.priority asc, m.provider_id asc, m.model_id asc`)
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
	rows, err := s.pool.Query(ctx, modelSelect+` order by m.provider_id asc, m.priority asc, m.model_id asc`)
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
	rows, err := s.pool.Query(ctx, modelSelect+` where m.provider_id = $1 order by m.priority asc, m.model_id asc`, providerID)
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
	return scanModel(s.pool.QueryRow(ctx, modelSelect+` where m.provider_id = $1 and m.model_id = $2 and m.enabled and p.enabled`, providerID, modelKey))
}

// GetModelByID returns one model regardless of enabled flags (admin view).
func (s *Store) GetModelByID(ctx context.Context, id int64) (catalog.Model, error) {
	return scanModel(s.pool.QueryRow(ctx, modelSelect+` where m.id = $1`, id))
}

// DeleteModel removes a model row. Its special discounts cascade away with it;
// usage and wallet history keep their numeric model references.
func (s *Store) DeleteModel(ctx context.Context, id int64) error {
	tag, err := s.pool.Exec(ctx, `delete from models where id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SetModelCapabilities overwrites only the capabilities column of a model row
// (used by the admin capability probe).
func (s *Store) SetModelCapabilities(ctx context.Context, id int64, caps catalog.Capabilities) error {
	raw, err := json.Marshal(caps)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `update models set capabilities = $1::jsonb where id = $2`, raw, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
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
	// The admin API edits the temperature whitelist through the serialized
	// TemperatureAllowed field; fold it back into quirks before persisting.
	q = applyTemperatureAllowed(q, m.TemperatureAllowed)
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
	err = s.pool.QueryRow(ctx, `insert into models (provider_id, model_id, public_id, display_name, capabilities, context_window, is_free, quota, quirks, priority, enabled, group_id, price_input_micro, price_output_micro, price_cache_read_micro, price_cache_write_micro, discount_bps, origin, admin_locked)
		values ($1, $2, $3, $4, $5::jsonb, $6, $7, $8::jsonb, $9::jsonb, $10, $11, $12, $13, $14, $15, $16, $17, 'admin', true)
		returning id`,
		m.ProviderID, m.ModelID, m.PublicID, m.DisplayName, caps, m.ContextWindow, m.IsFree, quota, quirks, m.Priority, m.Enabled, m.GroupID, m.PriceInputMicro, m.PriceOutputMicro, m.PriceCacheReadMicro, m.PriceCacheWriteMicro, m.DiscountBps).Scan(&id)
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
// seed stops overwriting it. Provider and model_id are immutable.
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
			public_id = $2, display_name = $3, capabilities = $4::jsonb, context_window = $5, is_free = $6,
			quota = $7::jsonb, quirks = $8::jsonb, priority = $9, enabled = $10,
			group_id = $11, price_input_micro = $12, price_output_micro = $13,
			price_cache_read_micro = $14, price_cache_write_micro = $15, discount_bps = $16,
			admin_locked = true
		where id = $1
		returning id, provider_id, model_id, public_id, display_name, capabilities, coalesce(context_window, 0), is_free, quota, quirks, priority, enabled, group_id, price_input_micro, price_output_micro, price_cache_read_micro, price_cache_write_micro, discount_bps, origin, admin_locked`,
		m.ID, m.PublicID, m.DisplayName, caps, m.ContextWindow, m.IsFree, quota, quirks, m.Priority, m.Enabled, m.GroupID, m.PriceInputMicro, m.PriceOutputMicro, m.PriceCacheReadMicro, m.PriceCacheWriteMicro, m.DiscountBps)
	out, err := scanModel(row)
	if err != nil {
		return catalog.Model{}, err
	}
	out.ProviderID = m.ProviderID
	out.ModelID = m.ModelID
	return out, nil
}

// FindModelsByKey returns enabled models matching model_id across providers.
func (s *Store) FindModelsByKey(ctx context.Context, modelKey string) ([]catalog.Model, error) {
	rows, err := s.pool.Query(ctx, modelSelect+` where m.model_id = $1 and m.enabled and p.enabled order by m.priority asc, m.provider_id asc`, modelKey)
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
			u.id, u.email, u.password_hash, u.display_name, u.role, u.status, u.region, u.plan, u.plan_expires_at, u.email_verified_at, u.totp_enabled, u.totp_secret, u.created_at, u.last_login_at
		from api_tokens t join users u on u.id = t.user_id
		where t.token_hash = $1 and t.revoked_at is null and (t.expires_at is null or t.expires_at > now()) and u.status = 'active'`, hash).
		Scan(&t.ID, &t.UserID, &t.Name, &t.TokenPrefix, &t.TokenHash, &t.RPMLimit, &t.DailyLimit, &t.ExpiresAt, &t.LastUsedAt, &t.RevokedAt, &t.CreatedAt,
			&u.ID, &u.Email, &u.PasswordHash, &u.DisplayName, &u.Role, &u.Status, &u.Region, &u.Plan, &u.PlanExpiresAt, &u.EmailVerifiedAt, &u.TOTPEnabled, &u.TOTPSecret, &u.CreatedAt, &u.LastLoginAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return APIToken{}, User{}, ErrNotFound
	}
	if err == nil {
		u.Plan = effectivePlan(u.Plan, u.PlanExpiresAt)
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

// ---------------------------------------------------------------- usage

// InsertUsageEvent appends one usage record.
func (s *Store) InsertUsageEvent(ctx context.Context, e UsageEvent) error {
	_, err := s.pool.Exec(ctx, `insert into usage_events (user_id, api_token_id, upstream_api_key_id, provider_id, model_id, request_id, input_tokens, output_tokens, latency_ms, status, error_code, catalog_model_id, cost_micro, discount_bps, input_price_micro, output_price_micro, cache_read_tokens, cache_write_tokens, cache_read_price_micro, cache_write_price_micro)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, nullif($11, ''), $12, $13, $14, $15, $16, $17, $18, $19, $20)`,
		e.UserID, e.APITokenID, e.UpstreamAPIKeyID, e.ProviderID, e.ModelID, e.RequestID, e.InputTokens, e.OutputTokens, e.LatencyMS, e.Status, e.ErrorCode, e.CatalogModelID, e.CostMicro, e.DiscountBps, e.InputPriceMicro, e.OutputPriceMicro, e.CacheReadTokens, e.CacheWriteTokens, e.CacheReadPriceMicro, e.CacheWritePriceMicro)
	return err
}

// ListUsageEvents returns recent usage events for a user. The upstream API key id
// is intentionally not returned to end users.
func (s *Store) ListUsageEvents(ctx context.Context, userID int64, since time.Time, limit int) ([]UsageEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `select id, user_id, api_token_id, provider_id, model_id, request_id, input_tokens, output_tokens, latency_ms, status, coalesce(error_code, ''), catalog_model_id, cost_micro, discount_bps, input_price_micro, output_price_micro, cache_read_tokens, cache_write_tokens, cache_read_price_micro, cache_write_price_micro, created_at
		from usage_events where user_id = $1 and created_at >= $2 order by created_at desc limit $3`, userID, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageEvent
	for rows.Next() {
		var e UsageEvent
		if err := rows.Scan(&e.ID, &e.UserID, &e.APITokenID, &e.ProviderID, &e.ModelID, &e.RequestID, &e.InputTokens, &e.OutputTokens, &e.LatencyMS, &e.Status, &e.ErrorCode, &e.CatalogModelID, &e.CostMicro, &e.DiscountBps, &e.InputPriceMicro, &e.OutputPriceMicro, &e.CacheReadTokens, &e.CacheWriteTokens, &e.CacheReadPriceMicro, &e.CacheWritePriceMicro, &e.CreatedAt); err != nil {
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
