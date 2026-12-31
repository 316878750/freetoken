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

// chatAs sends a non-streaming chat completion for model and returns the
// status, body and response headers (X-Provider / X-Model / X-Fallback-Count).
func chatAs(t *testing.T, e *env, user *env, auth map[string]string, model string) (int, []byte, http.Header) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"model":    model,
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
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
		t.Fatalf("chat %q: %v", model, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data, resp.Header
}

// TestModelPublicAlias verifies caller-facing model ids (models.public_id):
// models sharing an alias are exposed once on /v1/models and routed under one
// name with cross-channel fallback, `provider/model_id` keeps addressing a
// single channel, clearing the alias restores the qualified id, and reserved
// or malformed aliases are rejected.
func TestModelPublicAlias(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// --- admin with upstream API keys on two channels ---------------------------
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
	for _, k := range []struct{ id, key string }{{"groq", groqKey}, {"cerebras", cerebrasKey}} {
		status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/"+k.id+"/keys", map[string]any{
			"api_key": k.key, "label": "pool-" + k.id,
		}, csrfHeader)
		if status != http.StatusCreated {
			t.Fatalf("create %s upstream API key: %d %s", k.id, status, body)
		}
	}

	// --- regular user with a token ------------------------------------------
	userJar, _ := cookiejar.New(nil)
	user := &env{t: t, client: &http.Client{Jar: userJar, Timeout: 30 * time.Second}}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "yuri@example.com", "password": "yuri-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register yuri: %d %s", status, body)
	}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": "yuri"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("yuri token: %d %s", status, body)
	}
	auth := map[string]string{"Authorization": "Bearer " + decodeMap(t, body)["token"].(string)}

	// --- two channels, one public alias -------------------------------------
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
		"provider_id": "groq", "model_id": "alias-groq-1", "public_id": "unified-chat",
		"display_name": "Unified (Groq)", "is_free": true, "priority": 10,
		"capabilities": map[string]any{"chat": true},
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create groq alias model: %d %s", status, body)
	}
	groqModel := decodeMap(t, body)["model"].(map[string]any)
	if groqModel["public_id"] != "unified-chat" {
		t.Fatalf("public_id not persisted on create: %s", body)
	}
	groqID := itoa(int64(groqModel["id"].(float64)))

	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
		"provider_id": "cerebras", "model_id": "alias-cerebras-1", "public_id": "unified-chat",
		"display_name": "Unified (Cerebras)", "is_free": true, "priority": 20,
		"capabilities": map[string]any{"chat": true},
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create cerebras alias model: %d %s", status, body)
	}
	cerebrasID := itoa(int64(decodeMap(t, body)["model"].(map[string]any)["id"].(float64)))

	// /v1/models lists the alias once and hides the upstream qualified ids.
	status, body = user.do(http.MethodGet, e.public.URL+"/v1/models", nil, auth)
	if status != http.StatusOK {
		t.Fatalf("models: %d %s", status, body)
	}
	if n := strings.Count(string(body), `"id":"unified-chat"`); n != 1 {
		t.Fatalf("/v1/models should list unified-chat exactly once, got %d: %s", n, body)
	}
	if !strings.Contains(string(body), `"owned_by":"freetoken"`) {
		t.Fatalf("alias entry should be owned by freetoken: %s", body)
	}
	if strings.Contains(string(body), "groq/alias-groq-1") || strings.Contains(string(body), "cerebras/alias-cerebras-1") {
		t.Fatalf("aliased models must not be listed under their qualified id: %s", body)
	}
	// Seed models without an alias stay listed as provider/model_id.
	if !strings.Contains(string(body), `"id":"groq/llama-3.3-70b-versatile"`) {
		t.Fatalf("non-aliased seed model missing from /v1/models: %s", body)
	}

	// Calling the alias routes by priority (groq 10 before cerebras 20).
	status, body, hdr := chatAs(t, e, user, auth, "unified-chat")
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from groq") {
		t.Fatalf("alias call: %d %s", status, body)
	}
	if hdr.Get("X-Provider") != "groq" || hdr.Get("X-Model") != "alias-groq-1" {
		t.Fatalf("alias call headers: provider=%q model=%q", hdr.Get("X-Provider"), hdr.Get("X-Model"))
	}
	if hdr.Get("X-Fallback-Count") != "0" {
		t.Fatalf("alias call fallback count = %q, want 0", hdr.Get("X-Fallback-Count"))
	}

	// The qualified id still addresses one specific channel.
	status, body, hdr = chatAs(t, e, user, auth, "cerebras/alias-cerebras-1")
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from cerebras") || hdr.Get("X-Provider") != "cerebras" {
		t.Fatalf("qualified call: %d %s provider=%q", status, body, hdr.Get("X-Provider"))
	}

	// Disabling the first member falls through to the remaining one.
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+groqID, map[string]any{"enabled": false}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("disable groq alias model: %d %s", status, body)
	}
	status, body, hdr = chatAs(t, e, user, auth, "unified-chat")
	if status != http.StatusOK || hdr.Get("X-Provider") != "cerebras" {
		t.Fatalf("alias call after disabling groq: %d %s provider=%q", status, body, hdr.Get("X-Provider"))
	}
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+groqID, map[string]any{"enabled": true}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("re-enable groq alias model: %d %s", status, body)
	}

	// Priority decides the order: raising groq's number puts cerebras first.
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+groqID, map[string]any{"priority": 30}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("raise groq priority: %d %s", status, body)
	}
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+cerebrasID, map[string]any{"priority": 10}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("lower cerebras priority: %d %s", status, body)
	}
	status, body, hdr = chatAs(t, e, user, auth, "unified-chat")
	if status != http.StatusOK || hdr.Get("X-Provider") != "cerebras" {
		t.Fatalf("alias call after priority swap: %d %s provider=%q", status, body, hdr.Get("X-Provider"))
	}
	_, _ = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+groqID, map[string]any{"priority": 10}, csrfHeader)
	_, _ = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+cerebrasID, map[string]any{"priority": 20}, csrfHeader)

	// --- upstream 429 on the first alias member falls back to the next ------
	// Seed models groq/openai/gpt-oss-120b (priority 14, mock answers 429) and
	// cerebras/openai/gpt-oss-120b (priority 26) share the alias "oss-chat".
	rows, err := e.pool.Query(ctx, `select id from models where model_id = 'openai/gpt-oss-120b' and provider_id in ('groq', 'cerebras') order by provider_id`)
	if err != nil {
		t.Fatal(err)
	}
	var ossIDs []string
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ossIDs = append(ossIDs, itoa(id))
	}
	rows.Close()
	if len(ossIDs) != 2 {
		t.Fatalf("expected 2 seed gpt-oss-120b models, got %d", len(ossIDs))
	}
	for _, id := range ossIDs {
		status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+id, map[string]any{"public_id": "oss-chat"}, csrfHeader)
		if status != http.StatusOK {
			t.Fatalf("patch seed model %s alias: %d %s", id, status, body)
		}
	}
	status, body, hdr = chatAs(t, e, user, auth, "oss-chat")
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from cerebras") {
		t.Fatalf("alias failover call: %d %s", status, body)
	}
	if hdr.Get("X-Provider") != "cerebras" || hdr.Get("X-Fallback-Count") != "1" {
		t.Fatalf("alias failover headers: provider=%q fallback=%q", hdr.Get("X-Provider"), hdr.Get("X-Fallback-Count"))
	}
	status, body = user.do(http.MethodGet, e.public.URL+"/v1/models", nil, auth)
	if strings.Count(string(body), `"id":"oss-chat"`) != 1 || strings.Contains(string(body), "groq/openai/gpt-oss-120b") {
		t.Fatalf("/v1/models after oss-chat alias: %s", body)
	}

	// --- model square: mirrors the admin model list --------------------------
	// Aliased models are published under their public id; unaliased models
	// (seed + created) appear under their qualified id, the same id
	// /v1/models already lists for them. Upstream API key labels and the
	// model_ids of aliased models never appear.
	status, body = user.do(http.MethodGet, e.console.URL+"/api/square", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("square: %d %s", status, body)
	}
	if !strings.Contains(string(body), `"public_id":"unified-chat"`) || !strings.Contains(string(body), `"call_id":"unified-chat"`) {
		t.Fatalf("square should expose public_id and call_id: %s", body)
	}
	if !strings.Contains(string(body), `"public_id":"oss-chat"`) {
		t.Fatalf("square should list every aliased model: %s", body)
	}
	// Unaliased models sync to the square under their qualified id.
	if !strings.Contains(string(body), `"call_id":"groq/llama-3.3-70b-versatile"`) {
		t.Fatalf("square should list unaliased models by qualified id: %s", body)
	}
	for _, leak := range []string{"alias-groq-1", "alias-cerebras-1", `"provider_id"`, `"model_id"`, `"qualified_id"`, `"provider_name"`} {
		if strings.Contains(string(body), leak) {
			t.Fatalf("square leaks upstream detail %s: %s", leak, body)
		}
	}

	// --- validation ---------------------------------------------------------
	for _, bad := range []any{"auto", "AUTO", "has space", strings.Repeat("x", 129), "tab\there"} {
		status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
			"provider_id": "groq", "model_id": "bad-alias-" + itoa(int64(len(bad.(string)))), "public_id": bad,
			"display_name": "Bad", "capabilities": map[string]any{"chat": true},
		}, csrfHeader)
		if status != http.StatusBadRequest || !strings.Contains(string(body), "invalid_public_id") {
			t.Fatalf("public_id %q should be rejected: %d %s", bad, status, body)
		}
	}
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+groqID, map[string]any{
		"public_id": strings.Repeat("y", 129),
	}, csrfHeader)
	if status != http.StatusBadRequest || !strings.Contains(string(body), "invalid_public_id") {
		t.Fatalf("oversized PATCH public_id should be rejected: %d %s", status, body)
	}

	// --- clearing the alias restores the qualified id -----------------------
	status, body = e.do(http.MethodPatch, e.console.URL+"/api/admin/models/"+groqID, map[string]any{"public_id": ""}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("clear alias: %d %s", status, body)
	}
	if _, present := decodeMap(t, body)["model"].(map[string]any)["public_id"]; present {
		t.Fatalf("cleared public_id should be omitted: %s", body)
	}
	status, body = user.do(http.MethodGet, e.public.URL+"/v1/models", nil, auth)
	if !strings.Contains(string(body), `"id":"groq/alias-groq-1"`) || strings.Count(string(body), `"id":"unified-chat"`) != 1 {
		t.Fatalf("/v1/models after clearing groq alias: %s", body)
	}
	status, body, hdr = chatAs(t, e, user, auth, "unified-chat")
	if status != http.StatusOK || hdr.Get("X-Provider") != "cerebras" {
		t.Fatalf("alias now resolves to cerebras only: %d %s provider=%q", status, body, hdr.Get("X-Provider"))
	}
	status, body, hdr = chatAs(t, e, user, auth, "groq/alias-groq-1")
	if status != http.StatusOK || hdr.Get("X-Provider") != "groq" {
		t.Fatalf("qualified id after clearing alias: %d %s provider=%q", status, body, hdr.Get("X-Provider"))
	}
}
