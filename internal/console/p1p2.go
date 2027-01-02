package console

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/316878750/freetoken/internal/httpx"
	"github.com/316878750/freetoken/internal/store"
)

// ---------------------------------------------------------------- CSV helpers

func writeCSV(w http.ResponseWriter, filename string, headers []string, rows [][]string) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	w.WriteHeader(http.StatusOK)
	cw := csv.NewWriter(w)
	_ = cw.Write(headers)
	for _, row := range rows {
		safe := make([]string, len(row))
		for i, cell := range row {
			safe[i] = csvSafeCell(cell)
		}
		_ = cw.Write(safe)
	}
	cw.Flush()
}

// csvSafeCell neutralizes spreadsheet formula injection (CSV/Excel formulas
// starting with =, +, -, @, or a tab/CR prefix) in user-controlled exports.
// Plain numeric values (including negative amounts) are left untouched.
func csvSafeCell(s string) string {
	if s == "" {
		return s
	}
	trimmed := strings.TrimLeft(s, " \t")
	c := s[0]
	if c == '\t' || c == '\r' {
		return "'" + s
	}
	if trimmed == "" {
		return s
	}
	f := trimmed[0]
	if f == '=' || f == '+' || f == '@' || f == '-' {
		if trimmed == s {
			if _, err := strconv.ParseFloat(s, 64); err == nil {
				return s // genuine number like -12.500000
			}
		}
		return "'" + s
	}
	return s
}

// formatMicroUSD renders micro-USD as an exact decimal string with 6 decimals.
func formatMicroUSD(micro int64) string {
	sign := ""
	if micro < 0 {
		sign = "-"
		micro = -micro
	}
	return fmt.Sprintf("%s%d.%06d", sign, micro/1_000_000, micro%1_000_000)
}

func timeOrDash(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func usageCSVRows(events []store.UsageEvent) [][]string {
	rows := make([][]string, 0, len(events))
	for _, e := range events {
		rows = append(rows, []string{
			e.CreatedAt.UTC().Format(time.RFC3339), e.RequestID.String(), e.ProviderID, e.ModelID, e.Status, e.ErrorCode,
			strconv.Itoa(e.InputTokens), strconv.Itoa(e.CacheReadTokens), strconv.Itoa(e.OutputTokens), strconv.Itoa(e.LatencyMS),
			formatMicroUSD(e.CostMicro), strconv.Itoa(e.DiscountBps),
		})
	}
	return rows
}

func orderCSVRows(orders []store.PaymentOrder) [][]string {
	rows := make([][]string, 0, len(orders))
	for _, o := range orders {
		rows = append(rows, []string{
			o.CreatedAt.UTC().Format(time.RFC3339), o.OutTradeNo, strconv.FormatInt(o.UserID, 10), o.UserEmail, o.Plan, o.Provider, o.Status,
			formatMicroUSD(o.AmountMicro), o.Currency, o.CryptoAmount, o.TxHash, timeOrDash(o.PaidAt),
		})
	}
	return rows
}

var orderCSVHeader = []string{"created_at", "out_trade_no", "user_id", "user_email", "plan", "provider", "status", "amount_usd", "currency", "crypto_amount", "tx_hash", "paid_at"}

// ---------------------------------------------------------------- user exports

func (s *Server) handleUsageExport(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	days := 30
	if raw := strings.TrimSpace(r.URL.Query().Get("days")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 365 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_days", "days must be an integer between 1 and 365")
			return
		}
		days = n
	}
	until := time.Now().UTC()
	events, err := s.store.ExportUsageEvents(r.Context(), u.ID, until.AddDate(0, 0, -days), until)
	if err != nil {
		s.logger.Error("usage export failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	writeCSV(w, fmt.Sprintf("usage-%d-days.csv", days),
		[]string{"created_at", "request_id", "provider_id", "model_id", "status", "error_code", "input_tokens", "cache_read_tokens", "output_tokens", "latency_ms", "cost_usd", "discount_bps"},
		usageCSVRows(events))
}

func (s *Server) handleWalletExport(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	entries, err := s.store.ExportWalletLedger(r.Context(), u.ID)
	if err != nil {
		s.logger.Error("wallet export failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	rows := make([][]string, 0, len(entries))
	for _, e := range entries {
		cat := ""
		if e.CatalogModelID != nil {
			cat = strconv.FormatInt(*e.CatalogModelID, 10)
		}
		reqID := ""
		if e.RequestID != nil {
			reqID = e.RequestID.String()
		}
		rows = append(rows, []string{timeOrDash(e.CreatedAt), e.Kind, formatMicroUSD(e.AmountMicro), formatMicroUSD(e.BalanceAfterMicro), e.Note, cat, reqID})
	}
	writeCSV(w, "wallet-ledger.csv", []string{"created_at", "kind", "amount_usd", "balance_after_usd", "note", "catalog_model_id", "request_id"}, rows)
}

func (s *Server) handleOrdersExport(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	orders, err := s.store.ExportPaymentOrdersByUser(r.Context(), u.ID)
	if err != nil {
		s.logger.Error("orders export failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	writeCSV(w, "orders.csv", orderCSVHeader, orderCSVRows(orders))
}

// ---------------------------------------------------------------- admin exports

func (s *Server) handleAdminUsageExport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	days := 7
	if raw := strings.TrimSpace(q.Get("days")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 365 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_days", "days must be an integer between 1 and 365")
			return
		}
		days = n
	}
	var userID int64
	if raw := strings.TrimSpace(q.Get("user_id")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_user_id", "user_id must be a positive integer")
			return
		}
		userID = n
	}
	until := time.Now().UTC()
	events, err := s.store.ExportAdminUsageEvents(r.Context(), store.AdminUsageFilter{
		Since:      until.AddDate(0, 0, -days),
		Until:      until,
		UserID:     userID,
		ModelID:    strings.TrimSpace(q.Get("model")),
		ProviderID: strings.TrimSpace(q.Get("provider")),
		Status:     strings.TrimSpace(q.Get("status")),
		ErrorCode:  strings.TrimSpace(q.Get("error_code")),
		RequestID:  strings.TrimSpace(q.Get("request_id")),
	})
	if err != nil {
		s.logger.Error("admin usage export failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	rows := make([][]string, 0, len(events))
	for _, e := range events {
		rows = append(rows, []string{
			e.CreatedAt.UTC().Format(time.RFC3339), e.RequestID.String(), strconv.FormatInt(e.UserID, 10), e.UserEmail,
			e.ProviderID, e.ModelID, e.Status, e.ErrorCode,
			strconv.Itoa(e.InputTokens), strconv.Itoa(e.CacheReadTokens), strconv.Itoa(e.OutputTokens), strconv.Itoa(e.LatencyMS),
			formatMicroUSD(e.CostMicro),
		})
	}
	writeCSV(w, fmt.Sprintf("admin-usage-%d-days.csv", days),
		[]string{"created_at", "request_id", "user_id", "user_email", "provider_id", "model_id", "status", "error_code", "input_tokens", "cache_read_tokens", "output_tokens", "latency_ms", "cost_usd"}, rows)
}

func (s *Server) handleAdminOrdersExport(w http.ResponseWriter, r *http.Request) {
	orders, err := s.store.ExportPaymentOrdersAdmin(r.Context(), strings.TrimSpace(r.URL.Query().Get("status")))
	if err != nil {
		s.logger.Error("admin orders export failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	writeCSV(w, "admin-orders.csv", orderCSVHeader, orderCSVRows(orders))
}

// ---------------------------------------------------------------- invoices

func (s *Server) handleCreateInvoice(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	order, ok := s.loadUserOrder(w, r)
	if !ok {
		return
	}
	if order.Status != "paid" {
		httpx.WriteError(w, http.StatusBadRequest, "order_not_paid", "invoices can only be issued for paid orders")
		return
	}
	var req struct {
		Title string `json:"title"`
		TaxID string `json:"tax_id"`
		Email string `json:"email"`
	}
	if r.ContentLength > 0 {
		if status, msg, err := httpx.DecodeJSON(w, r, &req, 8<<10); err != nil {
			httpx.WriteError(w, status, "invalid_request", msg)
			return
		}
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = u.DisplayName
	}
	if title == "" {
		title = u.Email
	}
	if utf8Len(title) > 120 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_title", "billing title must be at most 120 characters")
		return
	}
	email := strings.TrimSpace(req.Email)
	if email == "" {
		email = u.Email
	}
	if !strings.Contains(email, "@") || utf8Len(email) > 200 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_email", "billing email must be a valid email address")
		return
	}
	taxID := strings.TrimSpace(req.TaxID)
	if utf8Len(taxID) > 60 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_tax_id", "tax_id must be at most 60 characters")
		return
	}
	if existing, err := s.store.GetInvoiceByOrder(r.Context(), order.ID); err == nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"invoice": existing, "existing": true})
		return
	}
	invID := uuid.New()
	now := time.Now().UTC()
	inv := store.Invoice{
		ID:          invID,
		Number:      "INV-" + now.Format("20060102") + "-" + strings.ToUpper(invID.String()[:8]),
		UserID:      u.ID,
		OrderID:     order.ID,
		Status:      "issued",
		Title:       title,
		TaxID:       taxID,
		Email:       email,
		AmountMicro: order.AmountMicro,
		Currency:    "USD",
	}
	created, err := s.store.CreateInvoice(r.Context(), inv)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			if existing, gerr := s.store.GetInvoiceByOrder(r.Context(), order.ID); gerr == nil {
				httpx.WriteJSON(w, http.StatusOK, map[string]any{"invoice": existing, "existing": true})
				return
			}
		}
		s.logger.Error("create invoice failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, u.ID, "invoice.create", "invoice", created.ID.String(), map[string]any{"number": created.Number, "order_id": order.ID.String(), "amount_micro": created.AmountMicro})
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"invoice": created, "existing": false})
}

func utf8Len(s string) int { return len([]rune(s)) }

func (s *Server) handleListInvoices(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	invoices, err := s.store.ListInvoicesByUser(r.Context(), u.ID)
	if err != nil {
		s.logger.Error("list invoices failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"invoices": invoices})
}

func (s *Server) loadInvoice(w http.ResponseWriter, r *http.Request, allowAdmin bool) (store.Invoice, bool) {
	u := userFrom(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "invoice id is not a valid UUID")
		return store.Invoice{}, false
	}
	inv, err := s.store.GetInvoice(r.Context(), id)
	if err != nil || (inv.UserID != u.ID && !(allowAdmin && u.Role == "admin")) {
		httpx.WriteError(w, http.StatusNotFound, "not_found", "invoice not found")
		return store.Invoice{}, false
	}
	return inv, true
}

func (s *Server) handleGetInvoice(w http.ResponseWriter, r *http.Request) {
	inv, ok := s.loadInvoice(w, r, true)
	if !ok {
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"invoice": inv})
}

// handleDownloadInvoice renders a self-contained, printable HTML invoice.
func (s *Server) handleDownloadInvoice(w http.ResponseWriter, r *http.Request) {
	inv, ok := s.loadInvoice(w, r, true)
	if !ok {
		return
	}
	order, _ := s.store.GetPaymentOrder(r.Context(), inv.OrderID)
	statusLine := "Issued"
	if inv.Status == "void" {
		statusLine = "VOID"
	}
	desc := fmt.Sprintf("freetoken %s plan subscription", order.Plan)
	period := "30 days"
	if order.Kind == "wallet" || order.Plan == "wallet" {
		desc = "freetoken wallet balance top-up"
		period = "—"
	}
	doc := fmt.Sprintf(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Invoice %s</title>
<style>body{font:14px/1.5 system-ui,sans-serif;max-width:760px;margin:40px auto;padding:24px;color:#111}
h1{margin:0 0 4px}.muted{color:#555}.row{display:flex;justify-content:space-between;gap:24px;margin:12px 0}
table{width:100%%;border-collapse:collapse;margin-top:20px}th,td{text-align:left;border-bottom:1px solid #ddd;padding:10px}
.badge{display:inline-block;padding:2px 10px;border:1px solid #888;border-radius:4px;font-weight:600}</style></head>
<body>
<div class="row"><div><h1>INVOICE</h1><div class="muted">freetoken platform billing</div></div>
<div><strong>%s</strong><br><span class="muted">Issued: %s</span><br><span class="badge">%s</span></div></div>
<hr>
<div class="row"><div><strong>Bill to</strong><br>%s<br>Tax ID: %s<br>%s</div>
<div><strong>Payment reference</strong><br>Order: %s<br>Method: %s<br>Paid at: %s</div></div>
<table><thead><tr><th>Description</th><th>Period</th><th>Amount</th></tr></thead>
<tbody><tr><td>%s</td><td>%s</td><td>$%s %s</td></tr></tbody></table>
<p class="muted" style="margin-top:24px">Amounts are denominated in USD. Cryptocurrency payments settle at the network/contract amount recorded on the order; WeChat payments settle in CNY per the applicable exchange rate.</p>
</body></html>`,
		html.EscapeString(inv.Number), html.EscapeString(inv.Number), html.EscapeString(inv.CreatedAt.UTC().Format(time.RFC3339)), html.EscapeString(statusLine),
		html.EscapeString(inv.Title), html.EscapeString(inv.TaxID), html.EscapeString(inv.Email),
		html.EscapeString(order.OutTradeNo), html.EscapeString(order.Provider), html.EscapeString(timeOrDash(order.PaidAt)),
		html.EscapeString(desc), period, formatMicroUSD(inv.AmountMicro), html.EscapeString(inv.Currency))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="invoice-`+inv.Number+`.html"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(doc))
}

func (s *Server) handleAdminListInvoices(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	invoices, total, err := s.store.ListInvoicesAdmin(r.Context(), strings.TrimSpace(q.Get("status")), limit, offset)
	if err != nil {
		s.logger.Error("admin list invoices failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"invoices": invoices, "total": total})
}

func (s *Server) handleAdminVoidInvoice(w http.ResponseWriter, r *http.Request) {
	actor := userFrom(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "invoice id is not a valid UUID")
		return
	}
	voided, err := s.store.VoidInvoice(r.Context(), id)
	if err != nil {
		s.logger.Error("void invoice failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if !voided {
		httpx.WriteError(w, http.StatusConflict, "invoice_not_issued", "invoice is missing or already void")
		return
	}
	inv, err := s.store.GetInvoice(r.Context(), id)
	if err != nil {
		s.logger.Error("reload invoice failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, actor.ID, "invoice.void", "invoice", inv.ID.String(), map[string]any{"number": inv.Number})
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"invoice": inv})
}

// ---------------------------------------------------------------- health check

func (s *Server) handleAdminHealth(w http.ResponseWriter, r *http.Request) {
	checks, err := s.store.ListUpstreamKeyChecks(r.Context(), 100)
	if err != nil {
		s.logger.Error("list upstream key checks failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	interval := s.health.Interval()
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"last":             s.health.Last(),
		"checks":           checks,
		"interval_seconds": int(interval.Seconds()),
		"enabled":          interval > 0,
	})
}

func (s *Server) handleAdminHealthCheck(w http.ResponseWriter, r *http.Request) {
	actor := userFrom(r.Context())
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	report := s.health.Check(ctx)
	if report == nil {
		httpx.WriteError(w, http.StatusServiceUnavailable, "health_unavailable", "health checker is not available")
		return
	}
	s.audit(r, actor.ID, "health.check", "upstream_api_key", "", map[string]any{
		"total": report.Total, "ok": report.OK, "invalid": report.Invalid,
	})
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"report": report, "last": report})
}

// ---------------------------------------------------------------- request logs

func (s *Server) handleAdminRequestLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	until := time.Now().UTC()
	if raw := strings.TrimSpace(q.Get("until")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_until", "until must be an RFC3339 timestamp")
			return
		}
		until = t
	}
	since := until.Add(-24 * time.Hour)
	if raw := strings.TrimSpace(q.Get("since")); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_since", "since must be an RFC3339 timestamp")
			return
		}
		since = t
	} else if raw := strings.TrimSpace(q.Get("hours")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 24*90 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_hours", "hours must be between 1 and 2160")
			return
		}
		since = until.Add(-time.Duration(n) * time.Hour)
	}
	status := 0
	if raw := strings.TrimSpace(q.Get("status")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 100 || n > 599 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_status", "status must be an HTTP status code between 100 and 599")
			return
		}
		status = n
	}
	var userID int64
	if raw := strings.TrimSpace(q.Get("user_id")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_user_id", "user_id must be a positive integer")
			return
		}
		userID = n
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	res, err := s.store.ListRequestLogs(r.Context(), store.RequestLogFilter{
		Since:      since,
		Until:      until,
		Plane:      strings.TrimSpace(q.Get("plane")),
		Method:     strings.TrimSpace(q.Get("method")),
		Route:      strings.TrimSpace(q.Get("route")),
		Status:     status,
		UserID:     userID,
		ProviderID: strings.TrimSpace(q.Get("provider")),
		ModelID:    strings.TrimSpace(q.Get("model")),
		ErrorCode:  strings.TrimSpace(q.Get("error_code")),
		RequestID:  strings.TrimSpace(q.Get("request_id")),
		Query:      strings.TrimSpace(q.Get("q")),
		Limit:      limit,
		Offset:     offset,
	})
	if err != nil {
		s.logger.Error("list request logs failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, res)
}
