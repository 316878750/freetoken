package store

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Invoice is a billing document issued for a paid plan order.
type Invoice struct {
	ID          uuid.UUID  `json:"id"`
	Number      string     `json:"number"`
	UserID      int64      `json:"user_id"`
	UserEmail   string     `json:"user_email,omitempty"`
	OrderID     uuid.UUID  `json:"order_id"`
	Status      string     `json:"status"`
	Title       string     `json:"title"`
	TaxID       string     `json:"tax_id,omitempty"`
	Email       string     `json:"email,omitempty"`
	AmountMicro int64      `json:"amount_micro"`
	Currency    string     `json:"currency"`
	CreatedAt   time.Time  `json:"created_at"`
	VoidedAt    *time.Time `json:"voided_at,omitempty"`
}

const invoiceColumns = `i.id, i.number, i.user_id, i.order_id, i.status, i.title, i.tax_id, i.email, i.amount_micro, i.currency, i.created_at, i.voided_at`

func scanInvoice(row pgx.Row) (Invoice, error) {
	var inv Invoice
	err := row.Scan(&inv.ID, &inv.Number, &inv.UserID, &inv.OrderID, &inv.Status, &inv.Title, &inv.TaxID, &inv.Email,
		&inv.AmountMicro, &inv.Currency, &inv.CreatedAt, &inv.VoidedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Invoice{}, ErrNotFound
	}
	return inv, err
}

// CreateInvoice inserts an invoice for a paid order. One invoice per order.
func (s *Store) CreateInvoice(ctx context.Context, inv Invoice) (Invoice, error) {
	row := s.pool.QueryRow(ctx, `insert into invoices (id, number, user_id, order_id, status, title, tax_id, email, amount_micro, currency)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
		returning id, number, user_id, order_id, status, title, tax_id, email, amount_micro, currency, created_at, voided_at`,
		inv.ID, inv.Number, inv.UserID, inv.OrderID, inv.Status, inv.Title, inv.TaxID, inv.Email, inv.AmountMicro, inv.Currency)
	out, err := scanInvoice(row)
	if isUniqueViolation(err) {
		return Invoice{}, ErrConflict
	}
	return out, err
}

// GetInvoice loads one invoice by id.
func (s *Store) GetInvoice(ctx context.Context, id uuid.UUID) (Invoice, error) {
	row := s.pool.QueryRow(ctx, `select `+invoiceColumns+` from invoices i where i.id = $1`, id)
	return scanInvoice(row)
}

// GetInvoiceByOrder loads the invoice of an order, if any.
func (s *Store) GetInvoiceByOrder(ctx context.Context, orderID uuid.UUID) (Invoice, error) {
	row := s.pool.QueryRow(ctx, `select `+invoiceColumns+` from invoices i where i.order_id = $1`, orderID)
	return scanInvoice(row)
}

// ListInvoicesByUser returns the invoices of one user, newest first.
func (s *Store) ListInvoicesByUser(ctx context.Context, userID int64) ([]Invoice, error) {
	rows, err := s.pool.Query(ctx, `select `+invoiceColumns+` from invoices i where i.user_id = $1 order by i.created_at desc limit 200`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Invoice{}
	for rows.Next() {
		inv, err := scanInvoice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, inv)
	}
	return out, rows.Err()
}

// ListInvoicesAdmin lists invoices across users, newest first.
func (s *Store) ListInvoicesAdmin(ctx context.Context, status string, limit, offset int) ([]Invoice, int64, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	where := "true"
	args := []any{}
	if status != "" {
		args = append(args, status)
		where = "i.status = $1"
	}
	var total int64
	if err := s.pool.QueryRow(ctx, `select count(*) from invoices i where `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	args = append(args, limit, offset)
	rows, err := s.pool.Query(ctx, `select i.id, i.number, i.user_id, i.order_id, i.status, i.title, i.tax_id, i.email, i.amount_micro, i.currency, i.created_at, i.voided_at, coalesce(u.email, '')
		from invoices i left join users u on u.id = i.user_id where `+where+`
		order by i.created_at desc limit $`+itoa(len(args)-1)+` offset $`+itoa(len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Invoice{}
	for rows.Next() {
		var inv Invoice
		if err := rows.Scan(&inv.ID, &inv.Number, &inv.UserID, &inv.OrderID, &inv.Status, &inv.Title, &inv.TaxID, &inv.Email,
			&inv.AmountMicro, &inv.Currency, &inv.CreatedAt, &inv.VoidedAt, &inv.UserEmail); err != nil {
			return nil, 0, err
		}
		out = append(out, inv)
	}
	return out, total, rows.Err()
}

// VoidInvoice marks an issued invoice as void.
func (s *Store) VoidInvoice(ctx context.Context, id uuid.UUID) (bool, error) {
	tag, err := s.pool.Exec(ctx, `update invoices set status = 'void', voided_at = now() where id = $1 and status = 'issued'`, id)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}
