package payments

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/316878750/freetoken/internal/config"
	"github.com/316878750/freetoken/internal/store"
)

func TestCreateWalletOrderValidation(t *testing.T) {
	s := New(nil, &config.Config{Crypto: config.CryptoConfig{Address: "TTestAddress1234567890123456789012", RateMicro: 1_000_000}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	u := store.User{ID: 42}

	for _, amt := range []int64{0, -1_000_000, MinTopUpMicro - 1, MaxTopUpMicro + 1} {
		if _, _, err := s.CreateWalletOrder(ctx, u, amt, "usdt"); err == nil {
			t.Fatalf("amount %d should be rejected", amt)
		} else if pe, ok := err.(*Error); !ok || pe.Code != "invalid_amount" || pe.Status != 400 {
			t.Fatalf("amount %d: expected invalid_amount 400, got %v", amt, err)
		}
	}
	// Valid bounds pass amount validation and fail only on missing provider config.
	for _, amt := range []int64{MinTopUpMicro, MaxTopUpMicro} {
		if _, _, err := s.CreateWalletOrder(ctx, u, amt, "wechat"); err == nil {
			t.Fatalf("unconfigured wechat must fail")
		} else if pe, ok := err.(*Error); !ok || pe.Code != "provider_unavailable" {
			t.Fatalf("expected provider_unavailable for amount %d, got %v", amt, err)
		}
	}
}
