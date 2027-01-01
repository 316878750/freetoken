package e2e

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"

	"github.com/316878750/freetoken/internal/catalog"
)

// TestAdminCatalog exercises the administrator catalog management: role
// checks, provider/model CRUD, validation, dynamic egress allowlist refresh,
// seed lock behaviour and audit logging.
func TestAdminCatalog(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// --- admin account + normal user ---------------------------------------
	status, body := e.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "root@example.com", "password": "root-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register admin: %d %s", status, body)
	}
	adminUser, err := e.st.GetUserByEmail(ctx, "root@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetUserRole(ctx, adminUser.ID, "admin"); err != nil {
		t.Fatal(err)
	}

	bobJar, _ := cookiejar.New(nil)
	bob := &env{t: t, client: &http.Client{Jar: bobJar, Timeout: 30 * time.Second}}
	status, body = bob.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "bob@example.com", "password": "bob-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register bob: %d %s", status, body)
	}

	// --- non-admin is rejected ---------------------------------------------
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/admin/providers"},
		{http.MethodPost, "/api/admin/providers"},
		{http.MethodGet, "/api/admin/models"},
		{http.MethodGet, "/api/admin/audit"},
		{http.MethodGet, "/api/admin/overview"},
	} {
		status, body = bob.do(tc.method, e.console.URL+tc.path, map[string]any{"id": "x", "name": "x"}, csrfHeader)
		if status != http.StatusForbidden || !strings.Contains(string(body), "admin_required") {
			t.Fatalf("non-admin %s %s: expected 403 admin_required, got %d %s", tc.method, tc.path, status, body)
		}
	}

	// --- overview + provider list ------------------------------------------
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/overview", nil, nil)
	if status != http.StatusOK || !strings.Contains(string(body), `"providers"`) {
		t.Fatalf("overview: %d %s", status, body)
	}
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/providers", nil, nil)
	if status != http.StatusOK || !strings.Contains(string(body), `"groq"`) || !strings.Contains(string(body), `"model_count"`) {
		t.Fatalf("list providers: %d %s", status, body)
	}

	// --- validation ---------------------------------------------------------
	badProviders := []map[string]any{
		{"id": "Bad ID!", "name": "x", "protocol": "openai", "base_url": e.mock.URL + "/custom/v1"},
		{"id": "auto", "name": "x", "protocol": "openai", "base_url": e.mock.URL + "/custom/v1"},
		{"id": "badproto", "name": "x", "protocol": "grpc", "base_url": e.mock.URL + "/custom/v1"},
		{"id": "badurl", "name": "x", "protocol": "openai", "base_url": "ftp://example.com/v1"},
		{"id": "baduserinfo", "name": "x", "protocol": "openai", "base_url": "https://user:pass@example.com/v1"},
		{"id": "badquery", "name": "x", "protocol": "openai", "base_url": "https://example.com/v1?x=1"},
	}
	for _, req := range badProviders {
		status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers", req, csrfHeader)
		if status != http.StatusBadRequest {
			t.Fatalf("bad provider %v: expected 400, got %d %s", req["id"], status, body)
		}
	}

	// --- create provider + model -------------------------------------------
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers", map[string]any{
		"id": "mockrelay", "name": "Mock Relay", "protocol": "openai",
		"base_url": e.mock.URL + "/custom/v1/", "free_tier_note": "e2e relay",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create provider: %d %s", status, body)
	}
	prov := decodeMap(t, body)["provider"].(map[string]any)
	if prov["base_url"] != e.mock.URL+"/custom/v1" || prov["origin"] != "admin" || prov["admin_locked"] != true {
		t.Fatalf("provider not normalized/locked: %v", prov)
	}
	// Duplicate provider id conflicts.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/admin/providers", map[string]any{
		"id": "mockrelay", "name": "Dup", "protocol": "openai", "base_url": e.mock.URL + "/custom/v1",
	}, csrfHeader)
	if status != http.StatusConflict {
		t.Fatalf("duplicate provider: expected 409, got %d", status)
	}

	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
		"provider_id": "mockrelay", "model_id": "mock-model", "display_name": "Mock Model",
		"capabilities":   map[string]any{"chat": true, "tools": true},
		"context_window": 32768, "is_free": true, "priority": 5,
		"quota": map[string]any{"rpm": 30, "rpd": 1000},
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create model: %d %s", status, body)
	}
	modelMap := decodeMap(t, body)["model"].(map[string]any)
	modelID := int64(modelMap["id"].(float64))
	if modelMap["origin"] != "admin" || modelMap["admin_locked"] != true {
		t.Fatalf("model not marked admin: %v", modelMap)
	}
	// Duplicate model conflicts.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
		"provider_id": "mockrelay", "model_id": "mock-model",
	}, csrfHeader)
	if status != http.StatusConflict {
		t.Fatalf("duplicate model: expected 409, got %d", status)
	}
	// Invalid model ID.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
		"provider_id": "mockrelay", "model_id": "bad key",
	}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("invalid model ID: expected 400, got %d", status)
	}

	// --- discover models using a temporary key -----------------------------
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/mockrelay/discover", map[string]any{
		"api_key": customKey,
	}, csrfHeader)
	if status != http.StatusOK || !strings.Contains(string(body), "mock-model-mini") {
		t.Fatalf("admin discover: %d %s", status, body)
	}
	// The zero-priced mock model is reported free, the priced one paid.
	discovered := decodeMap(t, body)["models"].([]any)
	freeByID := map[string]bool{}
	hintsByID := map[string]map[string]any{}
	for _, raw := range discovered {
		entry := raw.(map[string]any)
		id := entry["id"].(string)
		freeByID[id] = entry["free"] == true
		hintsByID[id] = entry
	}
	if !freeByID["mock-model"] || freeByID["mock-model-mini"] {
		t.Fatalf("discover free hints wrong: %v", freeByID)
	}
	// OpenRouter-style metadata is carried through normalization so the console
	// can prefill tools/vision instead of guessing.
	if hintsByID["mock-model"]["tools"] != true || hintsByID["mock-model"]["vision"] != true {
		t.Fatalf("discover capability hints lost: %v", hintsByID["mock-model"])
	}
	if _, has := hintsByID["mock-model-mini"]["tools"]; has {
		t.Fatalf("model without metadata must not carry a tools hint: %v", hintsByID["mock-model-mini"])
	}

	// --- egress allowlist was refreshed: bob can route to the new provider --
	// The administrator wires the channel's upstream key into the platform pool.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/mockrelay/keys", map[string]any{
		"api_key": customKey, "label": "relay",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("admin add mockrelay upstream API key: %d %s", status, body)
	}
	status, body = bob.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": "bob"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("bob token: %d %s", status, body)
	}
	bobToken := decodeMap(t, body)["token"].(string)
	bobAuth := map[string]string{"Authorization": "Bearer " + bobToken}
	status, body = bob.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "mockrelay/mock-model", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, bobAuth)
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from custom") {
		t.Fatalf("routing to admin-created provider: %d %s", status, body)
	}

	// --- disabling a model hides it from routing ----------------------------
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+itoa64(modelID), map[string]any{
		"enabled": false,
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("disable model: %d %s", status, body)
	}
	status, body = bob.do(http.MethodGet, e.public.URL+"/v1/models", nil, bobAuth)
	if status != http.StatusOK || strings.Contains(string(body), "mockrelay/mock-model") {
		t.Fatalf("disabled model still listed: %d %s", status, body)
	}
	status, _ = bob.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "mockrelay/mock-model", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, bobAuth)
	if status != http.StatusNotFound {
		t.Fatalf("disabled model routing: expected 404, got %d", status)
	}
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+itoa64(modelID), map[string]any{"enabled": true}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("re-enable model: %d %s", status, body)
	}

	// --- disabling a provider removes it from routing and the allowlist -----
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/providers/mockrelay", map[string]any{
		"enabled": false,
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("disable provider: %d %s", status, body)
	}
	status, body = bob.do(http.MethodGet, e.public.URL+"/v1/models", nil, bobAuth)
	if status != http.StatusOK || strings.Contains(string(body), "mockrelay/mock-model") {
		t.Fatalf("disabled provider still listed: %d %s", status, body)
	}
	status, _ = bob.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "mockrelay/mock-model", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, bobAuth)
	if status != http.StatusNotFound {
		t.Fatalf("disabled provider routing: expected 404, got %d", status)
	}
	// Re-enable and confirm it routes again.
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/providers/mockrelay", map[string]any{"enabled": true}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("re-enable provider: %d %s", status, body)
	}
	status, body = bob.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "mockrelay/mock-model", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, bobAuth)
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from custom") {
		t.Fatalf("routing after re-enable: %d %s", status, body)
	}

	// --- seed must not overwrite administrator edits -------------------------
	// Edit a built-in provider and model, then run the seed again.
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/providers/groq", map[string]any{
		"free_tier_note": "operator note",
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("patch groq provider: %d %s", status, body)
	}
	groqModel, err := e.st.GetModel(ctx, "groq", "llama-3.3-70b-versatile")
	if err != nil {
		t.Fatal(err)
	}
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+itoa64(groqModel.ID), map[string]any{
		"priority": 7, "display_name": "Operator Llama",
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("patch groq model: %d %s", status, body)
	}
	if err := catalog.Seed(ctx, e.pool); err != nil {
		t.Fatalf("re-seed: %v", err)
	}
	gp, err := e.st.GetProviderAny(ctx, "groq")
	if err != nil {
		t.Fatal(err)
	}
	if gp.FreeTierNote != "operator note" || !gp.AdminLocked {
		t.Fatalf("seed overwrote provider edit: %+v", gp)
	}
	gm, err := e.st.GetModel(ctx, "groq", "llama-3.3-70b-versatile")
	if err != nil {
		t.Fatal(err)
	}
	if gm.Priority != 7 || gm.DisplayName != "Operator Llama" || !gm.AdminLocked {
		t.Fatalf("seed overwrote model edit: %+v", gm)
	}
	// An untouched seeded provider is still refreshed by the seed.
	unlocked, err := e.st.GetProviderAny(ctx, "cerebras")
	if err != nil {
		t.Fatal(err)
	}
	if unlocked.AdminLocked {
		t.Fatalf("cerebras should not be locked: %+v", unlocked)
	}

	// --- delete model ---------------------------------------------------------
	status, _ = e.do(http.MethodDelete, e.console.URL+"/api/admin/models/"+itoa64(modelID), nil, csrfHeader)
	if status != http.StatusNoContent {
		t.Fatalf("delete model: expected 204, got %d", status)
	}
	status, _ = e.do(http.MethodDelete, e.console.URL+"/api/admin/models/"+itoa64(modelID), nil, csrfHeader)
	if status != http.StatusNotFound {
		t.Fatalf("delete missing model: expected 404, got %d", status)
	}
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/models?provider_id=mockrelay", nil, nil)
	if status != http.StatusOK || strings.Contains(string(body), `"model_id":"mock-model"`) {
		t.Fatalf("deleted model still listed: %d %s", status, body)
	}
	// The model_id is freed: the same id can be created again.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
		"provider_id": "mockrelay", "model_id": "mock-model", "display_name": "Mock Model",
		"capabilities":   map[string]any{"chat": true, "tools": true},
		"context_window": 32768, "is_free": true, "priority": 5,
		"quota": map[string]any{"rpm": 30, "rpd": 1000},
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("recreate deleted model: %d %s", status, body)
	}
	recreatedID := int64(decodeMap(t, body)["model"].(map[string]any)["id"].(float64))

	// --- capability probe -----------------------------------------------------
	// The mock upstream accepts any chat request, so all three probes succeed
	// and apply=true writes the suggested capabilities onto the model row
	// (vision was not set at creation time).
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models/"+itoa64(recreatedID)+"/probe", map[string]any{"apply": true}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("probe model: %d %s", status, body)
	}
	probe := decodeMap(t, body)
	for _, kind := range []string{"chat", "tools", "vision"} {
		chk := probe[kind].(map[string]any)
		if chk["ok"] != true {
			t.Fatalf("probe %s not ok: %v", kind, chk)
		}
	}
	suggested := probe["suggested"].(map[string]any)
	if suggested["tools"] != true || suggested["vision"] != true || suggested["chat"] != true {
		t.Fatalf("unexpected suggested capabilities: %v", suggested)
	}
	probed, err := e.st.GetModelByID(ctx, recreatedID)
	if err != nil {
		t.Fatal(err)
	}
	if !probed.Capabilities.Tools || !probed.Capabilities.Vision || !probed.Capabilities.Chat {
		t.Fatalf("probe did not apply capabilities: %+v", probed.Capabilities)
	}
	// Probe a missing model -> 404.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/admin/models/999999/probe", map[string]any{"apply": true}, csrfHeader)
	if status != http.StatusNotFound {
		t.Fatalf("probe missing model: expected 404, got %d", status)
	}

	// --- onboarding self-check ------------------------------------------------
	// The recreated model has all capabilities applied and a covering key, so
	// every step of the wizard should pass and ok must be true.
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/models/"+itoa64(recreatedID)+"/selfcheck", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("selfcheck model: %d %s", status, body)
	}
	sc := decodeMap(t, body)
	if sc["ok"] != true {
		t.Fatalf("selfcheck not ok: %s", body)
	}
	itemsByID := map[string]map[string]any{}
	for _, raw := range sc["items"].([]any) {
		it := raw.(map[string]any)
		itemsByID[it["id"].(string)] = it
	}
	for _, want := range []string{"model_enabled", "channel", "egress", "key_scope", "probe_chat", "probe_tools", "probe_vision", "pricing"} {
		it, ok := itemsByID[want]
		if !ok {
			t.Fatalf("selfcheck missing item %q: %s", want, body)
		}
		if it["status"] != "ok" {
			t.Fatalf("selfcheck item %q not ok: %v", want, it)
		}
	}

	// A model that declares tools disabled while the upstream supports them
	// gets a capability mismatch warning but still passes the self-check.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
		"provider_id": "mockrelay", "model_id": "mock-warn", "display_name": "Mock Warn",
		"capabilities": map[string]any{"chat": true}, "is_free": true,
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create warn model: %d %s", status, body)
	}
	warnID := int64(decodeMap(t, body)["model"].(map[string]any)["id"].(float64))
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/models/"+itoa64(warnID)+"/selfcheck", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("selfcheck warn model: %d %s", status, body)
	}
	if decodeMap(t, body)["ok"] != true {
		t.Fatalf("selfcheck warn model should still be ok: %s", body)
	}
	foundWarn := false
	for _, raw := range decodeMap(t, body)["items"].([]any) {
		it := raw.(map[string]any)
		if it["id"] == "cap_tools" {
			if it["status"] != "warn" {
				t.Fatalf("cap_tools should warn: %v", it)
			}
			foundWarn = true
		}
	}
	if !foundWarn {
		t.Fatalf("selfcheck did not report cap_tools mismatch: %s", body)
	}

	// Self-check a missing model -> 404.
	status, _ = e.do(http.MethodGet, e.console.URL+"/api/admin/models/999999/selfcheck", nil, nil)
	if status != http.StatusNotFound {
		t.Fatalf("selfcheck missing model: expected 404, got %d", status)
	}

	// --- audit log ----------------------------------------------------------
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/audit?limit=50", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("audit: %d %s", status, body)
	}
	for _, want := range []string{"admin.provider.create", "admin.model.create", "admin.model.delete", "admin.provider.update", "admin.model.update", "admin.model.probe"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("audit log missing %q: %s", want, body)
		}
	}

}

func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	var b [24]byte
	i := len(b)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
