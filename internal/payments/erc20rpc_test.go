package payments

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/316878750/freetoken/internal/config"
)

func TestExplorerEndpointMergesQuery(t *testing.T) {
	q := url.Values{}
	q.Set("module", "proxy")
	q.Set("action", "eth_blockNumber")

	got, err := explorerEndpoint("https://api.etherscan.io/v2/api", q)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(got)
	if u.Query().Get("chainid") != "1" || u.Query().Get("module") != "proxy" {
		t.Fatalf("etherscan v2 missing chainid=1: %s", got)
	}

	got2, err := explorerEndpoint("https://api.etherscan.io/v2/api?chainid=56", q)
	if err != nil {
		t.Fatal(err)
	}
	u2, _ := url.Parse(got2)
	if u2.Query().Get("chainid") != "56" || u2.Query().Get("module") != "proxy" {
		t.Fatalf("existing chainid must be preserved: %s", got2)
	}
}

func TestFindERC20RPCPaymentsFiltering(t *testing.T) {
	payAddr := "0x9b1f3494de4034c30b7ffc6916145e801a1c0951"
	contract := "0xdAC17F958D2ee523a2206206994597C13D831ec7"
	now := time.Now().Unix()
	const latest = int64(100000)
	const recentBlock = int64(99985) // 16 confirmations from latest (>= 12)

	logs := []map[string]any{
		// Exact match, old enough confirmation-wise.
		{
			"address": contract, "removed": false,
			"topics":          []string{erc20TransferTopic, "0x0", paddedTopicAddress(payAddr)},
			"data":            "0xbb8", // 3000 base units
			"transactionHash": "0xgood1", "blockNumber": fmt.Sprintf("0x%x", recentBlock),
		},
		// Under-confirmed (1 confirmation).
		{
			"address": contract, "removed": false,
			"topics": []string{erc20TransferTopic, "0x0", paddedTopicAddress(payAddr)},
			"data":   "0xbb8", "transactionHash": "0xtoo_new", "blockNumber": fmt.Sprintf("0x%x", latest),
		},
		// Wrong amount (3001).
		{
			"address": contract, "removed": false,
			"topics": []string{erc20TransferTopic, "0x0", paddedTopicAddress(payAddr)},
			"data":   "0xbb9", "transactionHash": "0xwrong_amt", "blockNumber": fmt.Sprintf("0x%x", recentBlock),
		},
		// Removed (reorged out).
		{
			"address": contract, "removed": true,
			"topics": []string{erc20TransferTopic, "0x0", paddedTopicAddress(payAddr)},
			"data":   "0xbb8", "transactionHash": "0xremoved", "blockNumber": fmt.Sprintf("0x%x", recentBlock),
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "eth_blockNumber":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": fmt.Sprintf("0x%x", latest)})
		case "eth_getLogs":
			var p []map[string]any
			_ = json.Unmarshal(req.Params, &p)
			topics := p[0]["topics"].([]any)
			if len(topics) != 3 || topics[2].(string) != paddedTopicAddress(payAddr) {
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": []any{}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": logs})
		case "eth_getBlockByNumber":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": map[string]any{"timestamp": fmt.Sprintf("0x%x", now)}})
		default:
			t.Errorf("unexpected RPC method %s", req.Method)
		}
	}))
	defer srv.Close()

	s := New(nil, &config.Config{Crypto: config.CryptoConfig{ERC20RPCURL: srv.URL}}, nil)
	hashes, err := s.findERC20RPCPayments(context.Background(), payAddr, contract, 3000, now-120, 12)
	if err != nil {
		t.Fatal(err)
	}
	if len(hashes) != 1 || hashes[0] != "0xgood1" {
		t.Fatalf("expected only 0xgood1 to match, got %v", hashes)
	}
}
