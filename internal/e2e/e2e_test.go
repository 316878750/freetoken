// Package e2e exercises the full stack against a real PostgreSQL instance
// (embedded-postgres) and a mock OpenAI-compatible upstream: registration,
// login, CSRF, credential vault, platform tokens, streaming chat, fallback,
// quota accounting, usage ledger and tenant isolation.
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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/316878750/freetoken/internal/catalog"
	"github.com/316878750/freetoken/internal/config"
	"github.com/316878750/freetoken/internal/console"
	"github.com/316878750/freetoken/internal/db"
	"github.com/316878750/freetoken/internal/egress"
	"github.com/316878750/freetoken/internal/gateway"
	"github.com/316878750/freetoken/internal/httpapi"
	"github.com/316878750/freetoken/internal/store"
	"github.com/316878750/freetoken/internal/upstream"
	"github.com/316878750/freetoken/internal/vault"
)

const (
	groqKey       = "groq-good-key-123456"
	cerebrasKey   = "cerebras-good-key-123456"
	openrouterKey = "openrouter-good-key-123456"
	customKey     = "custom-good-key-123456"
)

type env struct {
	t       *testing.T
	pool    *pgxpool.Pool
	st      *store.Store
	v       *vault.Vault
	gw      *gateway.Gateway
	cfg     *config.Config
	console *httptest.Server
	public  *httptest.Server
	client  *http.Client
	mock    *httptest.Server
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
			http.Error(w, `{"error":{"message":"invalid api key"}}`, http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data":   []any{map[string]any{"id": "mock-model"}, map[string]any{"id": "mock-model-mini"}},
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
	// Give Cerebras the same model key as Groq so a single logical request can
	// fall back between the two providers.
	if _, err := pool.Exec(ctx, `update models set model_key = 'openai/gpt-oss-120b' where provider_id = 'cerebras' and model_key = 'gpt-oss-120b'`); err != nil {
		t.Fatalf("align model key: %v", err)
	}

	masterKey := make([]byte, 32)
	if _, err := rand.Read(masterKey); err != nil {
		t.Fatal(err)
	}
	v, err := vault.New(masterKey, 1)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(pool)
	eg := egress.New(true, 10*time.Second)
	if err := eg.SetAllowedBaseURLs([]string{mock.URL + "/groq/v1"}); err != nil {
		t.Fatal(err)
	}
	gw := gateway.New(st, v, eg, upstream.NewRegistry(), 10*time.Second)
	gw.SetCustomProvidersEnabled(true)
	gw.SetPlatformPoolEnabled(true)
	gw.SetBYOKEnabled(true)

	cfg := &config.Config{
		Env: "development", Addr: "127.0.0.1:0", ConsoleAddr: "127.0.0.1:0", Region: "global",
		SessionTTL: time.Hour, SeedCatalog: true, AllowPrivateEgress: true, AllowCustomProviders: true,
		AllowBYOK: true, PlatformPoolEnabled: true,
		UpstreamTimeout: 10 * time.Second, MaxBodyBytes: 1 << 20, LogLevel: "error",
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	consoleSrv := httptest.NewServer(console.New(st, v, gw, cfg, logger, nil).Router())
	t.Cleanup(consoleSrv.Close)
	publicSrv := httptest.NewServer(httpapi.New(st, gw, logger, cfg.MaxBodyBytes).Router())
	t.Cleanup(publicSrv.Close)

	jar, _ := cookiejar.New(nil)
	return &env{t: t, pool: pool, st: st, v: v, gw: gw, cfg: cfg, console: consoleSrv, public: publicSrv, mock: mock, client: &http.Client{Jar: jar, Timeout: 30 * time.Second}}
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

func TestEndToEndBYOKFlow(t *testing.T) {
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
	alice, err := e.st.GetUserByEmail(ctx, "alice@example.com")
	if err != nil {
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
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/credentials", map[string]any{
		"provider_id": "groq", "api_key": groqKey,
	}, nil)
	if status != http.StatusForbidden {
		t.Fatalf("csrf: expected 403, got %d", status)
	}

	// --- credentials -------------------------------------------------------
	status, body = e.do(http.MethodPost, e.console.URL+"/api/credentials", map[string]any{
		"provider_id": "groq", "api_key": groqKey, "label": "primary",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create groq credential: %d %s", status, body)
	}
	credID := decodeMap(t, body)["credential"].(map[string]any)["id"].(string)

	// Ciphertext must not contain plaintext and must decrypt back to the key.
	credUUID, _ := uuid.Parse(credID)
	cred, err := e.st.GetCredential(ctx, alice.ID, credUUID)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(cred.KeyCiphertext, []byte(groqKey)) {
		t.Fatal("ciphertext contains plaintext key")
	}
	wrapped, _, err := e.st.GetUserDEK(ctx, alice.ID)
	if err != nil {
		t.Fatal(err)
	}
	dek, err := e.v.UnwrapDEK(alice.ID, wrapped)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := e.v.DecryptCredential(dek, alice.ID, cred.ID.String(), cred.ProviderID, cred.KeyNonce, cred.KeyCiphertext)
	if err != nil || plain != groqKey {
		t.Fatalf("decrypt roundtrip failed: %q %v", plain, err)
	}
	// Another user's DEK must not decrypt it.
	if _, err := e.v.DecryptCredential(make([]byte, 32), alice.ID, cred.ID.String(), cred.ProviderID, cred.KeyNonce, cred.KeyCiphertext); err == nil {
		t.Fatal("decrypt with wrong DEK should fail")
	}

	// Duplicate key is rejected.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/credentials", map[string]any{
		"provider_id": "groq", "api_key": groqKey,
	}, csrfHeader)
	if status != http.StatusConflict {
		t.Fatalf("duplicate credential: expected 409, got %d", status)
	}
	// Unknown provider.
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/credentials", map[string]any{
		"provider_id": "nope", "api_key": "some-key-123456",
	}, csrfHeader)
	if status != http.StatusBadRequest {
		t.Fatalf("unknown provider: expected 400, got %d", status)
	}

	// Add cerebras + openrouter, then hit the free plan limit (3).
	for _, kv := range []struct{ provider, key string }{{"cerebras", cerebrasKey}, {"openrouter", openrouterKey}} {
		status, body = e.do(http.MethodPost, e.console.URL+"/api/credentials", map[string]any{
			"provider_id": kv.provider, "api_key": kv.key,
		}, csrfHeader)
		if status != http.StatusCreated {
			t.Fatalf("create %s credential: %d %s", kv.provider, status, body)
		}
	}
	status, _ = e.do(http.MethodPost, e.console.URL+"/api/credentials", map[string]any{
		"provider_id": "mistral", "api_key": "mistral-extra-key-123456",
	}, csrfHeader)
	if status != http.StatusForbidden {
		t.Fatalf("plan limit: expected 403, got %d", status)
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

	// Unauthenticated public access is rejected.
	status, _ = e.do(http.MethodGet, e.public.URL+"/v1/models", nil, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("models without token: expected 401, got %d", status)
	}

	// --- /v1/models --------------------------------------------------------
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
		t.Fatalf("models should only list providers the user has credentials for: %s", body)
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

	// The groq credential for that model is now cooling down: a second call
	// should skip it and go straight to cerebras with one recorded attempt.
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

	// --- invalid upstream key marks credential invalid -----------------------
	// Upgrade the plan so a fourth credential is allowed.
	if _, err := e.pool.Exec(ctx, `update users set plan = 'plus' where id = $1`, alice.ID); err != nil {
		t.Fatal(err)
	}
	status, body = e.do(http.MethodPost, e.console.URL+"/api/credentials", map[string]any{
		"provider_id": "mistral", "api_key": "mistral-extra-key-123456",
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create mistral credential: %d %s", status, body)
	}
	mistralCredID := decodeMap(t, body)["credential"].(map[string]any)["id"].(string)
	// Point mistral at the mock as well (unknown path => 404, not 401), then
	// verify a real 401 path through a provider that echoes auth.
	if _, err := e.pool.Exec(ctx, `update providers set base_url = $1 where id = 'mistral'`, e.mock.URL+"/groq/v1"); err != nil {
		t.Fatal(err)
	}
	status, body = e.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model": "mistral/mistral-small-latest", "messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, map[string]string{"Authorization": "Bearer " + token})
	if status != http.StatusTooManyRequests {
		t.Fatalf("invalid key should exhaust candidates with 429, got %d %s", status, body)
	}
	mu, _ := uuid.Parse(mistralCredID)
	mc, err := e.st.GetCredential(ctx, alice.ID, mu)
	if err != nil {
		t.Fatal(err)
	}
	if mc.Status != "invalid" {
		t.Fatalf("mistral credential status = %q, want invalid", mc.Status)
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
	status, body = bob.do(http.MethodGet, e.console.URL+"/api/credentials", nil, nil)
	if status != http.StatusOK || strings.Contains(string(body), credID) {
		t.Fatalf("bob sees alice's credentials: %d %s", status, body)
	}
	status, _ = bob.do(http.MethodDelete, e.console.URL+"/api/credentials/"+credID, nil, csrfHeader)
	if status != http.StatusNotFound {
		t.Fatalf("bob deleting alice's credential: expected 404, got %d", status)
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
	tokenID := decodeMap(t, body)["tokens"].([]any)[0].(map[string]any)["id"].(string)
	status, _ = e.do(http.MethodDelete, e.console.URL+"/api/tokens/"+tokenID, nil, csrfHeader)
	if status != http.StatusNoContent {
		t.Fatalf("revoke token: %d", status)
	}
	status, _ = e.do(http.MethodGet, e.public.URL+"/v1/models", nil, map[string]string{"Authorization": "Bearer " + token})
	if status != http.StatusUnauthorized {
		t.Fatalf("revoked token: expected 401, got %d", status)
	}

	// --- cmd/smoke drives the same flow end to end -----------------------------
	smokeCmd := exec.Command("go", "run", "../../cmd/smoke", "-console", e.console.URL, "-api", e.public.URL)
	smokeCmd.Env = append(os.Environ(),
		"GROQ_API_KEY="+groqKey,
		"CEREBRAS_API_KEY="+cerebrasKey,
		"OPENROUTER_API_KEY="+openrouterKey,
	)
	smokeOut, err := smokeCmd.CombinedOutput()
	t.Logf("cmd/smoke output:\n%s", smokeOut)
	if err != nil {
		t.Fatalf("cmd/smoke failed: %v", err)
	}
	if !strings.Contains(string(smokeOut), "all 4 streaming checks passed") {
		t.Fatalf("cmd/smoke did not report 4 passing checks: %s", smokeOut)
	}

	// --- custom OpenAI-compatible endpoints (third-party / self-hosted) --------
	status, body = e.do(http.MethodPost, e.console.URL+"/api/endpoints/discover", map[string]any{
		"base_url": e.mock.URL + "/custom/v1",
		"api_key":  customKey,
	}, csrfHeader)
	if status != http.StatusOK || !strings.Contains(string(body), "mock-model") || !strings.Contains(string(body), "mock-model-mini") {
		t.Fatalf("discover models: %d %s", status, body)
	}

	// Non-https URLs (except plain http in development allow-private mode),
	// embedded credentials and query strings are rejected.
	for _, bad := range []string{"ftp://example.com/v1", "https://user:pass@example.com/v1", "https://example.com/v1?x=1"} {
		status, _ = e.do(http.MethodPost, e.console.URL+"/api/endpoints", map[string]any{
			"name": "bad", "base_url": bad, "api_key": customKey, "models": []string{"mock-model"},
		}, csrfHeader)
		if status != http.StatusBadRequest {
			t.Fatalf("bad base url %q: expected 400, got %d", bad, status)
		}
	}

	status, body = e.do(http.MethodPost, e.console.URL+"/api/endpoints", map[string]any{
		"name":     "my relay",
		"base_url": e.mock.URL + "/custom/v1/",
		"api_key":  customKey,
		"models":   []string{"mock-model", "mock-model", " "},
	}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create endpoint: %d %s", status, body)
	}
	if strings.Contains(string(body), customKey) {
		t.Fatalf("create endpoint leaked the plaintext key: %s", body)
	}
	epMap := decodeMap(t, body)["endpoint"].(map[string]any)
	epID := epMap["id"].(string)
	if epMap["base_url"] != e.mock.URL+"/custom/v1" {
		t.Fatalf("base url not normalized: %v", epMap["base_url"])
	}
	if got := epMap["models"].([]any); len(got) != 1 || got[0] != "mock-model" {
		t.Fatalf("models not normalized/deduped: %v", got)
	}
	customModel := "custom:" + epID + "/mock-model"

	// The custom credential is sealed with the same vault and linked to the endpoint.
	var customCredID uuid.UUID
	var storedProvider string
	var ciphertext []byte
	if err := e.pool.QueryRow(context.Background(), `select id, provider_id, key_ciphertext from credentials where endpoint_id = $1`, epID).Scan(&customCredID, &storedProvider, &ciphertext); err != nil {
		t.Fatalf("load custom credential: %v", err)
	}
	if storedProvider != "custom" || bytes.Contains(ciphertext, []byte(customKey)) {
		t.Fatalf("custom credential not encrypted correctly (provider=%s)", storedProvider)
	}

	status, body = e.do(http.MethodGet, e.console.URL+"/api/endpoints", nil, nil)
	if status != http.StatusOK || !strings.Contains(string(body), epID) || strings.Contains(string(body), customKey) {
		t.Fatalf("list endpoints: %d %s", status, body)
	}

	status, body = e.do(http.MethodPost, e.console.URL+"/api/endpoints/"+epID+"/test", nil, csrfHeader)
	if status != http.StatusOK || !strings.Contains(string(body), `"status":"ok"`) {
		t.Fatalf("test endpoint: %d %s", status, body)
	}

	// Mint a fresh platform token for alice (the earlier one was revoked).
	status, body = e.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": "custom-test"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create token for custom test: %d %s", status, body)
	}
	customToken := decodeMap(t, body)["token"].(string)
	authHeader := map[string]string{"Authorization": "Bearer " + customToken}

	status, body = e.do(http.MethodGet, e.public.URL+"/v1/models", nil, authHeader)
	if status != http.StatusOK || !strings.Contains(string(body), customModel) {
		t.Fatalf("/v1/models missing custom endpoint model: %d %s", status, body)
	}

	status, body = e.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model":    customModel,
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, authHeader)
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from custom") {
		t.Fatalf("custom chat: %d %s", status, body)
	}

	status, body = e.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model":    customModel,
		"stream":   true,
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, authHeader)
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from custom") || !strings.Contains(string(body), "[DONE]") {
		t.Fatalf("custom stream: %d %s", status, body)
	}

	// "auto" still prefers official providers over custom endpoints.
	status, body = e.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model":    "auto",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, authHeader)
	if status != http.StatusOK || !strings.Contains(string(body), "Hello from groq") {
		t.Fatalf("auto should prefer official provider: %d %s", status, body)
	}

	// Tenant isolation: bob cannot see, test, delete or route through alice's endpoint.
	status, body = bob.do(http.MethodGet, e.console.URL+"/api/endpoints", nil, nil)
	if status != http.StatusOK || strings.Contains(string(body), epID) {
		t.Fatalf("bob sees alice's endpoint: %d %s", status, body)
	}
	status, _ = bob.do(http.MethodPost, e.console.URL+"/api/endpoints/"+epID+"/test", nil, csrfHeader)
	if status != http.StatusNotFound {
		t.Fatalf("bob testing alice's endpoint: expected 404, got %d", status)
	}
	status, _ = bob.do(http.MethodDelete, e.console.URL+"/api/endpoints/"+epID, nil, csrfHeader)
	if status != http.StatusNotFound {
		t.Fatalf("bob deleting alice's endpoint: expected 404, got %d", status)
	}
	status, body = bob.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": "bob-token"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("bob create token: %d %s", status, body)
	}
	bobToken := decodeMap(t, body)["token"].(string)
	bobAuth := map[string]string{"Authorization": "Bearer " + bobToken}
	status, body = bob.do(http.MethodGet, e.public.URL+"/v1/models", nil, bobAuth)
	if status != http.StatusOK || strings.Contains(string(body), epID) {
		t.Fatalf("bob /v1/models lists alice's endpoint: %d %s", status, body)
	}
	status, _ = bob.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model":    customModel,
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, bobAuth)
	if status != http.StatusNotFound {
		t.Fatalf("bob routing through alice's endpoint: expected 404, got %d", status)
	}

	// Feature flag off: new endpoints are rejected and existing ones are not routed.
	e.cfg.AllowCustomProviders = false
	e.gw.SetCustomProvidersEnabled(false)
	status, body = e.do(http.MethodPost, e.console.URL+"/api/endpoints", map[string]any{
		"name": "off", "base_url": e.mock.URL + "/custom/v1", "api_key": customKey, "models": []string{"mock-model"},
	}, csrfHeader)
	if status != http.StatusForbidden || !strings.Contains(string(body), "custom_providers_disabled") {
		t.Fatalf("endpoint create with flag off: %d %s", status, body)
	}
	status, body = e.do(http.MethodGet, e.public.URL+"/v1/models", nil, authHeader)
	if status != http.StatusOK || strings.Contains(string(body), epID) {
		t.Fatalf("/v1/models still lists custom endpoint with flag off: %d %s", status, body)
	}
	status, _ = e.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model":    customModel,
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	}, authHeader)
	if status != http.StatusNotFound {
		t.Fatalf("routing custom model with flag off: expected 404, got %d", status)
	}
	e.cfg.AllowCustomProviders = true
	e.gw.SetCustomProvidersEnabled(true)

	// Deleting the endpoint removes its credential and model listing.
	status, _ = e.do(http.MethodDelete, e.console.URL+"/api/endpoints/"+epID, nil, csrfHeader)
	if status != http.StatusNoContent {
		t.Fatalf("delete endpoint: %d", status)
	}
	var remaining int
	if err := e.pool.QueryRow(context.Background(), `select count(*) from credentials where endpoint_id = $1`, epID).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("custom credential survived endpoint delete: count=%d err=%v", remaining, err)
	}
	status, body = e.do(http.MethodGet, e.public.URL+"/v1/models", nil, authHeader)
	if status != http.StatusOK || strings.Contains(string(body), epID) {
		t.Fatalf("/v1/models still lists deleted endpoint: %d %s", status, body)
	}
}
