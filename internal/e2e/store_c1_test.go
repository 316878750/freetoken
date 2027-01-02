package e2e

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/316878750/freetoken/internal/store"
)

// TestStorePricingBilling exercises the C1 store layer against real Postgres:
// model groups, pricing resolution priority, wallet hold/settle accounting,
// admin recharge/adjust and admin user management.
func TestStorePricingBilling(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// --- users -----------------------------------------------------------------
	status, body := e.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "dan@example.com", "password": "dan-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register dan: %d %s", status, body)
	}
	dan, err := e.st.GetUserByEmail(ctx, "dan@example.com")
	if err != nil {
		t.Fatal(err)
	}
	eve, err := e.st.CreateUser(ctx, "eve@example.com", "x", "eve", "global")
	if err != nil {
		t.Fatal(err)
	}

	// --- model groups ------------------------------------------------------------
	g1, err := e.st.CreateModelGroup(ctx, store.ModelGroup{Name: "flagship", Description: "big models", DiscountBps: 8000, SortOrder: 1, Enabled: true})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	if _, err := e.st.CreateModelGroup(ctx, store.ModelGroup{Name: "flagship"}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("duplicate group: %v", err)
	}

	// Group discount update + model assignment through UpdateModel.
	groqModel, err := e.st.GetModel(ctx, "groq", "llama-3.3-70b-versatile")
	if err != nil {
		t.Fatal(err)
	}
	groqModel.GroupID = &[]int64{g1.ID}[0]
	groqModel.PriceInputMicro = 1000 // $0.001 / 1M input tokens
	groqModel.PriceOutputMicro = 2000
	groqModel.PriceCacheReadMicro = 100
	groqModel.PriceCacheWriteMicro = 500
	groqModel.DiscountBps = 5000 // model-level 0.50
	groqModel.AdminLocked = true
	if _, err := e.st.UpdateModel(ctx, groqModel); err != nil {
		t.Fatalf("update model pricing: %v", err)
	}

	groups, err := e.st.ListModelGroups(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 1 || groups[0].ModelCount != 1 {
		t.Fatalf("groups = %+v, want 1 group with 1 model", groups)
	}

	// --- pricing priority: model < group < special --------------------------------
	pricing, err := e.st.ResolvePricing(ctx, dan.ID, groqModel.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pricing.DiscountBps != 8000 || pricing.DiscountSource != "group" {
		t.Fatalf("pricing = %+v, want group 8000", pricing)
	}

	disc, err := e.st.UpsertUserModelDiscount(ctx, store.UserModelDiscount{
		UserID: dan.ID, CatalogModelID: groqModel.ID, DiscountBps: 3000, Note: "vip",
		CreatedBy: &dan.ID,
	})
	if err != nil {
		t.Fatalf("upsert discount: %v", err)
	}
	if disc.DiscountBps != 3000 {
		t.Fatalf("discount = %d", disc.DiscountBps)
	}
	pricing, err = e.st.ResolvePricing(ctx, dan.ID, groqModel.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pricing.DiscountBps != 3000 || pricing.DiscountSource != "special" {
		t.Fatalf("pricing = %+v, want special 3000", pricing)
	}

	// eve (no special discount) still gets the group discount.
	pricingEve, err := e.st.ResolvePricing(ctx, eve.ID, groqModel.ID)
	if err != nil {
		t.Fatal(err)
	}
	if pricingEve.DiscountBps != 8000 || pricingEve.DiscountSource != "group" {
		t.Fatalf("eve pricing = %+v, want group 8000", pricingEve)
	}

	// Expired special discounts are ignored.
	expired := time.Now().Add(-time.Hour)
	if _, err := e.st.UpsertUserModelDiscount(ctx, store.UserModelDiscount{
		UserID: eve.ID, CatalogModelID: groqModel.ID, DiscountBps: 1000, ExpiresAt: &expired,
	}); err != nil {
		t.Fatal(err)
	}
	pricingEve, _ = e.st.ResolvePricing(ctx, eve.ID, groqModel.ID)
	if pricingEve.DiscountSource != "group" {
		t.Fatalf("expired special applied: %+v", pricingEve)
	}

	// --- cost arithmetic -----------------------------------------------------------
	// in=1_000_000 tokens × 1000 micro/1M = 1000 micro raw; out=500_000 × 2000/1M
	// = 1000 micro raw; total 2000 micro × 3000bps/10000 = 600 micro.
	if got := pricing.CostMicro(1_000_000, 500_000); got != 600 {
		t.Fatalf("CostMicro = %d, want 600", got)
	}
	if got := pricing.CostMicro(0, 0); got != 0 {
		t.Fatalf("CostMicro(0,0) = %d", got)
	}
	// --- cache pricing --------------------------------------------------------------
	// pricing: in=1000, out=2000, cacheRead=100, cacheWrite=500, bps=3000 (special).
	// Input 1_000_000 prompt tokens with 400_000 cache reads and 100_000 cache
	// writes → uncached 500_000 × 1000 + cacheRead 400_000 × 100 + cacheWrite
	// 100_000 × 500 + out 500_000 × 2000 = 500e6 + 40e6 + 50e6 + 1000e6 = 1590e6
	// raw; × 0.3 = 477e6 → /1e6 = 477 micro.
	if got := pricing.CostMicroWithCache(1_000_000, 400_000, 100_000, 500_000); got != 477 {
		t.Fatalf("CostMicroWithCache = %d, want 477", got)
	}
	// Zero cache prices fall back to the input price: with no separate cache
	// price the cost equals CostMicro(input, output).
	fallback := store.Pricing{InputPriceMicro: 1000, OutputPriceMicro: 2000, DiscountBps: 10000}
	if got, want := fallback.CostMicroWithCache(1_000_000, 400_000, 100_000, 500_000), fallback.CostMicro(1_000_000, 500_000); got != want || got != 2000 {
		t.Fatalf("cache fallback = %d, want %d (CostMicro=%d)", got, want, fallback.CostMicro(1_000_000, 500_000))
	}
	// Cache tokens can never exceed the prompt: clamping keeps the cost equal
	// to pricing the whole prompt as uncached.
	clamped := pricing.CostMicroWithCache(1_000_000, 2_000_000, 2_000_000, 0)
	if clamped <= 0 || clamped > pricing.CostMicroWithCache(1_000_000, 1_000_000, 0, 0) {
		t.Fatalf("clamped cache cost = %d", clamped)
	}
	// Effective cache prices follow the same discount and fallback rules.
	if pricing.EffectiveCacheReadMicro() != 30 || pricing.EffectiveCacheWriteMicro() != 150 {
		t.Fatalf("effective cache = %d/%d, want 30/150", pricing.EffectiveCacheReadMicro(), pricing.EffectiveCacheWriteMicro())
	}
	if pricingEve.EffectiveCacheReadMicro() != 80 || pricingEve.EffectiveCacheWriteMicro() != 400 {
		t.Fatalf("eve effective cache = %d/%d, want 80/400", pricingEve.EffectiveCacheReadMicro(), pricingEve.EffectiveCacheWriteMicro())
	}
	// A model with cache-only prices is not free.
	cacheOnly := store.Pricing{CacheReadPriceMicro: 100, DiscountBps: 10000}
	if cacheOnly.Free() {
		t.Fatal("cache-only pricing must not be reported as free")
	}
	// ResolvePricing surfaces the persisted cache prices.
	if pricing.CacheReadPriceMicro != 100 || pricing.CacheWritePriceMicro != 500 {
		t.Fatalf("resolved cache prices = %+v", pricing)
	}

	// --- wallet: recharge / hold / settle ------------------------------------------
	if err := e.st.EnsureWallet(ctx, dan.ID); err != nil {
		t.Fatal(err)
	}
	w, err := e.st.AdminRecharge(ctx, dan.ID, 500_000, "first top-up", 0)
	if err != nil {
		t.Fatalf("recharge: %v", err)
	}
	if w.BalanceMicro != 500_000 || w.TotalRechargedMicro != 500_000 {
		t.Fatalf("wallet after recharge = %+v", w)
	}

	reqID := uuid.New()
	ok, err := e.st.HoldWallet(ctx, reqID, dan.ID, 700_000)
	if err != nil || ok {
		t.Fatalf("hold above balance: ok=%v err=%v", ok, err)
	}
	ok, err = e.st.HoldWallet(ctx, reqID, dan.ID, 400_000)
	if err != nil || !ok {
		t.Fatalf("hold 400k: ok=%v err=%v", ok, err)
	}
	if w, _ = e.st.GetWallet(ctx, dan.ID); w.BalanceMicro != 100_000 {
		t.Fatalf("balance after hold = %d, want 100000", w.BalanceMicro)
	}

	// Actual cost exceeds the hold: the shortfall is debited on settle.
	if err := e.st.SettleWallet(ctx, reqID, dan.ID, 450_000, groqModel.ID); err != nil {
		t.Fatalf("settle: %v", err)
	}
	w, _ = e.st.GetWallet(ctx, dan.ID)
	// 500_000 - 400_000 hold = 100_000; shortfall 50_000 debited → 50_000.
	if w.BalanceMicro != 50_000 || w.TotalSpentMicro != 450_000 {
		t.Fatalf("wallet after settle = %+v", w)
	}
	// Settling twice fails cleanly.
	if err := e.st.SettleWallet(ctx, reqID, dan.ID, 450_000, groqModel.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("double settle err = %v", err)
	}

	// --- wallet: refund release + stale holds ---------------------------------------
	reqID2 := uuid.New()
	if _, err := e.st.HoldWallet(ctx, reqID2, dan.ID, 50_000); err != nil {
		t.Fatal(err)
	}
	if err := e.st.ReleaseHold(ctx, reqID2); err != nil {
		t.Fatalf("release hold: %v", err)
	}
	w, _ = e.st.GetWallet(ctx, dan.ID)
	if w.BalanceMicro != 50_000 {
		t.Fatalf("balance after release = %d, want 50000", w.BalanceMicro)
	}

	// eve needs a wallet and a tiny balance for the stale-hold check.
	if _, err := e.st.AdminRecharge(ctx, eve.ID, 10, "seed", 0); err != nil {
		t.Fatal(err)
	}
	reqID3 := uuid.New()
	if _, err := e.st.HoldWallet(ctx, reqID3, eve.ID, 1); err != nil {
		t.Fatal(err)
	}
	n, err := e.st.ReleaseStaleHolds(ctx, -time.Minute) // negative age = already stale
	if err != nil || n < 1 {
		t.Fatalf("release stale holds: n=%d err=%v", n, err)
	}

	// --- AdjustWalletHold delta reconciliation + ChargeWallet idempotency ------
	reqAdj := uuid.New()
	if ok, err := e.st.AdjustWalletHold(ctx, reqAdj, dan.ID, 20_000); err != nil || !ok {
		t.Fatalf("adjust hold 20k: ok=%v err=%v", ok, err)
	}
	if ok, err := e.st.AdjustWalletHold(ctx, reqAdj, dan.ID, 35_000); err != nil || !ok {
		t.Fatalf("adjust hold 35k: ok=%v err=%v", ok, err)
	}
	if w, _ := e.st.GetWallet(ctx, dan.ID); w.BalanceMicro != 15_000 {
		t.Fatalf("balance after hold top-up = %d, want 15000", w.BalanceMicro)
	}
	// Topping up beyond the remaining balance fails without changing the hold.
	if ok, err := e.st.AdjustWalletHold(ctx, reqAdj, dan.ID, 60_000); err != nil || ok {
		t.Fatalf("oversized hold top-up should fail: ok=%v err=%v", ok, err)
	}
	if ok, err := e.st.AdjustWalletHold(ctx, reqAdj, dan.ID, 0); err != nil || !ok {
		t.Fatalf("adjust hold to 0: ok=%v err=%v", ok, err)
	}
	if w, _ := e.st.GetWallet(ctx, dan.ID); w.BalanceMicro != 50_000 {
		t.Fatalf("balance after hold reconciliation = %d, want 50000", w.BalanceMicro)
	}
	// Direct fallback charge is idempotent per request_id.
	reqCharge := uuid.New()
	charged, err := e.st.ChargeWallet(ctx, reqCharge, eve.ID, 8, groqModel.ID)
	if err != nil || !charged {
		t.Fatalf("first ChargeWallet: charged=%v err=%v", charged, err)
	}
	charged, err = e.st.ChargeWallet(ctx, reqCharge, eve.ID, 8, groqModel.ID)
	if err != nil || charged {
		t.Fatalf("second ChargeWallet must be a no-op: charged=%v err=%v", charged, err)
	}
	if w, _ := e.st.GetWallet(ctx, eve.ID); w.BalanceMicro != 2 || w.TotalSpentMicro != 8 {
		t.Fatalf("wallet after idempotent ChargeWallet = %+v, want balance 2 spent 8", w)
	}

	ledger, err := e.st.ListWalletLedger(ctx, dan.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, l := range ledger {
		kinds[l.Kind]++
	}
	if kinds["recharge"] != 1 || kinds["consume"] != 1 || kinds["refund"] != 1 {
		t.Fatalf("ledger kinds = %v, want recharge/consume/refund each 1", kinds)
	}

	// Adjust cannot drive the balance below zero.
	if _, err := e.st.AdminAdjust(ctx, dan.ID, -400_000, "over-adjust", 0); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("over-adjust err = %v", err)
	}
	w, err = e.st.AdminAdjust(ctx, dan.ID, 300_000, "manual top-up", 0)
	if err != nil || w.BalanceMicro != 350_000 {
		t.Fatalf("adjust: w=%+v err=%v", w, err)
	}

	// --- admin user management -------------------------------------------------------
	users, err := e.st.ListUsers(ctx, "dan", "", "", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(users) != 1 || users[0].Email != "dan@example.com" || users[0].BalanceMicro != 350_000 {
		t.Fatalf("ListUsers = %+v", users)
	}
	proUsers, err := e.st.ListUsers(ctx, "", "", "pro", 50, 0)
	if err != nil || len(proUsers) != 0 {
		t.Fatalf("plan filter: n=%d err=%v", len(proUsers), err)
	}

	updated, err := e.st.UpdateUserAdmin(ctx, eve.ID, store.UserAdminPatch{
		Plan: ptrString("plus"), Status: ptrString("active"), Role: ptrString("user"),
	})
	if err != nil || updated.Plan != "plus" {
		t.Fatalf("update user admin: %+v err=%v", updated, err)
	}

	if err := e.st.SetUserRole(ctx, eve.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	adminN, err := e.st.CountAdmins(ctx)
	if err != nil || adminN != 1 {
		t.Fatalf("CountAdmins = %d err=%v (root admin only exists in other tests)", adminN, err)
	}

	// --- group delete clears membership ----------------------------------------------
	if err := e.st.DeleteModelGroup(ctx, g1.ID); err != nil {
		t.Fatalf("delete group: %v", err)
	}
	after, err := e.st.GetModelByID(ctx, groqModel.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.GroupID != nil {
		t.Fatalf("group_id not cleared after group delete: %v", *after.GroupID)
	}
}

func ptrString(s string) *string { return &s }
