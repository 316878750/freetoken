package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// RequestLogRow is one persisted HTTP request log entry enriched with the
// owner email for admin queries.
type RequestLogRow struct {
	ID         int64     `json:"id"`
	RequestID  string    `json:"request_id"`
	Plane      string    `json:"plane"`
	Method     string    `json:"method"`
	Path       string    `json:"path"`
	Route      string    `json:"route"`
	Status     int       `json:"status"`
	DurationMS float64   `json:"duration_ms"`
	Bytes      int64     `json:"bytes"`
	IP         string    `json:"ip"`
	UserAgent  string    `json:"user_agent"`
	UserID     *int64    `json:"user_id,omitempty"`
	UserEmail  string    `json:"user_email,omitempty"`
	ProviderID string    `json:"provider_id,omitempty"`
	ModelID    string    `json:"model_id,omitempty"`
	ErrorCode  string    `json:"error_code,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// RequestLogInput is the write-side shape used by the async log writer.
type RequestLogInput struct {
	RequestID  string
	Plane      string
	Method     string
	Path       string
	Route      string
	Status     int
	DurationMS float64
	Bytes      int64
	IP         string
	UserAgent  string
	UserID     int64
	ProviderID string
	ModelID    string
	ErrorCode  string
	CreatedAt  time.Time
}

// InsertRequestLog appends one HTTP request log row.
func (s *Store) InsertRequestLog(ctx context.Context, l RequestLogInput) error {
	var userID *int64
	if l.UserID > 0 {
		id := l.UserID
		userID = &id
	}
	createdAt := l.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	_, err := s.pool.Exec(ctx, `insert into request_logs
		(request_id, plane, method, path, route, status, duration_ms, bytes, ip, user_agent, user_id, provider_id, model_id, error_code, created_at)
		values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`,
		l.RequestID, l.Plane, l.Method, l.Path, l.Route, l.Status, l.DurationMS, l.Bytes, l.IP, l.UserAgent,
		userID, l.ProviderID, l.ModelID, l.ErrorCode, createdAt)
	return err
}

// InsertRequestLogs batch-inserts request logs inside one round trip.
func (s *Store) InsertRequestLogs(ctx context.Context, logs []RequestLogInput) error {
	if len(logs) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString(`insert into request_logs (request_id, plane, method, path, route, status, duration_ms, bytes, ip, user_agent, user_id, provider_id, model_id, error_code, created_at) values `)
	args := make([]any, 0, len(logs)*15)
	for i, l := range logs {
		if i > 0 {
			b.WriteByte(',')
		}
		n := len(args)
		fmt.Fprintf(&b, "($%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d,$%d)",
			n+1, n+2, n+3, n+4, n+5, n+6, n+7, n+8, n+9, n+10, n+11, n+12, n+13, n+14, n+15)
		var userID *int64
		if l.UserID > 0 {
			id := l.UserID
			userID = &id
		}
		createdAt := l.CreatedAt
		if createdAt.IsZero() {
			createdAt = time.Now().UTC()
		}
		args = append(args, l.RequestID, l.Plane, l.Method, l.Path, l.Route, l.Status, l.DurationMS, l.Bytes, l.IP, l.UserAgent,
			userID, l.ProviderID, l.ModelID, l.ErrorCode, createdAt)
	}
	_, err := s.pool.Exec(ctx, b.String(), args...)
	return err
}

// RequestLogFilter narrows GET /api/admin/request-logs.
type RequestLogFilter struct {
	Since      time.Time
	Until      time.Time
	Plane      string
	Method     string
	Route      string
	Status     int
	UserID     int64
	ProviderID string
	ModelID    string
	ErrorCode  string
	RequestID  string
	Query      string
	Limit      int
	Offset     int
}

// RequestLogResult is the payload of the admin request log query.
type RequestLogResult struct {
	Logs    []RequestLogRow `json:"logs"`
	Total   int64           `json:"total"`
	Planes  []string        `json:"planes"`
	Routes  []string        `json:"routes"`
	Methods []string        `json:"methods"`
}

// ListRequestLogs queries persisted HTTP request logs with filters.
func (s *Store) ListRequestLogs(ctx context.Context, f RequestLogFilter) (RequestLogResult, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	if f.Offset < 0 {
		f.Offset = 0
	}
	out := RequestLogResult{Logs: []RequestLogRow{}, Planes: []string{}, Routes: []string{}, Methods: []string{}}
	clauses := []string{"true"}
	args := []any{}
	add := func(tpl string, arg any) {
		args = append(args, arg)
		clauses = append(clauses, fmt.Sprintf(tpl, len(args)))
	}
	if !f.Since.IsZero() {
		add("l.created_at >= $%d", f.Since)
	}
	if !f.Until.IsZero() {
		add("l.created_at <= $%d", f.Until)
	}
	if f.Plane != "" {
		add("l.plane = $%d", f.Plane)
	}
	if f.Method != "" {
		add("l.method = $%d", strings.ToUpper(f.Method))
	}
	if f.Route != "" {
		add("l.route = $%d", f.Route)
	}
	if f.Status > 0 {
		add("l.status = $%d", f.Status)
	}
	if f.UserID > 0 {
		add("l.user_id = $%d", f.UserID)
	}
	if f.ProviderID != "" {
		add("l.provider_id = $%d", f.ProviderID)
	}
	if f.ModelID != "" {
		add("l.model_id = $%d", f.ModelID)
	}
	if f.ErrorCode != "" {
		add("l.error_code = $%d", f.ErrorCode)
	}
	if f.RequestID != "" {
		add("l.request_id = $%d", f.RequestID)
	}
	if f.Query != "" {
		add("(l.path ilike $%d or l.route ilike $%d or l.user_agent ilike $%d or l.model_id ilike $%d)", "%"+f.Query+"%")
		// The placeholder appears four times; rewrite the clause explicitly.
		clauses[len(clauses)-1] = fmt.Sprintf("(l.path ilike $%d or l.route ilike $%d or l.user_agent ilike $%d or l.model_id ilike $%d)", len(args), len(args), len(args), len(args))
	}
	where := strings.Join(clauses, " and ")
	if err := s.pool.QueryRow(ctx, `select count(*) from request_logs l where `+where, args...).Scan(&out.Total); err != nil {
		return out, err
	}
	pageArgs := append(append([]any{}, args...), f.Limit, f.Offset)
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`select l.id, l.request_id, l.plane, l.method, l.path, l.route, l.status, l.duration_ms, l.bytes,
			l.ip, l.user_agent, l.user_id, coalesce(u.email, ''), l.provider_id, l.model_id, l.error_code, l.created_at
		from request_logs l left join users u on u.id = l.user_id
		where %s order by l.created_at desc, l.id desc limit $%d offset $%d`, where, len(args)+1, len(args)+2), pageArgs...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var r RequestLogRow
		if err := rows.Scan(&r.ID, &r.RequestID, &r.Plane, &r.Method, &r.Path, &r.Route, &r.Status, &r.DurationMS, &r.Bytes,
			&r.IP, &r.UserAgent, &r.UserID, &r.UserEmail, &r.ProviderID, &r.ModelID, &r.ErrorCode, &r.CreatedAt); err != nil {
			return out, err
		}
		out.Logs = append(out.Logs, r)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	// Filter option lists scoped to the same time window.
	optSince := f.Since
	if optSince.IsZero() {
		optSince = time.Now().UTC().AddDate(0, 0, -7)
	}
	for _, opt := range []struct {
		dest *[]string
		sql  string
	}{
		{&out.Planes, `select distinct plane from request_logs where created_at >= $1 order by 1 limit 10`},
		{&out.Routes, `select distinct route from request_logs where created_at >= $1 order by 1 limit 200`},
		{&out.Methods, `select distinct method from request_logs where created_at >= $1 order by 1 limit 20`},
	} {
		optRows, err := s.pool.Query(ctx, opt.sql, optSince)
		if err != nil {
			return out, err
		}
		for optRows.Next() {
			var v string
			if err := optRows.Scan(&v); err != nil {
				optRows.Close()
				return out, err
			}
			*opt.dest = append(*opt.dest, v)
		}
		if err := optRows.Err(); err != nil {
			optRows.Close()
			return out, err
		}
		optRows.Close()
	}
	return out, nil
}
