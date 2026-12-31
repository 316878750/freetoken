package store

import (
	"context"
	"errors"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
)

// Pricing is the resolved price for one user × one model.
//
// Prices are micro-CNY per million tokens (list price); DiscountBps is the
// effective discount after applying the priority chain: special discount
// (user × model, unexpired) > group discount (enabled group) > model
// discount > 10000 (list price).
//
// CacheReadPriceMicro / CacheWritePriceMicro price prompt-cache reads and
// cache writes. Zero means "no separate cache price": those tokens are billed
// at InputPriceMicro instead.
type Pricing struct {
	InputPriceMicro      int64  `json:"input_price_micro"`
	OutputPriceMicro     int64  `json:"output_price_micro"`
	CacheReadPriceMicro  int64  `json:"cache_read_price_micro"`
	CacheWritePriceMicro int64  `json:"cache_write_price_micro"`
	DiscountBps          int    `json:"discount_bps"`
	DiscountSource       string `json:"discount_source"` // none | model | group | special
}

// DiscountSource is "none" when the list price applies.
// Free reports whether every list price is zero (no billing at all).
func (p Pricing) Free() bool {
	return p.InputPriceMicro <= 0 && p.OutputPriceMicro <= 0 && p.CacheReadPriceMicro <= 0 && p.CacheWritePriceMicro <= 0
}

// EffectiveInputMicro / EffectiveOutputMicro return the discounted per-million
// price (rounded up to one micro-CNY), useful for display.
func (p Pricing) EffectiveInputMicro() int64  { return applyBps(p.InputPriceMicro, p.DiscountBps) }
func (p Pricing) EffectiveOutputMicro() int64 { return applyBps(p.OutputPriceMicro, p.DiscountBps) }

// EffectiveCacheReadMicro / EffectiveCacheWriteMicro return the discounted
// cache prices. When no separate cache price is configured they fall back to
// the (discounted) input price, matching the billing formula.
func (p Pricing) EffectiveCacheReadMicro() int64 {
	return applyBps(p.cacheReadBase(), p.DiscountBps)
}
func (p Pricing) EffectiveCacheWriteMicro() int64 {
	return applyBps(p.cacheWriteBase(), p.DiscountBps)
}

// cacheReadBase / cacheWriteBase resolve the undiscounted base price used for
// cache tokens: the dedicated cache price when set, otherwise the input price.
func (p Pricing) cacheReadBase() int64 {
	if p.CacheReadPriceMicro > 0 {
		return p.CacheReadPriceMicro
	}
	return p.InputPriceMicro
}
func (p Pricing) cacheWriteBase() int64 {
	if p.CacheWritePriceMicro > 0 {
		return p.CacheWritePriceMicro
	}
	return p.InputPriceMicro
}

func applyBps(priceMicro int64, bps int) int64 {
	if priceMicro <= 0 {
		return 0
	}
	num := new(big.Int).Mul(big.NewInt(priceMicro), big.NewInt(int64(bps)))
	q, r := new(big.Int).QuoRem(num, big.NewInt(10_000), new(big.Int))
	if r.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		return 1<<62 - 1
	}
	return q.Int64()
}

// HoldMicro estimates the conservative amount to pre-debit for a request
// (spec §1.4): prompt estimate + expected output (max_tokens or the 1024
// default) priced at the (discounted) output price.
func (p Pricing) HoldMicro(promptEstimate int64, maxTokens int) int64 {
	if p.Free() {
		return 0
	}
	out := maxTokens
	if out <= 0 {
		out = 1024
	}
	in := promptEstimate
	if in < 0 {
		in = 0
	}
	return p.CostMicro(in, int64(out))
}

// CostMicro computes the ceil'd cost in micro-CNY for the given token counts:
// cost = ceil((in*pin + out*pout) * bps / 10000 / 1e6). Big-number arithmetic
// avoids int64 overflow for extreme inputs.
func (p Pricing) CostMicro(inputTokens, outputTokens int64) int64 {
	return p.CostMicroWithCache(inputTokens, 0, 0, outputTokens)
}

// CostMicroWithCache prices a request that reports prompt-cache tokens.
//
// inputTokens is the total prompt token count and includes cacheReadTokens and
// cacheWriteTokens (callers normalize usage to this shape). The uncached
// remainder is billed at InputPriceMicro, cache reads at CacheReadPriceMicro
// and cache writes at CacheWritePriceMicro; a zero cache price falls back to
// InputPriceMicro. The whole subtotal is then multiplied by DiscountBps:
//
// cost = ceil((uncached*pin + cacheRead*pcacheRead + cacheWrite*pcacheWrite
//   - out*pout) * bps / 10000 / 1e6)
func (p Pricing) CostMicroWithCache(inputTokens, cacheReadTokens, cacheWriteTokens, outputTokens int64) int64 {
	if p.Free() {
		return 0
	}
	if inputTokens < 0 {
		inputTokens = 0
	}
	if outputTokens < 0 {
		outputTokens = 0
	}
	if cacheReadTokens < 0 {
		cacheReadTokens = 0
	}
	if cacheWriteTokens < 0 {
		cacheWriteTokens = 0
	}
	// Cache tokens are a subset of the prompt: clamp so they can never be
	// billed twice or exceed the reported prompt size.
	if cacheReadTokens > inputTokens {
		cacheReadTokens = inputTokens
	}
	if cacheReadTokens+cacheWriteTokens > inputTokens {
		cacheWriteTokens = inputTokens - cacheReadTokens
	}
	uncached := inputTokens - cacheReadTokens - cacheWriteTokens

	num := new(big.Int).Mul(big.NewInt(uncached), big.NewInt(p.InputPriceMicro))
	if cacheReadTokens > 0 {
		num.Add(num, new(big.Int).Mul(big.NewInt(cacheReadTokens), big.NewInt(p.cacheReadBase())))
	}
	if cacheWriteTokens > 0 {
		num.Add(num, new(big.Int).Mul(big.NewInt(cacheWriteTokens), big.NewInt(p.cacheWriteBase())))
	}
	outPart := new(big.Int).Mul(big.NewInt(outputTokens), big.NewInt(p.OutputPriceMicro))
	num.Add(num, outPart)
	num.Mul(num, big.NewInt(int64(p.DiscountBps)))
	den := big.NewInt(10_000 * 1_000_000)
	// ceil(num/den)
	q, r := new(big.Int).QuoRem(num, den, new(big.Int))
	if r.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	if !q.IsInt64() {
		// Practically unreachable given validation caps; clamp defensively.
		return 1<<62 - 1
	}
	return q.Int64()
}

// UserModelDiscount is a per-user override for one model. It may expire.
type UserModelDiscount struct {
	UserID         int64      `json:"user_id"`
	CatalogModelID int64      `json:"catalog_model_id"`
	DiscountBps    int        `json:"discount_bps"`
	Note           string     `json:"note,omitempty"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
	CreatedBy      *int64     `json:"created_by,omitempty"`
	CreatedAt      *time.Time `json:"created_at,omitempty"`
	UpdatedAt      *time.Time `json:"updated_at,omitempty"`
	// Joined for list views.
	UserEmail  string `json:"user_email,omitempty"`
	ModelID    string `json:"model_id,omitempty"`
	ProviderID string `json:"provider_id,omitempty"`
}

const userDiscountColumns = `user_id, catalog_model_id, discount_bps, note, expires_at, created_by, created_at, updated_at`

func scanUserDiscount(row pgx.Row) (UserModelDiscount, error) {
	var d UserModelDiscount
	err := row.Scan(&d.UserID, &d.CatalogModelID, &d.DiscountBps, &d.Note, &d.ExpiresAt, &d.CreatedBy, &d.CreatedAt, &d.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return UserModelDiscount{}, ErrNotFound
	}
	return d, err
}

// ListUserModelDiscounts returns all special discounts, newest first, with the
// user email and model identity joined for display.
func (s *Store) ListUserModelDiscounts(ctx context.Context, limit int) ([]UserModelDiscount, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.pool.Query(ctx, `select d.user_id, d.catalog_model_id, d.discount_bps, d.note, d.expires_at, d.created_by, d.created_at, d.updated_at, u.email, m.model_id, m.provider_id
		from user_model_discounts d
		join users u on u.id = d.user_id
		join models m on m.id = d.catalog_model_id
		order by d.updated_at desc, d.user_id asc limit $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserModelDiscount
	for rows.Next() {
		var d UserModelDiscount
		if err := rows.Scan(&d.UserID, &d.CatalogModelID, &d.DiscountBps, &d.Note, &d.ExpiresAt, &d.CreatedBy, &d.CreatedAt, &d.UpdatedAt, &d.UserEmail, &d.ModelID, &d.ProviderID); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// UpsertUserModelDiscount inserts or updates the discount for (user, model).
func (s *Store) UpsertUserModelDiscount(ctx context.Context, d UserModelDiscount) (UserModelDiscount, error) {
	row := s.pool.QueryRow(ctx, `insert into user_model_discounts (user_id, catalog_model_id, discount_bps, note, expires_at, created_by)
		values ($1, $2, $3, $4, $5, $6)
		on conflict (user_id, catalog_model_id) do update set
			discount_bps = excluded.discount_bps, note = excluded.note,
			expires_at = excluded.expires_at, created_by = excluded.created_by, updated_at = now()
		returning `+userDiscountColumns,
		d.UserID, d.CatalogModelID, d.DiscountBps, d.Note, d.ExpiresAt, d.CreatedBy)
	return scanUserDiscount(row)
}

// DeleteUserModelDiscount removes a special discount.
func (s *Store) DeleteUserModelDiscount(ctx context.Context, userID, modelID int64) error {
	tag, err := s.pool.Exec(ctx, `delete from user_model_discounts where user_id = $1 and catalog_model_id = $2`, userID, modelID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ResolvePricing computes the effective price for one user × one model using
// the discount priority chain (§1.2 of the plan): special > group > model.
func (s *Store) ResolvePricing(ctx context.Context, userID int64, modelID int64) (Pricing, error) {
	var in, out, cacheRead, cacheWrite int64
	var modelBps, groupBps *int
	var groupEnabled *bool
	err := s.pool.QueryRow(ctx, `select m.price_input_micro, m.price_output_micro,
			m.price_cache_read_micro, m.price_cache_write_micro, m.discount_bps, m.group_id,
			g.discount_bps, g.enabled
		from models m left join model_groups g on g.id = m.group_id
		where m.id = $1`, modelID).
		Scan(&in, &out, &cacheRead, &cacheWrite, &modelBps, new(*int64), &groupBps, &groupEnabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return Pricing{}, ErrNotFound
	}
	if err != nil {
		return Pricing{}, err
	}

	p := Pricing{
		InputPriceMicro:      in,
		OutputPriceMicro:     out,
		CacheReadPriceMicro:  cacheRead,
		CacheWritePriceMicro: cacheWrite,
		DiscountBps:          10000,
		DiscountSource:       "none",
	}
	// Override chain (§1.2): later rules replace earlier ones. A rule counts as
	// set only when its bps differs from the neutral 10000.
	if modelBps != nil && *modelBps != 10000 {
		p.DiscountBps = *modelBps
		p.DiscountSource = "model"
	}
	if groupBps != nil && groupEnabled != nil && *groupEnabled && *groupBps != 10000 {
		p.DiscountBps = *groupBps
		p.DiscountSource = "group"
	}

	// Special discount wins when present and unexpired.
	var special *int
	err = s.pool.QueryRow(ctx, `select discount_bps from user_model_discounts
		where user_id = $1 and catalog_model_id = $2 and (expires_at is null or expires_at > now())`,
		userID, modelID).Scan(&special)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Pricing{}, err
	}
	if special != nil {
		p.DiscountBps = *special
		p.DiscountSource = "special"
	}
	return p, nil
}
