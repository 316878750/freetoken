package e2e

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/316878750/freetoken/internal/auth"
	"github.com/316878750/freetoken/internal/store"
	"github.com/316878750/freetoken/internal/vault"
)

// TestLowRiskHardeningE2E covers F-9, F-10, F-12 and F-15/F-16 end to end.
func TestLowRiskHardeningE2E(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// ---- F-9: public access log IP cannot be spoofed via XFF unless trusted.
	user := userSession(t, e, "low-ip@example.com")
	bearer := map[string]string{"Authorization": "Bearer " + issueAPIToken(t, user, e, "low")}
	bearer["X-Forwarded-For"] = "203.0.113.77"
	status, body := e.do(http.MethodGet, e.public.URL+"/v1/models", nil, bearer)
	if status != http.StatusOK {
		t.Fatalf("models: %d %s", status, body)
	}
	var loggedIP string
	if err := e.pool.QueryRow(ctx, `select ip::text from request_logs where plane = 'public' order by created_at desc limit 1`).Scan(&loggedIP); err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(loggedIP, "203.0.113.77") {
		t.Fatalf("XFF spoofed public access log IP when TrustProxy=false: %s", loggedIP)
	}
	e.publicApp.SetTrustProxy(true)
	defer e.publicApp.SetTrustProxy(false)
	status, _ = e.do(http.MethodGet, e.public.URL+"/v1/models", nil, bearer)
	if status != http.StatusOK {
		t.Fatalf("models 2: %d", status)
	}
	if err := e.pool.QueryRow(ctx, `select ip::text from request_logs where plane = 'public' order by created_at desc limit 1`).Scan(&loggedIP); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(loggedIP, "203.0.113.77") {
		t.Fatalf("explicit TrustProxy=true should honor XFF, got %s", loggedIP)
	}

	// ---- F-10: CSP headers on console and data plane.
	resp, err := e.client.Get(e.console.URL + "/api/me")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("console CSP missing or weak: %q", csp)
	}
	pResp, err := e.client.Get(e.public.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, pResp.Body)
	_ = pResp.Body.Close()
	if csp := pResp.Header.Get("Content-Security-Policy"); csp != "default-src 'none'; frame-ancestors 'none'" {
		t.Fatalf("unexpected public CSP: %q", csp)
	}

	// ---- F-12: TOTP secret is encrypted at rest; legacy plaintext auto-migrates.
	twofa := userSession(t, e, "low-2fa-enc@example.com")
	const pw = "user-long-passphrase-1"
	st, sb := twofa.do(http.MethodPost, e.console.URL+"/api/auth/2fa/setup", map[string]any{"current_password": pw}, csrfHeader)
	if st != http.StatusOK {
		t.Fatalf("2fa setup: %d %s", st, sb)
	}
	secret := decodeMap(t, sb)["secret"].(string)
	code, _ := auth.TOTPCode(secret, time.Now())
	st, sb = twofa.do(http.MethodPost, e.console.URL+"/api/auth/2fa/enable", map[string]any{"code": code}, csrfHeader)
	if st != http.StatusOK {
		t.Fatalf("2fa enable: %d %s", st, sb)
	}
	var stored string
	if err := e.pool.QueryRow(ctx, `select totp_secret from users where email = $1`, "low-2fa-enc@example.com").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !vault.IsEncryptedTOTPSecret(stored) || stored == secret {
		t.Fatalf("TOTP secret stored in cleartext: %q", stored)
	}
	u, err := e.st.GetUserByEmail(ctx, "low-2fa-enc@example.com")
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := e.st.ResolveTOTPSecret(ctx, u)
	if err != nil || resolved != secret {
		t.Fatalf("resolve encrypted secret: %q err=%v", resolved, err)
	}
	// Simulate a pre-encryption plaintext row: ResolveTOTPSecret must upgrade it.
	legacySecret, _ := auth.GenerateTOTPSecret()
	if _, err := e.pool.Exec(ctx, `update users set totp_secret = $1 where id = $2`, legacySecret, u.ID); err != nil {
		t.Fatal(err)
	}
	legacyUser, _ := e.st.GetUserByID(ctx, u.ID)
	plainLegacy, err := e.st.ResolveTOTPSecret(ctx, legacyUser)
	if err != nil || plainLegacy != legacySecret {
		t.Fatalf("legacy plaintext read failed: %q err=%v", plainLegacy, err)
	}
	var after string
	_ = e.pool.QueryRow(ctx, `select totp_secret from users where id = $1`, u.ID).Scan(&after)
	if !vault.IsEncryptedTOTPSecret(after) {
		t.Fatalf("legacy plaintext TOTP secret was not migrated to ciphertext: %q", after)
	}
}

// TestUpstreamErrorRedactionAndStreamIdleTimeout covers F-15 and F-16.
func TestUpstreamErrorRedactionAndStreamIdleTimeout(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	var mode = "bad_request"
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "bad_request":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"invalid api key sk-liveAbCdEf123456789012345"}}`))
		case "stall":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done() // stall until the gateway closes the stream
		}
	}))
	defer upstreamSrv.Close()

	adm := adminSession(t, e)
	if _, err := e.pool.Exec(ctx, `update providers set base_url = $1 where id = 'groq'`, upstreamSrv.URL+"/v1"); err != nil {
		t.Fatal(err)
	}
	if err := e.gw.RefreshEgressAllowlist(ctx); err != nil {
		t.Fatal(err)
	}
	var modelID int64
	if err := e.pool.QueryRow(ctx, `select id from models where provider_id = 'groq' order by priority asc limit 1`).Scan(&modelID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `update models set public_id = 'sec-redact-stream', group_id = null,
		price_input_micro = 0, price_output_micro = 0, price_cache_read_micro = 0, price_cache_write_micro = 0,
		priority = 1, enabled = true where id = $1`, modelID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `update upstream_api_keys set enabled = false`); err != nil {
		t.Fatal(err)
	}
	addPoolKey(t, e, adm, "groq", "groq-low-risk-test-key")

	user := userSession(t, e, "low-redact@example.com")
	bearer := map[string]string{"Authorization": "Bearer " + issueAPIToken(t, user, e, "redact")}

	// ---- F-15: upstream 400 message is redacted before reaching the caller.
	st, body := e.do(http.MethodPost, e.public.URL+"/v1/chat/completions", map[string]any{
		"model":    "sec-redact-stream",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, bearer)
	if st != http.StatusBadRequest {
		t.Fatalf("expected 400 upstream_bad_request, got %d %s", st, body)
	}
	if strings.Contains(string(body), "sk-liveAbCdEf123456789012345") {
		t.Fatalf("upstream API key leaked in 400 response: %s", body)
	}
	if !strings.Contains(string(body), "redacted") {
		t.Fatalf("expected redaction marker in 400 response: %s", body)
	}

	// ---- F-16: stalled SSE stream is cut off by the idle watchdog.
	mode = "stall"
	e.publicApp.SetStreamIdleTimeout(500 * time.Millisecond)
	defer e.publicApp.SetStreamIdleTimeout(10 * time.Second)

	reqBody, _ := json.Marshal(map[string]any{
		"model":    "sec-redact-stream",
		"stream":   true,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	})
	req, err := http.NewRequest(http.MethodPost, e.public.URL+"/v1/chat/completions", strings.NewReader(string(reqBody)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range bearer {
		req.Header.Set(k, v)
	}
	start := time.Now()
	sResp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer sResp.Body.Close()
	if sResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(sResp.Body)
		t.Fatalf("stream status = %d body=%s", sResp.StatusCode, raw)
	}
	data, _ := io.ReadAll(sResp.Body)
	elapsed := time.Since(start)
	if !strings.Contains(string(data), "data:") {
		t.Fatalf("expected initial SSE chunk before stall, got %q", data)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("stream stalled for %s despite 500ms idle timeout", elapsed)
	}
	reqID := sResp.Header.Get("X-Request-Id")
	deadline := time.Now().Add(5 * time.Second)
	var ev store.UsageEvent
	for time.Now().Before(deadline) {
		err = e.pool.QueryRow(ctx, `select status, coalesce(error_code, '') from usage_events where request_id = $1`, reqID).Scan(&ev.Status, &ev.ErrorCode)
		if err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if ev.Status != "stream_error" || ev.ErrorCode != "upstream_stream_timeout" {
		t.Fatalf("stream timeout usage event = status %q error_code %q (err=%v)", ev.Status, ev.ErrorCode, err)
	}
}
