// Package payments implements self-service plan purchases: order creation,
// provider verification (WeChat Pay v3 Native QR and TRC20 USDT/USDC
// transfers) and idempotent plan activation.
package payments

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	qrcode "github.com/skip2/go-qrcode"

	"github.com/316878750/freetoken/internal/config"
	"github.com/316878750/freetoken/internal/store"
)

// Error is a client-safe payment error.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Message }

const (
	// OrderTTL is how long an unpaid order stays valid.
	OrderTTL = 30 * time.Minute
	// PlanDurationDays is the plan period granted by one paid order.
	PlanDurationDays = 30
	// KindPlan and KindWallet distinguish subscription orders from wallet
	// balance top-ups in payment_orders.kind.
	KindPlan   = "plan"
	KindWallet = "wallet"
	// WalletPlan is the sentinel payment_orders.plan value for top-up orders.
	WalletPlan = "wallet"
	// MinTopUpMicro and MaxTopUpMicro bound a single wallet top-up in micro-USD
	// ($1 to $10,000).
	MinTopUpMicro int64 = 1_000_000
	MaxTopUpMicro int64 = 10_000_000_000
)

// Intent describes how the user pays an order. For WeChat it carries the
// Native code_url plus a server-rendered QR image; for crypto it carries the
// deposit address and the exact amount to send. PayAmount/Currency describe
// the amount actually charged by the provider when it differs from the order
// currency (WeChat Pay only settles in CNY).
type Intent struct {
	Provider     string `json:"provider"`
	CodeURL      string `json:"code_url,omitempty"`
	QRDataURL    string `json:"qr_data_url,omitempty"`
	Address      string `json:"address,omitempty"`
	CryptoAmount string `json:"crypto_amount,omitempty"`
	Currency     string `json:"currency,omitempty"`
	PayAmount    string `json:"pay_amount,omitempty"`
	Network      string `json:"network,omitempty"`
	Asset        string `json:"asset,omitempty"`
	ExpiresAt    string `json:"expires_at,omitempty"`
}

// PlanOffer is one purchasable plan.
type PlanOffer struct {
	Plan         string   `json:"plan"`
	PriceMicro   int64    `json:"price_micro"`
	DurationDays int      `json:"duration_days"`
	Methods      []string `json:"methods"`
	Available    bool     `json:"available"`
	Current      bool     `json:"current"`
}

// Service coordinates order creation and provider verification.
type Service struct {
	store  *store.Store
	cfg    *config.Config
	logger *slog.Logger
	client *http.Client
	now    func() time.Time
}

// New constructs the payment service.
func New(st *store.Store, cfg *config.Config, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		store:  st,
		cfg:    cfg,
		logger: logger,
		client: &http.Client{Timeout: 15 * time.Second},
		now:    time.Now,
	}
}

// Available reports whether a payment provider is configured.
func (s *Service) Available(provider string) bool {
	switch provider {
	case "wechat":
		return s.cfg.WeChat.Enabled()
	case "usdt", "usdc":
		return s.cfg.Crypto.Enabled()
	case "usdt_erc20", "usdc_erc20":
		return s.cfg.Crypto.ERC20Enabled()
	default:
		return false
	}
}

// Methods lists the payment providers currently configured on this server.
func (s *Service) Methods() []string {
	methods := make([]string, 0, 5)
	for _, p := range []string{"wechat", "usdt", "usdc", "usdt_erc20", "usdc_erc20"} {
		if s.Available(p) {
			methods = append(methods, p)
		}
	}
	return methods
}

// Plans lists the purchasable plans with their configured prices and the
// payment methods currently available.
func (s *Service) Plans() []PlanOffer {
	methods := s.Methods()
	out := make([]PlanOffer, 0, len(s.cfg.PlanPrices))
	for _, plan := range []string{"plus", "pro", "team"} {
		price, ok := s.cfg.PlanPrices[plan]
		if !ok {
			continue
		}
		out = append(out, PlanOffer{
			Plan:         plan,
			PriceMicro:   price,
			DurationDays: PlanDurationDays,
			Methods:      methods,
			Available:    len(methods) > 0,
		})
	}
	return out
}

// CreateOrder validates the request, creates a pending plan order and asks
// the provider for payment instructions.
func (s *Service) CreateOrder(ctx context.Context, user store.User, plan, provider string) (*store.PaymentOrder, *Intent, error) {
	price, ok := s.cfg.PlanPrices[plan]
	if !ok || price <= 0 {
		return nil, nil, &Error{Status: http.StatusBadRequest, Code: "invalid_plan", Message: "unknown or unpurchasable plan: " + plan}
	}
	return s.createOrder(ctx, user, KindPlan, plan, price, provider)
}

// CreateWalletOrder creates a pending order that credits the user's prepaid
// wallet balance by amountMicro once payment is confirmed.
func (s *Service) CreateWalletOrder(ctx context.Context, user store.User, amountMicro int64, provider string) (*store.PaymentOrder, *Intent, error) {
	if amountMicro < MinTopUpMicro || amountMicro > MaxTopUpMicro {
		return nil, nil, &Error{Status: http.StatusBadRequest, Code: "invalid_amount",
			Message: fmt.Sprintf("top-up amount must be between $%s and $%s", formatMicroAmount(MinTopUpMicro), formatMicroAmount(MaxTopUpMicro))}
	}
	return s.createOrder(ctx, user, KindWallet, WalletPlan, amountMicro, provider)
}

// createOrder creates a pending order and asks the provider for payment
// instructions. WeChat orders are created upstream before the row is inserted
// so a provider failure never leaves a dangling pending order; crypto
// instructions are computed locally with unique-amount conflict retries.
func (s *Service) createOrder(ctx context.Context, user store.User, kind, plan string, price int64, provider string) (*store.PaymentOrder, *Intent, error) {
	if !s.Available(provider) {
		return nil, nil, &Error{Status: http.StatusBadRequest, Code: "provider_unavailable",
			Message: "payment method " + provider + " is not configured on this platform"}
	}
	if _, err := s.store.ExpirePaymentOrders(ctx); err != nil {
		s.logger.Warn("expire orders failed", "error", err)
	}

	now := s.now().UTC()
	order := store.PaymentOrder{
		ID:          uuid.New(),
		UserID:      user.ID,
		Kind:        kind,
		Plan:        plan,
		Provider:    provider,
		AmountMicro: price,
		Currency:    "USD",
		Status:      "pending",
		OutTradeNo:  newOutTradeNo(now),
		ExpiresAt:   now.Add(OrderTTL),
	}
	intent := &Intent{Provider: provider, ExpiresAt: order.ExpiresAt.Format(time.RFC3339)}

	switch provider {
	case "wechat":
		codeURL, err := s.wechatCreateNative(ctx, &order)
		if err != nil {
			return nil, nil, err
		}
		order.CodeURL = codeURL
		intent.CodeURL = codeURL
		intent.Currency = "CNY"
		intent.PayAmount = formatCNY(s.wechatCents(order.AmountMicro))
		qr, qerr := qrDataURL(codeURL)
		if qerr != nil {
			return nil, nil, fmt.Errorf("render wechat qr: %w", qerr)
		}
		intent.QRDataURL = qr
	case "usdt", "usdc", "usdt_erc20", "usdc_erc20":
		taken, err := s.store.RecentCryptoAmounts(ctx)
		if err != nil {
			return nil, nil, err
		}
		order.PayAddress = s.cryptoAddress(provider)
		order.Currency = cryptoAsset(provider)
		intent.Address = order.PayAddress
		intent.Currency = order.Currency
		intent.Network = cryptoNetwork(provider)
		intent.Asset = cryptoAsset(provider)

		// Two concurrent requests can read the same `taken` snapshot. Insert
		// against the partial unique index on (provider, pay_address,
		// crypto_amount) and retry with a fresh order ID / merchant number /
		// micro offset whenever another request won the amount race.
		const maxAmountAttempts = 16
		for attempt := 0; attempt < maxAmountAttempts; attempt++ {
			amount, err := pickCryptoAmount(s.cfg.Crypto.RateMicro, price, taken)
			if err != nil {
				return nil, nil, err
			}
			attemptOrder := order
			attemptOrder.ID = uuid.New()
			attemptOrder.OutTradeNo = newOutTradeNo(now)
			attemptOrder.CryptoAmount = amount

			created, err := s.store.CreatePaymentOrder(ctx, attemptOrder)
			if err == nil {
				taken[amount] = true
				intent.CryptoAmount = created.CryptoAmount
				return &created, intent, nil
			}
			if !store.IsUniqueViolation(err) {
				return nil, nil, err
			}
			taken[amount] = true
		}
		return nil, nil, &Error{Status: http.StatusServiceUnavailable, Code: "crypto_amount_busy",
			Message: "could not reserve a unique crypto payment amount; please retry"}
	}

	created, err := s.store.CreatePaymentOrder(ctx, order)
	if err != nil {
		return nil, nil, err
	}
	return &created, intent, nil
}

// CheckOrder asks the provider whether a pending order has been paid and
// settles it when it has. Errors from the provider are returned separately
// from "not paid yet" so callers can keep polling.
func (s *Service) CheckOrder(ctx context.Context, order *store.PaymentOrder) (paid bool, err error) {
	if order.Status == "paid" {
		return true, nil
	}
	if order.Status != "pending" {
		return false, nil
	}
	if s.now().UTC().After(order.ExpiresAt) {
		if _, e := s.store.ExpirePaymentOrders(ctx); e != nil {
			s.logger.Warn("expire orders failed", "error", e)
		}
		return false, nil
	}
	switch order.Provider {
	case "wechat":
		return s.wechatCheck(ctx, order)
	case "usdt", "usdc":
		return s.cryptoCheck(ctx, order)
	case "usdt_erc20", "usdc_erc20":
		return s.cryptoCheckERC20(ctx, order)
	default:
		return false, &Error{Status: http.StatusBadRequest, Code: "provider_unavailable", Message: "unsupported payment method"}
	}
}

// IntentFor renders payment instructions for an existing pending order (used
// when a client re-opens an order page).
func (s *Service) IntentFor(order *store.PaymentOrder) *Intent {
	intent := &Intent{Provider: order.Provider, ExpiresAt: order.ExpiresAt.Format(time.RFC3339)}
	switch order.Provider {
	case "wechat":
		intent.CodeURL = order.CodeURL
		intent.Currency = "CNY"
		intent.PayAmount = formatCNY(s.wechatCents(order.AmountMicro))
		if order.CodeURL != "" {
			if qr, err := qrDataURL(order.CodeURL); err == nil {
				intent.QRDataURL = qr
			}
		}
	case "usdt", "usdc", "usdt_erc20", "usdc_erc20":
		intent.Address = order.PayAddress
		intent.CryptoAmount = order.CryptoAmount
		intent.Currency = order.Currency
		intent.Network = cryptoNetwork(order.Provider)
		intent.Asset = cryptoAsset(order.Provider)
	}
	return intent
}

func cryptoAsset(provider string) string {
	if strings.HasPrefix(provider, "usdc") {
		return "USDC"
	}
	return "USDT"
}

// cryptoNetwork returns the settlement network for a crypto payment provider.
func cryptoNetwork(provider string) string {
	if strings.HasSuffix(provider, "_erc20") {
		return "ERC20"
	}
	return "TRC20"
}

func (s *Service) cryptoAddress(provider string) string {
	if strings.HasSuffix(provider, "_erc20") {
		return s.cfg.Crypto.ERC20Address
	}
	return s.cfg.Crypto.Address
}

func qrDataURL(content string) (string, error) {
	png, err := qrcode.Encode(content, qrcode.Medium, 256)
	if err != nil {
		return "", err
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(png), nil
}

func newOutTradeNo(now time.Time) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "ft" + now.Format("20060102150405") + hex.EncodeToString(b)
}

// nextCryptoAmount computes the exact USDT/USDC amount for a USD price and
// adds a small unique micro-unit offset so two pending orders never share the
// same on-chain amount. exclude carries additional amounts reserved in the
// current batch (e.g. after a unique-index conflict).
func (s *Service) nextCryptoAmount(ctx context.Context, priceMicro int64, exclude ...map[string]bool) (string, error) {
	if s.cfg.Crypto.RateMicro <= 0 {
		return "", &Error{Status: http.StatusBadRequest, Code: "provider_unavailable", Message: "crypto rate is not configured"}
	}
	taken, err := s.store.RecentCryptoAmounts(ctx)
	if err != nil {
		return "", err
	}
	for _, m := range exclude {
		for k := range m {
			taken[k] = true
		}
	}
	return pickCryptoAmount(s.cfg.Crypto.RateMicro, priceMicro, taken)
}

func pickCryptoAmount(rateMicro, priceMicro int64, taken map[string]bool) (string, error) {
	if rateMicro <= 0 {
		return "", &Error{Status: http.StatusBadRequest, Code: "provider_unavailable", Message: "crypto rate is not configured"}
	}
	base := (priceMicro*1_000_000 + rateMicro - 1) / rateMicro // ceil to micro-USDT
	for offset := int64(1); offset <= 9999; offset++ {
		amount := formatMicroAmount(base + offset)
		if !taken[amount] {
			return amount, nil
		}
	}
	return "", &Error{Status: http.StatusServiceUnavailable, Code: "crypto_amount_busy", Message: "too many pending crypto orders; try again later"}
}

// formatMicroAmount renders micro units (1e-6) as a decimal string.
func formatMicroAmount(micro int64) string {
	return fmt.Sprintf("%d.%06d", micro/1_000_000, micro%1_000_000)
}

// formatCNY renders CNY cents as a two-decimal amount, e.g. 20880 -> "208.80".
func formatCNY(cents int64) string {
	return fmt.Sprintf("%d.%02d", cents/100, cents%100)
}

// parseAmountMicro converts a decimal string with up to 6 decimals to micro
// units (used to compare the order amount with the on-chain transfer value).
func parseAmountMicro(s string) (int64, bool) {
	whole, frac, hasDot := cutDot(s)
	if whole == "" {
		whole = "0"
	}
	if !hasDot {
		frac = ""
	}
	if len(frac) > 6 {
		return 0, false
	}
	for len(frac) < 6 {
		frac += "0"
	}
	var w, f int64
	for _, c := range whole {
		if c < '0' || c > '9' {
			return 0, false
		}
		w = w*10 + int64(c-'0')
	}
	for _, c := range frac {
		if c < '0' || c > '9' {
			return 0, false
		}
		f = f*10 + int64(c-'0')
	}
	return w*1_000_000 + f, true
}

func cutDot(s string) (string, string, bool) {
	for i := 0; i < len(s); i++ {
		if s[i] == '.' {
			return s[:i], s[i+1:], true
		}
	}
	return s, "", false
}
