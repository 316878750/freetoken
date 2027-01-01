package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"
)

// TestKeyModelFilterAndTemperatureQuirk covers the Task 3 quirk system:
//
//  1. model_filter on a upstream API key scopes it to the named models:
//     keys on the same channel each scoped to different models only get
//     paired with their model; a model not covered by any filter is reported
//     as no_candidates naming the filter, not a generic failure.
//  2. temperature_allowed on a model declares a whitelist (e.g. Kimi only
//     accepts 0, 0.6, 1): a request carrying 0.7 is snapped to 0.6 before the
//     upstream call and the rewrite is surfaced in X-Freetoken-Quirks.
func TestKeyModelFilterAndTemperatureQuirk(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// --- admin + regular user -------------------------------------------------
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

	// A channel whose keys are scoped to different models.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers", map[string]any{
		"id": "quirkco", "name": "Quirk Co", "protocol": "openai",
		"base_url": e.mock.URL + "/custom/v1",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create provider: %d %s", status, body)
	}
	// Key A: kimi-k3.2-flash only. Key B: *-pro only.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/quirkco/keys", map[string]any{
		"api_key": "quirk-key-a-123456", "label": "flash-key", "model_filter": "kimi-k3.2-flash",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create key A: %d %s", status, body)
	}
	if got := decodeMap(t, body)["key"].(map[string]any)["model_filter"]; got != "kimi-k3.2-flash" {
		t.Fatalf("model_filter not persisted: %v", got)
	}
	// Duplicate model_filter entries + whitespace are normalized.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/quirkco/keys", map[string]any{
		"api_key": "quirk-key-b-123456", "label": "pro-key", "model_filter": " *-pro , *-pro ",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create key B: %d %s", status, body)
	}
	if got := decodeMap(t, body)["key"].(map[string]any)["model_filter"]; got != "*-pro" {
		t.Fatalf("model_filter not normalized: %v", got)
	}
	// An invalid filter (whitespace inside an entry) is rejected.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/quirkco/keys", map[string]any{
		"api_key": "quirk-key-c-123456", "label": "bad", "model_filter": "kimi k3",
	}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("invalid model_filter: expected 400, got %d %s", status, body)
	}
	if err := e.gw.RefreshEgressAllowlist(ctx); err != nil {
		t.Fatal(err)
	}

	// PATCH can change the filter; entries are normalized and deduplicated.
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/providers/quirkco/keys", nil, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("list keys: %d %s", status, body)
	}
	proKeyID := ""
	for _, raw := range decodeMap(t, body)["keys"].([]any) {
		k := raw.(map[string]any)
		if k["label"] == "pro-key" {
			proKeyID = k["id"].(string)
		}
	}
	if proKeyID == "" {
		t.Fatalf("pro-key not found in key list")
	}
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/keys/"+proKeyID, map[string]any{
		"model_filter": "*-pro, kimi-k3.1-pro",
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("patch model_filter: %d %s", status, body)
	}
	if got := decodeMap(t, body)["key"].(map[string]any)["model_filter"]; got != "*-pro,kimi-k3.1-pro" {
		t.Fatalf("patched model_filter = %v", got)
	}

	// Model A: flash, covered by key A, with a temperature whitelist.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
		"provider_id": "quirkco", "model_id": "kimi-k3.2-flash", "display_name": "Kimi Flash",
		"is_free": true, "priority": 5,
		"temperature_allowed": []float64{0, 0.6, 1},
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create flash model: %d %s", status, body)
	}
	flash := decodeMap(t, body)["model"].(map[string]any)
	if len(flash["temperature_allowed"].([]any)) != 3 {
		t.Fatalf("temperature_allowed not persisted: %v", flash)
	}
	flashID := itoa(int64(flash["id"].(float64)))
	// Model B: pro, covered by key B via prefix and exact entry.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
		"provider_id": "quirkco", "model_id": "kimi-k3.1-pro", "display_name": "Kimi Pro",
		"is_free": true, "priority": 6,
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create pro model: %d %s", status, body)
	}
	// Model C: covered by no key filter -> no_candidates naming the filter.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
		"provider_id": "quirkco", "model_id": "deepseek-v3", "display_name": "DeepSeek",
		"is_free": true, "priority": 7,
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create deepseek model: %d %s", status, body)
	}

	// --- regular user with a token --------------------------------------------
	userJar, _ := cookiejar.New(nil)
	user := &env{t: t, client: &http.Client{Jar: userJar, Timeout: 30 * time.Second}}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "quirkuser@example.com", "password": "quirk-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register user: %d %s", status, body)
	}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": "quirk"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create token: %d %s", status, body)
	}
	auth := map[string]string{"Authorization": "Bearer " + decodeMap(t, body)["token"].(string)}

	// --- routing: each model pairs only with its scoped key -------------------
	status, body, hdr := chatWithBody(t, e, user, auth, map[string]any{
		"model":    "quirkco/kimi-k3.2-flash",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if status != http.StatusOK {
		t.Fatalf("flash call: %d %s", status, body)
	}
	if hdr.Get("X-Freetoken-Quirks") != "" {
		t.Fatalf("unexpected quirk rewrite without temperature: %q", hdr.Get("X-Freetoken-Quirks"))
	}

	// temperature 0.7 is snapped to 0.6 (whitelist 0, 0.6, 1) and reported.
	status, body, hdr = chatWithBody(t, e, user, auth, map[string]any{
		"model":       "quirkco/kimi-k3.2-flash",
		"temperature": 0.7,
		"messages":    []map[string]any{{"role": "user", "content": "hi"}},
	})
	if status != http.StatusOK {
		t.Fatalf("flash call with temperature: %d %s", status, body)
	}
	if hdr.Get("X-Freetoken-Quirks") != "temperature 0.7 -> 0.6" {
		t.Fatalf("quirk header = %q, want temperature 0.7 -> 0.6", hdr.Get("X-Freetoken-Quirks"))
	}

	// An allowed temperature passes through with no rewrite header.
	status, body, hdr = chatWithBody(t, e, user, auth, map[string]any{
		"model":       "quirkco/kimi-k3.2-flash",
		"temperature": 0.6,
		"messages":    []map[string]any{{"role": "user", "content": "hi"}},
	})
	if status != http.StatusOK {
		t.Fatalf("flash call with allowed temperature: %d %s", status, body)
	}
	if hdr.Get("X-Freetoken-Quirks") != "" {
		t.Fatalf("allowed temperature should not rewrite: %q", hdr.Get("X-Freetoken-Quirks"))
	}

	// The pro model routes through key B (prefix match), not key A.
	status, body, _ = chatWithBody(t, e, user, auth, map[string]any{
		"model":    "quirkco/kimi-k3.1-pro",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if status != http.StatusOK {
		t.Fatalf("pro call: %d %s", status, body)
	}

	// A model covered by no key filter is rejected as no_candidates naming
	// the filter, not a generic 400.
	status, body, _ = chatWithBody(t, e, user, auth, map[string]any{
		"model":    "quirkco/deepseek-v3",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("uncovered model: %d %s", status, body)
	}
	if !strings.Contains(string(body), "no_candidates") || !strings.Contains(string(body), "model_filter") {
		t.Fatalf("uncovered model error should mention no_candidates + model_filter: %s", body)
	}

	// --- clearing the filter makes a key serve every model of the channel -----
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/keys/"+proKeyID, map[string]any{
		"model_filter": "",
	}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("clear model_filter: %d %s", status, body)
	}
	status, body, _ = chatWithBody(t, e, user, auth, map[string]any{
		"model":    "quirkco/deepseek-v3",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if status != http.StatusOK {
		t.Fatalf("uncovered model after clearing filter: %d %s", status, body)
	}

	// --- validation: out-of-range temperature_allowed is rejected -------------
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+flashID, map[string]any{
		"temperature_allowed": []float64{0, 5},
	}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("invalid temperature_allowed: expected 400, got %d %s", status, body)
	}
}

// chatWithBody posts a chat completion with an arbitrary body and returns
// status, body and headers.
func chatWithBody(t *testing.T, e *env, user *env, auth map[string]string, payload map[string]any) (int, []byte, http.Header) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, e.public.URL+"/v1/chat/completions", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range auth {
		req.Header.Set(k, v)
	}
	resp, err := user.client.Do(req)
	if err != nil {
		t.Fatalf("chat request: %v", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data, resp.Header
}
