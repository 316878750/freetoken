package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/316878750/freetoken/internal/auth"
	"github.com/316878750/freetoken/internal/config"
	"github.com/316878750/freetoken/internal/payments"
	"github.com/316878750/freetoken/internal/store"
)

// TestGatewayFailoverBillingReconciliation covers F-1: wallet holds must follow
// the candidate that actually serves the request across free/paid failover,
// and F-2: failed/aborted requests never leave orphaned holds or silent charges.
func TestGatewayFailoverBillingReconciliation(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	var mu sync.Mutex
	failGroq, failCerebras := false, false
	upstreamMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		model, _ := body["model"].(string)
		mu.Lock()
		fail := (strings.HasPrefix(r.URL.Path, "/groq/") && failGroq) || (strings.HasPrefix(r.URL.Path, "/cerebras/") && failCerebras)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if fail {
			http.Error(w, `{"error":{"message":"forced upstream failure"}}`, http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-sec", "object": "chat.completion", "created": 1, "model": model,
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 11, "completion_tokens": 4, "total_tokens": 15},
		})
	}))
	defer upstreamMock.Close()

	adm := adminSession(t, e)
	if _, err := e.pool.Exec(ctx, `update providers set base_url = $1 where id = 'groq'`, upstreamMock.URL+"/groq/v1"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `update providers set base_url = $1 where id = 'cerebras'`, upstreamMock.URL+"/cerebras/v1"); err != nil {
		t.Fatal(err)
	}
	if err := e.gw.RefreshEgressAllowlist(ctx); err != nil {
		t.Fatal(err)
	}

	var groqModelID, cerModelID int64
	if err := e.pool.QueryRow(ctx, `select id from models where provider_id = 'groq' order by priority asc limit 1`).Scan(&groqModelID); err != nil {
		t.Fatal(err)
	}
	if err := e.pool.QueryRow(ctx, `select id from models where provider_id = 'cerebras' order by priority asc limit 1`).Scan(&cerModelID); err != nil {
		t.Fatal(err)
	}

	user := userSession(t, e, "fo-billing@example.com")
	bearer := map[string]string{"Authorization": "Bearer " + issueAPIToken(t, user, e, "fo")}
	u, err := e.st.GetUserByEmail(ctx, "fo-billing@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.AdminRecharge(ctx, u.ID, 5_000_000, "seed", 0); err != nil {
		t.Fatal(err)
	}

	setPair := func(groqIn, groqOut, cerIn, cerOut int64, groqPriority, cerPriority int) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `update models set public_id = 'sec-fo-alias', group_id = null, discount_bps = 10000,
			price_input_micro = $2, price_output_micro = $3, price_cache_read_micro = 0, price_cache_write_micro = 0, priority = $4, enabled = true
			where id = $1`, groqModelID, groqIn, groqOut, groqPriority); err != nil {
			t.Fatal(err)
		}
		if _, err := e.pool.Exec(ctx, `update models set public_id = 'sec-fo-alias', group_id = null, discount_bps = 10000,
			price_input_micro = $2, price_output_micro = $3, price_cache_read_micro = 0, price_cache_write_micro = 0, priority = $4, enabled = true
			where id = $1`, cerModelID, cerIn, cerOut, cerPriority); err != nil {
			t.Fatal(err)
		}
	}
	resetKeys := func(groqKeyVal, cerKeyVal string) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `update upstream_api_keys set enabled = false`); err != nil {
			t.Fatal(err)
		}
		if groqKeyVal != "" {
			addPoolKey(t, e, adm, "groq", groqKeyVal)
		}
		if cerKeyVal != "" {
			addPoolKey(t, e, adm, "cerebras", cerKeyVal)
		}
	}
	holdCount := func() int {
		t.Helper()
		var n int
		if err := e.pool.QueryRow(ctx, `select count(*) from wallet_holds where user_id = $1`, u.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	chat := func() (int, []byte) {
		t.Helper()
		return user.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
			"model": "sec-fo-alias", "messages": []map[string]any{{"role": "user", "content": "hello"}},
		}, bearer)
	}

	// Case A: FREE candidate first (fails 500) -> PAID candidate second (200).
	// Previously the free candidate flipped userPlatformConsumed without holding,
	// so the paid fallback served the request for free.
	setPair(0, 0, 1_000_000, 2_000_000, 1, 2) // paid: $1/1M in, $2/1M out -> 11*1 + 4*2 = 19 micro
	resetKeys("fo-groq-a", "fo-cerebras-a")
	mu.Lock()
	failGroq, failCerebras = true, false
	mu.Unlock()
	status, body := chat()
	if status != http.StatusOK {
		t.Fatalf("case A failover should succeed via paid candidate: %d %s", status, body)
	}
	if w, _ := e.st.GetWallet(ctx, u.ID); w.BalanceMicro != 5_000_000-19 || w.TotalSpentMicro != 19 {
		t.Fatalf("case A paid fallback was not billed correctly: %+v (want balance %d spent 19)", w, 5_000_000-19)
	}
	if n := holdCount(); n != 0 {
		t.Fatalf("case A left %d wallet holds", n)
	}

	// Case B: PAID candidate first (holds, then fails 500) -> FREE candidate (200).
	// The leftover hold must be reconciled/released and the user not charged.
	wBefore, _ := e.st.GetWallet(ctx, u.ID)
	setPair(1_000_000, 2_000_000, 0, 0, 1, 2)
	resetKeys("fo-groq-b", "fo-cerebras-b")
	mu.Lock()
	failGroq, failCerebras = true, false
	mu.Unlock()
	status, body = chat()
	if status != http.StatusOK {
		t.Fatalf("case B failover to free candidate should succeed: %d %s", status, body)
	}
	if w, _ := e.st.GetWallet(ctx, u.ID); w.BalanceMicro != wBefore.BalanceMicro || w.TotalSpentMicro != wBefore.TotalSpentMicro {
		t.Fatalf("case B free fallback changed wallet: before=%+v after=%+v", wBefore, w)
	}
	if n := holdCount(); n != 0 {
		t.Fatalf("case B leaked wallet hold: %d", n)
	}

	// Case C: an unaffordable PAID candidate first must NOT block a FREE fallback
	// candidate from serving the request (and must leave no hold behind).
	if _, err := e.st.AdminAdjust(ctx, u.ID, -(wBefore.BalanceMicro - 500), "trim balance to 500", 0); err != nil {
		t.Fatal(err)
	}
	setPair(1_000_000_000, 1_000_000_000, 0, 0, 1, 2) // $1000/1M hold exceeds 500 micro
	resetKeys("fo-groq-c", "fo-cerebras-c")
	mu.Lock()
	failGroq, failCerebras = false, false
	mu.Unlock()
	status, body = chat()
	if status != http.StatusOK {
		t.Fatalf("case C free fallback after insufficient paid balance should succeed: %d %s", status, body)
	}
	if w, _ := e.st.GetWallet(ctx, u.ID); w.BalanceMicro != 500 || w.TotalSpentMicro != wBefore.TotalSpentMicro {
		t.Fatalf("case C wallet changed: %+v", w)
	}
	if n := holdCount(); n != 0 {
		t.Fatalf("case C left wallet holds: %d", n)
	}

	// Case D: ONLY an unaffordable paid candidate exists -> 402 and no hold.
	if _, err := e.pool.Exec(ctx, `update models set public_id = 'sec-fo-other' where id = $1`, cerModelID); err != nil {
		t.Fatal(err)
	}
	status, _ = chat()
	if status != http.StatusPaymentRequired {
		t.Fatalf("case D expected 402 insufficient_balance, got %d", status)
	}
	if n := holdCount(); n != 0 {
		t.Fatalf("case D left wallet holds after 402: %d", n)
	}
}

// TestCryptoOrderConcurrentAmounts covers F-4: concurrent crypto order creation
// must never assign two pending orders the same on-chain amount.
func TestCryptoOrderConcurrentAmounts(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	userSession(t, e, "concamt@example.com")
	u, err := e.st.GetUserByEmail(ctx, "concamt@example.com")
	if err != nil {
		t.Fatal(err)
	}
	cfgCopy := *e.cfg
	cfgCopy.PlanPrices = config.DefaultPlanPrices()
	cfgCopy.Crypto = config.CryptoConfig{
		Address: "TConcurrentAddr1234567890123456", RateMicro: 1_000_000,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := payments.New(e.st, &cfgCopy, logger)

	const workers = 16
	start := make(chan struct{})
	type res struct {
		order *store.PaymentOrder
		err   error
	}
	results := make([]res, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			o, _, err := svc.CreateOrder(ctx, u, "plus", "usdt")
			results[i] = res{o, err}
		}(i)
	}
	close(start)
	wg.Wait()

	seen := map[string]bool{}
	for i, r := range results {
		if r.err != nil || r.order == nil {
			t.Fatalf("worker %d failed to create order: %v", i, r.err)
		}
		if r.order.Status != "pending" || r.order.CryptoAmount == "" {
			t.Fatalf("worker %d unexpected order: %+v", i, r.order)
		}
		if seen[r.order.CryptoAmount] {
			t.Fatalf("duplicate crypto_amount %s assigned to two concurrent pending orders", r.order.CryptoAmount)
		}
		seen[r.order.CryptoAmount] = true
	}
}

// TestTwoFAConcurrencyAndReplay covers F-6 (attempt counter and challenge
// consumption races) and F-7 (TOTP step replay protection).
func TestTwoFAConcurrencyAndReplay(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	hash, err := auth.HashPassword("twofa-concurrency-pass-1")
	if err != nil {
		t.Fatal(err)
	}
	u, err := e.st.CreateUser(ctx, "2fa-conc@example.com", hash, "conc", "global")
	if err != nil {
		t.Fatal(err)
	}
	secret, err := auth.GenerateTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetTOTPSecret(ctx, u.ID, secret); err != nil {
		t.Fatal(err)
	}
	if err := e.st.EnableTOTP(ctx, u.ID, [][]byte{auth.HashRecoveryCode("recover-me-1")}); err != nil {
		t.Fatal(err)
	}

	// 1. 40 concurrent wrong attempts against a max-5 challenge: exactly 5 claim.
	th1 := auth.HashToken("challenge-store-1")
	if err := e.st.CreateTwoFAChallenge(ctx, th1, u.ID, time.Now().Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	var claimed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.st.ClaimTwoFAAttempt(ctx, th1, 5); err == nil {
				claimed.Add(1)
			}
		}()
	}
	wg.Wait()
	if claimed.Load() != 5 {
		t.Fatalf("ClaimTwoFAAttempt succeeded %d times, want exactly 5", claimed.Load())
	}

	// 2. Concurrent ConsumeTwoFAChallenge: exactly one winner.
	th2 := auth.HashToken("challenge-store-2")
	if err := e.st.CreateTwoFAChallenge(ctx, th2, u.ID, time.Now().Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	var consumed atomic.Int32
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.st.ConsumeTwoFAChallenge(ctx, th2); err == nil {
				consumed.Add(1)
			}
		}()
	}
	wg.Wait()
	if consumed.Load() != 1 {
		t.Fatalf("ConsumeTwoFAChallenge succeeded %d times, want exactly 1", consumed.Load())
	}

	// 3. ClaimTOTPStep is monotonic and rejects replay.
	nowStep := time.Now().Unix() / 30
	if ok, err := e.st.ClaimTOTPStep(ctx, u.ID, nowStep); err != nil || !ok {
		t.Fatalf("first ClaimTOTPStep: ok=%v err=%v", ok, err)
	}
	if ok, _ := e.st.ClaimTOTPStep(ctx, u.ID, nowStep); ok {
		t.Fatal("replaying the same TOTP step succeeded")
	}
	if ok, _ := e.st.ClaimTOTPStep(ctx, u.ID, nowStep-1); ok {
		t.Fatal("claiming an older TOTP step succeeded")
	}
	// Release the test step so the HTTP login below can use the current code.
	if _, err := e.pool.Exec(ctx, `update users set last_totp_step = 0 where id = $1`, u.ID); err != nil {
		t.Fatal(err)
	}

	// 4. HTTP-level race: 10 concurrent /2fa/verify calls with the valid code on
	// ONE login challenge must mint exactly ONE session.
	jar, _ := cookiejar.New(nil)
	lc := &env{t: t, client: &http.Client{Jar: jar, Timeout: 15 * time.Second}}
	status, body := lc.do(http.MethodPost, e.console.URL+"/api/auth/login", map[string]any{
		"email": "2fa-conc@example.com", "password": "twofa-concurrency-pass-1",
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("login for challenge: %d %s", status, body)
	}
	challenge := decodeMap(t, body)["challenge"].(string)
	code, err := auth.TOTPCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"challenge": challenge, "code": code})

	var okCount atomic.Int32
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, e.console.URL+"/api/auth/2fa/verify", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				okCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if okCount.Load() != 1 {
		t.Fatalf("concurrent valid 2FA verifies returned 200 %d times, want 1", okCount.Load())
	}
	var sessions int
	if err := e.pool.QueryRow(ctx, `select count(*) from sessions where user_id = $1`, u.ID).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 1 {
		t.Fatalf("sessions after concurrent verify = %d, want 1", sessions)
	}
}
