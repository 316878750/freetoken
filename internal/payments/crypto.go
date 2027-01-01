package payments

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/316878750/freetoken/internal/store"
)

// TRC20 stablecoin contracts (both use 6 decimals).
const (
	trc20USDTContract = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	trc20USDCContract = "TEkxiTehnzSmSe2XqrBj4w32RUN966rdz8"
)

func cryptoContract(provider string) string {
	if provider == "usdc" {
		return trc20USDCContract
	}
	return trc20USDTContract
}

type tronTransfer struct {
	TransactionID string `json:"transaction_id"`
	TokenInfo     struct {
		Address  string `json:"address"`
		Symbol   string `json:"symbol"`
		Decimals int    `json:"decimals"`
	} `json:"token_info"`
	BlockTimestamp int64  `json:"block_timestamp"`
	From           string `json:"from"`
	To             string `json:"to"`
	Type           string `json:"type"`
	Value          string `json:"value"`
}

// cryptoCheck scans the receiving address' recent TRC20 transfers for the
// order's exact amount and settles the order when found. Matching is on
// (contract, to, exact value, block timestamp after order creation), which is
// why every pending order carries a unique micro-unit offset.
func (s *Service) cryptoCheck(ctx context.Context, order *store.PaymentOrder) (bool, error) {
	expected, ok := parseAmountMicro(order.CryptoAmount)
	if !ok || expected <= 0 {
		return false, &Error{Status: http.StatusBadRequest, Code: "invalid_order", Message: "order has no valid crypto amount"}
	}
	base := strings.TrimRight(s.cfg.Crypto.TronGridURL, "/")
	q := url.Values{}
	q.Set("only_to", "true")
	q.Set("limit", "200")
	q.Set("contract_address", cryptoContract(order.Provider))
	minTS := order.CreatedAt.Add(-2 * time.Minute).UnixMilli()
	q.Set("min_timestamp", strconv.FormatInt(minTS, 10))
	endpoint := base + "/v1/accounts/" + url.PathEscape(order.PayAddress) + "/transactions/trc20?" + q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/json")
	if s.cfg.Crypto.TronAPIKey != "" {
		req.Header.Set("TRON-PRO-API-KEY", s.cfg.Crypto.TronAPIKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return false, &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "TRON grid is unreachable"}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s.logger.Warn("trongrid query failed", "status", resp.StatusCode, "body", string(data))
		return false, &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "TRON grid query failed"}
	}
	var out struct {
		Data []tronTransfer `json:"data"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return false, &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "TRON grid returned an unreadable response"}
	}
	for _, t := range out.Data {
		if t.Type != "" && t.Type != "Transfer" {
			continue
		}
		if t.To != order.PayAddress {
			continue
		}
		if t.BlockTimestamp < minTS {
			continue
		}
		// TronGrid reports the transfer value in the token's smallest unit
		// (micro-USDT for 6-decimal stablecoins), i.e. already in micro units.
		value, perr := strconv.ParseInt(t.Value, 10, 64)
		if perr != nil || value != expected {
			continue
		}
		paid, err := s.store.MarkPaymentOrderPaid(ctx, order.ID, "", t.TransactionID)
		if err != nil {
			if store.IsUniqueViolation(err) {
				// This transaction already settled a different order.
				continue
			}
			return false, err
		}
		if paid {
			return true, nil
		}
		// Another concurrent check settled the order first.
		fresh, gerr := s.store.GetPaymentOrder(ctx, order.ID)
		if gerr != nil {
			return false, gerr
		}
		return fresh.Status == "paid", nil
	}
	return false, nil
}
