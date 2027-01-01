package e2e

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"
)

// TestAnthropicProtocolEndToEnd verifies the native Anthropic adapter through
// the real gateway: a channel with protocol "anthropic" serves non-streaming
// and streaming chat requests (translated to /v1/messages and back to OpenAI
// shapes), records cache-aware usage, and passes the capability probe and the
// onboarding self-check.
func TestAnthropicProtocolEndToEnd(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	status, body := e.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "antadmin@example.com", "password": "ant-admin-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register admin: %d %s", status, body)
	}
	admin, err := e.st.GetUserByEmail(ctx, "antadmin@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetUserRole(ctx, admin.ID, "admin"); err != nil {
		t.Fatal(err)
	}

	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers", map[string]any{
		"id": "mockclaude", "name": "Mock Claude", "protocol": "anthropic",
		"base_url": e.mock.URL + "/anthropic",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create anthropic provider: %d %s", status, body)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/mockclaude/keys", map[string]any{
		"api_key": anthropicKey, "label": "ant-key",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create anthropic key: %d %s", status, body)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
		"provider_id": "mockclaude", "model_id": "claude-mock", "display_name": "Claude Mock",
		"is_free": true, "priority": 5,
		"capabilities": map[string]any{"chat": true, "tools": true, "vision": true},
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create anthropic model: %d %s", status, body)
	}
	modelID := int64(decodeMap(t, body)["model"].(map[string]any)["id"].(float64))
	if err := e.gw.RefreshEgressAllowlist(ctx); err != nil {
		t.Fatal(err)
	}

	userJar, _ := cookiejar.New(nil)
	user := &env{t: t, client: &http.Client{Jar: userJar, Timeout: 30 * time.Second}}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "antuser@example.com", "password": "ant-user-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register user: %d %s", status, body)
	}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": "ant"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create token: %d %s", status, body)
	}
	auth := map[string]string{"Authorization": "Bearer " + decodeMap(t, body)["token"].(string)}

	// Non-streaming call is translated to /v1/messages and back.
	status, body, _ = chatWithBody(t, e, user, auth, map[string]any{
		"model":    "mockclaude/claude-mock",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if status != http.StatusOK {
		t.Fatalf("anthropic non-stream call: %d %s", status, body)
	}
	if !strings.Contains(string(body), "Hello from anthropic") || !strings.Contains(string(body), `"object":"chat.completion"`) {
		t.Fatalf("unexpected anthropic non-stream body: %s", body)
	}
	// usage: prompt = 11 + 6 cached, completion = 4
	var evUsage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	}
	row := e.pool.QueryRow(ctx, `select input_tokens, output_tokens from usage_events
		where provider_id = 'mockclaude' and model_id = 'claude-mock' order by created_at desc limit 1`)
	if err := row.Scan(&evUsage.InputTokens, &evUsage.OutputTokens); err != nil {
		t.Fatal(err)
	}
	if evUsage.InputTokens != 17 || evUsage.OutputTokens != 4 {
		t.Fatalf("anthropic usage not recorded as expected: %+v", evUsage)
	}

	// Streaming call yields OpenAI chunks and [DONE].
	req, _ := http.NewRequest(http.MethodPost, e.public.URL+"/v1/chat/completions", strings.NewReader(
		`{"model":"mockclaude/claude-mock","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range auth {
		req.Header.Set(k, v)
	}
	resp, err := user.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	streamData, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("anthropic stream call: %d %s", resp.StatusCode, streamData)
	}
	out := string(streamData)
	if !strings.Contains(out, `"content":"Hello from anthropic"`) || !strings.Contains(out, "data: [DONE]") ||
		!strings.Contains(out, `"finish_reason":"stop"`) {
		t.Fatalf("unexpected anthropic stream: %s", out)
	}

	// Probe and self-check both pass for the anthropic channel.
	status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models/"+itoa(modelID)+"/probe", map[string]any{"apply": true}, csrfHeader)
	if status != http.StatusOK {
		t.Fatalf("probe anthropic model: %d %s", status, body)
	}
	probe := decodeMap(t, body)
	for _, kind := range []string{"chat", "tools", "vision"} {
		if probe[kind].(map[string]any)["ok"] != true {
			t.Fatalf("anthropic probe %s failed: %s", kind, body)
		}
	}
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/models/"+itoa(modelID)+"/selfcheck", nil, nil)
	if status != http.StatusOK || decodeMap(t, body)["ok"] != true {
		t.Fatalf("anthropic self-check: %d %s", status, body)
	}
}
