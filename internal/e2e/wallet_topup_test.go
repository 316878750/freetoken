package e2e

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/316878750/freetoken/internal/config"
	"github.com/316878750/freetoken/internal/payments"
)

// TestWalletBalanceTopUp covers self-service wallet balance top-ups end to
// end: min/max validation, TRC20 confirmation gating, exact USD crediting
// (ignoring the unique micro offset used to match the transfer), idempotent
// settlement, ledger entry with request_id, plan invariance, admin manual
// settlement and invoice wording.
func TestWalletBalanceTopUp(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	var tronMu sync.Mutex
	var transfers []map[string]any
	tronBlocks := map[string]int64{}
	tronNowBlock := int64(60_000_000)
	tron := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		tronMu.Lock()
		defer tronMu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/wallet/getnowblock":
			_ = json.NewEncoder(w).Encode(map[string]any{"block_header": map[string]any{"raw_data": map[string]any{"number": tronNowBlock}}})
		case r.Method == http.MethodPost && r.URL.Path == "/wallet/gettransactioninfobyid":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{"blockNumber": tronBlocks[body["value"]], "receipt": map[string]any{"result": "SUCCESS"}})
		case strings.Contains(r.URL.Path, "/v1/accounts/") && strings.HasSuffix(r.URL.Path, "/transactions/trc20"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": transfers})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tron.Close()

	e.cfg.Crypto = config.CryptoConfig{
		Address: "TTestAddress1234567890123456789012", RateMicro: 1_000_000, TronGridURL: tron.URL, TRC20Confirmations: 3,
	}

	walletState := func(u *env) (int64, int64) {
		t.Helper()
		st, body := u.do(http.MethodGet, e.console.URL+"/api/wallet", nil, nil)
		if st != http.StatusOK {
			t.Fatalf("get wallet: %d %s", st, body)
		}
		m := decodeMap(t, body)
		w := m["wallet"].(map[string]any)
		b, _ := strconv.ParseInt(strconv.FormatFloat(w["balance_micro"].(float64), 'f', 0, 64), 10, 64)
		tr, _ := strconv.ParseInt(strconv.FormatFloat(w["total_recharged_micro"].(float64), 'f', 0, 64), 10, 64)
		return b, tr
	}

	u := userSession(t, e, "topup@example.com")

	// Plans endpoint advertises top-up limits and methods.
	status, body := u.do(http.MethodGet, e.console.URL+"/api/plans", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("plans: %d %s", status, body)
	}
	pm := decodeMap(t, body)
	if pm["payments_enabled"] != true || pm["topup"] == nil {
		t.Fatalf("topup config missing in plans: %s", body)
	}
	topupCfg := pm["topup"].(map[string]any)
	if int64(topupCfg["min_micro"].(float64)) != payments.MinTopUpMicro || int64(topupCfg["max_micro"].(float64)) != payments.MaxTopUpMicro {
		t.Fatalf("unexpected topup bounds: %v", topupCfg)
	}

	// Bounds validation rejects amounts outside [$1, $10,000].
	for _, amt := range []int64{0, 999999, payments.MaxTopUpMicro + 1} {
		st, b := u.do(http.MethodPost, e.console.URL+"/api/orders", map[string]any{
			"kind": "wallet", "amount_micro": amt, "provider": "usdt",
		}, csrfHeader)
		if st != http.StatusBadRequest {
			t.Fatalf("amount %d should 400, got %d %s", amt, st, b)
		}
	}

	bal0, rec0 := walletState(u)
	const topUpMicro int64 = 12_340_000 // $12.34

	// Create a wallet top-up order.
	status, body = u.do(http.MethodPost, e.console.URL+"/api/orders", map[string]any{
		"kind": "wallet", "amount_micro": topUpMicro, "provider": "usdt",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create wallet order: %d %s", status, body)
	}
	created := decodeMap(t, body)
	oMap := created["order"].(map[string]any)
	orderID := oMap["id"].(string)
	cryptoAmount := oMap["crypto_amount"].(string)
	if oMap["kind"] != "wallet" || oMap["plan"] != "wallet" || int64(oMap["amount_micro"].(float64)) != topUpMicro {
		t.Fatalf("unexpected wallet order fields: %v", oMap)
	}

	// Incoming exact crypto transfer with only 1 confirmation (< required 3).
	tronMu.Lock()
	tronBlocks["tx_topup_1"] = tronNowBlock
	transfers = append(transfers, map[string]any{
		"transaction_id": "tx_topup_1", "token_info": map[string]any{"address": "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", "symbol": "USDT", "decimals": 6},
		"block_timestamp": time.Now().UnixMilli(), "from": "TSender", "to": e.cfg.Crypto.Address,
		"type": "Transfer", "value": amountToMicro(t, cryptoAmount),
	})
	tronMu.Unlock()

	_, body = u.do(http.MethodPost, e.console.URL+"/api/orders/"+orderID+"/check", map[string]any{}, csrfHeader)
	if decodeMap(t, body)["order"].(map[string]any)["status"] != "pending" {
		t.Fatalf("1 confirmation must stay pending: %s", body)
	}
	if b, _ := walletState(u); b != bal0 {
		t.Fatalf("balance must not change before confirmations: got %d want %d", b, bal0)
	}

	// Advance chain head to reach the required confirmation depth.
	tronMu.Lock()
	tronNowBlock += 4
	tronMu.Unlock()
	_, body = u.do(http.MethodPost, e.console.URL+"/api/orders/"+orderID+"/check", map[string]any{}, csrfHeader)
	if decodeMap(t, body)["order"].(map[string]any)["status"] != "paid" {
		t.Fatalf("confirmed wallet order must become paid: %s", body)
	}
	bal1, rec1 := walletState(u)
	if bal1 != bal0+topUpMicro || rec1 != rec0+topUpMicro {
		t.Fatalf("wallet must be credited exact USD amount (ignoring crypto offset): bal %d->%d, recharged %d->%d", bal0, bal1, rec0, rec1)
	}

	// Ledger entry references the order ID via request_id.
	_, body = u.do(http.MethodGet, e.console.URL+"/api/wallet", nil, nil)
	entries := decodeMap(t, body)["ledger"].([]any)
	foundLedger := false
	for _, raw := range entries {
		eMap := raw.(map[string]any)
		if eMap["request_id"] == orderID {
			foundLedger = true
			if eMap["kind"] != "recharge" || int64(eMap["amount_micro"].(float64)) != topUpMicro {
				t.Fatalf("unexpected recharge ledger entry: %v", eMap)
			}
		}
	}
	if !foundLedger {
		t.Fatalf("no wallet_ledger entry with request_id=%s", orderID)
	}

	// User plan stays unchanged.
	_, body = u.do(http.MethodGet, e.console.URL+"/api/me", nil, nil)
	if p := decodeMap(t, body)["user"].(map[string]any)["plan"]; p != "free" {
		t.Fatalf("wallet top-up must not change plan, got %v", p)
	}

	// Re-checking an already paid order is idempotent.
	u.do(http.MethodPost, e.console.URL+"/api/orders/"+orderID+"/check", map[string]any{}, csrfHeader)
	if b, _ := walletState(u); b != bal1 {
		t.Fatalf("re-check double credited wallet: got %d want %d", b, bal1)
	}

	// Invoice wording for wallet top-ups (and CSV/invoice API compatibility).
	status, body = u.do(http.MethodPost, e.console.URL+"/api/orders/"+orderID+"/invoice", map[string]any{"title": "TopUp User"}, csrfHeader)
	if status != http.StatusCreated && status != http.StatusOK {
		t.Fatalf("create invoice for wallet order: %d %s", status, body)
	}
	invID := decodeMap(t, body)["invoice"].(map[string]any)["id"].(string)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.console.URL+"/api/invoices/"+invID+"/download", nil)
	resp, err := u.client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("download invoice: err=%v status=%v", err, resp)
	}
	invBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(invBytes), "freetoken wallet balance top-up") {
		t.Fatalf("invoice missing wallet top-up description: %s", invBytes)
	}

	// Admin manual mark-paid credits a second wallet order too.
	status, body = u.do(http.MethodPost, e.console.URL+"/api/orders", map[string]any{
		"kind": "wallet", "amount_micro": 5_000_000, "provider": "usdt",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create second wallet order: %d %s", status, body)
	}
	order2 := decodeMap(t, body)["order"].(map[string]any)["id"].(string)
	adm := adminSession(t, e)
	status, body = adm.do(http.MethodPost, e.console.URL+"/api/admin/orders/"+order2+"/mark-paid", map[string]any{"note": "bank transfer"}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("admin mark-paid wallet order: %d %s", status, body)
	}
	bal2, _ := walletState(u)
	if bal2 != bal1+5_000_000 {
		t.Fatalf("admin mark-paid did not credit wallet: got %d want %d", bal2, bal1+5_000_000)
	}
}
