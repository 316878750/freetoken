package payments

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

// ERC20 stablecoin contracts on Ethereum mainnet (both use 6 decimals).
const (
	erc20USDTContract = "0xdAC17F958D2ee523a2206206994597C13D831ec7"
	erc20USDCContract = "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"
)

func cryptoContract(provider string) string {
	if strings.HasSuffix(provider, "_erc20") {
		if strings.HasPrefix(provider, "usdc") {
			return erc20USDCContract
		}
		return erc20USDTContract
	}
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

func (s *Service) tronPost(ctx context.Context, base, path string, body any, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+path, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if s.cfg.Crypto.TronAPIKey != "" {
		req.Header.Set("TRON-PRO-API-KEY", s.cfg.Crypto.TronAPIKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "TRON grid is unreachable"}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s.logger.Warn("trongrid wallet rpc failed", "path", path, "status", resp.StatusCode, "body", string(data))
		return &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "TRON grid query failed"}
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "TRON grid returned an unreadable response"}
	}
	return nil
}

func (s *Service) tronNowBlock(ctx context.Context, base string) (int64, error) {
	var out struct {
		BlockHeader struct {
			RawData struct {
				Number int64 `json:"number"`
			} `json:"raw_data"`
		} `json:"block_header"`
	}
	if err := s.tronPost(ctx, base, "/wallet/getnowblock", map[string]any{}, &out); err != nil {
		return 0, err
	}
	if out.BlockHeader.RawData.Number <= 0 {
		return 0, &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "TRON grid returned an invalid block height"}
	}
	return out.BlockHeader.RawData.Number, nil
}

// tronTxConfirmation returns (confirmed, err): confirmed is false when the
// transaction failed on-chain, is not yet in a block, or has fewer than
// required confirmations.
func (s *Service) tronTxConfirmation(ctx context.Context, base, txID string, nowBlock int64, required int) (bool, error) {
	if txID == "" {
		return false, nil
	}
	var out struct {
		BlockNumber int64 `json:"blockNumber"`
		Receipt     struct {
			Result string `json:"result"`
		} `json:"receipt"`
	}
	if err := s.tronPost(ctx, base, "/wallet/gettransactioninfobyid", map[string]string{"value": txID}, &out); err != nil {
		return false, err
	}
	if out.Receipt.Result != "" && !strings.EqualFold(out.Receipt.Result, "SUCCESS") {
		return false, nil
	}
	if out.BlockNumber <= 0 || out.BlockNumber > nowBlock {
		return false, nil
	}
	conf := nowBlock - out.BlockNumber + 1
	return conf >= int64(required), nil
}

// cryptoCheck scans the receiving address' recent TRC20 transfers for the
// order's exact amount and settles the order when found. Matching is on
// (contract, to, exact value, block timestamp after order creation, execution
// result and confirmation depth), which is why every pending order carries a
// unique micro-unit offset.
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
	contract := cryptoContract(order.Provider)
	requiredConf := s.cfg.Crypto.TRC20Confirmations
	var nowBlock int64
	var nowBlockLoaded bool
	for _, t := range out.Data {
		if t.Type != "" && t.Type != "Transfer" {
			continue
		}
		if t.To != order.PayAddress {
			continue
		}
		// Verify the token contract and decimals on each returned record rather
		// than trusting the query parameter alone.
		if t.TokenInfo.Address != contract || (t.TokenInfo.Decimals != 0 && t.TokenInfo.Decimals != 6) {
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
		if requiredConf > 0 {
			if !nowBlockLoaded {
				nowBlock, err = s.tronNowBlock(ctx, base)
				if err != nil {
					return false, err
				}
				nowBlockLoaded = true
			}
			okConf, err := s.tronTxConfirmation(ctx, base, t.TransactionID, nowBlock, requiredConf)
			if err != nil {
				return false, err
			}
			if !okConf {
				continue
			}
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

type ethTransfer struct {
	Hash            string `json:"hash"`
	TimeStamp       string `json:"timeStamp"`
	BlockNumber     string `json:"blockNumber"`
	Confirmations   string `json:"confirmations"`
	To              string `json:"to"`
	ContractAddress string `json:"contractAddress"`
	Value           string `json:"value"`
	TokenDecimal    string `json:"tokenDecimal"`
}

func parseChainBlockNumber(raw string) (int64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	base := 10
	if strings.HasPrefix(raw, "0x") || strings.HasPrefix(raw, "0X") {
		base = 16
		raw = raw[2:]
	}
	n, err := strconv.ParseInt(raw, base, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// explorerEndpoint merges q into base while preserving any query parameters
// already present on base (e.g. chainid). Etherscan V2 URLs automatically get
// chainid=1 when omitted.
func explorerEndpoint(base string, q url.Values) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	merged := u.Query()
	for k, vs := range q {
		merged.Del(k)
		for _, v := range vs {
			merged.Add(k, v)
		}
	}
	if strings.Contains(u.Host, "etherscan.io") && strings.HasSuffix(u.Path, "/v2/api") && merged.Get("chainid") == "" {
		merged.Set("chainid", "1")
	}
	u.RawQuery = merged.Encode()
	return u.String(), nil
}

func (s *Service) ethLatestBlock(ctx context.Context) (int64, error) {
	if s.cfg.Crypto.ERC20RPCURL != "" {
		return s.rpcBlockNumber(ctx)
	}
	q := url.Values{}
	q.Set("module", "proxy")
	q.Set("action", "eth_blockNumber")
	if s.cfg.Crypto.ERC20APIKey != "" {
		q.Set("apikey", s.cfg.Crypto.ERC20APIKey)
	}
	endpoint, err := explorerEndpoint(s.cfg.Crypto.ERC20APIURL, q)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "ERC20 explorer is unreachable"}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s.logger.Warn("erc20 block number query failed", "status", resp.StatusCode, "body", string(data))
		return 0, &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "ERC20 explorer query failed"}
	}
	var out struct {
		Result string `json:"result"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return 0, fmt.Errorf("decode eth_blockNumber: %w", err)
	}
	n, ok := parseChainBlockNumber(out.Result)
	if !ok || n <= 0 {
		return 0, &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "ERC20 explorer returned an invalid block height"}
	}
	return n, nil
}

// cryptoCheckERC20 scans the receiving address' recent ERC20 transfers through
// an Etherscan-compatible explorer API for the order's exact amount and
// settles the order when found. Matching mirrors the TRC20 check: contract,
// recipient, exact base-unit value, timestamp after order creation and
// sufficient block confirmations.
func (s *Service) cryptoCheckERC20(ctx context.Context, order *store.PaymentOrder) (bool, error) {
	expected, ok := parseAmountMicro(order.CryptoAmount)
	if !ok || expected <= 0 {
		return false, &Error{Status: http.StatusBadRequest, Code: "invalid_order", Message: "order has no valid crypto amount"}
	}
	contract := cryptoContract(order.Provider)
	if s.cfg.Crypto.ERC20RPCURL != "" {
		return s.cryptoCheckERC20RPC(ctx, order, expected, contract)
	}
	q := url.Values{}
	q.Set("module", "account")
	q.Set("action", "tokentx")
	q.Set("address", order.PayAddress)
	q.Set("contractaddress", contract)
	q.Set("page", "1")
	q.Set("offset", "200")
	q.Set("sort", "desc")
	if s.cfg.Crypto.ERC20APIKey != "" {
		q.Set("apikey", s.cfg.Crypto.ERC20APIKey)
	}
	endpoint, err := explorerEndpoint(s.cfg.Crypto.ERC20APIURL, q)
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return false, &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "ERC20 explorer is unreachable"}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s.logger.Warn("erc20 explorer query failed", "status", resp.StatusCode, "body", string(data))
		return false, &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "ERC20 explorer query failed"}
	}
	var out struct {
		Status  string          `json:"status"`
		Message string          `json:"message"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return false, &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "ERC20 explorer returned an unreadable response"}
	}
	var transfers []ethTransfer
	if err := json.Unmarshal(out.Result, &transfers); err != nil {
		// A non-array result is an explorer error (e.g. invalid API key) or
		// "No transactions found"; distinguish the two by status.
		if out.Status != "1" {
			s.logger.Warn("erc20 explorer error", "message", out.Message, "result", string(out.Result))
			return false, &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "ERC20 explorer query failed"}
		}
		return false, nil
	}
	minTS := order.CreatedAt.Add(-2 * time.Minute).Unix()
	requiredConf := s.cfg.Crypto.ERC20Confirmations
	var latestBlock int64
	var latestLoaded bool
	for _, t := range transfers {
		if !strings.EqualFold(t.To, order.PayAddress) {
			continue
		}
		if !strings.EqualFold(t.ContractAddress, contract) {
			continue
		}
		if t.TokenDecimal != "" && t.TokenDecimal != "6" {
			continue
		}
		ts, perr := strconv.ParseInt(t.TimeStamp, 10, 64)
		if perr != nil || ts < minTS {
			continue
		}
		value, perr := strconv.ParseInt(t.Value, 10, 64)
		if perr != nil || value != expected {
			continue
		}
		if requiredConf > 0 {
			confirmed := false
			if blk, ok := parseChainBlockNumber(t.BlockNumber); ok {
				if !latestLoaded {
					latestBlock, err = s.ethLatestBlock(ctx)
					if err != nil {
						return false, err
					}
					latestLoaded = true
				}
				if blk > 0 && blk <= latestBlock {
					confirmed = (latestBlock - blk + 1) >= int64(requiredConf)
				}
			} else if conf, perr := strconv.ParseInt(strings.TrimSpace(t.Confirmations), 10, 64); perr == nil && conf >= 0 {
				confirmed = conf >= int64(requiredConf)
			}
			if !confirmed {
				continue
			}
		}
		paid, err := s.store.MarkPaymentOrderPaid(ctx, order.ID, "", t.Hash)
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
