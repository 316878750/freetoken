package e2e

import (
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/316878750/freetoken/internal/config"
)

// TestPaymentsSelfServicePlanUpgrade covers the self-service order flow end
// to end with mocked providers: crypto (TRC20 USDT) verification against a
// mock TronGrid, WeChat Pay v3 Native order creation / signed query / signed
// callback, plan activation and renewal, admin order listing and manual
// settlement, and validation errors.
func TestPaymentsSelfServicePlanUpgrade(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// --- mock TronGrid -------------------------------------------------------
	var tronMu sync.Mutex
	var transfers []map[string]any
	tronBlocks := map[string]int64{}
	tronNowBlock := int64(50_000_000)
	tron := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		tronMu.Lock()
		defer tronMu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/wallet/getnowblock":
			_ = json.NewEncoder(w).Encode(map[string]any{"block_header": map[string]any{"raw_data": map[string]any{"number": tronNowBlock}}})
		case r.Method == http.MethodPost && r.URL.Path == "/wallet/gettransactioninfobyid":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{"blockNumber": tronBlocks[body["value"]], "receipt": map[string]any{"result": "SUCCESS"}})
		case strings.Contains(r.URL.Path, "/v1/accounts/") && strings.HasSuffix(r.URL.Path, "/transactions/trc20"):
			_ = json.NewEncoder(w).Encode(map[string]any{"data": transfers})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tron.Close()

	// --- mock WeChat Pay v3 --------------------------------------------------
	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(privKey)
	if err != nil {
		t.Fatal(err)
	}
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))

	const (
		wechatMchID   = "1900000109"
		wechatAppID   = "wxtestappid"
		wechatV3Key   = "12345678901234567890123456789012"
		wechatSerial  = "SERIAL123456"
		wechatCodeURL = "weixin://wxpay/bizpayurl?pr=test123"
	)
	var wechatMu sync.Mutex
	wechatPaid := false
	wechatState := map[string]string{} // out_trade_no -> transaction_id
	wechatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify the merchant signature on every request.
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "WECHATPAY2-SHA256-RSA2048 ") {
			http.Error(w, `{"code":"SIGN_ERROR","message":"missing authorization"}`, http.StatusUnauthorized)
			return
		}
		fields := map[string]string{}
		for _, m := range regexp.MustCompile(`(\w+)="([^"]*)"`).FindAllStringSubmatch(auth, -1) {
			fields[m[1]] = m[2]
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		msg := r.Method + "\n" + r.URL.RequestURI() + "\n" + fields["timestamp"] + "\n" + fields["nonce_str"] + "\n" + string(body) + "\n"
		digest := sha256.Sum256([]byte(msg))
		sig, _ := base64.StdEncoding.DecodeString(fields["signature"])
		if rsa.VerifyPKCS1v15(&privKey.PublicKey, crypto.SHA256, digest[:], sig) != nil || fields["mchid"] != wechatMchID || fields["serial_no"] != wechatSerial {
			http.Error(w, `{"code":"SIGN_ERROR","message":"bad signature"}`, http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v3/pay/transactions/native":
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code_url": wechatCodeURL})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/pay/transactions/out-trade-no/"):
			outTradeNo := strings.TrimPrefix(r.URL.Path, "/v3/pay/transactions/out-trade-no/")
			wechatMu.Lock()
			txID := wechatState[outTradeNo]
			paid := wechatPaid
			wechatMu.Unlock()
			state := "NOTPAY"
			if paid {
				state = "SUCCESS"
				if txID == "" {
					txID = "wx_tx_" + outTradeNo
					wechatMu.Lock()
					wechatState[outTradeNo] = txID
					wechatMu.Unlock()
				}
			}
			// Echo the order amount from the DB so the amount check passes.
			order, _ := e.st.GetPaymentOrderByOutTradeNo(ctx, outTradeNo)
			rate := e.cfg.WeChat.CNYRateMicro
			if rate <= 0 {
				rate = 1_000_000
			}
			cents := (order.AmountMicro*rate + 10_000*1_000_000 - 1) / (10_000 * 1_000_000)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"out_trade_no": outTradeNo, "trade_state": state, "transaction_id": txID,
				"amount": map[string]any{"total": cents, "currency": "CNY"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer wechatSrv.Close()

	// Configure payments on the shared config (the console service holds a
	// pointer to it).
	e.cfg.PlanPrices = config.DefaultPlanPrices()
	e.cfg.Crypto = config.CryptoConfig{
		Address: "TTestAddress1234567890123456789012", RateMicro: 1_000_000, TronGridURL: tron.URL,
		TRC20Confirmations: 19,
	}
	e.cfg.WeChat = config.WeChatConfig{
		MchID: wechatMchID, AppID: wechatAppID, APIV3Key: wechatV3Key, SerialNo: wechatSerial,
		PrivateKeyPEM: privPEM, NotifyURL: "https://example.com/api/payments/wechat/notify", APIBase: wechatSrv.URL,
		CNYRateMicro: 7_200_000,
	}

	// --- admin + user --------------------------------------------------------
	status, body := e.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "payadmin@example.com", "password": "pay-admin-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register admin: %d %s", status, body)
	}
	admin, err := e.st.GetUserByEmail(ctx, "payadmin@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetUserRole(ctx, admin.ID, "admin"); err != nil {
		t.Fatal(err)
	}

	userJar, _ := cookiejar.New(nil)
	user := &env{t: t, client: &http.Client{Jar: userJar, Timeout: 30 * time.Second}}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "payuser@example.com", "password": "pay-user-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register user: %d %s", status, body)
	}
	userRec, err := e.st.GetUserByEmail(ctx, "payuser@example.com")
	if err != nil {
		t.Fatal(err)
	}

	// --- plans ---------------------------------------------------------------
	status, body = user.do(http.MethodGet, e.console.URL+"/api/plans", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("plans: %d %s", status, body)
	}
	plansResp := decodeMap(t, body)
	if plansResp["payments_enabled"] != true {
		t.Fatalf("payments should be enabled: %s", body)
	}
	plans := plansResp["plans"].([]any)
	if len(plans) != 3 {
		t.Fatalf("expected 3 plans, got %s", body)
	}
	first := plans[0].(map[string]any)
	if first["plan"] != "plus" || first["price_micro"].(float64) != 29_000_000 {
		t.Fatalf("unexpected plan offer: %v", first)
	}
	if len(first["methods"].([]any)) != 3 {
		t.Fatalf("expected wechat/usdt/usdc methods: %v", first["methods"])
	}

	// --- validation ----------------------------------------------------------
	status, _ = user.do(http.MethodPost, e.console.URL+"/api/orders", map[string]any{"plan": "free", "provider": "usdt"}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("invalid plan: expected 400, got %d", status)
	}
	status, _ = user.do(http.MethodPost, e.console.URL+"/api/orders", map[string]any{"plan": "plus", "provider": "alipay"}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("invalid provider: expected 400, got %d", status)
	}

	// --- USDT order ----------------------------------------------------------
	status, body = user.do(http.MethodPost, e.console.URL+"/api/orders", map[string]any{"plan": "plus", "provider": "usdt"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create usdt order: %d %s", status, body)
	}
	created := decodeMap(t, body)
	order := created["order"].(map[string]any)
	payment := created["payment"].(map[string]any)
	orderID := order["id"].(string)
	cryptoAmount := order["crypto_amount"].(string)
	if order["status"] != "pending" || cryptoAmount == "" || payment["address"] != e.cfg.Crypto.Address || payment["asset"] != "USDT" {
		t.Fatalf("unexpected usdt order: %s", body)
	}
	if payment["network"] != "TRC20" {
		t.Fatalf("network should be TRC20: %s", body)
	}

	// Not paid yet: check keeps the order pending.
	status, body = user.do(http.MethodPost, e.console.URL+"/api/orders/"+orderID+"/check", nil, csrfHeader)
	if status != http.StatusOK || decodeMap(t, body)["order"].(map[string]any)["status"] != "pending" {
		t.Fatalf("unpaid check: %d %s", status, body)
	}

	// A transfer with the exact amount settles the order.
	micro := amountToMicro(t, cryptoAmount)
	tronMu.Lock()
	transfers = append(transfers, map[string]any{
		"transaction_id":  "txhash_usdt_1",
		"token_info":      map[string]any{"address": "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", "symbol": "USDT", "decimals": 6},
		"block_timestamp": time.Now().UnixMilli(), "from": "TSender", "to": e.cfg.Crypto.Address,
		"type": "Transfer", "value": micro,
	})
	tronBlocks["txhash_usdt_1"] = tronNowBlock - 4 // only 5 confirmations (< 19)
	tronMu.Unlock()
	// Under-confirmed transfer must not settle the order (F-3).
	status, body = user.do(http.MethodPost, e.console.URL+"/api/orders/"+orderID+"/check", nil, csrfHeader)
	if status != http.StatusOK || decodeMap(t, body)["order"].(map[string]any)["status"] != "pending" {
		t.Fatalf("under-confirmed TRC20 transfer must stay pending: %d %s", status, body)
	}
	tronMu.Lock()
	tronBlocks["txhash_usdt_1"] = tronNowBlock - 25 // 26 confirmations >= 19
	tronMu.Unlock()
	status, body = user.do(http.MethodPost, e.console.URL+"/api/orders/"+orderID+"/check", nil, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("paid check: %d %s", status, body)
	}
	paidOrder := decodeMap(t, body)["order"].(map[string]any)
	if paidOrder["status"] != "paid" || paidOrder["tx_hash"] != "txhash_usdt_1" {
		t.Fatalf("order not settled: %s", body)
	}
	afterPay, err := e.st.GetUserByEmail(ctx, "payuser@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if afterPay.Plan != "plus" || afterPay.PlanExpiresAt == nil {
		t.Fatalf("plan not activated: %+v", afterPay)
	}
	firstExpiry := *afterPay.PlanExpiresAt
	if d := time.Until(firstExpiry); d < 29*24*time.Hour || d > 31*24*time.Hour {
		t.Fatalf("plan expiry should be ~30 days out, got %v", d)
	}

	// --- renewal: same plan stacks 30 days; reused tx hash is ignored --------
	status, body = user.do(http.MethodPost, e.console.URL+"/api/orders", map[string]any{"plan": "plus", "provider": "usdt"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create renewal order: %d %s", status, body)
	}
	renewal := decodeMap(t, body)["order"].(map[string]any)
	renewalID := renewal["id"].(string)
	if renewal["crypto_amount"].(string) == cryptoAmount {
		t.Fatalf("pending crypto orders must have distinct amounts, both are %s", cryptoAmount)
	}
	// Reusing the first tx hash must not settle the second order.
	status, body = user.do(http.MethodPost, e.console.URL+"/api/orders/"+renewalID+"/check", nil, csrfHeader)
	if status != http.StatusOK || decodeMap(t, body)["order"].(map[string]any)["status"] != "pending" {
		t.Fatalf("reused tx hash should not settle: %d %s", status, body)
	}
	tronMu.Lock()
	transfers = append(transfers, map[string]any{
		"transaction_id":  "txhash_usdt_2",
		"token_info":      map[string]any{"address": "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", "symbol": "USDT", "decimals": 6},
		"block_timestamp": time.Now().UnixMilli(), "from": "TSender", "to": e.cfg.Crypto.Address,
		"type": "Transfer", "value": amountToMicro(t, renewal["crypto_amount"].(string)),
	})
	tronBlocks["txhash_usdt_2"] = tronNowBlock - 25
	tronMu.Unlock()
	status, body = user.do(http.MethodPost, e.console.URL+"/api/orders/"+renewalID+"/check", nil, csrfHeader)
	if status != http.StatusOK || decodeMap(t, body)["order"].(map[string]any)["status"] != "paid" {
		t.Fatalf("renewal not settled: %d %s", status, body)
	}
	afterRenew, _ := e.st.GetUserByEmail(ctx, "payuser@example.com")
	if afterRenew.PlanExpiresAt == nil || time.Until(*afterRenew.PlanExpiresAt) < 59*24*time.Hour {
		t.Fatalf("renewal should stack 30 days on the current expiry: %+v", afterRenew.PlanExpiresAt)
	}

	// --- WeChat Native order -------------------------------------------------
	status, body = user.do(http.MethodPost, e.console.URL+"/api/orders", map[string]any{"plan": "pro", "provider": "wechat"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create wechat order: %d %s", status, body)
	}
	wxCreated := decodeMap(t, body)
	wxOrder := wxCreated["order"].(map[string]any)
	wxPayment := wxCreated["payment"].(map[string]any)
	wxOrderID := wxOrder["id"].(string)
	if wxPayment["code_url"] != wechatCodeURL || !strings.HasPrefix(wxPayment["qr_data_url"].(string), "data:image/png;base64,") {
		t.Fatalf("wechat payment instructions wrong: %s", body)
	}
	// Orders are priced in USD; WeChat Pay settles in CNY at the configured rate
	// (pro = $99.00 -> 712.80 CNY).
	if wxOrder["currency"] != "USD" || wxOrder["amount_micro"].(float64) != 99_000_000 {
		t.Fatalf("wechat order should be priced in USD: %s", body)
	}
	if wxPayment["currency"] != "CNY" || wxPayment["pay_amount"] != "712.80" {
		t.Fatalf("wechat CNY charge wrong: %s", body)
	}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/orders/"+wxOrderID+"/check", nil, csrfHeader)
	if status != http.StatusOK || decodeMap(t, body)["order"].(map[string]any)["status"] != "pending" {
		t.Fatalf("unpaid wechat check: %d %s", status, body)
	}
	wechatMu.Lock()
	wechatPaid = true
	wechatMu.Unlock()
	status, body = user.do(http.MethodPost, e.console.URL+"/api/orders/"+wxOrderID+"/check", nil, csrfHeader)
	if status != http.StatusOK || decodeMap(t, body)["order"].(map[string]any)["status"] != "paid" {
		t.Fatalf("wechat order not settled: %d %s", status, body)
	}
	afterWx, _ := e.st.GetUserByEmail(ctx, "payuser@example.com")
	if afterWx.Plan != "pro" {
		t.Fatalf("wechat purchase should switch plan to pro: %+v", afterWx)
	}

	// --- WeChat notify callback (encrypted resource) --------------------------
	status, body = user.do(http.MethodPost, e.console.URL+"/api/orders", map[string]any{"plan": "plus", "provider": "wechat"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create callback order: %d %s", status, body)
	}
	cbOrder := decodeMap(t, body)["order"].(map[string]any)
	cbOutTradeNo := cbOrder["out_trade_no"].(string)
	notifyPayload := buildWechatNotify(t, wechatV3Key, cbOutTradeNo)
	req, _ := http.NewRequest(http.MethodPost, e.console.URL+"/api/payments/wechat/notify", strings.NewReader(notifyPayload))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	notifyBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(notifyBody), "SUCCESS") {
		t.Fatalf("wechat notify: %d %s", resp.StatusCode, notifyBody)
	}
	cbFresh, _ := e.st.GetPaymentOrderByOutTradeNo(ctx, cbOutTradeNo)
	if cbFresh.Status != "paid" {
		t.Fatalf("notify did not settle order: %+v", cbFresh)
	}

	// --- admin orders + manual settlement ------------------------------------
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/orders?status=paid", nil, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("admin list orders: %d %s", status, body)
	}
	adminList := decodeMap(t, body)
	if adminList["total"].(float64) < 3 || !strings.Contains(string(body), "payuser@example.com") {
		t.Fatalf("admin orders missing rows: %s", body)
	}

	status, body = user.do(http.MethodPost, e.console.URL+"/api/orders", map[string]any{"plan": "team", "provider": "usdt"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create team order: %d %s", status, body)
	}
	teamOrderID := decodeMap(t, body)["order"].(map[string]any)["id"].(string)
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/orders/"+teamOrderID+"/mark-paid", map[string]any{"tx_hash": "manualtx1", "note": "bank transfer"}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("admin mark paid: %d %s", status, body)
	}
	afterTeam, _ := e.st.GetUserByEmail(ctx, "payuser@example.com")
	if afterTeam.Plan != "team" {
		t.Fatalf("manual settlement should activate team: %+v", afterTeam)
	}
	// Marking an already paid order again is a conflict.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/admin/orders/"+teamOrderID+"/mark-paid", map[string]any{}, csrfHeader)
	if status != http.StatusConflict {
		t.Fatalf("mark paid twice: expected 409, got %d", status)
	}

	// --- expired order does not activate -------------------------------------
	status, body = user.do(http.MethodPost, e.console.URL+"/api/orders", map[string]any{"plan": "plus", "provider": "usdt"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create expiring order: %d %s", status, body)
	}
	expOrder := decodeMap(t, body)["order"].(map[string]any)
	expID := expOrder["id"].(string)
	if _, err := e.pool.Exec(ctx, `update payment_orders set expires_at = now() - interval '1 minute' where id = $1`, expID); err != nil {
		t.Fatal(err)
	}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/orders/"+expID+"/check", nil, csrfHeader)
	if status != http.StatusOK || decodeMap(t, body)["order"].(map[string]any)["status"] != "expired" {
		t.Fatalf("expired order check: %d %s", status, body)
	}

	// --- expired plan falls back to free for effective limits ----------------
	if _, err := e.pool.Exec(ctx, `update users set plan = 'team', plan_expires_at = now() - interval '1 hour' where id = $1`, userRec.ID); err != nil {
		t.Fatal(err)
	}
	downgraded, err := e.st.GetUserByID(ctx, userRec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if downgraded.Plan != "free" {
		t.Fatalf("expired plan should be effective free, got %q", downgraded.Plan)
	}
}

// amountToMicro converts a decimal amount string to its integer micro units
// as a string (what TRC20 transfers carry).
func amountToMicro(t *testing.T, amount string) string {
	t.Helper()
	whole, frac, _ := strings.Cut(amount, ".")
	for len(frac) < 6 {
		frac += "0"
	}
	var w int64
	if _, err := fmt.Sscanf(whole, "%d", &w); err != nil {
		t.Fatalf("bad amount %q: %v", amount, err)
	}
	var f int64
	if _, err := fmt.Sscanf(frac, "%d", &f); err != nil {
		t.Fatalf("bad amount %q: %v", amount, err)
	}
	return fmt.Sprintf("%d", w*1_000_000+f)
}

// buildWechatNotify encrypts a SUCCESS transaction resource with the API v3
// key in the AEAD_AES_256_GCM format WeChat Pay uses.
func buildWechatNotify(t *testing.T, apiV3Key, outTradeNo string) string {
	t.Helper()
	plain, _ := json.Marshal(map[string]any{
		"out_trade_no": outTradeNo, "transaction_id": "wx_notify_" + outTradeNo,
		"trade_state": "SUCCESS", "amount": map[string]any{"total": 1, "currency": "CNY"},
	})
	block, err := aes.NewCipher([]byte(apiV3Key))
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := []byte("0123456789ab")
	ct := gcm.Seal(nil, nonce, plain, []byte("transaction"))
	payload, _ := json.Marshal(map[string]any{
		"id": "evt-1", "event_type": "TRANSACTION.SUCCESS",
		"resource": map[string]any{
			"algorithm": "AEAD_AES_256_GCM", "ciphertext": base64.StdEncoding.EncodeToString(ct),
			"associated_data": "transaction", "nonce": string(nonce),
		},
	})
	return string(payload)
}
