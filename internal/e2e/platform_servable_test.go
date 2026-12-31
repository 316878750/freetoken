package e2e

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestPlatformServableDecoupled verifies that platform-pool eligibility is
// decoupled from is_free: a paid third-party model (is_free=false) on a
// channel with a upstream API key is listed on /v1/models and /api/square, routes
// through the upstream API key pool and settles against the user's wallet, while
// disabling the model (or its channel) removes it from listing and routing.
func TestPlatformServableDecoupled(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// --- admin + paying user ---------------------------------------------------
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

	// A third-party channel with its own upstream API key and a PAID model.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers", map[string]any{
		"id": "relayco", "name": "Relay Co", "protocol": "openai",
		"base_url": e.mock.URL + "/custom/v1", "tos_status": "allowed",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create provider: %d %s", status, body)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/relayco/keys", map[string]any{
		"api_key": customKey, "label": "relay-pool",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create upstream API key: %d %s", status, body)
	}
	if err := e.gw.RefreshEgressAllowlist(ctx); err != nil {
		t.Fatal(err)
	}

	// Paid model: is_free=false, priced in/out, on a channel with a upstream API key.
	// It carries a public id so it is published on the model square.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
		"provider_id": "relayco", "model_id": "mock-model", "public_id": "relay-paid", "display_name": "Relay Paid",
		"is_free": false, "priority": 5,
		"price_input_micro": 2_000_000, "price_output_micro": 4_000_000,
		"capabilities": map[string]any{"chat": true},
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create paid model: %d %s", status, body)
	}
	paid := decodeMap(t, body)["model"].(map[string]any)
	paidID := int64(paid["id"].(float64))
	if paid["is_free"] != false {
		t.Fatalf("paid model flags = %v", paid["is_free"])
	}
	// A disabled model on the same channel is not exposed by the platform pool.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
		"provider_id": "relayco", "model_id": "mock-model-mini", "display_name": "Relay Hidden",
		"is_free": true, "priority": 6, "enabled": false,
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create disabled model: %d %s", status, body)
	}
	hiddenID := int64(decodeMap(t, body)["model"].(map[string]any)["id"].(float64))

	// Regular user with a token, no provider keys.
	userJar, _ := cookiejar.New(nil)
	user := &env{t: t, client: &http.Client{Jar: userJar, Timeout: 30 * time.Second}}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "zoe@example.com", "password": "zoe-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register zoe: %d %s", status, body)
	}
	zoe, err := e.st.GetUserByEmail(ctx, "zoe@example.com")
	if err != nil {
		t.Fatal(err)
	}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": "zoe"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("zoe token: %d %s", status, body)
	}
	auth := map[string]string{"Authorization": "Bearer " + decodeMap(t, body)["token"].(string)}

	// /v1/models lists the paid platform-servable model but not the excluded one.
	status, body = user.do(http.MethodGet, e.public.URL+"/v1/models", nil, auth)
	if status != http.StatusOK {
		t.Fatalf("models: %d %s", status, body)
	}
	if !strings.Contains(string(body), `"id":"relay-paid"`) {
		t.Fatalf("paid platform model missing from /v1/models: %s", body)
	}
	if strings.Contains(string(body), "relayco/mock-model") || strings.Contains(string(body), "relay-paid-mini") {
		t.Fatalf("qualified ids of aliased / disabled models should not be listed: %s", body)
	}

	// /api/square publishes the paid model under its public id only, and hides
	// the disabled one.
	status, body = user.do(http.MethodGet, e.console.URL+"/api/square", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("square: %d %s", status, body)
	}
	if !strings.Contains(string(body), `"call_id":"relay-paid"`) || !strings.Contains(string(body), `"public_id":"relay-paid"`) {
		t.Fatalf("square missing paid platform model: %s", body)
	}
	if strings.Contains(string(body), "relayco/") || strings.Contains(string(body), "mock-model") {
		t.Fatalf("square must not expose upstream provider/model IDs: %s", body)
	}
	if strings.Contains(string(body), "relay-paid-mini") || strings.Contains(string(body), "mock-model-mini") {
		t.Fatalf("square should hide the disabled model: %s", body)
	}
	if !strings.Contains(string(body), `"balance_state":"insufficient"`) {
		t.Fatalf("square should mark insufficient balance for paid model: %s", body)
	}

	// Calling the paid model with an empty wallet → 402 and no hold.
	status, body = user.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "relayco/mock-model", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, auth)
	if status != http.StatusPaymentRequired || !strings.Contains(string(body), "insufficient_balance") {
		t.Fatalf("expected 402 insufficient_balance, got %d %s", status, body)
	}

	// The disabled model is not routable at all.
	status, body = user.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "relayco/mock-model-mini", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, auth)
	if status != http.StatusNotFound {
		t.Fatalf("disabled model should give 404, got %d %s", status, body)
	}

	// Recharge and call the paid model: platform route, wallet settled.
	if _, err := e.st.AdminRecharge(ctx, zoe.ID, 5_000_000, "test top-up", admin.ID); err != nil {
		t.Fatalf("recharge: %v", err)
	}
	status, body = user.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "relayco/mock-model", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, auth)
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from custom") {
		t.Fatalf("paid platform call: %d %s", status, body)
	}
	// mock usage: prompt 11 (6 cached), completion 4; price in=2e6, out=4e6,
	// cache read price 0 → falls back to input price: 11*2e6 + 4*4e6 = 38e6 → 38 micro.
	var cost int64
	if err := e.pool.QueryRow(ctx, `select cost_micro from usage_events
		where user_id = $1 and provider_id = 'relayco' and status = 'ok' order by created_at desc limit 1`, zoe.ID).Scan(&cost); err != nil {
		t.Fatalf("load usage event: %v", err)
	}
	if cost != 38 {
		t.Fatalf("usage cost = %d, want 38", cost)
	}
	w, err := e.st.GetWallet(ctx, zoe.ID)
	if err != nil {
		t.Fatal(err)
	}
	if w.BalanceMicro != 5_000_000-38 || w.TotalSpentMicro != 38 {
		t.Fatalf("wallet after paid platform call = %+v", w)
	}

	// --- admin toggle: disabling the model removes it from listing and routing -
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+itoa(paidID), map[string]any{
		"enabled": false,
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("disable model: %d %s", status, body)
	}
	if decodeMap(t, body)["model"].(map[string]any)["enabled"] != false {
		t.Fatalf("patch did not persist enabled=false: %s", body)
	}
	status, body = user.do(http.MethodGet, e.public.URL+"/v1/models", nil, auth)
	if status != http.StatusOK || strings.Contains(string(body), `"id":"relay-paid"`) {
		t.Fatalf("disabled model still listed: %d %s", status, body)
	}
	status, body = user.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "relayco/mock-model", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, auth)
	if status != http.StatusNotFound {
		t.Fatalf("disabled model routing: expected 404, got %d %s", status, body)
	}
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+itoa(paidID), map[string]any{
		"enabled": true,
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("re-enable model: %d %s", status, body)
	}
	status, body = user.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "relayco/mock-model", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, auth)
	if status != http.StatusOK {
		t.Fatalf("model enabled again: %d %s", status, body)
	}
	_ = hiddenID
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
