package e2e

import (
	"bytes"
	"context"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestPlatformPool exercises the platform key pool: admin key CRUD, encryption
// at rest, ToS gating, free-user fallback routing (BYOK wins), invalid key
// handling, the platform-pool flag and audit entries.
func TestPlatformPool(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// --- admin + pool user (zero credentials) --------------------------------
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

	carolJar, _ := cookiejar.New(nil)
	carol := &env{t: t, client: &http.Client{Jar: carolJar, Timeout: 30 * time.Second}}
	status, body = carol.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "carol@example.com", "password": "carol-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register carol: %d %s", status, body)
	}

	// --- admin adds a platform key on groq -----------------------------------
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/groq/keys", map[string]any{
		"api_key": groqKey, "label": "groq-pool-1",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create platform key: %d %s", status, body)
	}
	keyView := decodeMap(t, body)["key"].(map[string]any)
	if strings.Contains(string(body), groqKey) {
		t.Fatalf("platform key response leaked the plaintext key: %s", body)
	}
	if keyView["key_hint"] != "••••3456" {
		t.Fatalf("unexpected key hint: %v", keyView["key_hint"])
	}
	keyID := keyView["id"].(string)

	// Ciphertext is sealed with the platform subkey and never contains plaintext.
	var ciphertext, nonce []byte
	if err := e.pool.QueryRow(ctx, `select key_ciphertext, key_nonce from platform_keys where id = $1`, keyID).Scan(&ciphertext, &nonce); err != nil {
		t.Fatalf("load platform key row: %v", err)
	}
	if bytes.Contains(ciphertext, []byte(groqKey)) {
		t.Fatal("platform key ciphertext contains plaintext")
	}
	plain, err := e.v.DecryptPlatformKey(keyID, "groq", nonce, ciphertext)
	if err != nil || plain != groqKey {
		t.Fatalf("platform key decrypt roundtrip failed: %q %v", plain, err)
	}

	// Duplicate fingerprint for the same provider conflicts.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/groq/keys", map[string]any{
		"api_key": groqKey,
	}, csrfHeader)
	if status != http.StatusConflict {
		t.Fatalf("duplicate platform key: expected 409, got %d %s", status, body)
	}

	// Unknown provider.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/nope/keys", map[string]any{
		"api_key": "some-key-123456",
	}, csrfHeader)
	if status != http.StatusNotFound {
		t.Fatalf("unknown provider key: expected 404, got %d", status)
	}

	// --- ToS forbidden providers reject platform keys -------------------------
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/providers/cerebras", map[string]any{
		"tos_status": "forbidden",
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("mark cerebras forbidden: %d %s", status, body)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/cerebras/keys", map[string]any{
		"api_key": cerebrasKey,
	}, csrfHeader)
	if status != http.StatusForbidden || !strings.Contains(string(body), "provider_not_allowed") {
		t.Fatalf("forbidden provider key: expected 403 provider_not_allowed, got %d %s", status, body)
	}
	status, _ = e.do(http.MethodPatch, e.console.URL+"/api/admin/providers/cerebras", map[string]any{
		"tos_status": "allowed",
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("restore cerebras: %d", status)
	}

	// --- test endpoint probes the upstream ------------------------------------
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/keys/"+keyID+"/test", map[string]any{}, csrfHeader)
	if status != http.StatusOK || !strings.Contains(string(body), `"status":"ok"`) {
		t.Fatalf("test platform key: %d %s", status, body)
	}

	// --- carol sees pooled models and routes through the platform -------------
	status, body = carol.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": "carol"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("carol token: %d %s", status, body)
	}
	carolToken := decodeMap(t, body)["token"].(string)
	carolAuth := map[string]string{"Authorization": "Bearer " + carolToken}

	status, body = carol.do(http.MethodGet, e.public.URL+"/v1/models", nil, carolAuth)
	if status != http.StatusOK || !strings.Contains(string(body), "groq/llama-3.3-70b-versatile") {
		t.Fatalf("carol models missing pooled groq: %d %s", status, body)
	}
	if strings.Contains(string(body), "cerebras/") {
		t.Fatalf("carol models should not list cerebras without any key: %s", body)
	}

	status, body = carol.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "groq/llama-3.3-70b-versatile", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, carolAuth)
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from groq") {
		t.Fatalf("platform fallback chat: %d %s", status, body)
	}
	// Route source is recorded in the usage ledger and visible in the summary.
	status, body = carol.do(http.MethodGet, e.console.URL+"/api/usage?days=7", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("carol usage: %d %s", status, body)
	}
	if !strings.Contains(string(body), `"route_source":"platform"`) {
		t.Fatalf("usage events missing route_source=platform: %s", body)
	}
	status, body = carol.do(http.MethodGet, e.console.URL+"/api/summary", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("carol summary: %d %s", status, body)
	}
	pu := decodeMap(t, body)["platform_usage"].(map[string]any)
	if pu["requests"].(float64) < 1 {
		t.Fatalf("platform_usage.requests = %v, want >= 1", pu["requests"])
	}

	// --- BYOK wins over the pool ----------------------------------------------
	status, body = carol.do(http.MethodPost, e.console.URL+"/api/credentials", map[string]any{
		"provider_id": "groq", "api_key": groqKey, "label": "own",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("carol credential: %d %s", status, body)
	}
	carolCredID := decodeMap(t, body)["credential"].(map[string]any)["id"].(string)

	status, body = carol.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "groq/llama-3.3-70b-versatile", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, carolAuth)
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from groq") {
		t.Fatalf("byok chat: %d %s", status, body)
	}
	status, body = carol.do(http.MethodGet, e.console.URL+"/api/usage?days=7", nil, nil)
	if !strings.Contains(string(body), `"route_source":"byok"`) {
		t.Fatalf("usage events missing route_source=byok: %s", body)
	}

	// Revoking her own key falls back to the platform again.
	status, _ = carol.do(http.MethodDelete, e.console.URL+"/api/credentials/"+carolCredID, nil, csrfHeader)
	if status != http.StatusNoContent {
		t.Fatalf("carol revoke credential: %d", status)
	}
	status, body = carol.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "groq/llama-3.3-70b-versatile", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, carolAuth)
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from groq") {
		t.Fatalf("fallback after byok revoke: %d %s", status, body)
	}

	// --- invalid upstream key gets marked and the pool fails over -------------
	if err := e.gw.RefreshEgressAllowlist(ctx); err != nil {
		t.Fatal(err)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/openrouter/keys", map[string]any{
		"api_key": "openrouter-bad-key-999", "label": "broken",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create bad openrouter key: %d %s", status, body)
	}
	badKeyID := decodeMap(t, body)["key"].(map[string]any)["id"].(string)

	// A second good key keeps the pool alive: requests fail over to it.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/openrouter/keys", map[string]any{
		"api_key": openrouterKey, "label": "openrouter-pool-1",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create good openrouter key: %d %s", status, body)
	}

	status, body = carol.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "openrouter/meta-llama/llama-3.3-70b-instruct:free", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, carolAuth)
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from openrouter") {
		t.Fatalf("openrouter failover chat: %d %s", status, body)
	}
	badKey, err := e.st.GetPlatformKey(ctx, mustUUID(t, badKeyID))
	if err != nil {
		t.Fatal(err)
	}
	if badKey.Status != "invalid" {
		t.Fatalf("bad platform key status = %q, want invalid", badKey.Status)
	}

	// --- platform pool flag off -------------------------------------------------
	e.cfg.PlatformPoolEnabled = false
	e.gw.SetPlatformPoolEnabled(false)
	status, body = carol.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "groq/llama-3.3-70b-versatile", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, carolAuth)
	if status != http.StatusBadRequest || !strings.Contains(string(body), "no_candidates") {
		t.Fatalf("platform flag off: expected 400 no_candidates, got %d %s", status, body)
	}
	e.cfg.PlatformPoolEnabled = true
	e.gw.SetPlatformPoolEnabled(true)

	// --- admin key list, summary, update, revoke --------------------------------
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/keys/"+badKeyID, map[string]any{
		"label": "broken relay",
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("update platform key label: %d %s", status, body)
	}

	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/providers/openrouter/keys", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("list platform keys: %d %s", status, body)
	}
	keys := decodeMap(t, body)["keys"].([]any)
	if len(keys) != 2 {
		t.Fatalf("openrouter platform keys = %d, want 2", len(keys))
	}

	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/providers", nil, nil)
	if status != http.StatusOK || !strings.Contains(string(body), `"platform_keys"`) {
		t.Fatalf("provider list missing platform_keys summary: %d %s", status, body)
	}

	status, _ = e.do(http.MethodDelete, e.console.URL+"/api/admin/keys/"+keyID, nil, csrfHeader)
	if status != http.StatusNoContent {
		t.Fatalf("revoke platform key: %d", status)
	}
	status, body = carol.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "groq/llama-3.3-70b-versatile", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, carolAuth)
	if status != http.StatusBadRequest || !strings.Contains(string(body), "no_candidates") {
		t.Fatalf("chat after pool revoke: expected 400 no_candidates, got %d %s", status, body)
	}

	// --- audit trail -------------------------------------------------------------
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/audit?limit=200", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("audit: %d %s", status, body)
	}
	for _, action := range []string{"admin.key.create", "admin.key.update", "admin.key.revoke"} {
		if !strings.Contains(string(body), `"`+action+`"`) {
			t.Fatalf("audit missing %s: %s", action, body)
		}
	}
}

func mustUUID(t *testing.T, raw string) uuid.UUID {
	t.Helper()
	id, err := uuid.Parse(raw)
	if err != nil {
		t.Fatalf("parse uuid %q: %v", raw, err)
	}
	return id
}
