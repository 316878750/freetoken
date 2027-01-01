package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// AdminUsageFilter narrows the admin usage/log queries.
type AdminUsageFilter struct {
	Since      time.Time
	Until      time.Time
	UserID     int64
	ModelID    string
	ProviderID string
	Status     string // "", "ok", "error" or an exact usage status
	ErrorCode  string
	Limit      int
	Offset     int
	RequestID  string
}

// AdminUsageSummary aggregates the filtered usage window.
type AdminUsageSummary struct {
	Requests     int64   `json:"requests"`
	OK           int64   `json:"ok"`
	Errors       int64   `json:"errors"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CostMicro    int64   `json:"cost_micro"`
	AvgLatencyMS float64 `json:"avg_latency_ms"`
}

// AdminUsageDay is one point of the daily request chart.
type AdminUsageDay struct {
	Day          string `json:"day"`
	Requests     int64  `json:"requests"`
	OK           int64  `json:"ok"`
	Errors       int64  `json:"errors"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	CostMicro    int64  `json:"cost_micro"`
}

// AdminUsageBucket is a grouped aggregate (by model, provider or user).
type AdminUsageBucket struct {
	Key          string  `json:"key"`
	UserID       int64   `json:"user_id,omitempty"`
	Email        string  `json:"email,omitempty"`
	Requests     int64   `json:"requests"`
	Errors       int64   `json:"errors"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	CostMicro    int64   `json:"cost_micro"`
	AvgLatencyMS float64 `json:"avg_latency_ms"`
}

// AdminUsageErrorReason counts failures by status + error code.
type AdminUsageErrorReason struct {
	Status    string `json:"status"`
	ErrorCode string `json:"error_code"`
	Count     int64  `json:"count"`
}

// AdminUsageEvent is a usage row enriched with the owner email.
type AdminUsageEvent struct {
	UsageEvent
	UserEmail string `json:"user_email"`
}

// AdminUsageResult is the payload of GET /api/admin/usage.
type AdminUsageResult struct {
	Summary      AdminUsageSummary       `json:"summary"`
	Series       []AdminUsageDay         `json:"series"`
	ByModel      []AdminUsageBucket      `json:"by_model"`
	ByProvider   []AdminUsageBucket      `json:"by_provider"`
	ByUser       []AdminUsageBucket      `json:"by_user"`
	ErrorReasons []AdminUsageErrorReason `json:"error_reasons"`
	Events       []AdminUsageEvent       `json:"events"`
	Total        int64                   `json:"total"`
	Models       []string                `json:"models"`
	Providers    []string                `json:"providers"`
	Statuses     []string                `json:"statuses"`
	ErrorCodes   []string                `json:"error_codes"`
}

type usageWhere struct {
	clauses []string
	args    []any
}

// add appends a clause template containing "%s" (column prefix) and "%d"
// (placeholder number).
func (w *usageWhere) add(tpl string, arg any) {
	w.args = append(w.args, arg)
	w.clauses = append(w.clauses, fmt.Sprintf(tpl, "%s", len(w.args)))
}

func (w *usageWhere) sql(prefix string) string {
	if len(w.clauses) == 0 {
		return "true"
	}
	parts := make([]string, len(w.clauses))
	for i, c := range w.clauses {
		parts[i] = fmt.Sprintf(c, prefix)
	}
	return strings.Join(parts, " and ")
}

func buildUsageWhere(f AdminUsageFilter) *usageWhere {
	w := &usageWhere{}
	w.add("%screated_at >= $%d", f.Since)
	if !f.Until.IsZero() {
		w.add("%screated_at <= $%d", f.Until)
	}
	if f.UserID > 0 {
		w.add("%suser_id = $%d", f.UserID)
	}
	if f.ModelID != "" {
		w.add("%smodel_id = $%d", f.ModelID)
	}
	if f.ProviderID != "" {
		w.add("%sprovider_id = $%d", f.ProviderID)
	}
	switch f.Status {
	case "":
	case "error":
		w.add("%sstatus <> $%d", "ok")
	case "ok":
		w.add("%sstatus = $%d", "ok")
	default:
		w.add("%sstatus = $%d", f.Status)
	}
	if f.ErrorCode != "" {
		w.add("%serror_code = $%d", f.ErrorCode)
	}
	if f.RequestID != "" {
		w.add("%srequest_id::text = $%d", f.RequestID)
	}
	return w
}

// AdminUsage runs the aggregate + log queries behind the admin usage page.
func (s *Store) AdminUsage(ctx context.Context, f AdminUsageFilter) (AdminUsageResult, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	w := buildUsageWhere(f)
	where := w.sql("")
	out := AdminUsageResult{
		Series:       []AdminUsageDay{},
		ByModel:      []AdminUsageBucket{},
		ByProvider:   []AdminUsageBucket{},
		ByUser:       []AdminUsageBucket{},
		ErrorReasons: []AdminUsageErrorReason{},
		Events:       []AdminUsageEvent{},
		Models:       []string{},
		Providers:    []string{},
		Statuses:     []string{},
		ErrorCodes:   []string{},
	}

	// Summary
	if err := s.pool.QueryRow(ctx, `select count(*),
			count(*) filter (where status = 'ok'),
			count(*) filter (where status <> 'ok'),
			coalesce(sum(input_tokens), 0),
			coalesce(sum(output_tokens), 0),
			coalesce(sum(cost_micro), 0),
			coalesce(avg(latency_ms), 0)
		from usage_events where `+where, w.args...).
		Scan(&out.Summary.Requests, &out.Summary.OK, &out.Summary.Errors, &out.Summary.InputTokens, &out.Summary.OutputTokens, &out.Summary.CostMicro, &out.Summary.AvgLatencyMS); err != nil {
		return out, err
	}

	// Daily series
	rows, err := s.pool.Query(ctx, `select to_char(created_at at time zone 'UTC', 'YYYY-MM-DD') as day,
			count(*),
			count(*) filter (where status = 'ok'),
			count(*) filter (where status <> 'ok'),
			coalesce(sum(input_tokens), 0),
			coalesce(sum(output_tokens), 0),
			coalesce(sum(cost_micro), 0)
		from usage_events where `+where+` group by 1 order by 1`, w.args...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var d AdminUsageDay
		if err := rows.Scan(&d.Day, &d.Requests, &d.OK, &d.Errors, &d.InputTokens, &d.OutputTokens, &d.CostMicro); err != nil {
			rows.Close()
			return out, err
		}
		out.Series = append(out.Series, d)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	// Grouped aggregates share one SQL shape with a different key expression.
	grouped := []struct {
		dest *[]AdminUsageBucket
		sql  string
	}{
		{&out.ByModel, `select model_id as key, 0::bigint as user_id, '' as email,
				count(*), count(*) filter (where status <> 'ok'),
				coalesce(sum(input_tokens), 0), coalesce(sum(output_tokens), 0), coalesce(sum(cost_micro), 0), coalesce(avg(latency_ms), 0)
			from usage_events where ` + where + ` group by 1 order by count(*) desc, 1 limit 20`},
		{&out.ByProvider, `select provider_id as key, 0::bigint as user_id, '' as email,
				count(*), count(*) filter (where status <> 'ok'),
				coalesce(sum(input_tokens), 0), coalesce(sum(output_tokens), 0), coalesce(sum(cost_micro), 0), coalesce(avg(latency_ms), 0)
			from usage_events where ` + where + ` group by 1 order by count(*) desc, 1 limit 20`},
		{&out.ByUser, `select '' as key, e.user_id, coalesce(u.email, ''),
				count(*), count(*) filter (where e.status <> 'ok'),
				coalesce(sum(e.input_tokens), 0), coalesce(sum(e.output_tokens), 0), coalesce(sum(e.cost_micro), 0), coalesce(avg(e.latency_ms), 0)
			from usage_events e left join users u on u.id = e.user_id where ` + w.sql("e.") + ` group by e.user_id, u.email order by count(*) desc limit 20`},
	}
	for _, g := range grouped {
		rows, err := s.pool.Query(ctx, g.sql, w.args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var b AdminUsageBucket
			if err := rows.Scan(&b.Key, &b.UserID, &b.Email, &b.Requests, &b.Errors, &b.InputTokens, &b.OutputTokens, &b.CostMicro, &b.AvgLatencyMS); err != nil {
				rows.Close()
				return out, err
			}
			*g.dest = append(*g.dest, b)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return out, err
		}
		rows.Close()
	}

	// Failure reason distribution
	rows, err = s.pool.Query(ctx, `select status, coalesce(error_code, ''), count(*)
		from usage_events where `+where+` and status <> 'ok'
		group by 1, 2 order by count(*) desc, 1, 2 limit 30`, w.args...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var r AdminUsageErrorReason
		if err := rows.Scan(&r.Status, &r.ErrorCode, &r.Count); err != nil {
			rows.Close()
			return out, err
		}
		out.ErrorReasons = append(out.ErrorReasons, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	// Total matching rows + paged request log
	if err := s.pool.QueryRow(ctx, `select count(*) from usage_events where `+where, w.args...).Scan(&out.Total); err != nil {
		return out, err
	}
	limitIdx := len(w.args) + 1
	offsetIdx := len(w.args) + 2
	eventArgs := append(append([]any{}, w.args...), f.Limit, f.Offset)
	rows, err = s.pool.Query(ctx, fmt.Sprintf(`select e.id, e.user_id, e.api_token_id, e.provider_id, e.model_id, e.request_id,
			e.input_tokens, e.output_tokens, e.latency_ms, e.status, coalesce(e.error_code, ''),
			e.catalog_model_id, e.cost_micro, e.discount_bps, e.input_price_micro, e.output_price_micro,
			e.cache_read_tokens, e.cache_write_tokens, e.cache_read_price_micro, e.cache_write_price_micro, e.created_at,
			coalesce(u.email, '')
		from usage_events e left join users u on u.id = e.user_id
		where %s
		order by e.created_at desc, e.id desc
		limit $%d offset $%d`, w.sql("e."), limitIdx, offsetIdx), eventArgs...)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var e AdminUsageEvent
		if err := rows.Scan(&e.ID, &e.UserID, &e.APITokenID, &e.ProviderID, &e.ModelID, &e.RequestID,
			&e.InputTokens, &e.OutputTokens, &e.LatencyMS, &e.Status, &e.ErrorCode,
			&e.CatalogModelID, &e.CostMicro, &e.DiscountBps, &e.InputPriceMicro, &e.OutputPriceMicro,
			&e.CacheReadTokens, &e.CacheWriteTokens, &e.CacheReadPriceMicro, &e.CacheWritePriceMicro, &e.CreatedAt,
			&e.UserEmail); err != nil {
			rows.Close()
			return out, err
		}
		out.Events = append(out.Events, e)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return out, err
	}
	rows.Close()

	// Filter option lists (scoped to the same time window, not the other filters)
	optWhere := `created_at >= $1`
	optRows, err := s.pool.Query(ctx, `select distinct model_id from usage_events where `+optWhere+` order by 1 limit 200`, f.Since)
	if err != nil {
		return out, err
	}
	for optRows.Next() {
		var v string
		if err := optRows.Scan(&v); err != nil {
			optRows.Close()
			return out, err
		}
		out.Models = append(out.Models, v)
	}
	if err := optRows.Err(); err != nil {
		optRows.Close()
		return out, err
	}
	optRows.Close()

	optRows, err = s.pool.Query(ctx, `select distinct provider_id from usage_events where `+optWhere+` order by 1 limit 200`, f.Since)
	if err != nil {
		return out, err
	}
	for optRows.Next() {
		var v string
		if err := optRows.Scan(&v); err != nil {
			optRows.Close()
			return out, err
		}
		out.Providers = append(out.Providers, v)
	}
	if err := optRows.Err(); err != nil {
		optRows.Close()
		return out, err
	}
	optRows.Close()

	optRows, err = s.pool.Query(ctx, `select distinct status from usage_events where `+optWhere+` order by 1 limit 50`, f.Since)
	if err != nil {
		return out, err
	}
	for optRows.Next() {
		var v string
		if err := optRows.Scan(&v); err != nil {
			optRows.Close()
			return out, err
		}
		out.Statuses = append(out.Statuses, v)
	}
	if err := optRows.Err(); err != nil {
		optRows.Close()
		return out, err
	}
	optRows.Close()

	optRows, err = s.pool.Query(ctx, `select distinct error_code from usage_events where `+optWhere+` and error_code is not null and error_code <> '' order by 1 limit 100`, f.Since)
	if err != nil {
		return out, err
	}
	for optRows.Next() {
		var v string
		if err := optRows.Scan(&v); err != nil {
			optRows.Close()
			return out, err
		}
		out.ErrorCodes = append(out.ErrorCodes, v)
	}
	if err := optRows.Err(); err != nil {
		optRows.Close()
		return out, err
	}
	optRows.Close()

	return out, nil
}
