package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Wallet is a user's prepaid balance in micro-USD. Balance may go negative
// after a settle tops up the shortfall, which blocks new paid calls until
// recharged.
type Wallet struct {
	UserID              int64      `json:"user_id"`
	BalanceMicro        int64      `json:"balance_micro"`
	TotalRechargedMicro int64      `json:"total_recharged_micro"`
	TotalSpentMicro     int64      `json:"total_spent_micro"`
	UpdatedAt           *time.Time `json:"updated_at,omitempty"`
}

// WalletLedgerEntry is one immutable wallet movement.
type WalletLedgerEntry struct {
	ID                int64      `json:"id"`
	UserID            int64      `json:"-"`
	Kind              string     `json:"kind"` // signup_bonus | recharge | adjust | consume | refund
	AmountMicro       int64      `json:"amount_micro"`
	BalanceAfterMicro int64      `json:"balance_after_micro"`
	CatalogModelID    *int64     `json:"catalog_model_id,omitempty"`
	RequestID         *uuid.UUID `json:"request_id,omitempty"`
	Note              string     `json:"note,omitempty"`
	CreatedBy         *int64     `json:"created_by,omitempty"`
	CreatedAt         *time.Time `json:"created_at,omitempty"`
}

const walletColumns = `user_id, balance_micro, total_recharged_micro, total_spent_micro, updated_at`

func scanWallet(row pgx.Row) (Wallet, error) {
	var w Wallet
	err := row.Scan(&w.UserID, &w.BalanceMicro, &w.TotalRechargedMicro, &w.TotalSpentMicro, &w.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Wallet{}, ErrNotFound
	}
	return w, err
}

// GetWallet returns a user's wallet or ErrNotFound when none exists yet.
func (s *Store) GetWallet(ctx context.Context, userID int64) (Wallet, error) {
	return scanWallet(s.pool.QueryRow(ctx, `select `+walletColumns+` from user_wallets where user_id = $1`, userID))
}

// EnsureWallet creates the wallet row when missing (idempotent).
func (s *Store) EnsureWallet(ctx context.Context, userID int64) error {
	_, err := s.pool.Exec(ctx, `insert into user_wallets (user_id) values ($1) on conflict (user_id) do nothing`, userID)
	return err
}

// EnsureWalletTx creates the wallet row inside an existing transaction.
func (s *Store) EnsureWalletTx(ctx context.Context, tx pgx.Tx, userID int64) error {
	_, err := tx.Exec(ctx, `insert into user_wallets (user_id) values ($1) on conflict (user_id) do nothing`, userID)
	return err
}

// AdminRecharge credits a positive amount and records the recharge ledger
// entry. The whole operation is atomic.
func (s *Store) AdminRecharge(ctx context.Context, userID, amountMicro int64, note string, actor int64) (Wallet, error) {
	if amountMicro <= 0 {
		return Wallet{}, errors.New("recharge amount must be positive")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Wallet{}, err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `insert into user_wallets (user_id) values ($1) on conflict (user_id) do nothing`, userID); err != nil {
		return Wallet{}, err
	}
	var w Wallet
	err = tx.QueryRow(ctx, `update user_wallets set
			balance_micro = balance_micro + $2, total_recharged_micro = total_recharged_micro + $2, updated_at = now()
		where user_id = $1 returning `+walletColumns, userID, amountMicro).Scan(&w.UserID, &w.BalanceMicro, &w.TotalRechargedMicro, &w.TotalSpentMicro, &w.UpdatedAt)
	if err != nil {
		return Wallet{}, err
	}
	if _, err := tx.Exec(ctx, `insert into wallet_ledger (user_id, kind, amount_micro, balance_after_micro, note, created_by)
		values ($1, 'recharge', $2, $3, $4, $5)`, userID, amountMicro, w.BalanceMicro, note, actor); err != nil {
		return Wallet{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Wallet{}, err
	}
	return w, nil
}

// AdminAdjust applies a signed balance correction; the resulting balance must
// stay non-negative.
func (s *Store) AdminAdjust(ctx context.Context, userID, amountMicro int64, note string, actor int64) (Wallet, error) {
	if amountMicro == 0 {
		return Wallet{}, errors.New("adjust amount must not be zero")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Wallet{}, err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `insert into user_wallets (user_id) values ($1) on conflict (user_id) do nothing`, userID); err != nil {
		return Wallet{}, err
	}
	var w Wallet
	err = tx.QueryRow(ctx, `update user_wallets set balance_micro = balance_micro + $2, updated_at = now()
		where user_id = $1 and balance_micro + $2 >= 0 returning `+walletColumns,
		userID, amountMicro).Scan(&w.UserID, &w.BalanceMicro, &w.TotalRechargedMicro, &w.TotalSpentMicro, &w.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Wallet{}, ErrConflict
	}
	if err != nil {
		return Wallet{}, err
	}
	if _, err := tx.Exec(ctx, `insert into wallet_ledger (user_id, kind, amount_micro, balance_after_micro, note, created_by)
		values ($1, 'adjust', $2, $3, $4, $5)`, userID, amountMicro, w.BalanceMicro, note, actor); err != nil {
		return Wallet{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Wallet{}, err
	}
	return w, nil
}

// HoldWallet conditionally sets a hold for the request to amountMicro. Calling
// it twice for the same request never double-debits the balance.
func (s *Store) HoldWallet(ctx context.Context, requestID uuid.UUID, userID, amountMicro int64) (bool, error) {
	return s.AdjustWalletHold(ctx, requestID, userID, amountMicro)
}

// AdjustWalletHold atomically reconciles the hold for requestID to targetMicro:
// positive deltas top up the hold (only when the remaining balance covers the
// difference), negative deltas shrink it and targetMicro == 0 releases it. On
// insufficient balance the transaction rolls back and (false, nil) is returned.
func (s *Store) AdjustWalletHold(ctx context.Context, requestID uuid.UUID, userID, targetMicro int64) (bool, error) {
	if targetMicro < 0 {
		return false, errors.New("hold amount must not be negative")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)

	var current int64
	err = tx.QueryRow(ctx, `select amount_micro from wallet_holds where request_id = $1 and user_id = $2 for update`, requestID, userID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		current = 0
	} else if err != nil {
		return false, err
	}
	if current == targetMicro {
		return true, tx.Commit(ctx)
	}

	delta := targetMicro - current
	if delta > 0 {
		tag, err := tx.Exec(ctx, `update user_wallets set balance_micro = balance_micro - $2, updated_at = now()
			where user_id = $1 and balance_micro >= $2`, userID, delta)
		if err != nil {
			return false, err
		}
		if tag.RowsAffected() == 0 {
			return false, nil // rollback keeps balance and hold unchanged
		}
	} else {
		if _, err := tx.Exec(ctx, `update user_wallets set balance_micro = balance_micro + $2, updated_at = now()
			where user_id = $1`, userID, -delta); err != nil {
			return false, err
		}
	}

	if targetMicro == 0 {
		if _, err := tx.Exec(ctx, `delete from wallet_holds where request_id = $1`, requestID); err != nil {
			return false, err
		}
	} else {
		if _, err := tx.Exec(ctx, `insert into wallet_holds (request_id, user_id, amount_micro) values ($1, $2, $3)
			on conflict (request_id) do update set amount_micro = excluded.amount_micro, created_at = now()`, requestID, userID, targetMicro); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// SettleWallet settles a held request to its actual cost: deletes the hold,
// tops up or refunds the difference (the balance may go negative), accumulates
// total_spent and writes the consume ledger entry. Returns ErrNotFound when
// there is no hold (e.g. settled twice).
func (s *Store) SettleWallet(ctx context.Context, requestID uuid.UUID, userID, actualCostMicro int64, modelID int64) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var hold int64
	err = tx.QueryRow(ctx, `delete from wallet_holds where request_id = $1 and user_id = $2 returning amount_micro`,
		requestID, userID).Scan(&hold)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}

	// The hold was already debited from the balance, so settle adjusts by
	// (hold - actual): a shortfall (actual > hold) subtracts more, an
	// overhold refunds. The balance may go negative here by design.
	delta := hold - actualCostMicro
	var balance int64
	if delta != 0 {
		err = tx.QueryRow(ctx, `update user_wallets set balance_micro = balance_micro + $2, updated_at = now()
			where user_id = $1 returning balance_micro`, userID, delta).Scan(&balance)
		if err != nil {
			return err
		}
	} else {
		err = tx.QueryRow(ctx, `select balance_micro from user_wallets where user_id = $1`, userID).Scan(&balance)
		if err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `update user_wallets set total_spent_micro = total_spent_micro + $2 where user_id = $1`,
		userID, actualCostMicro); err != nil {
		return err
	}
	if actualCostMicro != 0 {
		modelIDArg := any(modelID)
		if modelID <= 0 {
			modelIDArg = nil
		}
		if _, err := tx.Exec(ctx, `insert into wallet_ledger (user_id, kind, amount_micro, balance_after_micro, catalog_model_id, request_id)
			values ($1, 'consume', $2, $3, $4, $5)`, userID, -actualCostMicro, balance, modelIDArg, requestID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ChargeWallet charges actualCostMicro directly to the wallet for a paid
// request whose hold is missing (e.g. released unexpectedly). It is idempotent
// per (request_id, kind='consume'): once a consume ledger row exists for the
// request, further calls are no-ops. Returns true when it charged.
func (s *Store) ChargeWallet(ctx context.Context, requestID uuid.UUID, userID, actualCostMicro, modelID int64) (bool, error) {
	if actualCostMicro < 0 {
		return false, errors.New("cost must not be negative")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)

	// Lock the wallet row so concurrent fallback charges for the same user serialize.
	var balance int64
	err = tx.QueryRow(ctx, `select balance_micro from user_wallets where user_id = $1 for update`, userID).Scan(&balance)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := s.EnsureWalletTx(ctx, tx, userID); err != nil {
			return false, err
		}
		balance = 0
	} else if err != nil {
		return false, err
	}
	var already bool
	if err := tx.QueryRow(ctx, `select exists(select 1 from wallet_ledger where request_id = $1 and kind = 'consume')`, requestID).Scan(&already); err != nil {
		return false, err
	}
	if already {
		return false, nil
	}
	balance -= actualCostMicro
	if _, err := tx.Exec(ctx, `update user_wallets set
		balance_micro = balance_micro - $2, total_spent_micro = total_spent_micro + $2, updated_at = now()
		where user_id = $1`, userID, actualCostMicro); err != nil {
		return false, err
	}
	if actualCostMicro > 0 {
		var modelArg any
		if modelID > 0 {
			modelArg = modelID
		}
		if _, err := tx.Exec(ctx, `insert into wallet_ledger (user_id, kind, amount_micro, balance_after_micro, catalog_model_id, request_id, note)
			values ($1, 'consume', $2, $3, $4, $5, 'settled without hold')`, userID, -actualCostMicro, balance, modelArg, requestID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// ReleaseHold aborts a held request: the held amount returns to the balance
// and a refund ledger entry records the release.
func (s *Store) ReleaseHold(ctx context.Context, requestID uuid.UUID) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var userID, amount int64
	err = tx.QueryRow(ctx, `delete from wallet_holds where request_id = $1 returning user_id, amount_micro`, requestID).
		Scan(&userID, &amount)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if amount > 0 {
		var balance int64
		if err := tx.QueryRow(ctx, `update user_wallets set balance_micro = balance_micro + $2, updated_at = now()
			where user_id = $1 returning balance_micro`, userID, amount).Scan(&balance); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `insert into wallet_ledger (user_id, kind, amount_micro, balance_after_micro, request_id, note)
			values ($1, 'refund', $2, $3, $4, 'hold released')`, userID, amount, balance, requestID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ReleaseStaleHolds releases holds older than the given age (crash recovery)
// and returns how many were released.
func (s *Store) ReleaseStaleHolds(ctx context.Context, olderThan time.Duration) (int, error) {
	rows, err := s.pool.Query(ctx, `select request_id from wallet_holds where created_at < $1`, time.Now().Add(-olderThan))
	if err != nil {
		return 0, err
	}
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	released := 0
	for _, id := range ids {
		if err := s.ReleaseHold(ctx, id); err != nil && !errors.Is(err, ErrNotFound) {
			return released, err
		}
		released++
	}
	return released, nil
}

// ListWalletLedger returns the user's wallet movements, newest first.
func (s *Store) ListWalletLedger(ctx context.Context, userID int64, limit int) ([]WalletLedgerEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `select id, user_id, kind, amount_micro, balance_after_micro, catalog_model_id, request_id, note, created_by, created_at
		from wallet_ledger where user_id = $1 order by created_at desc, id desc limit $2`, userID, limit)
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

// CreditSignupBonus creates the user's wallet (if missing) and credits the
// registration bonus atomically, writing a signup_bonus ledger entry.
func (s *Store) CreditSignupBonus(ctx context.Context, userID, amountMicro int64) (Wallet, error) {
	if amountMicro <= 0 {
		return s.GetWallet(ctx, userID)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Wallet{}, err
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `insert into user_wallets (user_id) values ($1) on conflict (user_id) do nothing`, userID); err != nil {
		return Wallet{}, err
	}
	var w Wallet
	err = tx.QueryRow(ctx, `update user_wallets set balance_micro = balance_micro + $2, updated_at = now()
		where user_id = $1 returning `+walletColumns, userID, amountMicro).
		Scan(&w.UserID, &w.BalanceMicro, &w.TotalRechargedMicro, &w.TotalSpentMicro, &w.UpdatedAt)
	if err != nil {
		return Wallet{}, err
	}
	if _, err := tx.Exec(ctx, `insert into wallet_ledger (user_id, kind, amount_micro, balance_after_micro, note)
		values ($1, 'signup_bonus', $2, $3, 'new user signup bonus')`, userID, amountMicro, w.BalanceMicro); err != nil {
		return Wallet{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Wallet{}, err
	}
	return w, nil
}

// SpentSince returns the sum of consume costs (micro-USD) for a user since the
// given time, derived from the immutable wallet ledger.
func (s *Store) SpentSince(ctx context.Context, userID int64, since time.Time) (int64, error) {
	var total int64
	err := s.pool.QueryRow(ctx, `select coalesce(sum(-amount_micro), 0) from wallet_ledger
		where user_id = $1 and kind = 'consume' and created_at >= $2`, userID, since).Scan(&total)
	return total, err
}
