package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// ModelGroup is an admin-defined bucket of models carrying a shared discount.
type ModelGroup struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// DiscountBps: 10000 = 1.0000 list price, 8000 = 0.80.
	DiscountBps int        `json:"discount_bps"`
	SortOrder   int        `json:"sort_order"`
	Enabled     bool       `json:"enabled"`
	ModelCount  int64      `json:"model_count"`
	CreatedAt   *time.Time `json:"created_at,omitempty"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
}

const modelGroupColumns = `id, name, description, discount_bps, sort_order, enabled, created_at, updated_at`

func scanModelGroup(row pgx.Row) (ModelGroup, error) {
	var g ModelGroup
	err := row.Scan(&g.ID, &g.Name, &g.Description, &g.DiscountBps, &g.SortOrder, &g.Enabled, &g.CreatedAt, &g.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return ModelGroup{}, ErrNotFound
	}
	return g, err
}

// ListModelGroups returns all groups with their model counts, ordered by
// sort_order then name.
func (s *Store) ListModelGroups(ctx context.Context) ([]ModelGroup, error) {
	rows, err := s.pool.Query(ctx, `select `+modelGroupColumns+`, (select count(*) from models m where m.group_id = g.id)
		from model_groups g order by g.sort_order asc, g.name asc`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ModelGroup
	for rows.Next() {
		var g ModelGroup
		if err := rows.Scan(&g.ID, &g.Name, &g.Description, &g.DiscountBps, &g.SortOrder, &g.Enabled, &g.CreatedAt, &g.UpdatedAt, &g.ModelCount); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// CreateModelGroup inserts a group. Duplicate name returns ErrConflict.
func (s *Store) CreateModelGroup(ctx context.Context, g ModelGroup) (ModelGroup, error) {
	if g.DiscountBps <= 0 || g.DiscountBps > 10000 {
		g.DiscountBps = 10000
	}
	if g.SortOrder < 0 {
		g.SortOrder = 0
	}
	row := s.pool.QueryRow(ctx, `insert into model_groups (name, description, discount_bps, sort_order, enabled)
		values ($1, $2, $3, $4, $5) returning `+modelGroupColumns,
		g.Name, g.Description, g.DiscountBps, g.SortOrder, g.Enabled)
	out, err := scanModelGroup(row)
	if isUniqueViolation(err) {
		return ModelGroup{}, ErrConflict
	}
	return out, err
}

// UpdateModelGroup updates name/description/discount/order/enabled.
func (s *Store) UpdateModelGroup(ctx context.Context, g ModelGroup) (ModelGroup, error) {
	if g.DiscountBps <= 0 || g.DiscountBps > 10000 {
		g.DiscountBps = 10000
	}
	if g.SortOrder < 0 {
		g.SortOrder = 0
	}
	row := s.pool.QueryRow(ctx, `update model_groups set
			name = $2, description = $3, discount_bps = $4, sort_order = $5, enabled = $6, updated_at = now()
		where id = $1 returning `+modelGroupColumns,
		g.ID, g.Name, g.Description, g.DiscountBps, g.SortOrder, g.Enabled)
	out, err := scanModelGroup(row)
	if isUniqueViolation(err) {
		return ModelGroup{}, ErrConflict
	}
	return out, err
}

// DeleteModelGroup removes a group; member models keep their rows with
// group_id cleared (ON DELETE SET NULL).
func (s *Store) DeleteModelGroup(ctx context.Context, id int64) error {
	tag, err := s.pool.Exec(ctx, `delete from model_groups where id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// GetModelGroup returns one group by id, with its model count.
func (s *Store) GetModelGroup(ctx context.Context, id int64) (ModelGroup, error) {
	var g ModelGroup
	err := s.pool.QueryRow(ctx, `select `+modelGroupColumns+`, (select count(*) from models m where m.group_id = g.id)
		from model_groups g where g.id = $1`, id).
		Scan(&g.ID, &g.Name, &g.Description, &g.DiscountBps, &g.SortOrder, &g.Enabled, &g.CreatedAt, &g.UpdatedAt, &g.ModelCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return ModelGroup{}, ErrNotFound
	}
	return g, err
}
