package payments

import (
	"bytes"
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/316878750/freetoken/internal/store"
)

// wechatAuth builds the WECHATPAY2-SHA256-RSA2048 Authorization header for a
// WeChat Pay v3 request. urlPath must include the query string, if any.
func (s *Service) wechatAuth(method, urlPath, body string) (string, error) {
	key, err := parseRSAPrivateKey(s.cfg.WeChat.PrivateKeyPEM)
	if err != nil {
		return "", fmt.Errorf("wechat private key: %w", err)
	}
	ts := strconv.FormatInt(s.now().Unix(), 10)
	nonce := randomHex(16)
	message := method + "\n" + urlPath + "\n" + ts + "\n" + nonce + "\n" + body + "\n"
	digest := sha256.Sum256([]byte(message))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`WECHATPAY2-SHA256-RSA2048 mchid="%s",nonce_str="%s",signature="%s",timestamp="%s",serial_no="%s"`,
		s.cfg.WeChat.MchID, nonce, base64.StdEncoding.EncodeToString(sig), ts, s.cfg.WeChat.SerialNo), nil
}

func parseRSAPrivateKey(pemStr string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, errors.New("no PEM block found")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	k, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private key is not RSA")
	}
	return k, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// wechatCents converts a micro-USD order amount to CNY cents using the
// configured CNY-per-USD rate (WeChat Pay only settles in CNY).
func (s *Service) wechatCents(amountMicro int64) int64 {
	rate := s.cfg.WeChat.CNYRateMicro
	if rate <= 0 {
		rate = 1_000_000
	}
	const denom = int64(10_000) * 1_000_000 // micro-USD -> USD cents, scaled by rate
	return (amountMicro*rate + denom - 1) / denom
}

// wechatCreateNative creates a WeChat Pay v3 Native transaction and returns
// its code_url (the content to render as a QR code).
func (s *Service) wechatCreateNative(ctx context.Context, order *store.PaymentOrder) (string, error) {
	desc := fmt.Sprintf("freetoken %s plan (%d days)", order.Plan, PlanDurationDays)
	if order.Kind == KindWallet || order.Plan == WalletPlan {
		desc = "freetoken wallet top-up $" + formatMicroAmount(order.AmountMicro)
	}
	body := map[string]any{
		"appid":        s.cfg.WeChat.AppID,
		"mchid":        s.cfg.WeChat.MchID,
		"description":  desc,
		"out_trade_no": order.OutTradeNo,
		"notify_url":   s.cfg.WeChat.NotifyURL,
		"amount":       map[string]any{"total": s.wechatCents(order.AmountMicro), "currency": "CNY"},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	const path = "/v3/pay/transactions/native"
	auth, err := s.wechatAuth(http.MethodPost, path, string(raw))
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.cfg.WeChat.APIBase, "/")+path, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "WeChat Pay is unreachable"}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s.logger.Warn("wechat native order failed", "status", resp.StatusCode, "body", string(data))
		return "", &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "WeChat Pay rejected the order: " + wechatErrorMessage(data)}
	}
	var out struct {
		CodeURL string `json:"code_url"`
	}
	if err := json.Unmarshal(data, &out); err != nil || out.CodeURL == "" {
		return "", &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "WeChat Pay returned no code_url"}
	}
	return out.CodeURL, nil
}

func wechatErrorMessage(data []byte) string {
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &e) == nil && e.Message != "" {
		return e.Code + ": " + e.Message
	}
	if len(data) > 200 {
		data = data[:200]
	}
	return strings.TrimSpace(string(data))
}

// wechatCheck queries the order status at WeChat Pay and settles it when the
// trade state is SUCCESS and the paid amount matches the order.
func (s *Service) wechatCheck(ctx context.Context, order *store.PaymentOrder) (bool, error) {
	path := "/v3/pay/transactions/out-trade-no/" + url.PathEscape(order.OutTradeNo) + "?mchid=" + url.QueryEscape(s.cfg.WeChat.MchID)
	auth, err := s.wechatAuth(http.MethodGet, path, "")
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(s.cfg.WeChat.APIBase, "/")+path, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return false, &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "WeChat Pay is unreachable"}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "WeChat Pay query failed: " + wechatErrorMessage(data)}
	}
	var out struct {
		TradeState    string `json:"trade_state"`
		TransactionID string `json:"transaction_id"`
		Amount        struct {
			Total int64 `json:"total"`
		} `json:"amount"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return false, &Error{Status: http.StatusBadGateway, Code: "payment_provider_error", Message: "WeChat Pay returned an unreadable response"}
	}
	if out.TradeState != "SUCCESS" {
		return false, nil
	}
	if want := s.wechatCents(order.AmountMicro); out.Amount.Total != want {
		return false, &Error{Status: http.StatusBadGateway, Code: "payment_amount_mismatch",
			Message: fmt.Sprintf("WeChat paid amount %d cents does not match order %d cents", out.Amount.Total, want)}
	}
	ok, err := s.store.MarkPaymentOrderPaid(ctx, order.ID, out.TransactionID, "")
	if err != nil {
		return false, err
	}
	return ok, nil
}

// HandleWeChatNotify processes a WeChat Pay v3 payment notification: it
// decrypts the AEAD resource with the API v3 key and then confirms the order
// through the active query API before activating the plan, so a forged
// callback can never grant a plan.
func (s *Service) HandleWeChatNotify(ctx context.Context, body []byte) error {
	if !s.cfg.WeChat.Enabled() {
		return &Error{Status: http.StatusNotFound, Code: "provider_unavailable", Message: "WeChat Pay is not configured"}
	}
	var ev struct {
		ID       string `json:"id"`
		EventTyp string `json:"event_type"`
		Resource struct {
			Algorithm      string `json:"algorithm"`
			Ciphertext     string `json:"ciphertext"`
			AssociatedData string `json:"associated_data"`
			Nonce          string `json:"nonce"`
		} `json:"resource"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return &Error{Status: http.StatusBadRequest, Code: "invalid_notify", Message: "invalid notification payload"}
	}
	if ev.Resource.Ciphertext == "" {
		return &Error{Status: http.StatusBadRequest, Code: "invalid_notify", Message: "missing encrypted resource"}
	}
	plain, err := s.wechatDecrypt(ev.Resource.Ciphertext, ev.Resource.Nonce, ev.Resource.AssociatedData)
	if err != nil {
		return &Error{Status: http.StatusBadRequest, Code: "invalid_notify", Message: "could not decrypt notification"}
	}
	var resource struct {
		OutTradeNo    string `json:"out_trade_no"`
		TransactionID string `json:"transaction_id"`
		TradeState    string `json:"trade_state"`
	}
	if err := json.Unmarshal(plain, &resource); err != nil || resource.OutTradeNo == "" {
		return &Error{Status: http.StatusBadRequest, Code: "invalid_notify", Message: "notification resource is missing out_trade_no"}
	}
	order, err := s.store.GetPaymentOrderByOutTradeNo(ctx, resource.OutTradeNo)
	if err != nil {
		return &Error{Status: http.StatusNotFound, Code: "order_not_found", Message: "order not found"}
	}
	if order.Status == "paid" {
		return nil
	}
	// Never trust the callback alone: confirm via the signed query API.
	paid, cerr := s.CheckOrder(ctx, &order)
	if cerr != nil {
		return cerr
	}
	if !paid {
		return &Error{Status: http.StatusConflict, Code: "not_paid", Message: "order is not paid yet"}
	}
	return nil
}

func (s *Service) wechatDecrypt(ciphertextB64, nonce, associatedData string) ([]byte, error) {
	key := []byte(s.cfg.WeChat.APIV3Key)
	if len(key) != 32 {
		return nil, errors.New("API v3 key must be 32 bytes")
	}
	ct, err := base64.StdEncoding.DecodeString(ciphertextB64)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(nonce) != gcm.NonceSize() {
		return nil, errors.New("unexpected nonce size")
	}
	return gcm.Open(nil, []byte(nonce), ct, []byte(associatedData))
}
