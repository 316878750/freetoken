package console

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/316878750/freetoken/internal/httpx"
	"github.com/316878750/freetoken/internal/store"
)

type adminUsageResponse struct {
	Days  int       `json:"days"`
	Since time.Time `json:"since"`
	Until time.Time `json:"until"`
	*store.AdminUsageResult
}

// handleAdminUsage serves global usage aggregates and the request log with
// filters for user, model, provider, status and error code.
func (s *Server) handleAdminUsage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	days := 7
	if raw := strings.TrimSpace(q.Get("days")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 90 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_days", "days must be an integer between 1 and 90")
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
	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 200 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_limit", "limit must be an integer between 1 and 200")
			return
		}
		limit = n
	}
	offset := 0
	if raw := strings.TrimSpace(q.Get("offset")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_offset", "offset must be a non-negative integer")
			return
		}
		offset = n
	}
	status := strings.TrimSpace(q.Get("status"))
	until := time.Now().UTC()
	since := until.AddDate(0, 0, -days)
	res, err := s.store.AdminUsage(r.Context(), store.AdminUsageFilter{
		Since:      since,
		Until:      until,
		UserID:     userID,
		ModelID:    strings.TrimSpace(q.Get("model")),
		ProviderID: strings.TrimSpace(q.Get("provider")),
		Status:     status,
		ErrorCode:  strings.TrimSpace(q.Get("error_code")),
		RequestID:  strings.TrimSpace(q.Get("request_id")),
		Limit:      limit,
		Offset:     offset,
	})
	if err != nil {
		s.logger.Error("admin usage query failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, adminUsageResponse{Days: days, Since: since, Until: until, AdminUsageResult: &res})
}
