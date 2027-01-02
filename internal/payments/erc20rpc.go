package payments

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/316878750/freetoken/internal/store"
)

// erc20TransferTopic is keccak256("Transfer(address,address,uint256)").
const erc20TransferTopic = "0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

// eth_getLogs scan window and per-request chunk size (keeps public RPC nodes
// from rejecting oversized block ranges).
const (
	rpcScanWindowBlocks = 7200 // ~24 hours at 12s block time
	rpcScanChunkBlocks  = 1800
)

var rpcReqID atomic.Int64

type rpcErrorBody struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcErrorBody   `json:"error"`
}

func (s *Service) rpcCall(ctx context.Context, method string, params any, result any) error {
	id := rpcReqID.Add(1)
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.Crypto.ERC20RPCURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "Ethereum RPC node is unreachable"}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s.logger.Warn("ethereum rpc http error", "method", method, "status", resp.StatusCode)
		return &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "Ethereum RPC node query failed"}
	}
	var out rpcResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "Ethereum RPC node returned an unreadable response"}
	}
	if out.Error != nil {
		s.logger.Warn("ethereum rpc error", "method", method, "code", out.Error.Code, "message", out.Error.Message)
		return &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "Ethereum RPC error: " + out.Error.Message}
	}
	if err := json.Unmarshal(out.Result, result); err != nil {
		return fmt.Errorf("decode rpc %s result: %w", method, err)
	}
	return nil
}

func (s *Service) rpcBlockNumber(ctx context.Context) (int64, error) {
	var raw string
	if err := s.rpcCall(ctx, "eth_blockNumber", []any{}, &raw); err != nil {
		return 0, err
	}
	n, ok := parseChainBlockNumber(raw)
	if !ok || n <= 0 {
		return 0, &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "Ethereum RPC returned an invalid block height"}
	}
	return n, nil
}

func (s *Service) rpcBlockTimestamp(ctx context.Context, blockNum int64) (int64, error) {
	var out struct {
		Timestamp string `json:"timestamp"`
	}
	numHex := fmt.Sprintf("0x%x", blockNum)
	if err := s.rpcCall(ctx, "eth_getBlockByNumber", []any{numHex, false}, &out); err != nil {
		return 0, err
	}
	ts, ok := parseChainBlockNumber(out.Timestamp)
	if !ok {
		return 0, fmt.Errorf("invalid block timestamp %q", out.Timestamp)
	}
	return ts, nil
}

type erc20Log struct {
	Address         string   `json:"address"`
	Topics          []string `json:"topics"`
	Data            string   `json:"data"`
	TransactionHash string   `json:"transactionHash"`
	BlockNumber     string   `json:"blockNumber"`
	Removed         bool     `json:"removed"`
}

func hexToBigInt(raw string) (*big.Int, bool) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		s = s[2:]
	}
	if s == "" {
		return nil, false
	}
	n, ok := new(big.Int).SetString(s, 16)
	return n, ok
}

func paddedTopicAddress(addr string) string {
	return "0x000000000000000000000000" + strings.TrimPrefix(strings.ToLower(addr), "0x")
}

// findERC20RPCPayments scans recent chain logs newest-first for ERC20 Transfer
// events matching contract, recipient, exact token amount, timestamp and
// confirmation depth. Returns matching transaction hashes (newest first).
func (s *Service) findERC20RPCPayments(ctx context.Context, payAddress, contract string, expected, minTS int64, requiredConf int) ([]string, error) {
	latest, err := s.rpcBlockNumber(ctx)
	if err != nil {
		return nil, err
	}
	wantAmount := big.NewInt(expected)
	paddedTo := paddedTopicAddress(payAddress)
	tsCache := map[int64]int64{}
	var hashes []string

	lowerBound := int64(0)
	if latest > rpcScanWindowBlocks {
		lowerBound = latest - rpcScanWindowBlocks
	}
	for chunkEnd := latest; chunkEnd >= lowerBound; {
		chunkStart := chunkEnd - rpcScanChunkBlocks + 1
		if chunkStart < lowerBound {
			chunkStart = lowerBound
		}
		params := []any{map[string]any{
			"address":   contract,
			"fromBlock": fmt.Sprintf("0x%x", chunkStart),
			"toBlock":   fmt.Sprintf("0x%x", chunkEnd),
			"topics":    []any{erc20TransferTopic, nil, paddedTo},
		}}
		var logs []erc20Log
		if err := s.rpcCall(ctx, "eth_getLogs", params, &logs); err != nil {
			return nil, err
		}
		for i := len(logs) - 1; i >= 0; i-- {
			l := logs[i]
			if l.Removed || !strings.EqualFold(l.Address, contract) {
				continue
			}
			if len(l.Topics) < 3 || !strings.EqualFold(l.Topics[2], paddedTo) || l.TransactionHash == "" {
				continue
			}
			val, ok := hexToBigInt(l.Data)
			if !ok || val.Cmp(wantAmount) != 0 {
				continue
			}
			blk, ok := parseChainBlockNumber(l.BlockNumber)
			if !ok || blk < chunkStart || blk > chunkEnd || blk > latest {
				continue
			}
			if requiredConf > 0 && (latest-blk+1) < int64(requiredConf) {
				continue
			}
			ts, cached := tsCache[blk]
			if !cached {
				ts, err = s.rpcBlockTimestamp(ctx, blk)
				if err != nil {
					return nil, err
				}
				tsCache[blk] = ts
			}
			if ts < minTS {
				continue
			}
			hashes = append(hashes, l.TransactionHash)
		}
		chunkEnd = chunkStart - 1
	}
	return hashes, nil
}

// cryptoCheckERC20RPC verifies ERC20 stablecoin transfers via a native
// Ethereum JSON-RPC endpoint (no explorer API key needed) and settles the
// order once a matching transfer reaches the required confirmations.
func (s *Service) cryptoCheckERC20RPC(ctx context.Context, order *store.PaymentOrder, expected int64, contract string) (bool, error) {
	minTS := order.CreatedAt.Add(-2 * time.Minute).Unix()
	hashes, err := s.findERC20RPCPayments(ctx, order.PayAddress, contract, expected, minTS, s.cfg.Crypto.ERC20Confirmations)
	if err != nil {
		return false, err
	}
	for _, txHash := range hashes {
		paid, err := s.store.MarkPaymentOrderPaid(ctx, order.ID, "", txHash)
		if err != nil {
			if store.IsUniqueViolation(err) {
				continue
			}
			return false, err
		}
		if paid {
			return true, nil
		}
		fresh, gerr := s.store.GetPaymentOrder(ctx, order.ID)
		if gerr != nil {
			return false, gerr
		}
		return fresh.Status == "paid", nil
	}
	return false, nil
}
