package e2e

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/316878750/freetoken/internal/alerts"
)

func scrapeMetrics(t *testing.T, url string) (int, string, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Content-Type"), string(data)
}

// TestObservabilityMetricsAlertsAndAccessLogs covers /metrics on both planes,
// structured access log metrics, the three alert rules (invalid upstream key,
// exhausted quota, upstream 5xx spike), webhook delivery and the admin alerts
// feed.
func TestObservabilityMetricsAlertsAndAccessLogs(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// --- admin + user --------------------------------------------------------
	status, body := e.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "obsadmin@example.com", "password": "obs-admin-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register admin: %d %s", status, body)
	}
	admin, err := e.st.GetUserByEmail(ctx, "obsadmin@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetUserRole(ctx, admin.ID, "admin"); err != nil {
		t.Fatal(err)
	}

	userJar, _ := cookiejar.New(nil)
	user := &env{t: t, client: &http.Client{Jar: userJar, Timeout: 30 * time.Second}}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "opsuser@example.com", "password": "ops-user-long-passphrase-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register user: %d %s", status, body)
	}
	opsUser, err := e.st.GetUserByEmail(ctx, "opsuser@example.com")
	if err != nil {
		t.Fatal(err)
	}
	status, body = user.do(http.MethodPost, e.console.URL+"/api/tokens", map[string]any{"name": "obs"}, csrfHeader)
	if status != http.StatusCreated {
		t.Fatalf("create token: %d %s", status, body)
	}
	authHeader := map[string]string{"Authorization": "Bearer " + decodeMap(t, body)["token"].(string)}

	// --- channels: one with a bad key, one healthy ---------------------------
	for _, prov := range []struct {
		id, name, key, label, model string
	}{
		{"mockbad", "Mock Bad Key", "bad-key-000", "bad-key", "badmodel"},
		{"mockgood", "Mock Good Key", groqKey, "good-key", "goodmodel"},
	} {
		status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers", map[string]any{
			"id": prov.id, "name": prov.name, "protocol": "openai", "base_url": e.mock.URL + "/groq/v1",
		}, csrfHeader)
		if status != http.StatusCreated {
			t.Fatalf("create provider %s: %d %s", prov.id, status, body)
		}
		status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/providers/"+prov.id+"/keys", map[string]any{
			"api_key": prov.key, "label": prov.label,
		}, csrfHeader)
		if status != http.StatusCreated {
			t.Fatalf("create key %s: %d %s", prov.id, status, body)
		}
		status, body = e.do(http.MethodPost, e.console.URL+"/api/admin/models", map[string]any{
			"provider_id": prov.id, "model_id": prov.model, "display_name": prov.model,
			"is_free": true, "priority": 5,
			"capabilities": map[string]any{"chat": true},
		}, csrfHeader)
		if status != http.StatusCreated {
			t.Fatalf("create model %s: %d %s", prov.model, status, body)
		}
	}
	if err := e.gw.RefreshEgressAllowlist(ctx); err != nil {
		t.Fatal(err)
	}

	// --- /metrics on both planes --------------------------------------------
	code, ctype, metricsBody := scrapeMetrics(t, e.public.URL+"/metrics")
	if code != http.StatusOK || !strings.Contains(ctype, "text/plain") {
		t.Fatalf("public /metrics: %d content-type=%q", code, ctype)
	}
	for _, want := range []string{
		"# TYPE freetoken_http_requests_total counter",
		"# TYPE freetoken_users_total gauge",
		"freetoken_users_total 2",
		"freetoken_providers_enabled ",
		"# TYPE freetoken_usage_events_total counter",
	} {
		if !strings.Contains(metricsBody, want) {
			t.Errorf("public /metrics missing %q", want)
		}
	}
	code, _, consoleMetrics := scrapeMetrics(t, e.console.URL+"/metrics")
	if code != http.StatusOK {
		t.Fatalf("console /metrics: %d", code)
	}
	// The second scrape sees the first scrape itself plus earlier console calls.
	_, _, consoleMetrics = scrapeMetrics(t, e.console.URL+"/metrics")
	if !strings.Contains(consoleMetrics, `freetoken_http_requests_total{method="GET",plane="console",route="/metrics",status="200"}`) {
		t.Errorf("console /metrics missing its own request counter")
	}
	if !strings.Contains(consoleMetrics, `freetoken_http_requests_total{method="POST",plane="console",route="/api/auth/register",status="201"}`) {
		t.Errorf("console /metrics missing register request counter")
	}

	// A public API call is recorded under the chi route pattern.
	req, _ := http.NewRequest(http.MethodGet, e.public.URL+"/v1/models", nil)
	for k, v := range authHeader {
		req.Header.Set(k, v)
	}
	resp, err := user.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/v1/models: %d", resp.StatusCode)
	}
	_, _, metricsBody = scrapeMetrics(t, e.public.URL+"/metrics")
	if !strings.Contains(metricsBody, `freetoken_http_requests_total{method="GET",plane="public",route="/v1/models",status="200"}`) {
		t.Errorf("public /metrics missing /v1/models counter:\n%s", metricsBody)
	}

	// --- webhook receiver ----------------------------------------------------
	webhookCh := make(chan map[string]any, 8)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		select {
		case webhookCh <- payload:
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer webhook.Close()
	e.consoleApp.Alerts().SetWebhook(webhook.URL)

	// --- alert 1: upstream key invalid --------------------------------------
	status, body, _ = chatWithBody(t, e, user, authHeader, map[string]any{
		"model":    "mockbad/badmodel",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if status == http.StatusOK {
		t.Fatalf("bad key request unexpectedly succeeded: %s", body)
	}
	var keyStatus string
	if err := e.pool.QueryRow(ctx, `select status from upstream_api_keys where provider_id = 'mockbad'`).Scan(&keyStatus); err != nil {
		t.Fatal(err)
	}
	if keyStatus != "invalid" {
		t.Fatalf("expected bad key to be marked invalid, got %q", keyStatus)
	}
	select {
	case payload := <-webhookCh:
		if payload["rule"] != alerts.RuleUpstreamKeyInvalid || payload["severity"] != "critical" {
			t.Fatalf("unexpected key alert payload: %v", payload)
		}
		labels, _ := payload["labels"].(map[string]any)
		if labels["provider"] != "mockbad" || labels["http_status"] != "401" || labels["key_id"] == "" {
			t.Fatalf("unexpected key alert labels: %v", labels)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("key invalid alert webhook was not delivered")
	}

	// --- alert 2: quota exhausted -------------------------------------------
	minuteStart := time.Now().UTC().Truncate(time.Minute)
	for i := 0; i < 20; i++ {
		ok, err := e.st.ConsumeUserPlatformRequest(ctx, opsUser.ID, "minute", minuteStart, 10)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
	}
	status, body, _ = chatWithBody(t, e, user, authHeader, map[string]any{
		"model":    "mockgood/goodmodel",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if status != http.StatusTooManyRequests || !strings.Contains(string(body), "platform_quota_exceeded") {
		t.Fatalf("expected platform_quota_exceeded, got %d %s", status, body)
	}

	// --- alert 3: upstream 5xx spike ----------------------------------------
	now := time.Now().UTC()
	for i := 0; i < 8; i++ {
		insertUsageRow(t, e, admin.ID, "groq", "openai/gpt-oss-120b", "upstream_error", "http_502", 0, 0, 0, 100, now.Add(-time.Minute))
	}
	for i := 0; i < 2; i++ {
		insertUsageRow(t, e, admin.ID, "groq", "openai/gpt-oss-120b", "ok", "", 10, 5, 0, 100, now.Add(-time.Minute))
	}
	monitor := alerts.NewMonitor(e.st, e.consoleApp.Alerts(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	fired := monitor.Check(ctx)
	foundSpike := false
	for _, a := range fired {
		if a.Rule == alerts.RuleUpstream5xxSpike && a.Labels["provider"] == "groq" {
			foundSpike = true
		}
	}
	if !foundSpike {
		t.Fatalf("expected an upstream_5xx_spike alert for groq, got %v", fired)
	}
	if again := monitor.Check(ctx); len(again) != 0 {
		t.Fatalf("expected cooldown to suppress duplicate spike alert, got %v", again)
	}

	// --- admin alerts feed ---------------------------------------------------
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/alerts?limit=100", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("admin alerts: %d %s", status, body)
	}
	alertList := decodeMap(t, body)["alerts"].([]any)
	seen := map[string]map[string]any{}
	for _, raw := range alertList {
		a := raw.(map[string]any)
		labels, _ := a["labels"].(map[string]any)
		seen[a["rule"].(string)+"|"+labelString(labels, "kind")+labelString(labels, "provider")] = a
	}
	if _, ok := seen[alerts.RuleUpstreamKeyInvalid+"|mockbad"]; !ok {
		t.Errorf("alerts feed missing upstream_key_invalid for mockbad: %v", alertList)
	}
	if _, ok := seen[alerts.RuleQuotaExhausted+"|platform"]; !ok {
		t.Errorf("alerts feed missing quota_exhausted(platform): %v", alertList)
	}
	if _, ok := seen[alerts.RuleUpstream5xxSpike+"|groq"]; !ok {
		t.Errorf("alerts feed missing upstream_5xx_spike(groq): %v", alertList)
	}
	// The quota alert labels carry the affected user id.
	for _, raw := range alertList {
		a := raw.(map[string]any)
		if a["rule"] == alerts.RuleQuotaExhausted {
			labels, _ := a["labels"].(map[string]any)
			if labels["kind"] == "platform" && labels["user_id"] != strconv.FormatInt(opsUser.ID, 10) {
				t.Errorf("quota alert user_id = %v, want %d", labels["user_id"], opsUser.ID)
			}
		}
	}

	// Non-admins cannot read the alert feed.
	status, body = doClient(t, user.client, http.MethodGet, e.console.URL+"/api/admin/alerts", nil, nil)
	if status != http.StatusForbidden || !strings.Contains(string(body), "admin_required") {
		t.Fatalf("non-admin alerts: expected 403 admin_required, got %d %s", status, body)
	}
	status, _ = e.do(http.MethodGet, e.console.URL+"/api/admin/alerts?limit=0", nil, nil)
	if status != http.StatusBadRequest {
		t.Fatalf("invalid alerts limit: expected 400, got %d", status)
	}

	// Alert counters are exported on /metrics.
	_, _, metricsBody = scrapeMetrics(t, e.console.URL+"/metrics")
	for _, want := range []string{
		`freetoken_alerts_total{rule="upstream_key_invalid",severity="critical"}`,
		`freetoken_alerts_total{rule="quota_exhausted",severity="warning"}`,
		`freetoken_alerts_total{rule="upstream_5xx_spike",severity="critical"}`,
		`freetoken_alerts_last_fired_timestamp_seconds{rule="upstream_5xx_spike"}`,
		`freetoken_usage_events_total{model="badmodel",provider="mockbad",status="invalid_key"} 1`,
	} {
		if !strings.Contains(metricsBody, want) {
			t.Errorf("console /metrics missing %q", want)
		}
	}
}

func labelString(labels map[string]any, key string) string {
	if labels == nil {
		return ""
	}
	v, _ := labels[key].(string)
	return v
}
