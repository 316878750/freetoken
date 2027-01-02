package e2e

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/316878750/freetoken/internal/auth"
	"github.com/316878750/freetoken/internal/config"
	"github.com/316878750/freetoken/internal/console"
	"github.com/316878750/freetoken/internal/store"
)

func adminSession(t *testing.T, e *env) *env {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	adm := &env{t: t, client: &http.Client{Jar: jar, Timeout: 60 * time.Second}}
	status, body := adm.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "root@example.com", "password": "root-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register admin: %d %s", status, body)
	}
	u, err := e.st.GetUserByEmail(context.Background(), "root@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetUserRole(context.Background(), u.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	return adm
}

func userSession(t *testing.T, e *env, email string) *env {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	u := &env{t: t, client: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
	status, body := u.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": email, "password": "user-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register user %s: %d %s", email, status, body)
	}
	return u
}

func issueAPIToken(t *testing.T, u *env, e *env, name string) string {
	t.Helper()
	status, body := u.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": name}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create api token: %d %s", status, body)
	}
	return decodeMap(t, body)["token"].(string)
}

func addPoolKey(t *testing.T, e *env, adm *env, provider, apiKey string) string {
	t.Helper()
	status, body := adm.do(http.MethodPost, e.console.URL+"/api/admin/providers/"+provider+"/keys", map[string]any{
		"api_key": apiKey, "label": provider + "-key",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("add %s key: %d %s", provider, status, body)
	}
	return decodeMap(t, body)["key"].(map[string]any)["id"].(string)
}

func TestEmbeddingsAndModelsFields(t *testing.T) {
	e := setup(t)
	adm := adminSession(t, e)
	addPoolKey(t, e, adm, "groq", groqKey)
	user := userSession(t, e, "emb@example.com")
	token := issueAPIToken(t, user, e, "emb")
	bearer := map[string]string{"Authorization": "Bearer " + token}

	// Full model object fields are present on /v1/models.
	status, body := e.do(http.MethodGet, e.public.URL+"/v1/models", nil, bearer)
	if status != http.StatusOK {
		t.Fatalf("models: %d %s", status, body)
	}
	var models struct {
		Object string `json:"object"`
		Data   []map[string]any
	}
	if err := json.Unmarshal(body, &models); err != nil || len(models.Data) == 0 {
		t.Fatalf("decode models: %v %s", err, body)
	}
	first := models.Data[0]
	for _, field := range []string{"id", "object", "created", "owned_by", "root", "parent", "permission", "context_window", "capabilities", "pricing"} {
		if _, ok := first[field]; !ok {
			t.Fatalf("/v1/models entry missing field %q: %s", field, body)
		}
	}

	// Enable the embedding capability on one model.
	if _, err := e.pool.Exec(context.Background(), `update models set capabilities = jsonb_set(capabilities, '{embedding}', 'true') where provider_id = 'groq' and model_id = 'llama-3.3-70b-versatile'`); err != nil {
		t.Fatal(err)
	}
	status, body = e.do(http.MethodPost, e.public.URL+"/v1/embeddings", map[string]any{
		"model": "groq/llama-3.3-70b-versatile", "input": []string{"hello world", "second text"},
	}, bearer)
	if status != http.StatusOK {
		t.Fatalf("embeddings: %d %s", status, body)
	}
	resp := decodeMap(t, body)
	data := resp["data"].([]any)
	if len(data) == 0 || resp["object"] != "list" {
		t.Fatalf("unexpected embeddings body: %s", body)
	}
	if _, ok := data[0].(map[string]any)["embedding"]; !ok {
		t.Fatalf("embeddings data missing vector: %s", body)
	}
	// Usage settled from upstream prompt_tokens (7), recorded for the user.
	u, _ := e.st.GetUserByEmail(context.Background(), "emb@example.com")
	events, err := e.st.ListUsageEvents(context.Background(), u.ID, time.Now().Add(-time.Hour), 10)
	if err != nil || len(events) == 0 {
		t.Fatalf("expected usage event for embeddings: %v", err)
	}
	if events[0].InputTokens != 7 || events[0].Status != "ok" {
		t.Fatalf("unexpected embeddings usage event: %+v", events[0])
	}

	// Model without embedding capability is rejected with a clear error.
	status, body = e.do(http.MethodPost, e.public.URL+"/v1/embeddings", map[string]any{
		"model": "groq/llama-3.1-8b-instant", "input": "hi",
	}, bearer)
	if status != http.StatusBadRequest || !strings.Contains(string(body), "embedding capability") {
		t.Fatalf("non-embedding model should 400: %d %s", status, body)
	}
	// Validation errors.
	status, _ = e.do(http.MethodPost, e.public.URL+"/v1/embeddings", map[string]any{"model": "auto"}, bearer)
	if status != http.StatusBadRequest {
		t.Fatalf("missing input should 400, got %d", status)
	}
	// Path tolerance /embeddings without /v1.
	status, body = e.do(http.MethodPost, e.public.URL+"/embeddings", map[string]any{
		"model": "groq/llama-3.3-70b-versatile", "input": "hello",
	}, bearer)
	if status != http.StatusOK {
		t.Fatalf("tolerant /embeddings path: %d %s", status, body)
	}
}

func TestHealthInspectionScheduledAndManual(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	adm := adminSession(t, e)
	addPoolKey(t, e, adm, "groq", groqKey)
	if _, err := e.pool.Exec(ctx, `update providers set base_url = $1 where id = 'mistral'`, e.mock.URL+"/groq/v1"); err != nil {
		t.Fatal(err)
	}
	if err := e.gw.RefreshEgressAllowlist(ctx); err != nil {
		t.Fatal(err)
	}
	addPoolKey(t, e, adm, "mistral", "mistral-invalid-key-123")

	report := e.consoleApp.Health().Check(ctx)
	if report == nil || report.Total != 2 || report.OK != 1 || report.Invalid != 1 {
		t.Fatalf("unexpected health report: %+v", report)
	}
	// Persisted history + last report exposed to admins.
	status, body := adm.do(http.MethodGet, e.console.URL+"/api/admin/health", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("admin health: %d %s", status, body)
	}
	h := decodeMap(t, body)
	if h["last"] == nil || len(h["checks"].([]any)) < 2 {
		t.Fatalf("expected last report and check history: %s", body)
	}
	// Manual trigger via API also returns a report.
	status, body = adm.do(http.MethodPost, e.console.URL+"/api/admin/health/check", map[string]any{}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("manual health check: %d %s", status, body)
	}
	if r := decodeMap(t, body)["report"].(map[string]any); r["total"].(float64) != 2 {
		t.Fatalf("manual check report total mismatch: %s", body)
	}
	// The newly-invalid key fired an alert tagged with the health check source.
	_, body = adm.do(http.MethodGet, e.console.URL+"/api/admin/alerts?limit=50", nil, nil)
	if !strings.Contains(string(body), `"source":"health_check"`) || !strings.Contains(string(body), "mistral") {
		t.Fatalf("expected health check invalid-key alert: %s", body)
	}
}

func TestBillingExportsAndInvoices(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	adm := adminSession(t, e)
	user := userSession(t, e, "billing@example.com")
	ub, _ := e.st.GetUserByEmail(ctx, "billing@example.com")

	if _, err := e.st.AdminRecharge(ctx, ub.ID, 5_000_000, "seed top up", 1); err != nil {
		t.Fatal(err)
	}
	ord, err := e.st.CreatePaymentOrder(ctx, store.PaymentOrder{
		ID: uuid.New(), UserID: ub.ID, Plan: "pro", Provider: "usdt", AmountMicro: 99_000_000, Currency: "USD",
		CryptoAmount: "99.000123", Status: "pending", OutTradeNo: "ft-test-" + uuid.NewString()[:8], ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if paid, err := e.st.MarkPaymentOrderPaid(ctx, ord.ID, "", "0xpaytx-"+uuid.NewString()[:8]); err != nil || !paid {
		t.Fatalf("mark paid: %v %v", paid, err)
	}
	// A pending order cannot be invoiced.
	pending, err := e.st.CreatePaymentOrder(ctx, store.PaymentOrder{
		ID: uuid.New(), UserID: ub.ID, Plan: "plus", Provider: "wechat", AmountMicro: 29_000_000, Currency: "USD",
		Status: "pending", OutTradeNo: "ft-pend-" + uuid.NewString()[:8], ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _ := user.do(http.MethodPost, e.console.URL+"/api/orders/"+pending.ID.String()+"/invoice", map[string]any{}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("pending order invoice should 400, got %d", status)
	}

	// Create invoice with HTML-hostile title to verify escaping, and idempotency.
	status, body := user.do(http.MethodPost, e.console.URL+"/api/orders/"+ord.ID.String()+"/invoice", map[string]any{
		"title": "Acme <b>Co</b>", "tax_id": "TAX-42", "email": "ap@acme.example",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create invoice: %d %s", status, body)
	}
	inv := decodeMap(t, body)["invoice"].(map[string]any)
	invID := inv["id"].(string)
	invNum := inv["number"].(string)
	status, body = user.do(http.MethodPost, e.console.URL+"/api/orders/"+ord.ID.String()+"/invoice", map[string]any{}, csrfHeader)
	if status != http.StatusOK || decodeMap(t, body)["existing"] != true {
		t.Fatalf("idempotent invoice: %d %s", status, body)
	}
	status, body = user.do(http.MethodGet, e.console.URL+"/api/invoices", nil, nil)
	if status != http.StatusOK || len(decodeMap(t, body)["invoices"].([]any)) != 1 {
		t.Fatalf("list invoices: %d %s", status, body)
	}
	status, body = user.do(http.MethodGet, e.console.URL+"/api/invoices/"+invID+"/download", nil, nil)
	if status != http.StatusOK || !strings.Contains(string(body), "Acme &lt;b&gt;Co&lt;/b&gt;") || strings.Contains(string(body), "Acme <b>Co</b>") || !strings.Contains(string(body), invNum) {
		t.Fatalf("invoice download: %d %s", status, body)
	}
	// Another user cannot read or download the invoice.
	bob := userSession(t, e, "bob-inv@example.com")
	if status, _ = bob.do(http.MethodGet, e.console.URL+"/api/invoices/"+invID, nil, nil); status != http.StatusNotFound {
		t.Fatalf("cross-user invoice read: got %d", status)
	}

	// Admin invoice listing + void.
	status, body = adm.do(http.MethodGet, e.console.URL+"/api/admin/invoices?status=issued", nil, nil)
	if status != http.StatusOK || len(decodeMap(t, body)["invoices"].([]any)) != 1 {
		t.Fatalf("admin invoices: %d %s", status, body)
	}
	status, body = adm.do(http.MethodPost, e.console.URL+"/api/admin/invoices/"+invID+"/void", map[string]any{}, csrfHeader)
	if status != http.StatusOK || decodeMap(t, body)["invoice"].(map[string]any)["status"] != "void" {
		t.Fatalf("void invoice: %d %s", status, body)
	}

	// CSV exports for usage, wallet and orders.
	for path, wantHeader := range map[string]string{
		"/api/usage/export?days=30": "created_at,request_id,provider_id",
		"/api/wallet/export":        "created_at,kind,amount_usd",
		"/api/orders/export":        "created_at,out_trade_no",
	} {
		req, _ := http.NewRequest(http.MethodGet, e.console.URL+path, nil)
		resp, err := user.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		buf := new(strings.Builder)
		_, _ = io.Copy(buf, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/csv") || !strings.HasPrefix(strings.TrimPrefix(buf.String(), "\ufeff"), wantHeader) {
			t.Fatalf("export %s: status=%d ct=%s body=%s", path, resp.StatusCode, resp.Header.Get("Content-Type"), buf.String())
		}
	}
	// User wallet export contains the recharge amount.
	_, body = user.do(http.MethodGet, e.console.URL+"/api/wallet/export", nil, nil)
	if !strings.Contains(string(body), "5.000000") {
		t.Fatalf("wallet csv missing recharge: %s", body)
	}
	// Admin CSV exports + non-admin guard.
	_, body = adm.do(http.MethodGet, e.console.URL+"/api/admin/orders/export", nil, nil)
	if !strings.Contains(string(body), ord.OutTradeNo) {
		t.Fatalf("admin orders csv missing order: %s", body)
	}
	_, body = adm.do(http.MethodGet, e.console.URL+"/api/admin/usage/export?days=7", nil, nil)
	if !strings.Contains(string(body), "user_email") {
		t.Fatalf("admin usage csv header: %s", body)
	}
	if status, _ := user.do(http.MethodGet, e.console.URL+"/api/admin/orders/export", nil, nil); status != http.StatusForbidden {
		t.Fatalf("non-admin orders export should 403, got %d", status)
	}
}

func TestRequestLogsPersistedAndSearchable(t *testing.T) {
	e := setup(t)
	adm := adminSession(t, e)
	addPoolKey(t, e, adm, "groq", groqKey)
	user := userSession(t, e, "logs@example.com")
	token := issueAPIToken(t, user, e, "logs")
	ub, _ := e.st.GetUserByEmail(context.Background(), "logs@example.com")

	// One successful chat call and one unauthenticated failure.
	status, body := e.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "groq/llama-3.3-70b-versatile", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"Authorization": "Bearer " + token})
	if status != http.StatusOK {
		t.Fatalf("chat: %d %s", status, body)
	}
	if status, _ = e.do(http.MethodGet, e.public.URL+"/v1/models", nil, nil); status != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing key, got %d", status)
	}
	// Console request with known route too.
	adm.do(http.MethodGet, e.console.URL+"/api/admin/overview", nil, nil)

	// Filter by model and plane.
	status, body = adm.do(http.MethodGet, e.console.URL+"/api/admin/request-logs?plane=public&model=llama-3.3-70b-versatile&status=200", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("request-logs: %d %s", status, body)
	}
	res := decodeMap(t, body)
	logs := res["logs"].([]any)
	if len(logs) == 0 {
		t.Fatalf("expected persisted logs: %s", body)
	}
	foundUser := false
	for _, raw := range logs {
		l := raw.(map[string]any)
		if l["user_id"] == float64(ub.ID) && l["method"] == "POST" {
			foundUser = true
		}
	}
	if !foundUser {
		t.Fatalf("expected user_id=%d on logged chat request: %s", ub.ID, body)
	}
	// Filter by status=401 (unauthenticated /v1/models call). Note chi's
	// RouteContext pattern may still be the mount pattern (/v1/*) when auth
	// middleware rejects before matching, so match on path as well.
	_, body = adm.do(http.MethodGet, e.console.URL+"/api/admin/request-logs?plane=public&status=401", nil, nil)
	found401Path := false
	for _, raw := range decodeMap(t, body)["logs"].([]any) {
		if raw.(map[string]any)["path"] == "/v1/models" {
			found401Path = true
		}
	}
	if !found401Path {
		t.Fatalf("expected 401 request log rows for /v1/models: %s", body)
	}
	// Filter by user_id and full-text query q.
	_, body = adm.do(http.MethodGet, e.console.URL+"/api/admin/request-logs?user_id="+strconv.FormatInt(ub.ID, 10)+"&q=chat/completions", nil, nil)
	if len(decodeMap(t, body)["logs"].([]any)) == 0 {
		t.Fatalf("expected filtered rows for user query: %s", body)
	}
	// Non-admin cannot query persisted request logs.
	if status, _ = user.do(http.MethodGet, e.console.URL+"/api/admin/request-logs", nil, nil); status != http.StatusForbidden {
		t.Fatalf("non-admin request-logs: got %d", status)
	}
}

func TestERC20CryptoPayment(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	ercAddr := "0x1111111111111111111111111111111111111111"
	var mu sync.Mutex
	var txs []map[string]any
	ethNowBlock := int64(25_000_000)
	explorer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		if q.Get("module") == "proxy" && q.Get("action") == "eth_blockNumber" && q.Get("apikey") == "erc-key" {
			mu.Lock()
			b := ethNowBlock
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": "0x" + strconv.FormatInt(b, 16)})
			return
		}
		if q.Get("module") != "account" || q.Get("action") != "tokentx" || q.Get("apikey") != "erc-key" {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "0", "message": "NOTOK", "result": "bad params"})
			return
		}
		mu.Lock()
		defer mu.Unlock()
		// Only return transfers matching the requested recipient.
		out := []map[string]any{}
		for _, tx := range txs {
			if strings.EqualFold(tx["to"].(string), q.Get("address")) {
				out = append(out, tx)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "1", "message": "OK", "result": out})
	}))
	defer explorer.Close()

	e.cfg.PlanPrices = config.DefaultPlanPrices()
	e.cfg.Crypto.RateMicro = 1_000_000
	e.cfg.Crypto.ERC20Address = ercAddr
	e.cfg.Crypto.ERC20APIURL = explorer.URL
	e.cfg.Crypto.ERC20APIKey = "erc-key"
	e.cfg.Crypto.ERC20Confirmations = 12

	// Plans advertise ERC20 methods but not TRC20 (no TRON address).
	u := userSession(t, e, "erc20@example.com")
	_, body := u.do(http.MethodGet, e.console.URL+"/api/plans", nil, nil)
	plansResp := decodeMap(t, body)
	methods := plansResp["plans"].([]any)[0].(map[string]any)["methods"].([]any)
	hasTRC20, hasERC20 := false, false
	for _, m := range methods {
		if m == "usdt" || m == "usdc" {
			hasTRC20 = true
		}
		if m == "usdt_erc20" {
			hasERC20 = true
		}
	}
	if hasTRC20 || !hasERC20 {
		t.Fatalf("unexpected available methods: %v", methods)
	}

	// TRC20 order must be rejected when only ERC20 is configured.
	status, _ := u.do(http.MethodPost, e.console.URL+"/api/orders", map[string]any{"plan": "pro", "provider": "usdt"}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("TRC20 without address should 400, got %d", status)
	}
	// Create an ERC20 USDT order.
	status, body = u.do(http.MethodPost, e.console.URL+"/api/orders", map[string]any{"plan": "pro", "provider": "usdt_erc20"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create usdt_erc20 order: %d %s", status, body)
	}
	created := decodeMap(t, body)
	order := created["order"].(map[string]any)
	pay := created["payment"].(map[string]any)
	if pay["network"] != "ERC20" || pay["asset"] != "USDT" || pay["address"] != ercAddr || order["provider"] != "usdt_erc20" {
		t.Fatalf("unexpected erc20 intent: %s", body)
	}
	orderID := order["id"].(string)
	// Parse exact crypto_amount into micro units.
	cryptoAmt := order["crypto_amount"].(string)
	whole, frac, _ := strings.Cut(cryptoAmt, ".")
	wInt, _ := strconv.ParseInt(whole, 10, 64)
	fInt, _ := strconv.ParseInt(frac, 10, 64)
	microVal := wInt*1_000_000 + fInt

	// An unrelated transfer (wrong amount or wrong token) must NOT settle it.
	mu.Lock()
	txs = append(txs, map[string]any{
		"hash": "0xwrongamt", "timeStamp": strconv.FormatInt(time.Now().Unix(), 10), "blockNumber": strconv.FormatInt(ethNowBlock-30, 10), "to": ercAddr,
		"contractAddress": "0xdAC17F958D2ee523a2206206994597C13D831ec7", "value": strconv.FormatInt(microVal+1, 10), "tokenDecimal": "6",
	}, map[string]any{
		"hash": "0xwrongtoken", "timeStamp": strconv.FormatInt(time.Now().Unix(), 10), "blockNumber": strconv.FormatInt(ethNowBlock-30, 10), "to": ercAddr,
		"contractAddress": "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48", "value": strconv.FormatInt(microVal, 10), "tokenDecimal": "6",
	})
	mu.Unlock()
	_, body = u.do(http.MethodPost, e.console.URL+"/api/orders/"+orderID+"/check", map[string]any{}, csrfHeader)
	if decodeMap(t, body)["order"].(map[string]any)["status"] != "pending" {
		t.Fatalf("mismatched transfer must not settle order: %s", body)
	}
	// Now the exact USDT transfer, initially with only 3 confirmations (< 12).
	mu.Lock()
	exactTx := map[string]any{
		"hash": "0xexact-" + uuid.NewString()[:8], "timeStamp": strconv.FormatInt(time.Now().Unix(), 10), "blockNumber": strconv.FormatInt(ethNowBlock-2, 10), "to": ercAddr,
		"contractAddress": "0xdAC17F958D2ee523a2206206994597C13D831ec7", "value": strconv.FormatInt(microVal, 10), "tokenDecimal": "6",
	}
	txs = append(txs, exactTx)
	mu.Unlock()
	_, body = u.do(http.MethodPost, e.console.URL+"/api/orders/"+orderID+"/check", map[string]any{}, csrfHeader)
	if decodeMap(t, body)["order"].(map[string]any)["status"] != "pending" {
		t.Fatalf("under-confirmed ERC20 transfer must stay pending: %s", body)
	}
	mu.Lock()
	exactTx["blockNumber"] = strconv.FormatInt(ethNowBlock-20, 10) // 21 confirmations >= 12
	mu.Unlock()
	_, body = u.do(http.MethodPost, e.console.URL+"/api/orders/"+orderID+"/check", map[string]any{}, csrfHeader)
	o := decodeMap(t, body)["order"].(map[string]any)
	if o["status"] != "paid" {
		t.Fatalf("exact ERC20 transfer did not settle order: %s", body)
	}
	fresh, err := e.st.GetUserByEmail(ctx, "erc20@example.com")
	if err != nil || fresh.Plan != "pro" {
		t.Fatalf("user plan not upgraded: %+v %v", fresh, err)
	}
}

func TestAdminRequire2FA(t *testing.T) {
	e := setup(t)
	adm := adminSession(t, e)
	e.cfg.AdminRequire2FA = true

	status, body := adm.do(http.MethodGet, e.console.URL+"/api/admin/overview", nil, nil)
	if status != http.StatusForbidden || decodeMap(t, body)["error"].(map[string]any)["code"] != "admin_2fa_required" {
		t.Fatalf("admin without 2FA should be blocked: %d %s", status, body)
	}
	// me / features surface the requirement; 2FA setup endpoints remain usable.
	_, body = adm.do(http.MethodGet, e.console.URL+"/api/me", nil, nil)
	if decodeMap(t, body)["admin_2fa_required"] != true {
		t.Fatalf("me should report admin_2fa_required: %s", body)
	}
	_, body = adm.do(http.MethodGet, e.console.URL+"/api/auth/features", nil, nil)
	if decodeMap(t, body)["admin_2fa_required"] != true {
		t.Fatalf("features should report admin_2fa_required: %s", body)
	}
	// Enable TOTP directly through the store (setup/enable endpoints are in the
	// authenticated group, which is intentionally NOT gated by requireAdmin).
	u, _ := e.st.GetUserByEmail(context.Background(), "root@example.com")
	secret, err := auth.GenerateTOTPSecret()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetTOTPSecret(context.Background(), u.ID, secret); err != nil {
		t.Fatal(err)
	}
	if err := e.st.EnableTOTP(context.Background(), u.ID, [][]byte{auth.HashRecoveryCode("code1")}); err != nil {
		t.Fatal(err)
	}
	// F-5: the pre-existing password-only session must STILL be rejected even
	// after totp_enabled became true in the database.
	status, body = adm.do(http.MethodGet, e.console.URL+"/api/admin/overview", nil, nil)
	if status != http.StatusForbidden || decodeMap(t, body)["error"].(map[string]any)["code"] != "admin_2fa_required" {
		t.Fatalf("password-only session must not gain admin access when 2FA is enabled: %d %s", status, body)
	}
	_, body = adm.do(http.MethodGet, e.console.URL+"/api/me", nil, nil)
	if decodeMap(t, body)["session_totp_verified"] != false {
		t.Fatalf("password-only session must report session_totp_verified=false: %s", body)
	}

	// A fresh session that completes /2fa/verify is allowed.
	jar, _ := cookiejar.New(nil)
	fresh := &env{t: t, client: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
	status, body = fresh.do(http.MethodPost, e.console.URL+"/api/auth/login", map[string]any{
		"email": "root@example.com", "password": "root-long-passphrase-1",
	}, nil)
	if status != http.StatusOK || decodeMap(t, body)["twofa_required"] != true {
		t.Fatalf("admin login should require 2FA: %d %s", status, body)
	}
	challenge, _ := decodeMap(t, body)["challenge"].(string)
	code, err := auth.TOTPCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	status, body = fresh.do(http.MethodPost, e.console.URL+"/api/auth/2fa/verify", map[string]any{"challenge": challenge, "code": code}, nil)
	if status != http.StatusOK {
		t.Fatalf("2fa verify: %d %s", status, body)
	}
	_, body = fresh.do(http.MethodGet, e.console.URL+"/api/me", nil, nil)
	if decodeMap(t, body)["session_totp_verified"] != true {
		t.Fatalf("2FA session should report session_totp_verified=true: %s", body)
	}
	status, body = fresh.do(http.MethodGet, e.console.URL+"/api/admin/overview", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("admin session with 2FA verification should pass: %d %s", status, body)
	}
}

func TestAlertEmailsDeliveredViaSMTP(t *testing.T) {
	e := setup(t)
	m := startMockSMTP(t)
	cfg2 := *e.cfg
	cfg2.SMTP = config.SMTPConfig{Host: "127.0.0.1", Port: m.port(), From: "alerts@example.com", TLS: "none"}
	cfg2.AlertEmails = []string{"ops@example.com", "sre@example.com"}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := console.New(e.st, e.v, e.gw, &cfg2, logger, nil)
	if !app.Alerts().Fire("upstream_key_invalid", "critical", "hello alert body", map[string]string{"provider": "groq"}, 0) {
		t.Fatal("expected alert to fire")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m.count() >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	m.mu.Lock()
	mails := append([]capturedMail(nil), m.mails...)
	m.mu.Unlock()
	if len(mails) != 2 {
		t.Fatalf("expected 2 alert emails, got %d", len(mails))
	}
	recipients := mails[0].To + " " + mails[1].To
	if !strings.Contains(recipients, "ops@example.com") || !strings.Contains(recipients, "sre@example.com") {
		t.Fatalf("unexpected alert recipients: %s", recipients)
	}
	for _, mail := range mails {
		if !strings.Contains(mail.Subject, "[freetoken][critical] upstream_key_invalid") || !strings.Contains(mail.Body, "hello alert body") || !strings.Contains(mail.Body, "provider") {
			t.Fatalf("unexpected alert mail content: %+v", mail)
		}
	}
}

func TestMetricsTokenAuthentication(t *testing.T) {
	e := setup(t)
	token := "metrics-secret-token-1"
	e.cfg.MetricsToken = token
	e.publicApp.SetMetricsToken(token)

	for _, base := range []string{e.public.URL, e.console.URL} {
		if status, _ := e.do(http.MethodGet, base+"/metrics", nil, nil); status != http.StatusUnauthorized {
			t.Fatalf("%s/metrics without token should 401, got %d", base, status)
		}
		if status, body := e.do(http.MethodGet, base+"/metrics", nil, map[string]string{"Authorization": "Bearer " + token}); status != http.StatusOK {
			t.Fatalf("%s/metrics with bearer token: %d %s", base, status, body)
		}
		if status, _ := e.do(http.MethodGet, base+"/metrics?token="+token, nil, nil); status != http.StatusOK {
			t.Fatalf("%s/metrics?token=... should 200, got %d", base, status)
		}
		if status, _ := e.do(http.MethodGet, base+"/metrics", nil, map[string]string{"Authorization": "Bearer wrong"}); status != http.StatusUnauthorized {
			t.Fatalf("%s/metrics with wrong token should 401, got %d", base, status)
		}
	}
}

func TestCNRegionRegistration(t *testing.T) {
	e := setup(t)
	e.cfg.Region = "cn"
	status, body := e.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "cn-user@example.cn", "password": "cn-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("cn register: %d %s", status, body)
	}
	if u := decodeMap(t, body)["user"].(map[string]any); u["region"] != "cn" {
		t.Fatalf("expected region cn on registered user: %s", body)
	}
}
