// Package e2e exercises the full stack against a real PostgreSQL instance
// (embedded-postgres) and a mock OpenAI-compatible upstream: registration,
// login, CSRF, admin-managed upstream API keys, platform tokens, streaming chat,
// fallback, quota accounting, usage ledger and tenant isolation.
package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/316878750/freetoken/internal/catalog"
	"github.com/316878750/freetoken/internal/config"
	"github.com/316878750/freetoken/internal/console"
	"github.com/316878750/freetoken/internal/db"
	"github.com/316878750/freetoken/internal/egress"
	"github.com/316878750/freetoken/internal/gateway"
	"github.com/316878750/freetoken/internal/httpapi"
	"github.com/316878750/freetoken/internal/metrics"
	"github.com/316878750/freetoken/internal/store"
	"github.com/316878750/freetoken/internal/upstream"
	"github.com/316878750/freetoken/internal/vault"
)

const (
	groqKey       = "groq-good-key-123456"
	cerebrasKey   = "cerebras-good-key-123456"
	openrouterKey = "openrouter-good-key-123456"
	customKey     = "custom-good-key-123456"
	anthropicKey  = "sk-ant-mock-key-123456"
)

type env struct {
	t          *testing.T
	pool       *pgxpool.Pool
	st         *store.Store
	v          *vault.Vault
	gw         *gateway.Gateway
	cfg        *config.Config
	console    *httptest.Server
	consoleApp *console.Server
	public     *httptest.Server
	publicApp  *httpapi.Server
	client     *http.Client
	mock       *httptest.Server
}

func freePort(t *testing.T) uint32 {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return uint32(port)
}

func startPostgres(t *testing.T) (*pgxpool.Pool, string) {
	t.Helper()
	base := t.TempDir()
	port := freePort(t)
	pg := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Username("postgres").
		Password("postgres").
		Database("postgres").
		Port(port).
		Locale("C").
		StartTimeout(180 * time.Second).
		RuntimePath(filepath.Join(base, "runtime")).
		DataPath(filepath.Join(base, "data")).
		BinariesPath(filepath.Join(base, "bin")).
		Logger(io.Discard))
	if err := pg.Start(); err != nil {
		t.Fatalf("start embedded postgres: %v", err)
	}
	t.Cleanup(func() { _ = pg.Stop() })

	dsn := fmt.Sprintf("postgres://postgres:postgres@127.0.0.1:%d/postgres?sslmode=disable", port)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, err := db.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := db.EnsureUsagePartitions(ctx, pool, time.Now()); err != nil {
		t.Fatalf("partitions: %v", err)
	}
	if err := catalog.Seed(ctx, pool); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return pool, dsn
}

// mockUpstream emulates three OpenAI-compatible providers. Groq returns 429
// for openai/gpt-oss-120b so the gateway has to fall back to Cerebras.
func mockUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		model, _ := body["model"].(string)
		stream, _ := body["stream"].(bool)

		// Native Anthropic Messages API mock (protocol "anthropic").
		if strings.HasPrefix(r.URL.Path, "/anthropic/") {
			if r.Header.Get("x-api-key") != anthropicKey {
				http.Error(w, `{"error":{"type":"authentication_error","message":"invalid x-api-key"}}`, http.StatusUnauthorized)
				return
			}
			if r.URL.Path != "/anthropic/v1/messages" {
				http.NotFound(w, r)
				return
			}
			if !stream {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "msg_mock", "type": "message", "role": "assistant", "model": model,
					"content":     []any{map[string]any{"type": "text", "text": "Hello from anthropic"}},
					"stop_reason": "end_turn",
					"usage":       map[string]any{"input_tokens": 11, "output_tokens": 4, "cache_read_input_tokens": 6},
				})
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			events := []string{
				`{"type":"message_start","message":{"id":"msg_mock","type":"message","role":"assistant","model":"` + model + `","content":[],"usage":{"input_tokens":11,"output_tokens":0,"cache_read_input_tokens":6}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello from anthropic"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
				`{"type":"message_stop"}`,
			}
			for _, ev := range events {
				_, _ = io.WriteString(w, "data: "+ev+"\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}
			return
		}

		provider := ""
		expectedAuth := ""
		switch {
		case strings.HasPrefix(r.URL.Path, "/groq/"):
			provider, expectedAuth = "groq", "Bearer "+groqKey
		case strings.HasPrefix(r.URL.Path, "/cerebras/"):
			provider, expectedAuth = "cerebras", "Bearer "+cerebrasKey
		case strings.HasPrefix(r.URL.Path, "/openrouter/"):
			provider, expectedAuth = "openrouter", "Bearer "+openrouterKey
		case strings.HasPrefix(r.URL.Path, "/custom/"):
			provider, expectedAuth = "custom", "Bearer "+customKey
		default:
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != expectedAuth {
			// The quirk tests scope multiple keys to one channel; accept them so
			// the routing assertions exercise the filter instead of auth.
			authKey := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !(provider == "custom" && strings.HasPrefix(authKey, "quirk-key-")) {
				http.Error(w, `{"error":{"message":"invalid api key"}}`, http.StatusUnauthorized)
				return
			}
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data": []any{
					map[string]any{
						"id": "mock-model", "pricing": map[string]any{"prompt": "0", "completion": "0"},
						// OpenRouter-style metadata: the console pre-fills tools/vision from it.
						"supported_parameters": []string{"temperature", "tools"},
						"architecture":         map[string]any{"input_modalities": []string{"text", "image"}},
					},
					map[string]any{"id": "mock-model-mini", "pricing": map[string]any{"prompt": "0.000001", "completion": "0.000002"}},
				},
			})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			if strings.HasSuffix(r.URL.Path, "/cerebras/v1/embeddings") || r.Header.Get("X-Embed-Reject") == "1" {
				http.Error(w, `{"error":{"message":"embeddings disabled"}}`, http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list", "model": model,
				"data":  []any{map[string]any{"object": "embedding", "index": 0, "embedding": []float64{0.125, -0.5, 0.75}}},
				"usage": map[string]any{"prompt_tokens": 7, "total_tokens": 7},
			})
			return
		}
		if provider == "groq" && model == "openai/gpt-oss-120b" {
			http.Error(w, `{"error":{"message":"rate limit reached"}}`, http.StatusTooManyRequests)
			return
		}
		content := "Hello from " + provider

		if !stream {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "chatcmpl-mock", "object": "chat.completion", "created": 1, "model": model,
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
				"usage": map[string]any{
					"prompt_tokens": 11, "completion_tokens": 4, "total_tokens": 15,
					"prompt_tokens_details": map[string]any{"cached_tokens": 6},
				},
			})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			fmt.Sprintf(`{"id":"chatcmpl-mock","object":"chat.completion.chunk","created":1,"model":%q,"choices":[{"index":0,"delta":{"role":"assistant","content":%q},"finish_reason":null}]}`, model, content),
			fmt.Sprintf(`{"id":"chatcmpl-mock","object":"chat.completion.chunk","created":1,"model":%q,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":4,"total_tokens":15,"prompt_tokens_details":{"cached_tokens":6}}}`, model),
		}
		for _, c := range chunks {
			_, _ = io.WriteString(w, "data: "+c+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
}

func setup(t *testing.T) *env {
	t.Helper()
	pool, _ := startPostgres(t)
	mock := mockUpstream(t)
	t.Cleanup(mock.Close)

	ctx := context.Background()
	for id, path := range map[string]string{"groq": "/groq/v1", "cerebras": "/cerebras/v1", "openrouter": "/openrouter/v1"} {
		if _, err := pool.Exec(ctx, `update providers set base_url = $2 where id = $1`, id, mock.URL+path); err != nil {
			t.Fatalf("rewrite provider %s: %v", id, err)
		}
	}
	// Give Cerebras the same model ID as Groq so a single logical request can
	// fall back between the two providers.
	if _, err := pool.Exec(ctx, `update models set model_id = 'openai/gpt-oss-120b' where provider_id = 'cerebras' and model_id = 'gpt-oss-120b'`); err != nil {
		t.Fatalf("align model ID: %v", err)
	}

	masterKey := make([]byte, 32)
	if _, err := rand.Read(masterKey); err != nil {
		t.Fatal(err)
	}
	v, err := vault.New(masterKey)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	st.SetTOTPVault(v)
	eg := egress.New(true, 10*time.Second)
	if err := eg.SetAllowedBaseURLs([]string{mock.URL + "/groq/v1", mock.URL + "/cerebras/v1", mock.URL + "/openrouter/v1"}); err != nil {
		t.Fatal(err)
	}
	gw := gateway.New(st, v, eg, upstream.NewRegistry(), 10*time.Second)

	cfg := &config.Config{
		Env: "development", Addr: "127.0.0.1:0", ConsoleAddr: "127.0.0.1:0", Region: "global",
		SessionTTL: time.Hour, SeedCatalog: true, AllowPrivateEgress: true,
		UpstreamTimeout: 10 * time.Second, MaxBodyBytes: 1 << 20, LogLevel: "error",
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// Persist HTTP request logs synchronously in e2e tests so admin log queries
	// see every completed request immediately.
	metrics.SetRequestLogSink(func(l metrics.RequestLog) {
		_ = st.InsertRequestLog(context.Background(), store.RequestLogInput{
			RequestID: l.RequestID, Plane: l.Plane, Method: l.Method, Path: l.Path, Route: l.Route,
			Status: l.Status, DurationMS: l.DurationMS, Bytes: l.Bytes, IP: l.IP, UserAgent: l.UserAgent,
			UserID: l.UserID, ProviderID: l.ProviderID, ModelID: l.ModelID, ErrorCode: l.ErrorCode, CreatedAt: l.CreatedAt,
		})
	})
	t.Cleanup(func() { metrics.SetRequestLogSink(nil) })
	consoleApp := console.New(st, v, gw, cfg, logger, nil)
	gw.SetAlerts(consoleApp.Alerts())
	consoleSrv := httptest.NewServer(consoleApp.Router())
	t.Cleanup(consoleSrv.Close)
	publicApp := httpapi.New(st, gw, logger, cfg.MaxBodyBytes)
	publicApp.SetMetricsToken(cfg.MetricsToken)
	publicSrv := httptest.NewServer(publicApp.Router())
	t.Cleanup(publicSrv.Close)

	jar, _ := cookiejar.New(nil)
	return &env{t: t, pool: pool, st: st, v: v, gw: gw, cfg: cfg, console: consoleSrv, consoleApp: consoleApp, public: publicSrv, publicApp: publicApp, mock: mock, client: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
}

// do sends a JSON request and returns status + body.
func (e *env) do(method, url string, body any, headers map[string]string) (int, []byte) {
	e.t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		e.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

var csrfHeader = map[string]string{"X-Requested-With": "freetoken"}

func withCSRF(extra map[string]string) map[string]string {
	out := map[string]string{"X-Requested-With": "freetoken"}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func decodeMap(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("decode %s: %v", data, err)
	}
	return m
}

func TestEndToEndPlatformFlow(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// --- register / me -----------------------------------------------------
	status, body := e.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "Alice@Example.com", "password": "a-very-long-passphrase", "display_name": "Alice",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register: %d %s", status, body)
	}
	status, body = e.do(http.MethodGet, e.console.URL+"/api/me", nil, nil)
	if status != http.StatusOK || !strings.Contains(string(body), "alice@example.com") {
		t.Fatalf("me: %d %s", status, body)
	}
	if _, err := e.st.GetUserByEmail(ctx, "alice@example.com"); err != nil {
		t.Fatal(err)
	}

	// Duplicate registration must conflict.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "alice@example.com", "password": "a-very-long-passphrase",
	}, nil)
	if status != http.StatusConflict {
		t.Fatalf("duplicate register: expected 409, got %d", status)
	}

	// Weak password must be rejected.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "weak@example.com", "password": "password123",
	}, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("weak password: expected 400, got %d", status)
	}

	// --- CSRF: mutation without the custom header is rejected --------------
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{
		"name": "no-csrf",
	}, nil)
	if status != http.StatusForbidden {
		t.Fatalf("csrf: expected 403, got %d", status)
	}

	// --- upstream API keys are supplied by an administrator ----------------------
	// Alice is a normal user: she cannot create upstream API keys and has no
	// BYOK surface left to call.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/groq/keys", map[string]any{
		"api_key": groqKey,
	}, csrfHeader)
	if status != http.StatusForbidden {
		t.Fatalf("non-admin upstream API key create: expected 403, got %d", status)
	}
	for _, gone := range []string{"/api/credentials", "/api/endpoints"} {
		status, _ = e.do(http.MethodGet, e.console.URL+gone, nil, nil)
		if status != http.StatusNotFound {
			t.Fatalf("removed route %s: expected 404, got %d", gone, status)
		}
	}

	// Promote a throwaway operator account and let it wire groq, cerebras and
	// openrouter into the upstream API key pool.
	adminJar, _ := cookiejar.New(nil)
	adminClient := &env{t: t, client: &http.Client{Jar: adminJar, Timeout: 30 * time.Second}}
	status, body = adminClient.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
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
	for _, kv := range []struct{ provider, key string }{
		{"groq", groqKey}, {"cerebras", cerebrasKey}, {"openrouter", openrouterKey},
	} {
		status, body = adminClient.do(http.MethodPost, e.console.URL+"/api/admin/providers/"+kv.provider+"/keys", map[string]any{
			"api_key": kv.key, "label": kv.provider + "-pool",
		}, csrfHeader)
		if status != http.StatusCreated {
			t.Fatalf("create %s upstream API key: %d %s", kv.provider, status, body)
		}
		if strings.Contains(string(body), kv.key) {
			t.Fatalf("%s upstream API key response leaked plaintext: %s", kv.provider, body)
		}
	}

	// --- tokens ------------------------------------------------------------
	status, body = e.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": "laptop"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create token: %d %s", status, body)
	}
	token := decodeMap(t, body)["token"].(string)
	if !strings.HasPrefix(token, "ft_") {
		t.Fatalf("unexpected token %q", token)
	}
	// API keys are not capped: a free-plan user can hold several keys.
	for _, extra := range []string{"phone", "ci"} {
		status, body = e.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": extra}, csrfHeader)
		if status != http.StatusCreated {
			t.Fatalf("create extra API key %s: %d %s", extra, status, body)
		}
	}

	// Unauthenticated public access is rejected.
	status, _ = e.do(http.MethodGet, e.public.URL+"/v1/models", nil, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("models without token: expected 401, got %d", status)
	}

	// --- /v1/models lists the platform pool ---------------------------------
	status, body = e.do(http.MethodGet, e.public.URL+"/v1/models", nil, map[string]string{"Authorization": "Bearer " + token})
	if status != http.StatusOK {
		t.Fatalf("models: %d %s", status, body)
	}
	for _, want := range []string{"groq/llama-3.3-70b-versatile", "cerebras/llama-3.3-70b", "openrouter/meta-llama/llama-3.3-70b-instruct:free"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("models missing %q: %s", want, body)
		}
	}
	if strings.Contains(string(body), "mistral/") {
		t.Fatalf("models should only list providers with a upstream API key: %s", body)
	}

	// --- non-streaming chat, explicit provider/model ------------------------
	status, body = e.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "groq/llama-3.3-70b-versatile", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"Authorization": "Bearer " + token})
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from groq") {
		t.Fatalf("non-stream chat: %d %s", status, body)
	}

	// --- streaming chat, auto routing picks groq (priority 10) --------------
	req, _ := http.NewRequest(http.MethodPost, e.public.URL+"/v1/chat/completions", strings.NewReader(`{"model":"auto","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	streamBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream chat: %d %s", resp.StatusCode, streamBody)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("stream content-type = %q", ct)
	}
	if resp.Header.Get("X-Provider") != "groq" || resp.Header.Get("X-Fallback-Count") != "0" {
		t.Fatalf("unexpected routing headers: provider=%q fallback=%q", resp.Header.Get("X-Provider"), resp.Header.Get("X-Fallback-Count"))
	}
	for _, want := range []string{`"content":"Hello from groq"`, `"finish_reason":"stop"`, "data: [DONE]"} {
		if !strings.Contains(string(streamBody), want) {
			t.Fatalf("stream missing %q: %s", want, streamBody)
		}
	}

	// --- fallback: groq 429 on gpt-oss-120b -> cerebras serves it ------------
	status, body = e.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "openai/gpt-oss-120b", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"Authorization": "Bearer " + token})
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from cerebras") {
		t.Fatalf("fallback chat: %d %s", status, body)
	}

	// The groq upstream API key for that model is now cooling down: a second call
	// should skip it and go straight to cerebras.
	req, _ = http.NewRequest(http.MethodPost, e.public.URL+"/v1/chat/completions", strings.NewReader(`{"model":"openai/gpt-oss-120b","messages":[{"role":"user","content":"again"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err = e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.Header.Get("X-Provider") != "cerebras" {
		t.Fatalf("expected cerebras after cooldown, got %q", resp.Header.Get("X-Provider"))
	}

	// --- unknown model -> 404 ------------------------------------------------
	status, body = e.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "nope/nothing", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"Authorization": "Bearer " + token})
	if status != http.StatusNotFound {
		t.Fatalf("unknown model: expected 404, got %d %s", status, body)
	}

	// --- invalid upstream key gets marked and the pool fails over ------------
	// Point mistral at the mock (unknown auth => 401) and give it a bad key.
	if _, err := e.pool.Exec(ctx, `update providers set base_url = $1 where id = 'mistral'`, e.mock.URL+"/groq/v1"); err != nil {
		t.Fatal(err)
	}
	if err := e.gw.RefreshEgressAllowlist(ctx); err != nil {
		t.Fatal(err)
	}
	status, body = adminClient.do(http.MethodPost, e.console.URL+"/api/admin/providers/mistral/keys", map[string]any{
		"api_key": "mistral-bad-key-123456", "label": "bad",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create mistral upstream API key: %d %s", status, body)
	}
	badKeyID := decodeMap(t, body)["key"].(map[string]any)["id"].(string)
	status, body = e.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "mistral/mistral-small-latest", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"Authorization": "Bearer " + token})
	if status != http.StatusTooManyRequests || !strings.Contains(string(body), "all_candidates_exhausted") {
		t.Fatalf("invalid key should exhaust candidates with 429, got %d %s", status, body)
	}
	// The aggregated 429 must expose the real per-attempt failures, not mask
	// them: each attempt carries the upstream key hint, error code and the
	// sanitized upstream detail (401 from the mock).
	var errBody struct {
		Error    map[string]any `json:"error"`
		Attempts []struct {
			ProviderID string `json:"provider_id"`
			Key        string `json:"key"`
			ErrorCode  string `json:"error_code"`
			Detail     string `json:"detail"`
		} `json:"attempts"`
	}
	if err := json.Unmarshal(body, &errBody); err != nil {
		t.Fatalf("exhausted response not JSON: %v: %s", err, body)
	}
	if len(errBody.Attempts) == 0 {
		t.Fatalf("exhausted response must include attempts trace: %s", body)
	}
	for _, at := range errBody.Attempts {
		if at.ProviderID != "mistral" {
			t.Fatalf("unexpected attempt provider %q", at.ProviderID)
		}
		if !strings.HasPrefix(at.Key, "••••") {
			t.Fatalf("attempt missing key hint: %+v", at)
		}
		if at.ErrorCode == "" {
			t.Fatalf("attempt missing error_code: %+v", at)
		}
		if at.ErrorCode == "invalid_key" && at.Detail == "" {
			t.Fatalf("invalid_key attempt must carry upstream detail: %+v", at)
		}
	}
	badKey, err := e.st.GetUpstreamAPIKey(ctx, mustUUID(t, badKeyID))
	if err != nil {
		t.Fatal(err)
	}
	if badKey.Status != "invalid" {
		t.Fatalf("mistral upstream API key status = %q, want invalid", badKey.Status)
	}

	// --- usage ledger --------------------------------------------------------
	status, body = e.do(http.MethodGet, e.console.URL+"/api/usage?days=7", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("usage: %d %s", status, body)
	}
	usage := decodeMap(t, body)
	summary := usage["summary"].(map[string]any)
	if summary["requests"].(float64) < 5 {
		t.Fatalf("expected at least 5 usage events, got %v", summary["requests"])
	}
	events := usage["events"].([]any)
	foundRateLimited, foundOK := false, false
	for _, raw := range events {
		ev := raw.(map[string]any)
		if ev["status"] == "rate_limited" && ev["provider_id"] == "groq" {
			foundRateLimited = true
		}
		if ev["status"] == "ok" && ev["provider_id"] == "cerebras" {
			foundOK = true
		}
	}
	if !foundRateLimited || !foundOK {
		t.Fatalf("usage events missing expected statuses: %s", body)
	}

	// --- tenant isolation ----------------------------------------------------
	bobJar, _ := cookiejar.New(nil)
	bob := &env{t: t, client: &http.Client{Jar: bobJar, Timeout: 30 * time.Second}}
	status, body = bob.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "bob@example.com", "password": "bob-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("bob register: %d %s", status, body)
	}
	status, body = bob.do(http.MethodGet, e.console.URL+"/api/tokens", nil, nil)
	if status != http.StatusOK || strings.Contains(string(body), "laptop") {
		t.Fatalf("bob sees alice's tokens: %d %s", status, body)
	}
	status, body = bob.do(http.MethodGet, e.console.URL+"/api/usage?days=7", nil, nil)
	if status != http.StatusOK || strings.Contains(string(body), `"provider_id"`) {
		t.Fatalf("bob sees alice's usage events: %d %s", status, body)
	}
	// Bob's token is his own; he can still route through the shared pool.
	status, body = bob.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": "bob"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("bob token: %d %s", status, body)
	}
	bobToken := decodeMap(t, body)["token"].(string)
	status, body = bob.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "groq/llama-3.1-8b-instant", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"Authorization": "Bearer " + bobToken})
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from groq") {
		t.Fatalf("bob platform chat: %d %s", status, body)
	}

	// --- logout invalidates the session ---------------------------------------
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/logout", nil, csrfHeader)
	if status != http.StatusNoContent {
		t.Fatalf("logout: %d", status)
	}
	status, _ = e.do(http.MethodGet, e.console.URL+"/api/me", nil, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("me after logout: expected 401, got %d", status)
	}

	// --- login again with wrong + right password -------------------------------
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/auth/login", map[string]any{
		"email": "alice@example.com", "password": "wrong-password-123",
	}, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("wrong password: expected 401, got %d", status)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/auth/login", map[string]any{
		"email": "alice@example.com", "password": "a-very-long-passphrase",
	}, nil)
	if status != http.StatusOK {
		t.Fatalf("login: %d %s", status, body)
	}

	// --- revoking the platform token blocks /v1 --------------------------------
	status, body = e.do(http.MethodGet, e.console.URL+"/api/tokens", nil, nil)
	if status != http.StatusOK || !strings.Contains(string(body), "laptop") {
		t.Fatalf("list tokens: %d %s", status, body)
	}
	var laptopID string
	for _, raw := range decodeMap(t, body)["tokens"].([]any) {
		entry := raw.(map[string]any)
		if entry["name"] == "laptop" {
			laptopID = entry["id"].(string)
		}
	}
	if laptopID == "" {
		t.Fatalf("laptop key missing from list: %s", body)
	}
	status, _ = e.do(http.MethodDelete, e.console.URL+"/api/tokens/"+laptopID, nil, csrfHeader)
	if status != http.StatusNoContent {
		t.Fatalf("revoke token: %d", status)
	}
	status, _ = e.do(http.MethodGet, e.public.URL+"/v1/models", nil, map[string]string{"Authorization": "Bearer " + token})
	if status != http.StatusUnauthorized {
		t.Fatalf("revoked token: expected 401, got %d", status)
	}
	// Revoking one key leaves the others untouched.
	status, body = e.do(http.MethodGet, e.console.URL+"/api/tokens", nil, nil)
	if status != http.StatusOK || strings.Contains(string(body), "laptop") || !strings.Contains(string(body), "phone") || !strings.Contains(string(body), "ci") {
		t.Fatalf("list keys after revoke: %d %s", status, body)
	}

	// --- cmd/smoke drives the same flow end to end -----------------------------
	smokeCmd := exec.Command("go", "run", "../../cmd/smoke", "-console", e.console.URL, "-api", e.public.URL)
	smokeOut, err := smokeCmd.CombinedOutput()
	t.Logf("cmd/smoke output:\n%s", smokeOut)
	if err != nil {
		t.Fatalf("cmd/smoke failed: %v", err)
	}
	if !strings.Contains(string(smokeOut), "all 4 streaming checks passed") {
		t.Fatalf("cmd/smoke did not report 4 passing checks: %s", smokeOut)
	}
}
