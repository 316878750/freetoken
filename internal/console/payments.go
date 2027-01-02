package console

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/316878750/freetoken/internal/httpx"
	"github.com/316878750/freetoken/internal/payments"
	"github.com/316878750/freetoken/internal/store"
)

// writePaymentError maps a payments.Error to a JSON error response.
func (s *Server) writePaymentError(w http.ResponseWriter, err error) {
	var pe *payments.Error
	if errors.As(err, &pe) {
		httpx.WriteError(w, pe.Status, pe.Code, pe.Message)
		return
	}
	s.logger.Error("payment request failed", "error", err)
	httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
}

// handlePlans lists the purchasable plans and available payment methods.
func (s *Server) handlePlans(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	offers := s.payments.Plans()
	methods := s.payments.Methods()
	for i := range offers {
		if offers[i].Plan == u.Plan {
			offers[i].Current = true
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"plans":            offers,
		"methods":          methods,
		"payments_enabled": len(methods) > 0,
		"current_plan":     u.Plan,
		"plan_expires_at":  u.PlanExpiresAt,
		"duration_days":    payments.PlanDurationDays,
		"topup": map[string]any{
			"min_micro":     payments.MinTopUpMicro,
			"max_micro":     payments.MaxTopUpMicro,
			"presets_micro": []int64{10_000_000, 25_000_000, 50_000_000, 100_000_000},
			"available":     len(methods) > 0,
		},
	})
}

func (s *Server) handleCreateOrder(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	var req struct {
		Kind        string `json:"kind"`
		Plan        string `json:"plan"`
		AmountMicro int64  `json:"amount_micro"`
		Provider    string `json:"provider"`
	}
	if status, msg, err := httpx.DecodeJSON(w, r, &req, 4<<10); err != nil {
		httpx.WriteError(w, status, "invalid_request", msg)
		return
	}
	req.Kind = strings.ToLower(strings.TrimSpace(req.Kind))
	req.Plan = strings.ToLower(strings.TrimSpace(req.Plan))
	req.Provider = strings.ToLower(strings.TrimSpace(req.Provider))
	if !s.orderLimiter.Allow(strconv.FormatInt(u.ID, 10)) {
		httpx.WriteError(w, http.StatusTooManyRequests, "too_many_requests", "too many orders; try again later")
		return
	}
	var order *store.PaymentOrder
	var intent *payments.Intent
	var err error
	if req.Kind == payments.KindWallet || (req.Kind == "" && req.Plan == payments.WalletPlan) {
		order, intent, err = s.payments.CreateWalletOrder(r.Context(), u, req.AmountMicro, req.Provider)
	} else {
		order, intent, err = s.payments.CreateOrder(r.Context(), u, req.Plan, req.Provider)
	}
	if err != nil {
		s.writePaymentError(w, err)
		return
	}
	s.audit(r, u.ID, "order.create", "payment_order", order.ID.String(), map[string]any{
		"kind": order.Kind, "plan": order.Plan, "provider": order.Provider, "amount_micro": order.AmountMicro,
	})
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"order": order, "payment": intent})
}

func (s *Server) handleListOrders(w http.ResponseWriter, r *http.Request) {
	u := userFrom(r.Context())
	orders, err := s.store.ListPaymentOrdersByUser(r.Context(), u.ID, 50)
	if err != nil {
		s.logger.Error("list orders failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"orders": orders})
}

// loadUserOrder parses the order id and enforces ownership.
func (s *Server) loadUserOrder(w http.ResponseWriter, r *http.Request) (store.PaymentOrder, bool) {
	u := userFrom(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "order id is not a valid UUID")
		return store.PaymentOrder{}, false
	}
	order, err := s.store.GetPaymentOrder(r.Context(), id)
	if err != nil || order.UserID != u.ID {
		httpx.WriteError(w, http.StatusNotFound, "not_found", "order not found")
		return store.PaymentOrder{}, false
	}
	return order, true
}

// handleGetOrder returns one order and its payment instructions, actively
// checking the provider while the order is still pending.
func (s *Server) handleGetOrder(w http.ResponseWriter, r *http.Request) {
	order, ok := s.loadUserOrder(w, r)
	if !ok {
		return
	}
	s.respondOrder(w, r, order, true)
}

// handleCheckOrder forces a provider check ("I have paid" button).
func (s *Server) handleCheckOrder(w http.ResponseWriter, r *http.Request) {
	order, ok := s.loadUserOrder(w, r)
	if !ok {
		return
	}
	s.respondOrder(w, r, order, true)
}

func (s *Server) respondOrder(w http.ResponseWriter, r *http.Request, order store.PaymentOrder, check bool) {
	var checkErr string
	if check && order.Status == "pending" {
		if _, err := s.payments.CheckOrder(r.Context(), &order); err != nil {
			var pe *payments.Error
			if errors.As(err, &pe) {
				checkErr = pe.Message
			} else {
				s.logger.Warn("order check failed", "order", order.ID.String(), "error", err)
				checkErr = "payment provider check failed"
			}
		}
		fresh, err := s.store.GetPaymentOrder(r.Context(), order.ID)
		if err == nil {
			order = fresh
		}
	}
	resp := map[string]any{"order": order, "payment": s.payments.IntentFor(&order)}
	if checkErr != "" {
		resp["check_error"] = checkErr
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCancelOrder(w http.ResponseWriter, r *http.Request) {
	order, ok := s.loadUserOrder(w, r)
	if !ok {
		return
	}
	cancelled, err := s.store.CancelPaymentOrder(r.Context(), order.ID, order.UserID)
	if err != nil {
		s.logger.Error("cancel order failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if !cancelled {
		httpx.WriteError(w, http.StatusConflict, "order_not_pending", "only pending orders can be cancelled")
		return
	}
	fresh, err := s.store.GetPaymentOrder(r.Context(), order.ID)
	if err != nil {
		s.logger.Error("reload order failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, order.UserID, "order.cancel", "payment_order", order.ID.String(), nil)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"order": fresh})
}

// handleWeChatNotify is the public WeChat Pay callback. The payload is
// decrypted with the API v3 key and then re-confirmed through the signed
// query API before the plan is activated.
func (s *Server) handleWeChatNotify(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"code":"FAIL","message":"bad request"}`))
		return
	}
	if err := s.payments.HandleWeChatNotify(r.Context(), body); err != nil {
		s.logger.Warn("wechat notify rejected", "error", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":"FAIL","message":"not confirmed"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"code":"SUCCESS","message":"OK"}`))
}

// ---------------------------------------------------------------- admin

func (s *Server) handleAdminListOrders(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	status := strings.TrimSpace(q.Get("status"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	orders, total, err := s.store.ListPaymentOrdersAdmin(r.Context(), status, limit, offset)
	if err != nil {
		s.logger.Error("admin list orders failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"orders": orders, "total": total})
}

// handleAdminMarkOrderPaid lets an administrator settle a pending order
// manually (for example a crypto transfer that the explorer API missed).
func (s *Server) handleAdminMarkOrderPaid(w http.ResponseWriter, r *http.Request) {
	actor := userFrom(r.Context())
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "invalid_id", "order id is not a valid UUID")
		return
	}
	var req struct {
		TxHash string `json:"tx_hash"`
		Note   string `json:"note"`
	}
	if r.ContentLength > 0 {
		if status, msg, err := httpx.DecodeJSON(w, r, &req, 4<<10); err != nil {
			httpx.WriteError(w, status, "invalid_request", msg)
			return
		}
	}
	paid, err := s.store.MarkPaymentOrderPaid(r.Context(), id, "admin", strings.TrimSpace(req.TxHash))
	if err != nil {
		s.logger.Error("admin mark order paid failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if !paid {
		httpx.WriteError(w, http.StatusConflict, "order_not_pending", "order is not pending")
		return
	}
	order, err := s.store.GetPaymentOrder(r.Context(), id)
	if err != nil {
		s.logger.Error("reload order failed", "error", err)
		httpx.WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	s.audit(r, actor.ID, "admin.order.mark_paid", "payment_order", id.String(), map[string]any{
		"user_id": order.UserID, "plan": order.Plan, "amount_micro": order.AmountMicro, "note": req.Note,
	})
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"order": order})
}
