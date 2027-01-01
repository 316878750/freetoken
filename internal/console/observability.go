package console

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/316878750/freetoken/internal/httpx"
	"github.com/316878750/freetoken/internal/metrics"
)

// handleMetrics refreshes DB-backed gauges and renders Prometheus text.
func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if !metrics.Authorized(r, s.cfg.MetricsToken) {
		httpx.WriteError(w, http.StatusUnauthorized, "metrics_unauthorized", "metrics requires a valid bearer token")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	metrics.CollectDB(ctx, s.store)
	metrics.Handler(w, r)
}

// handleAdminListAlerts returns recent operational alerts, newest first.
func (s *Server) handleAdminListAlerts(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 200 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_limit", "limit must be an integer between 1 and 200")
			return
		}
		limit = n
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"alerts": s.alerts.List(limit)})
}
