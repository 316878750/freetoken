package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/316878750/freetoken/internal/config"
)

// TestERC20RPCCryptoPayment exercises ERC20 wallet top-up verification over
// native Ethereum JSON-RPC (eth_getLogs + eth_blockNumber) without any
// explorer API key.
func TestERC20RPCCryptoPayment(t *testing.T) {
	e := setup(t)

	const payAddr = "0x9b1f3494de4034c30b7ffc6916145e801a1c0951"
	const usdtERC20 = "0xdAC17F958D2ee523a2206206994597C13D831ec7"

	var mu sync.Mutex
	latest := int64(20000000)
	blockTS := time.Now().Unix()
	var logs []map[string]any

	rpc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch req.Method {
		case "eth_blockNumber":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": fmt.Sprintf("0x%x", latest)})
		case "eth_getLogs":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": logs})
		case "eth_getBlockByNumber":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"timestamp": fmt.Sprintf("0x%x", blockTS)}})
		default:
			t.Errorf("unexpected RPC method %s", req.Method)
		}
	}))
	defer rpc.Close()

	e.cfg.Crypto = config.CryptoConfig{
		Address:            "TTestAddress1234567890123456789012",
		RateMicro:          1_000_000,
		ERC20Address:       payAddr,
		ERC20APIURL:        "https://api.etherscan.io/v2/api",
		ERC20RPCURL:        rpc.URL,
		ERC20Confirmations: 3,
	}

	u := userSession(t, e, "erc20rpc@example.com")
	walletBal := func() int64 {
		_, body := u.do(http.MethodGet, e.console.URL+"/api/wallet", nil, nil)
		return int64(decodeMap(t, body)["wallet"].(map[string]any)["balance_micro"].(float64))
	}
	bal0 := walletBal()

	status, body := u.do(http.MethodPost, e.console.URL+"/api/orders", map[string]any{
		"kind": "wallet", "amount_micro": 5_000_000, "provider": "usdt_erc20",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create ERC20 top-up order: %d %s", status, body)
	}
	res := decodeMap(t, body)
	oMap := res["order"].(map[string]any)
	orderID := oMap["id"].(string)
	pay := res["payment"].(map[string]any)
	cryptoAmt := oMap["crypto_amount"].(string)
	if pay["network"] != "ERC20" || strings.ToLower(pay["address"].(string)) != strings.ToLower(payAddr) || cryptoAmt == "" {
		t.Fatalf("unexpected ERC20 payment intent: %v", pay)
	}

	microStr := amountToMicro(t, cryptoAmt)
	microInt, err := strconv.ParseInt(microStr, 10, 64)
	if err != nil {
		t.Fatal(err)
	}

	// Matching log with only 1 confirmation (below required 3).
	mu.Lock()
	logs = append(logs, map[string]any{
		"address": usdtERC20, "removed": false,
		"topics": []string{"0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef", "0x0000000000000000000000000000000000000000000000000000000000000001", "0x000000000000000000000000" + strings.TrimPrefix(payAddr, "0x")},
		"data":   fmt.Sprintf("0x%x", microInt), "transactionHash": "0xerc20_tx_1", "blockNumber": fmt.Sprintf("0x%x", latest),
	})
	mu.Unlock()

	_, body = u.do(http.MethodPost, e.console.URL+"/api/orders/"+orderID+"/check", map[string]any{}, csrfHeader)
	if decodeMap(t, body)["order"].(map[string]any)["status"] != "pending" {
		t.Fatalf("under-confirmed ERC20 transfer must stay pending: %s", body)
	}
	if b := walletBal(); b != bal0 {
		t.Fatalf("balance must not change before confirmations: %d", b)
	}

	mu.Lock()
	latest += 3
	mu.Unlock()
	_, body = u.do(http.MethodPost, e.console.URL+"/api/orders/"+orderID+"/check", map[string]any{}, csrfHeader)
	if decodeMap(t, body)["order"].(map[string]any)["status"] != "paid" {
		t.Fatalf("confirmed ERC20 transfer must settle: %s", body)
	}
	if b := walletBal(); b != bal0+5_000_000 {
		t.Fatalf("wallet credited wrong amount: got %d want %d", b, bal0+5_000_000)
	}
}
