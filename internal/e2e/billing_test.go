package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"
)

func newJar(t *testing.T) *cookiejar.Jar {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return jar
}

func newClient(jar *cookiejar.Jar) *http.Client {
	return &http.Client{Jar: jar, Timeout: 30 * time.Second}
}

// TestBillingPlatformModel exercises C2: wallet billing on platform-pool
// models, discount resolution in the model square, insufficient-balance 402,
// failed-request hold release, free models, signup bonus and wallet APIs.
func TestBillingPlatformModel(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// --- admin + regular user ---------------------------------------------------
	status, body := e.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "root@example.com", "password": "root-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register admin: %d %s", status, body)
	}
	admin, err := e.st.GetUserByEmail(ctx, "root@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetUserRole(ctx, admin.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	// Admin adds a groq upstream API key and opens egress to the mock providers.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/groq/keys", map[string]any{
		"api_key": groqKey, "label": "groq-pool",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create upstream API key: %d %s", status, body)
	}
	if err := e.gw.RefreshEgressAllowlist(ctx); err != nil {
		t.Fatal(err)
	}

	// dav: a paying user; eve: a broke user; frank: free-plan check.
	davJar := newJar(t)
	dav := &env{t: t, client: newClient(davJar)}
	status, body = dav.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "dav@example.com", "password": "dav-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register dav: %d %s", status, body)
	}
	davUser, err := e.st.GetUserByEmail(ctx, "dav@example.com")
	if err != nil {
		t.Fatal(err)
	}

	eveJar := newJar(t)
	eve := &env{t: t, client: newClient(eveJar)}
	status, body = eve.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "eve@example.com", "password": "eve-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register eve: %d %s", status, body)
	}

	// --- pricing: groq llama-3.3-70b priced at ¥2 in / ¥4 out per 1M ---------
	// The public id publishes the model on the model square under a clean name.
	res, err := e.pool.Exec(ctx, `update models set price_input_micro = 2000000, price_output_micro = 4000000,
		price_cache_read_micro = 500000, price_cache_write_micro = 0, public_id = 'llama-3.3-70b'
		where provider_id = 'groq' and model_id = 'llama-3.3-70b-versatile'`)
	if err != nil || res.RowsAffected() != 1 {
		t.Fatalf("set price: %v rows=%d", err, res.RowsAffected())
	}
	// A group discount on groq would need a group; set a model-level discount instead.
	if _, err := e.pool.Exec(ctx, `update models set discount_bps = 8000 where provider_id = 'groq' and model_id = 'llama-3.3-70b-versatile'`); err != nil {
		t.Fatal(err)
	}

	// --- token for dav -----------------------------------------------------------
	status, body = dav.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": "dav"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("dav token: %d %s", status, body)
	}
	davAuth := map[string]string{"Authorization": "Bearer " + decodeMap(t, body)["token"].(string)}

	// --- /api/square: public name + prices + my discounted price ----------------
	status, body = dav.do(http.MethodGet, e.console.URL+"/api/square", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("square: %d %s", status, body)
	}
	if !strings.Contains(string(body), `"call_id":"llama-3.3-70b"`) || !strings.Contains(string(body), `"public_id":"llama-3.3-70b"`) {
		t.Fatalf("square missing public model name: %s", body)
	}
	// Upstream routing details (provider, upstream model ID) stay hidden.
	for _, leak := range []string{"groq/llama-3.3-70b-versatile", `"provider_id"`, `"model_id"`, `"qualified_id"`, `"provider_name"`} {
		if strings.Contains(string(body), leak) {
			t.Fatalf("square leaks upstream detail %s: %s", leak, body)
		}
	}
	if !strings.Contains(string(body), `"effective_input_micro":1600000`) {
		t.Fatalf("square missing discounted price 1600000: %s", body)
	}
	if !strings.Contains(string(body), `"discount_source":"model"`) {
		t.Fatalf("square missing discount source: %s", body)
	}
	if !strings.Contains(string(body), `"balance_state":"insufficient"`) {
		t.Fatalf("square should mark insufficient balance for a broke user: %s", body)
	}

	// --- 402 before any top-up, and hold is not left behind ---------------------
	status, body = dav.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "groq/llama-3.3-70b-versatile", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, davAuth)
	if status != http.StatusPaymentRequired {
		t.Fatalf("expected 402 insufficient_balance, got %d %s", status, body)
	}
	if !strings.Contains(string(body), "insufficient_balance") {
		t.Fatalf("402 body missing error code: %s", body)
	}
	if w, _ := e.st.GetWallet(ctx, davUser.ID); w.BalanceMicro != 0 {
		t.Fatalf("wallet changed on a rejected request: %+v", w)
	}
	var holds int
	if err := e.pool.QueryRow(ctx, `select count(*) from wallet_holds where user_id = $1`, davUser.ID).Scan(&holds); err != nil {
		t.Fatal(err)
	}
	if holds != 0 {
		t.Fatalf("rejected request left wallet_holds = %d", holds)
	}

	// --- admin recharge via SQL + verify wallet API ----------------------------
	if _, err := e.st.AdminRecharge(ctx, davUser.ID, 5_000_000, "test top-up", admin.ID); err != nil {
		t.Fatalf("recharge: %v", err)
	}
	status, body = dav.do(http.MethodGet, e.console.URL+"/api/wallet", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("wallet: %d %s", status, body)
	}
	wm := decodeMap(t, body)["wallet"].(map[string]any)
	if wm["balance_micro"].(float64) != 5_000_000 {
		t.Fatalf("wallet balance = %v, want 5000000", wm["balance_micro"])
	}

	// --- successful billed call: hold → settle → ledger ---------------------------
	status, body = dav.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "groq/llama-3.3-70b-versatile", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, davAuth)
	if status != http.StatusOK {
		t.Fatalf("billed chat: %d %s", status, body)
	}
	// mock usage: prompt 11 (6 served from the prompt cache), completion 4;
	// price in=2e6, cacheRead=5e5, out=4e6, bps 8000.
	// uncached = 11-6 = 5 → 5*2e6 = 10e6; cacheRead 6*5e5 = 3e6;
	// out 4*4e6 = 16e6; subtotal 29e6 × 0.8 = 23.2e6 → ceil /1e6 = 24 micro.
	var cost int64
	var discount int
	var inPrice, outPrice, cacheReadPrice int64
	var cacheReadTokens, cacheWriteTokens int
	if err := e.pool.QueryRow(ctx, `select cost_micro, discount_bps, input_price_micro, output_price_micro, cache_read_price_micro, cache_read_tokens, cache_write_tokens
		from usage_events where user_id = $1 and status = 'ok' order by created_at desc limit 1`, davUser.ID).
		Scan(&cost, &discount, &inPrice, &outPrice, &cacheReadPrice, &cacheReadTokens, &cacheWriteTokens); err != nil {
		t.Fatalf("load usage event: %v", err)
	}
	if cost != 24 {
		t.Fatalf("cost_micro = %d, want 24", cost)
	}
	if discount != 8000 || inPrice != 2_000_000 || outPrice != 4_000_000 || cacheReadPrice != 500_000 {
		t.Fatalf("pricing snapshot = %d/%d/%d/%d", discount, inPrice, outPrice, cacheReadPrice)
	}
	if cacheReadTokens != 6 || cacheWriteTokens != 0 {
		t.Fatalf("cache tokens = %d/%d, want 6/0", cacheReadTokens, cacheWriteTokens)
	}
	w, err := e.st.GetWallet(ctx, davUser.ID)
	if err != nil {
		t.Fatal(err)
	}
	if w.BalanceMicro != 5_000_000-24 || w.TotalSpentMicro != 24 {
		t.Fatalf("wallet after billed call = %+v", w)
	}
	ledger, err := e.st.ListWalletLedger(ctx, davUser.ID, 5)
	if err != nil {
		t.Fatal(err)
	}
	foundConsume := false
	for _, l := range ledger {
		if l.Kind == "consume" && l.AmountMicro == -24 {
			foundConsume = true
		}
	}
	if !foundConsume {
		t.Fatalf("wallet ledger missing consume entry: %+v", ledger)
	}
	// No hold should remain after settlement.
	if err := e.pool.QueryRow(ctx, `select count(*) from wallet_holds where user_id = $1`, davUser.ID).Scan(&holds); err != nil {
		t.Fatal(err)
	}
	if holds != 0 {
		t.Fatalf("wallet_holds left = %d, want 0", holds)
	}

	// --- upstream failure releases the hold in full -------------------------------
	// A model with an upstream 429 (openai/gpt-oss-120b on groq) gives a failed
	// platform request: no charge and no leftover hold.
	balanceBefore := w.BalanceMicro
	status, body = dav.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "groq/openai/gpt-oss-120b", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, davAuth)
	if status == http.StatusOK {
		t.Fatalf("expected failure for groq/openai/gpt-oss-120b, got 200: %s", body)
	}
	w, _ = e.st.GetWallet(ctx, davUser.ID)
	if w.BalanceMicro != balanceBefore {
		t.Fatalf("failed request changed balance: %d -> %d", balanceBefore, w.BalanceMicro)
	}
	if err := e.pool.QueryRow(ctx, `select count(*) from wallet_holds where user_id = $1`, davUser.ID).Scan(&holds); err != nil {
		t.Fatal(err)
	}
	if holds != 0 {
		t.Fatalf("failed request left wallet_holds = %d", holds)
	}

	// --- free model (price 0) needs no balance and costs nothing -------------------
	// Clear dav's wallet, then call a zero-priced model.
	if _, err := e.st.AdminAdjust(ctx, davUser.ID, -w.BalanceMicro, "drain", admin.ID); err != nil {
		t.Fatalf("drain: %v", err)
	}
	status, body = dav.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "groq/llama-3.1-8b-instant", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, davAuth)
	if status != http.StatusOK {
		t.Fatalf("free model with zero balance: %d %s", status, body)
	}
	w, _ = e.st.GetWallet(ctx, davUser.ID)
	if w.BalanceMicro != 0 || w.TotalSpentMicro != 24 {
		t.Fatalf("free model changed wallet: %+v", w)
	}

	// --- signup bonus: configured on the env → credited on register ---------------
	e.cfg.SignupBonusMicro = 1_000_000
	ginaClient := &env{t: t, client: newClient(newJar(t))}
	status, body = ginaClient.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "gina@example.com", "password": "gina-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register gina: %d %s", status, body)
	}
	gina, err := e.st.GetUserByEmail(ctx, "gina@example.com")
	if err != nil {
		t.Fatal(err)
	}
	e.cfg.SignupBonusMicro = 0
	gw, err := e.st.GetWallet(ctx, gina.ID)
	if err != nil {
		t.Fatalf("gina wallet: %v", err)
	}
	if gw.BalanceMicro != 1_000_000 {
		t.Fatalf("gina balance = %d, want 1000000 (signup bonus)", gw.BalanceMicro)
	}
	ledger, _ = e.st.ListWalletLedger(ctx, gina.ID, 5)
	if len(ledger) == 0 || ledger[0].Kind != "signup_bonus" || ledger[0].AmountMicro != 1_000_000 {
		t.Fatalf("gina ledger = %+v", ledger)
	}

	// --- /api/summary carries the wallet block -------------------------------------
	status, body = dav.do(http.MethodGet, e.console.URL+"/api/summary", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("summary: %d %s", status, body)
	}
	var sum map[string]any
	if err := json.Unmarshal(body, &sum); err != nil {
		t.Fatal(err)
	}
	walletBlock, ok := sum["wallet"].(map[string]any)
	if !ok {
		t.Fatalf("summary missing wallet block: %s", body)
	}
	if walletBlock["total_spent_micro"].(float64) != 24 {
		t.Fatalf("summary wallet total_spent = %v, want 24", walletBlock["total_spent_micro"])
	}
}
