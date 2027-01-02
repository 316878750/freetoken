package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// PaymentOrder is one self-service plan purchase. Status transitions:
// pending → paid (provider confirmed) | expired (ttl passed) | cancelled (user).
type PaymentOrder struct {
	ID              uuid.UUID  `json:"id"`
	UserID          int64      `json:"user_id"`
	UserEmail       string     `json:"user_email,omitempty"`
	Kind            string     `json:"kind"` // plan | wallet
	Plan            string     `json:"plan"`
	Provider        string     `json:"provider"`
	AmountMicro     int64      `json:"amount_micro"`
	Currency        string     `json:"currency"`
	CryptoAmount    string     `json:"crypto_amount,omitempty"`
	Status          string     `json:"status"`
	OutTradeNo      string     `json:"out_trade_no"`
	ProviderTradeNo string     `json:"provider_trade_no,omitempty"`
	CodeURL         string     `json:"code_url,omitempty"`
	PayAddress      string     `json:"pay_address,omitempty"`
	TxHash          string     `json:"tx_hash,omitempty"`
	PaidAt          *time.Time `json:"paid_at,omitempty"`
	ExpiresAt       time.Time  `json:"expires_at"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

const paymentOrderColumns = `id, user_id, plan, provider, amount_micro, currency, crypto_amount, status, out_trade_no, provider_trade_no, code_url, pay_address, tx_hash, paid_at, expires_at, created_at, updated_at, kind`

func scanPaymentOrder(row pgx.Row) (PaymentOrder, error) {
	var o PaymentOrder
	err := row.Scan(&o.ID, &o.UserID, &o.Plan, &o.Provider, &o.AmountMicro, &o.Currency, &o.CryptoAmount,
		&o.Status, &o.OutTradeNo, &o.ProviderTradeNo, &o.CodeURL, &o.PayAddress, &o.TxHash,
		&o.PaidAt, &o.ExpiresAt, &o.CreatedAt, &o.UpdatedAt, &o.Kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return PaymentOrder{}, ErrNotFound
	}
	return o, err
}

// CreatePaymentOrder inserts a pending order.
func (s *Store) CreatePaymentOrder(ctx context.Context, o PaymentOrder) (PaymentOrder, error) {
	if o.Kind == "" {
		o.Kind = "plan"
	}
	row := s.pool.QueryRow(ctx, `insert into payment_orders
		(id, user_id, plan, provider, amount_micro, currency, crypto_amount, status, out_trade_no, code_url, pay_address, expires_at, kind)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) returning `+paymentOrderColumns,
		o.ID, o.UserID, o.Plan, o.Provider, o.AmountMicro, o.Currency, o.CryptoAmount, o.Status, o.OutTradeNo, o.CodeURL, o.PayAddress, o.ExpiresAt, o.Kind)
	return scanPaymentOrder(row)
}

// GetPaymentOrder loads one order by id.
func (s *Store) GetPaymentOrder(ctx context.Context, id uuid.UUID) (PaymentOrder, error) {
	return scanPaymentOrder(s.pool.QueryRow(ctx, `select `+paymentOrderColumns+` from payment_orders where id = $1`, id))
}

// GetPaymentOrderByOutTradeNo loads one order by merchant order number.
func (s *Store) GetPaymentOrderByOutTradeNo(ctx context.Context, outTradeNo string) (PaymentOrder, error) {
	return scanPaymentOrder(s.pool.QueryRow(ctx, `select `+paymentOrderColumns+` from payment_orders where out_trade_no = $1`, outTradeNo))
}

// UpdatePaymentOrderIntent stores the provider-side payment instructions
// (WeChat code_url or crypto amount/address) after the order row exists.
func (s *Store) UpdatePaymentOrderIntent(ctx context.Context, id uuid.UUID, providerTradeNo, codeURL, payAddress, cryptoAmount string) error {
	tag, err := s.pool.Exec(ctx, `update payment_orders set
			provider_trade_no = case when $2 <> '' then $2 else provider_trade_no end,
			code_url = case when $3 <> '' then $3 else code_url end,
			pay_address = case when $4 <> '' then $4 else pay_address end,
			crypto_amount = case when $5 <> '' then $5 else crypto_amount end,
			updated_at = now()
		where id = $1`, id, providerTradeNo, codeURL, payAddress, cryptoAmount)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ListPaymentOrdersByUser returns the user's most recent orders.
func (s *Store) ListPaymentOrdersByUser(ctx context.Context, userID int64, limit int) ([]PaymentOrder, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	rows, err := s.pool.Query(ctx, `select `+paymentOrderColumns+` from payment_orders
		where user_id = $1 order by created_at desc limit $2`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PaymentOrder{}
	for rows.Next() {
		o, err := scanPaymentOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ListPaymentOrdersAdmin lists orders across users with an optional status
// filter, newest first, plus the total row count for the filter.
func (s *Store) ListPaymentOrdersAdmin(ctx context.Context, status string, limit, offset int) ([]PaymentOrder, int64, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	where := `where true`
	args := []any{}
	if status != "" {
		args = append(args, status)
		where = `where o.status = $1`
	}
	var total int64
	if err := s.pool.QueryRow(ctx, `select count(*) from payment_orders o `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, limit, offset)
	rows, err := s.pool.Query(ctx, `select o.id, o.user_id, o.plan, o.provider, o.amount_micro, o.currency, o.crypto_amount,
			o.status, o.out_trade_no, o.provider_trade_no, o.code_url, o.pay_address, o.tx_hash, o.paid_at, o.expires_at, o.created_at, o.updated_at, o.kind,
			coalesce(u.email, '')
		from payment_orders o left join users u on u.id = o.user_id `+where+`
		order by o.created_at desc limit $`+itoa(len(args)-1)+` offset $`+itoa(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []PaymentOrder{}
	for rows.Next() {
		var o PaymentOrder
		if err := rows.Scan(&o.ID, &o.UserID, &o.Plan, &o.Provider, &o.AmountMicro, &o.Currency, &o.CryptoAmount,
			&o.Status, &o.OutTradeNo, &o.ProviderTradeNo, &o.CodeURL, &o.PayAddress, &o.TxHash,
			&o.PaidAt, &o.ExpiresAt, &o.CreatedAt, &o.UpdatedAt, &o.Kind, &o.UserEmail); err != nil {
			return nil, 0, err
		}
		out = append(out, o)
	}
	return out, total, rows.Err()
}

// MarkPaymentOrderPaid settles a pending order exactly once: it flips the
// order to paid, records a payment_events row (idempotent on provider +
// out_trade_no) and either activates/extends the purchased plan by 30 days
// (kind='plan') or credits the user's prepaid wallet balance (kind='wallet').
// Returns false when the order was not pending (already paid, expired or
// cancelled).
func (s *Store) MarkPaymentOrderPaid(ctx context.Context, id uuid.UUID, providerTradeNo, txHash string) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)

	var userID, amountMicro int64
	var kind, plan, provider, outTradeNo string
	err = tx.QueryRow(ctx, `update payment_orders set
			status = 'paid', paid_at = now(),
			provider_trade_no = coalesce(nullif($2, ''), provider_trade_no),
			tx_hash = coalesce(nullif($3, ''), tx_hash),
			updated_at = now()
		where id = $1 and status = 'pending'
		returning user_id, plan, provider, out_trade_no, amount_micro, kind`, id, providerTradeNo, txHash).
		Scan(&userID, &plan, &provider, &outTradeNo, &amountMicro, &kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	payload, _ := json.Marshal(map[string]any{
		"order_id": id.String(), "out_trade_no": outTradeNo, "user_id": userID, "kind": kind, "plan": plan,
		"provider": provider, "amount_micro": amountMicro, "provider_trade_no": providerTradeNo, "tx_hash": txHash,
	})
	if _, err := tx.Exec(ctx, `insert into payment_events (provider, event_id, event_type, payload, processed_at)
		values ($1, $2, 'order.paid', $3, now()) on conflict (provider, event_id) do nothing`, provider, outTradeNo, payload); err != nil {
		return false, err
	}

	if kind == "wallet" {
		if _, err := tx.Exec(ctx, `insert into user_wallets (user_id) values ($1) on conflict (user_id) do nothing`, userID); err != nil {
			return false, err
		}
		var balanceAfter int64
		if err := tx.QueryRow(ctx, `update user_wallets set
				balance_micro = balance_micro + $2, total_recharged_micro = total_recharged_micro + $2, updated_at = now()
			where user_id = $1 returning balance_micro`, userID, amountMicro).Scan(&balanceAfter); err != nil {
			return false, err
		}
		if _, err := tx.Exec(ctx, `insert into wallet_ledger
			(user_id, kind, amount_micro, balance_after_micro, request_id, note, created_by)
			values ($1, 'recharge', $2, $3, $4, $5, $1)`, userID, amountMicro, balanceAfter, id, "online wallet top-up "+outTradeNo); err != nil {
			return false, err
		}
	} else {
		// Activate or extend the plan: a renewal of the same still-active plan
		// stacks 30 days on the current expiry, anything else starts from now.
		if _, err := tx.Exec(ctx, `update users set
				plan = $2,
				plan_expires_at = greatest(now(), case when plan = $2 and plan_expires_at is not null then plan_expires_at else now() end) + interval '30 days'
			where id = $1`, userID, plan); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// CancelPaymentOrder lets a user cancel their own pending order.
func (s *Store) CancelPaymentOrder(ctx context.Context, id uuid.UUID, userID int64) (bool, error) {
	tag, err := s.pool.Exec(ctx, `update payment_orders set status = 'cancelled', updated_at = now()
		where id = $1 and user_id = $2 and status = 'pending'`, id, userID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// RecentCryptoAmounts returns the exact crypto amounts of recently created
// crypto orders (any status), so a new order picks an amount that cannot be
// confused with a transfer that settled an earlier order.
func (s *Store) RecentCryptoAmounts(ctx context.Context) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `select crypto_amount from payment_orders
		where provider in ('usdt', 'usdc', 'usdt_erc20', 'usdc_erc20') and crypto_amount <> ''
		  and status <> 'cancelled' and created_at > now() - interval '6 hours'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var amt string
		if err := rows.Scan(&amt); err != nil {
			return nil, err
		}
		out[amt] = true
	}
	return out, rows.Err()
}

// ExpirePaymentOrders marks pending orders whose TTL has passed as expired.
func (s *Store) ExpirePaymentOrders(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `update payment_orders set status = 'expired', updated_at = now()
		where status = 'pending' and expires_at < now()`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
