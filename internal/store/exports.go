package store

import (
	"context"
	"time"
)

// ExportUsageEvents returns up to 50k usage events of one user since the given
// time for CSV export, newest first.
func (s *Store) ExportUsageEvents(ctx context.Context, userID int64, since, until time.Time) ([]UsageEvent, error) {
	rows, err := s.pool.Query(ctx, `select id, user_id, api_token_id, provider_id, model_id, request_id, input_tokens, output_tokens, latency_ms, status, coalesce(error_code, ''), catalog_model_id, cost_micro, discount_bps, input_price_micro, output_price_micro, cache_read_tokens, cache_write_tokens, cache_read_price_micro, cache_write_price_micro, created_at
		from usage_events where user_id = $1 and created_at >= $2 and created_at <= $3 order by created_at desc limit 50000`, userID, since, until)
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

// ExportWalletLedger returns up to 50k ledger entries of one user, newest first.
func (s *Store) ExportWalletLedger(ctx context.Context, userID int64) ([]WalletLedgerEntry, error) {
	rows, err := s.pool.Query(ctx, `select id, user_id, kind, amount_micro, balance_after_micro, catalog_model_id, request_id, note, created_by, created_at
		from wallet_ledger where user_id = $1 order by created_at desc, id desc limit 50000`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WalletLedgerEntry
	for rows.Next() {
		var e WalletLedgerEntry
		if err := rows.Scan(&e.ID, &e.UserID, &e.Kind, &e.AmountMicro, &e.BalanceAfterMicro, &e.CatalogModelID, &e.RequestID, &e.Note, &e.CreatedBy, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ExportPaymentOrdersByUser returns up to 10k orders of one user, newest first.
func (s *Store) ExportPaymentOrdersByUser(ctx context.Context, userID int64) ([]PaymentOrder, error) {
	rows, err := s.pool.Query(ctx, `select `+paymentOrderColumns+` from payment_orders where user_id = $1 order by created_at desc limit 10000`, userID)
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

// ExportPaymentOrdersAdmin returns up to 50k orders across users for admin CSV
// export, optionally filtered by status.
func (s *Store) ExportPaymentOrdersAdmin(ctx context.Context, status string) ([]PaymentOrder, error) {
	where := "true"
	args := []any{}
	if status != "" {
		args = append(args, status)
		where = "o.status = $1"
	}
	rows, err := s.pool.Query(ctx, `select o.id, o.user_id, o.plan, o.provider, o.amount_micro, o.currency, o.crypto_amount,
			o.status, o.out_trade_no, o.provider_trade_no, o.code_url, o.pay_address, o.tx_hash, o.paid_at, o.expires_at, o.created_at, o.updated_at,
			coalesce(u.email, '')
		from payment_orders o left join users u on u.id = o.user_id where `+where+` order by o.created_at desc limit 50000`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PaymentOrder{}
	for rows.Next() {
		var o PaymentOrder
		if err := rows.Scan(&o.ID, &o.UserID, &o.Plan, &o.Provider, &o.AmountMicro, &o.Currency, &o.CryptoAmount,
			&o.Status, &o.OutTradeNo, &o.ProviderTradeNo, &o.CodeURL, &o.PayAddress, &o.TxHash,
			&o.PaidAt, &o.ExpiresAt, &o.CreatedAt, &o.UpdatedAt, &o.UserEmail); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ExportAdminUsageEvents returns up to 50k usage events matching an admin
// filter (used by the admin CSV export). Aggregates are skipped.
func (s *Store) ExportAdminUsageEvents(ctx context.Context, f AdminUsageFilter) ([]AdminUsageEvent, error) {
	w := buildUsageWhere(f)
	args := append([]any{}, w.args...)
	args = append(args, 50000)
	rows, err := s.pool.Query(ctx, `select e.id, e.user_id, e.api_token_id, e.provider_id, e.model_id, e.request_id,
			e.input_tokens, e.output_tokens, e.latency_ms, e.status, coalesce(e.error_code, ''),
			e.catalog_model_id, e.cost_micro, e.discount_bps, e.input_price_micro, e.output_price_micro,
			e.cache_read_tokens, e.cache_write_tokens, e.cache_read_price_micro, e.cache_write_price_micro, e.created_at,
			coalesce(u.email, '')
		from usage_events e left join users u on u.id = e.user_id
		where `+w.sql("e.")+` order by e.created_at desc, e.id desc limit $`+itoa(len(args)), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AdminUsageEvent{}
	for rows.Next() {
		var e AdminUsageEvent
		if err := rows.Scan(&e.ID, &e.UserID, &e.APITokenID, &e.ProviderID, &e.ModelID, &e.RequestID,
			&e.InputTokens, &e.OutputTokens, &e.LatencyMS, &e.Status, &e.ErrorCode,
			&e.CatalogModelID, &e.CostMicro, &e.DiscountBps, &e.InputPriceMicro, &e.OutputPriceMicro,
			&e.CacheReadTokens, &e.CacheWriteTokens, &e.CacheReadPriceMicro, &e.CacheWritePriceMicro, &e.CreatedAt,
			&e.UserEmail); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
