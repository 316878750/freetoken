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
// decoupled from is_free: a paid third-party model (is_free=false) marked
// platform_servable=true is listed on /v1/models and /api/square, routes
// through the platform key pool and settles against the user's wallet; a
// model with platform_servable=false disappears from the platform pool even
// when is_free=true; and the admin PATCH toggle persists.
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

	// A third-party channel with its own platform key and a PAID model.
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
		t.Fatalf("create platform key: %d %s", status, body)
	}
	if err := e.gw.RefreshEgressAllowlist(ctx); err != nil {
		t.Fatal(err)
	}

	// Paid model: is_free=false, platform_servable=true, priced in/out.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
		"provider_id": "relayco", "model_key": "mock-model", "display_name": "Relay Paid",
		"is_free": false, "platform_servable": true, "priority": 5,
		"price_input_micro": 2_000_000, "price_output_micro": 4_000_000,
		"capabilities": map[string]any{"chat": true},
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create paid model: %d %s", status, body)
	}
	paid := decodeMap(t, body)["model"].(map[string]any)
	paidID := int64(paid["id"].(float64))
	if paid["is_free"] != false || paid["platform_servable"] != true {
		t.Fatalf("paid model flags = %v / %v", paid["is_free"], paid["platform_servable"])
	}
	// A free-tier model explicitly excluded from the platform pool.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
		"provider_id": "relayco", "model_key": "mock-model-mini", "display_name": "Relay Hidden",
		"is_free": true, "platform_servable": false, "priority": 6,
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create non-servable model: %d %s", status, body)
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
	if !strings.Contains(string(body), "relayco/mock-model") {
		t.Fatalf("paid platform_servable model missing from /v1/models: %s", body)
	}
	if strings.Contains(string(body), "relayco/mock-model-mini") {
		t.Fatalf("platform_servable=false model should not be listed: %s", body)
	}

	// /api/square shows the paid model with platform source and insufficient balance.
	status, body = user.do(http.MethodGet, e.console.URL+"/api/square", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("square: %d %s", status, body)
	}
	if !strings.Contains(string(body), `"qualified_id":"relayco/mock-model"`) {
		t.Fatalf("square missing paid platform model: %s", body)
	}
	if strings.Contains(string(body), `"qualified_id":"relayco/mock-model-mini"`) {
		t.Fatalf("square should hide platform_servable=false model: %s", body)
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

	// Excluded model cannot be routed through the platform pool.
	status, body = user.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "relayco/mock-model-mini", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, auth)
	if status != http.StatusBadRequest || !strings.Contains(string(body), "no_candidates") {
		t.Fatalf("platform_servable=false should give 400 no_candidates, got %d %s", status, body)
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
	var route string
	if err := e.pool.QueryRow(ctx, `select cost_micro, route_source from usage_events
		where user_id = $1 and provider_id = 'relayco' and status = 'ok' order by created_at desc limit 1`, zoe.ID).Scan(&cost, &route); err != nil {
		t.Fatalf("load usage event: %v", err)
	}
	if route != "platform" || cost != 38 {
		t.Fatalf("usage = route %q cost %d, want platform/38", route, cost)
	}
	w, err := e.st.GetWallet(ctx, zoe.ID)
	if err != nil {
		t.Fatal(err)
	}
	if w.BalanceMicro != 5_000_000-38 || w.TotalSpentMicro != 38 {
		t.Fatalf("wallet after paid platform call = %+v", w)
	}

	// --- admin toggle: platform_servable off/on persists and takes effect -------
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+itoa(paidID), map[string]any{
		"platform_servable": false,
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("patch servable off: %d %s", status, body)
	}
	if decodeMap(t, body)["model"].(map[string]any)["platform_servable"] != false {
		t.Fatalf("patch did not persist platform_servable=false: %s", body)
	}
	status, body = user.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "relayco/mock-model", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, auth)
	if status != http.StatusBadRequest || !strings.Contains(string(body), "no_candidates") {
		t.Fatalf("servable off: expected 400 no_candidates, got %d %s", status, body)
	}
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+itoa(paidID), map[string]any{
		"platform_servable": true,
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("patch servable on: %d %s", status, body)
	}
	status, body = user.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "relayco/mock-model", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, auth)
	if status != http.StatusOK {
		t.Fatalf("servable on again: %d %s", status, body)
	}
	_ = hiddenID
}

// TestBYOKDisabledByDefault verifies the default platform mode: users cannot
// add provider keys or custom endpoints, the features flag reports byok=false,
// stored BYOK credentials are ignored by routing, and users rely on platform
// tokens + the platform key pool.
func TestBYOKDisabledByDefault(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.cfg.AllowBYOK = false
	e.gw.SetBYOKEnabled(false)

	// Admin adds a groq platform key.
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
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/groq/keys", map[string]any{
		"api_key": groqKey, "label": "groq-pool",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("platform key: %d %s", status, body)
	}
	if err := e.gw.RefreshEgressAllowlist(ctx); err != nil {
		t.Fatal(err)
	}

	// Regular user: /api/me and /api/summary report byok=false.
	userJar, _ := cookiejar.New(nil)
	user := &env{t: t, client: &http.Client{Jar: userJar, Timeout: 30 * time.Second}}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "mia@example.com", "password": "mia-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register mia: %d %s", status, body)
	}
	status, body = user.do(http.MethodGet, e.console.URL+"/api/me", nil, nil)
	if status != http.StatusOK || !strings.Contains(string(body), `"byok":false`) {
		t.Fatalf("me should report byok=false: %d %s", status, body)
	}

	// Adding a provider key or custom endpoint is rejected.
	status, body = user.do(http.MethodPost, e.console.URL+"/api/credentials", map[string]any{
		"provider_id": "groq", "api_key": groqKey, "label": "own",
	}, csrfHeader)
	if status != http.StatusForbidden || !strings.Contains(string(body), "byok_disabled") {
		t.Fatalf("credential create with BYOK off: expected 403 byok_disabled, got %d %s", status, body)
	}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/endpoints", map[string]any{
		"name": "relay", "base_url": e.mock.URL + "/custom/v1", "api_key": customKey,
		"models": []string{"mock-model"},
	}, csrfHeader)
	if status != http.StatusForbidden || !strings.Contains(string(body), "byok_disabled") {
		t.Fatalf("endpoint create with BYOK off: expected 403 byok_disabled, got %d %s", status, body)
	}

	// A stored BYOK credential (e.g. from before the switch was flipped) is ignored.
	mia, err := e.st.GetUserByEmail(ctx, "mia@example.com")
	if err != nil {
		t.Fatal(err)
	}
	e.cfg.AllowBYOK = true
	e.gw.SetBYOKEnabled(true)
	status, body = user.do(http.MethodPost, e.console.URL+"/api/credentials", map[string]any{
		"provider_id": "groq", "api_key": groqKey, "label": "own",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("credential create with BYOK on: %d %s", status, body)
	}
	e.cfg.AllowBYOK = false
	e.gw.SetBYOKEnabled(false)
	// Re-register flow: after disabling, create a token and route the platform pool.
	status, body = user.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": "mia"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("mia token: %d %s", status, body)
	}
	auth := map[string]string{"Authorization": "Bearer " + decodeMap(t, body)["token"].(string)}
	status, body = user.do(http.MethodGet, e.public.URL+"/v1/models", nil, auth)
	if status != http.StatusOK {
		t.Fatalf("models: %d %s", status, body)
	}
	if !strings.Contains(string(body), `"x_freetoken_source":"platform"`) {
		t.Fatalf("/v1/models should list platform source: %s", body)
	}
	if strings.Contains(string(body), `"x_freetoken_source":"byok"`) {
		t.Fatalf("/v1/models must not expose byok source when BYOK is off: %s", body)
	}
	status, body = user.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "groq/llama-3.3-70b-versatile", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, auth)
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from groq") {
		t.Fatalf("platform call with stored BYOK ignored: %d %s", status, body)
	}
	// The stored credential is still in the database but must not be routed.
	status, body = user.do(http.MethodGet, e.console.URL+"/api/usage?days=7", nil, nil)
	if status != http.StatusOK || !strings.Contains(string(body), `"route_source":"platform"`) {
		t.Fatalf("expected platform route source: %s", body)
	}
	if strings.Contains(string(body), `"route_source":"byok"`) {
		t.Fatalf("stored BYOK credential must not be routed while BYOK is off: %s", body)
	}

	// A stored custom endpoint (created while BYOK was on) must also disappear
	// from /v1/models once BYOK is off, even though custom providers stay on.
	e.cfg.AllowBYOK = true
	e.gw.SetBYOKEnabled(true)
	status, body = user.do(http.MethodPost, e.console.URL+"/api/endpoints", map[string]any{
		"name": "relay", "base_url": e.mock.URL + "/custom/v1", "api_key": customKey,
		"models": []string{"mock-model"},
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("endpoint create with BYOK on: %d %s", status, body)
	}
	epID := decodeMap(t, body)["endpoint"].(map[string]any)["id"].(string)
	e.cfg.AllowBYOK = false
	e.gw.SetBYOKEnabled(false)
	status, body = user.do(http.MethodGet, e.public.URL+"/v1/models", nil, auth)
	if status != http.StatusOK || strings.Contains(string(body), epID) {
		t.Fatalf("/v1/models must hide stored custom endpoints while BYOK is off: %d %s", status, body)
	}
	status, body = user.do(http.MethodGet, e.console.URL+"/api/endpoints", nil, nil)
	if status != http.StatusOK || !strings.Contains(string(body), `"enabled":false`) {
		t.Fatalf("endpoint list should report enabled=false while BYOK is off: %d %s", status, body)
	}
	_ = mia
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
