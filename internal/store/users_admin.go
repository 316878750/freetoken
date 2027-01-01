package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// AdminUserView is one row of the admin user list: identity plus wallet
// aggregates.
type AdminUserView struct {
	User
	BalanceMicro        int64 `json:"balance_micro"`
	TotalRechargedMicro int64 `json:"total_recharged_micro"`
	TotalSpentMicro     int64 `json:"total_spent_micro"`
}

const adminUserColumns = `u.id, u.email, u.password_hash, u.display_name, u.role, u.status, u.region, u.plan, u.plan_expires_at, u.email_verified_at, u.totp_enabled, u.totp_secret, u.created_at, u.last_login_at`

func scanAdminUser(row pgx.Row) (AdminUserView, error) {
	var v AdminUserView
	err := row.Scan(&v.ID, &v.Email, &v.PasswordHash, &v.DisplayName, &v.Role, &v.Status, &v.Region, &v.Plan, &v.PlanExpiresAt, &v.EmailVerifiedAt, &v.TOTPEnabled, &v.TOTPSecret, &v.CreatedAt, &v.LastLoginAt,
		&v.BalanceMicro, &v.TotalRechargedMicro, &v.TotalSpentMicro)
	if errors.Is(err, pgx.ErrNoRows) {
		return AdminUserView{}, ErrNotFound
	}
	if err == nil {
		v.Plan = effectivePlan(v.Plan, v.PlanExpiresAt)
	}
	return v, err
}

// ListUsers returns users matching the optional email/name query, status and
// plan filters, with wallet aggregates, newest first.
func (s *Store) ListUsers(ctx context.Context, query, status, plan string, limit, offset int) ([]AdminUserView, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	sql := `select ` + adminUserColumns + `,
			coalesce(w.balance_micro, 0), coalesce(w.total_recharged_micro, 0), coalesce(w.total_spent_micro, 0)
		from users u
		left join user_wallets w on w.user_id = u.id
		where true`
	args := []any{}
	if query != "" {
		args = append(args, "%"+query+"%")
		sql += ` and (u.email ilike $` + itoa(len(args)) + ` or u.display_name ilike $` + itoa(len(args)) + `)`
	}
	if status != "" {
		args = append(args, status)
		sql += ` and u.status = $` + itoa(len(args))
	}
	if plan != "" {
		args = append(args, plan)
		sql += ` and u.plan = $` + itoa(len(args))
	}
	args = append(args, limit, offset)
	sql += ` order by u.created_at desc, u.id desc limit $` + itoa(len(args)-1) + ` offset $` + itoa(len(args))

	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AdminUserView
	for rows.Next() {
		v, err := scanAdminUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// GetUserDetail returns one user with wallet aggregates (admin view).
func (s *Store) GetUserDetail(ctx context.Context, id int64) (AdminUserView, error) {
	return scanAdminUser(s.pool.QueryRow(ctx, `select `+adminUserColumns+`,
			coalesce(w.balance_micro, 0), coalesce(w.total_recharged_micro, 0), coalesce(w.total_spent_micro, 0)
		from users u left join user_wallets w on w.user_id = u.id where u.id = $1`, id))
}

// UserAdminPatch carries optional admin-editable user fields.
type UserAdminPatch struct {
	Plan   *string `json:"plan"`
	Status *string `json:"status"`
	Role   *string `json:"role"`
}

// UpdateUserAdmin applies a partial admin update and returns the fresh user.
func (s *Store) UpdateUserAdmin(ctx context.Context, id int64, patch UserAdminPatch) (User, error) {
	// An admin plan change is a manual grant with no expiry: clear any
	// purchased plan expiry so the new plan does not silently expire.
	row := s.pool.QueryRow(ctx, `update users set
			plan = coalesce($2, plan),
			plan_expires_at = case when $2::text is not null then null else plan_expires_at end,
			status = coalesce($3, status),
			role = coalesce($4, role)
		where id = $1 returning `+userColumns,
		id, patch.Plan, patch.Status, patch.Role)
	return scanUser(row)
}

// CountAdmins returns the number of active admin accounts (used to keep at
// least one admin when demoting or banning).
func (s *Store) CountAdmins(ctx context.Context) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx, `select count(*) from users where role = 'admin' and status = 'active'`).Scan(&n)
	return n, err
}

// itoa is a tiny helper for building numbered SQL placeholders.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
