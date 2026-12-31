package console

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/316878750/freetoken/internal/httpx"
	"github.com/316878750/freetoken/internal/store"
)

// ---------------------------------------------------------------- model groups

func (s *Server) handleAdminListModelGroups(w http.ResponseWriter, r *http.Request) {
	groups, err := s.store.ListModelGroups(r.Context())
	if err != nil {
		s.logger.Error("list model groups failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if groups == nil {
		groups = []store.ModelGroup{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"groups": groups})
}

func normalizeGroup(g *store.ModelGroup) (code, msg string) {
	g.Name = strings.TrimSpace(g.Name)
	g.Description = strings.TrimSpace(g.Description)
	if g.Name == "" || utf8.RuneCountInString(g.Name) > 60 {
		return "invalid_name", "name is required and must be at most 60 characters"
	}
	if utf8.RuneCountInString(g.Description) > 300 {
		return "invalid_description", "description must be at most 300 characters"
	}
	if g.DiscountBps < 1 || g.DiscountBps > 10000 {
		return "invalid_discount", "discount_bps must be between 1 and 10000 (0.0001–1.0000)"
	}
	if g.SortOrder < 0 || g.SortOrder > 100000 {
		return "invalid_sort_order", "sort_order must be between 0 and 100000"
	}
	return "", ""
}

func (s *Server) handleAdminCreateModelGroup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		DiscountBps *int   `json:"discount_bps"`
		SortOrder   *int   `json:"sort_order"`
		Enabled     *bool  `json:"enabled"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	g := store.ModelGroup{
		Name:        req.Name,
		Description: req.Description,
		DiscountBps: 10000,
		Enabled:     true,
	}
	if req.DiscountBps != nil {
		g.DiscountBps = *req.DiscountBps
	}
	if req.SortOrder != nil {
		g.SortOrder = *req.SortOrder
	}
	if req.Enabled != nil {
		g.Enabled = *req.Enabled
	}
	if code, msg := normalizeGroup(&g); msg != "" {
		httpx.WriteError(w, http.StatusBadRequest, code, msg)
		return
	}
	created, err := s.store.CreateModelGroup(r.Context(), g)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			httpx.WriteError(w, http.StatusConflict, "group_exists", "a model group with that name already exists")
			return
		}
		s.logger.Error("create model group failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	u := userFrom(r.Context())
	s.audit(r, u.ID, "admin.group.create", "model_group", strconv.FormatInt(created.ID, 10), map[string]any{"name": created.Name, "discount_bps": created.DiscountBps})
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"group": created})
}

func (s *Server) handleAdminUpdateModelGroup(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "group id must be a positive integer")
		return
	}
	existing, err := s.store.GetModelGroup(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "model group not found")
			return
		}
		s.logger.Error("load model group failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	var patch struct {
		Name        *string `json:"name"`
		Description *string `json:"description"`
		DiscountBps *int    `json:"discount_bps"`
		SortOrder   *int    `json:"sort_order"`
		Enabled     *bool   `json:"enabled"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &patch, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	if patch.Name != nil {
		existing.Name = *patch.Name
	}
	if patch.Description != nil {
		existing.Description = *patch.Description
	}
	if patch.DiscountBps != nil {
		existing.DiscountBps = *patch.DiscountBps
	}
	if patch.SortOrder != nil {
		existing.SortOrder = *patch.SortOrder
	}
	if patch.Enabled != nil {
		existing.Enabled = *patch.Enabled
	}
	if code, msg := normalizeGroup(&existing); msg != "" {
		httpx.WriteError(w, http.StatusBadRequest, code, msg)
		return
	}
	updated, err := s.store.UpdateModelGroup(r.Context(), existing)
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			httpx.WriteError(w, http.StatusConflict, "group_exists", "a model group with that name already exists")
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "model group not found")
			return
		}
		s.logger.Error("update model group failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	u := userFrom(r.Context())
	s.audit(r, u.ID, "admin.group.update", "model_group", strconv.FormatInt(updated.ID, 10), map[string]any{"name": updated.Name, "discount_bps": updated.DiscountBps, "enabled": updated.Enabled})
	updated.ModelCount = existing.ModelCount
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"group": updated})
}

func (s *Server) handleAdminDeleteModelGroup(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "group id must be a positive integer")
		return
	}
	if err := s.store.DeleteModelGroup(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "model group not found")
			return
		}
		s.logger.Error("delete model group failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	u := userFrom(r.Context())
	s.audit(r, u.ID, "admin.group.delete", "model_group", strconv.FormatInt(id, 10), nil)
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------- special discounts

func (s *Server) handleAdminListDiscounts(w http.ResponseWriter, r *http.Request) {
	limit := 200
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	list, err := s.store.ListUserModelDiscounts(r.Context(), limit)
	if err != nil {
		s.logger.Error("list discounts failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if list == nil {
		list = []store.UserModelDiscount{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"discounts": list})
}

func (s *Server) handleAdminUpsertDiscount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UserID         int64   `json:"user_id"`
		CatalogModelID int64   `json:"catalog_model_id"`
		DiscountBps    *int    `json:"discount_bps"`
		Note           string  `json:"note"`
		ExpiresAt      *string `json:"expires_at"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	if req.UserID <= 0 || req.CatalogModelID <= 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_target", "user_id and catalog_model_id are required")
		return
	}
	if req.DiscountBps == nil || *req.DiscountBps < 1 || *req.DiscountBps > 10000 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_discount", "discount_bps must be between 1 and 10000 (0.0001–1.0000)")
		return
	}
	note := strings.TrimSpace(req.Note)
	if utf8.RuneCountInString(note) > 200 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_note", "note must be at most 200 characters")
		return
	}
	var expires *time.Time
	if req.ExpiresAt != nil && strings.TrimSpace(*req.ExpiresAt) != "" {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(*req.ExpiresAt))
		if err != nil {
			if t2, err2 := time.Parse("2006-01-02", strings.TrimSpace(*req.ExpiresAt)); err2 == nil {
				t = t2
			} else {
				httpx.WriteError(w, http.StatusBadRequest, "invalid_expires_at", "expires_at must be an RFC3339 timestamp or a date (YYYY-MM-DD)")
				return
			}
		}
		expires = &t
	}
	if _, err := s.store.GetUserByID(r.Context(), req.UserID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusBadRequest, "unknown_user", "user not found")
			return
		}
		s.logger.Error("load user failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if _, err := s.store.GetModelByID(r.Context(), req.CatalogModelID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusBadRequest, "unknown_model", "model not found")
			return
		}
		s.logger.Error("load model failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	actor := userFrom(r.Context())
	saved, err := s.store.UpsertUserModelDiscount(r.Context(), store.UserModelDiscount{
		UserID:         req.UserID,
		CatalogModelID: req.CatalogModelID,
		DiscountBps:    *req.DiscountBps,
		Note:           note,
		ExpiresAt:      expires,
		CreatedBy:      &actor.ID,
	})
	if err != nil {
		s.logger.Error("upsert discount failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, actor.ID, "admin.discount.set", "user_model_discount", strconv.FormatInt(req.UserID, 10)+":"+strconv.FormatInt(req.CatalogModelID, 10),
		map[string]any{"user_id": req.UserID, "catalog_model_id": req.CatalogModelID, "discount_bps": saved.DiscountBps})
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"discount": saved})
}

func (s *Server) handleAdminDeleteDiscount(w http.ResponseWriter, r *http.Request) {
	userID, err1 := strconv.ParseInt(chi.URLParam(r, "userId"), 10, 64)
	catalogModelID, err2 := strconv.ParseInt(chi.URLParam(r, "modelId"), 10, 64)
	if err1 != nil || err2 != nil || userID <= 0 || catalogModelID <= 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "user id and catalog model id must be positive integers")
		return
	}
	if err := s.store.DeleteUserModelDiscount(r.Context(), userID, catalogModelID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "discount not found")
			return
		}
		s.logger.Error("delete discount failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	u := userFrom(r.Context())
	s.audit(r, u.ID, "admin.discount.delete", "user_model_discount", strconv.FormatInt(userID, 10)+":"+strconv.FormatInt(catalogModelID, 10),
		map[string]any{"user_id": userID, "catalog_model_id": catalogModelID})
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------- users

func (s *Server) handleAdminListUsers(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("query"))
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	plan := strings.TrimSpace(r.URL.Query().Get("plan"))
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	offset := 0
	if raw := r.URL.Query().Get("offset"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			offset = n
		}
	}
	if status != "" && status != "active" && status != "suspended" && status != "deleted" {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_status", "status must be active, suspended or deleted")
		return
	}
	if plan != "" && plan != "free" && plan != "plus" && plan != "pro" && plan != "team" {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_plan", "plan must be free, plus, pro or team")
		return
	}
	users, err := s.store.ListUsers(r.Context(), q, status, plan, limit, offset)
	if err != nil {
		s.logger.Error("list users failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if users == nil {
		users = []store.AdminUserView{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"users": users, "limit": limit, "offset": offset})
}

// handleAdminGetUser returns one user with wallet, ledger and recent usage.
func (s *Server) handleAdminGetUser(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "user id must be a positive integer")
		return
	}
	user, err := s.store.GetUserDetail(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "user not found")
			return
		}
		s.logger.Error("load user failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	ledger, err := s.store.ListWalletLedger(r.Context(), id, 50)
	if err != nil {
		s.logger.Error("load wallet ledger failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if ledger == nil {
		ledger = []store.WalletLedgerEntry{}
	}
	since := time.Now().UTC().AddDate(0, 0, -30)
	events, err := s.store.ListUsageEvents(r.Context(), id, since, 50)
	if err != nil {
		s.logger.Error("load usage events failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if events == nil {
		events = []store.UsageEvent{}
	}
	usage, err := s.store.UsageSummary(r.Context(), id, since)
	if err != nil {
		s.logger.Error("usage summary failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"user":         user,
		"wallet":       store.Wallet{UserID: user.ID, BalanceMicro: user.BalanceMicro, TotalRechargedMicro: user.TotalRechargedMicro, TotalSpentMicro: user.TotalSpentMicro},
		"ledger":       ledger,
		"usage_30d":    usage,
		"usage_events": events,
	})
}

func validPlan(p string) bool { return p == "free" || p == "plus" || p == "pro" || p == "team" }
func validUserStatus(s string) bool {
	return s == "active" || s == "suspended" || s == "deleted"
}
func validRole(r string) bool { return r == "user" || r == "admin" }

func (s *Server) handleAdminUpdateUser(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "user id must be a positive integer")
		return
	}
	var patch struct {
		Plan   *string `json:"plan"`
		Status *string `json:"status"`
		Role   *string `json:"role"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &patch, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	target, err := s.store.GetUserByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "user not found")
			return
		}
		s.logger.Error("load user failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	actor := userFrom(r.Context())
	if patch.Plan != nil && !validPlan(*patch.Plan) {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_plan", "plan must be free, plus, pro or team")
		return
	}
	if patch.Status != nil && !validUserStatus(*patch.Status) {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_status", "status must be active, suspended or deleted")
		return
	}
	if patch.Role != nil && !validRole(*patch.Role) {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_role", "role must be user or admin")
		return
	}
	// Guards: an admin cannot ban or demote themselves, and the platform must
	// keep at least one active admin.
	if id == actor.ID {
		if patch.Status != nil && *patch.Status != "active" {
			httpx.WriteError(w, http.StatusBadRequest, "self_guard", "you cannot suspend or delete your own account")
			return
		}
		if patch.Role != nil && *patch.Role != "admin" {
			httpx.WriteError(w, http.StatusBadRequest, "self_guard", "you cannot remove your own admin role")
			return
		}
	}
	losingAdmin := target.Role == "admin" && target.Status == "active" &&
		((patch.Role != nil && *patch.Role != "admin") || (patch.Status != nil && *patch.Status != "active"))
	if losingAdmin {
		n, err := s.store.CountAdmins(r.Context())
		if err != nil {
			s.logger.Error("count admins failed", "error", err)
			httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		if n <= 1 {
			httpx.WriteError(w, http.StatusConflict, "last_admin", "cannot demote or suspend the last active administrator")
			return
		}
	}
	updated, err := s.store.UpdateUserAdmin(r.Context(), id, store.UserAdminPatch{Plan: patch.Plan, Status: patch.Status, Role: patch.Role})
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "user not found")
			return
		}
		s.logger.Error("update user failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, actor.ID, "admin.user.update", "user", strconv.FormatInt(id, 10), map[string]any{
		"plan": updated.Plan, "status": updated.Status, "role": updated.Role,
	})
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"user": updated})
}

// handleAdminWallet adjusts a user's wallet: {"kind":"recharge"|"adjust","amount_micro":N,"note":""}.
func (s *Server) handleAdminWallet(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "user id must be a positive integer")
		return
	}
	var req struct {
		Kind        string `json:"kind"`
		AmountMicro int64  `json:"amount_micro"`
		Note        string `json:"note"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 8<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	note := strings.TrimSpace(req.Note)
	if utf8.RuneCountInString(note) > 200 {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_note", "note must be at most 200 characters")
		return
	}
	const maxAmount int64 = 1_000_000 * 1_000_000 // ¥1,000,000 in micro-CNY
	if _, err := s.store.GetUserByID(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			httpx.WriteError(w, http.StatusNotFound, "not_found", "user not found")
			return
		}
		s.logger.Error("load user failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	actor := userFrom(r.Context())
	var wallet store.Wallet
	switch req.Kind {
	case "recharge":
		if req.AmountMicro <= 0 || req.AmountMicro > maxAmount {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_amount", "recharge amount_micro must be between 1 and 1000000000000 (¥1,000,000)")
			return
		}
		wallet, err = s.store.AdminRecharge(r.Context(), id, req.AmountMicro, note, actor.ID)
	case "adjust":
		if req.AmountMicro == 0 || req.AmountMicro > maxAmount || req.AmountMicro < -maxAmount {
			httpx.WriteError(w, http.StatusBadRequest, "invalid_amount", "adjust amount_micro must be non-zero and within ±1000000000000 (¥1,000,000)")
			return
		}
		wallet, err = s.store.AdminAdjust(r.Context(), id, req.AmountMicro, note, actor.ID)
		if errors.Is(err, store.ErrConflict) {
			httpx.WriteError(w, http.StatusConflict, "insufficient_balance", "adjustment would make the balance negative")
			return
		}
	default:
		httpx.WriteError(w, http.StatusBadRequest, "invalid_kind", "kind must be \"recharge\" or \"adjust\"")
		return
	}
	if err != nil {
		s.logger.Error("wallet update failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	action := "admin.user.recharge"
	if req.Kind == "adjust" {
		action = "admin.user.adjust"
	}
	s.audit(r, actor.ID, action, "user", strconv.FormatInt(id, 10), map[string]any{
		"amount_micro": req.AmountMicro, "balance_after_micro": wallet.BalanceMicro, "note": note,
	})
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"wallet": wallet})
}
