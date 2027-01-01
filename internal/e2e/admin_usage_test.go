package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/316878750/freetoken/internal/auth"
)

func insertUsageRow(t *testing.T, e *env, userID int64, provider, model, status, errCode string, inTok, outTok, cost, latency int, createdAt time.Time) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := e.pool.Exec(context.Background(), `insert into usage_events
		(user_id, provider_id, model_id, request_id, input_tokens, output_tokens, latency_ms, status, error_code, cost_micro, created_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8, nullif($9, ''), $10, $11)`,
		userID, provider, model, id, inTok, outTok, latency, status, errCode, cost, createdAt)
	if err != nil {
		t.Fatalf("insert usage row: %v", err)
	}
	return id
}

func jsonNum(m map[string]any, key string) int64 {
	v, _ := m[key].(float64)
	return int64(v)
}

// TestAdminUsageExplorer covers the admin global usage aggregates, failure
// reason distribution, filtering, pagination and access control.
func TestAdminUsageExplorer(t *testing.T) {
	e := setup(t)
	ctx := context.Background()

	// Alice registers and is promoted to admin (her session picks up the role
	// on the next request because sessions resolve the user row each time).
	status, body := e.do(http.MethodPost, e.console.URL+"/api/auth/register", map[string]any{
		"email": "alice@example.com", "password": "alice-long-password-1",
	}, nil)
	if status != http.StatusCreated {
		t.Fatalf("register alice: %d %s", status, body)
	}
	if _, err := e.pool.Exec(ctx, `update users set role = 'admin' where email = 'alice@example.com'`); err != nil {
		t.Fatal(err)
	}
	alice, err := e.st.GetUserByEmail(ctx, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}

	hash, err := auth.HashPassword("bob-long-password-1")
	if err != nil {
		t.Fatal(err)
	}
	bob, err := e.st.CreateUser(ctx, "bob@example.com", hash, "Bob", "global")
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	req1 := insertUsageRow(t, e, alice.ID, "groq", "openai/gpt-oss-120b", "ok", "", 100, 20, 150000, 100, now.Add(-time.Hour))
	req2 := insertUsageRow(t, e, alice.ID, "groq", "openai/gpt-oss-120b", "ok", "", 50, 10, 75000, 200, now.Add(-2*time.Hour))
	req3 := insertUsageRow(t, e, bob.ID, "cerebras", "gpt-oss-120b", "rate_limited", "http_429", 30, 0, 0, 50, now.Add(-3*time.Hour))
	req4 := insertUsageRow(t, e, bob.ID, "cerebras", "gpt-oss-120b", "upstream_error", "http_500", 40, 0, 0, 300, now.Add(-4*time.Hour))
	insertUsageRow(t, e, alice.ID, "openrouter", "mock-model", "ok", "", 10, 5, 5000, 400, now.Add(-72*time.Hour))
	insertUsageRow(t, e, bob.ID, "groq", "openai/gpt-oss-120b", "ok", "", 1, 1, 0, 10, now.Add(-20*24*time.Hour))

	// Unauthenticated and non-admin callers are rejected.
	anon := &http.Client{Jar: mustJar(t), Timeout: 30 * time.Second}
	status, _ = doClient(t, anon, http.MethodGet, e.console.URL+"/api/admin/usage", nil, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("anonymous admin usage: expected 401, got %d", status)
	}
	bobClient := &http.Client{Jar: mustJar(t), Timeout: 30 * time.Second}
	status, body = doClient(t, bobClient, http.MethodPost, e.console.URL+"/api/auth/login", map[string]any{"email": "bob@example.com", "password": "bob-long-password-1"}, nil)
	if status != http.StatusOK {
		t.Fatalf("login bob: %d %s", status, body)
	}
	status, body = doClient(t, bobClient, http.MethodGet, e.console.URL+"/api/admin/usage", nil, nil)
	if status != http.StatusForbidden || !strings.Contains(string(body), "admin_required") {
		t.Fatalf("non-admin admin usage: expected 403 admin_required, got %d %s", status, body)
	}

	// Full 7-day window.
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/usage?days=7", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("admin usage: %d %s", status, body)
	}
	res := decodeMap(t, body)
	if jsonNum(res, "total") != 5 {
		t.Fatalf("expected total 5, got %v", res["total"])
	}
	sm := res["summary"].(map[string]any)
	if jsonNum(sm, "requests") != 5 || jsonNum(sm, "ok") != 3 || jsonNum(sm, "errors") != 2 ||
		jsonNum(sm, "input_tokens") != 230 || jsonNum(sm, "output_tokens") != 35 || jsonNum(sm, "cost_micro") != 230000 {
		t.Fatalf("unexpected summary: %v", sm)
	}
	if avg, _ := sm["avg_latency_ms"].(float64); int(avg) != 210 {
		t.Fatalf("expected avg latency 210, got %v", sm["avg_latency_ms"])
	}
	events := res["events"].([]any)
	if len(events) != 5 {
		t.Fatalf("expected 5 events, got %d", len(events))
	}
	first := events[0].(map[string]any)
	if first["request_id"] != req1.String() || first["user_email"] != "alice@example.com" || first["status"] != "ok" {
		t.Fatalf("unexpected newest event: %v", first)
	}
	if first["provider_id"] != "groq" || first["model_id"] != "openai/gpt-oss-120b" {
		t.Fatalf("unexpected newest event dimensions: %v", first)
	}

	// Daily series covers the window and sums to the summary.
	series := res["series"].([]any)
	var seriesTotal int64
	days := map[string]bool{}
	for _, raw := range series {
		d := raw.(map[string]any)
		seriesTotal += jsonNum(d, "requests")
		days[d["day"].(string)] = true
	}
	expectedDays := map[string]bool{}
	for _, ts := range []time.Time{now.Add(-time.Hour), now.Add(-2 * time.Hour), now.Add(-3 * time.Hour), now.Add(-4 * time.Hour), now.Add(-72 * time.Hour)} {
		expectedDays[ts.UTC().Format("2006-01-02")] = true
	}
	if seriesTotal != 5 || len(series) != len(expectedDays) {
		t.Fatalf("expected %d days summing to 5 requests, got %d days summing to %d: %v", len(expectedDays), len(series), seriesTotal, series)
	}
	for d := range days {
		if !expectedDays[d] {
			t.Fatalf("unexpected day bucket %q in series %v", d, series)
		}
	}

	// Failure reasons.
	reasons := res["error_reasons"].([]any)
	if len(reasons) != 2 {
		t.Fatalf("expected 2 failure reasons, got %v", reasons)
	}
	seenReason := map[string]int64{}
	for _, raw := range reasons {
		r := raw.(map[string]any)
		seenReason[r["status"].(string)+"/"+r["error_code"].(string)] = jsonNum(r, "count")
	}
	if seenReason["rate_limited/http_429"] != 1 || seenReason["upstream_error/http_500"] != 1 {
		t.Fatalf("unexpected failure reasons: %v", seenReason)
	}

	// Grouped aggregates.
	byModel := res["by_model"].([]any)
	if len(byModel) != 3 {
		t.Fatalf("expected 3 model buckets, got %v", byModel)
	}
	modelCounts := map[string]int64{}
	for _, raw := range byModel {
		b := raw.(map[string]any)
		modelCounts[b["key"].(string)] = jsonNum(b, "requests")
	}
	if modelCounts["openai/gpt-oss-120b"] != 2 || modelCounts["gpt-oss-120b"] != 2 || modelCounts["mock-model"] != 1 {
		t.Fatalf("unexpected by_model: %v", modelCounts)
	}
	byProvider := res["by_provider"].([]any)
	providerCounts := map[string]int64{}
	for _, raw := range byProvider {
		b := raw.(map[string]any)
		providerCounts[b["key"].(string)] = jsonNum(b, "requests")
	}
	if providerCounts["groq"] != 2 || providerCounts["cerebras"] != 2 || providerCounts["openrouter"] != 1 {
		t.Fatalf("unexpected by_provider: %v", providerCounts)
	}
	byUser := res["by_user"].([]any)
	if len(byUser) != 2 {
		t.Fatalf("expected 2 user buckets, got %v", byUser)
	}
	userCounts := map[string]int64{}
	for _, raw := range byUser {
		b := raw.(map[string]any)
		userCounts[b["email"].(string)] = jsonNum(b, "requests")
	}
	if userCounts["alice@example.com"] != 3 || userCounts["bob@example.com"] != 2 {
		t.Fatalf("unexpected by_user: %v", userCounts)
	}

	// Filter option lists.
	for _, check := range []struct {
		key  string
		want string
	}{
		{"models", "openai/gpt-oss-120b"}, {"models", "mock-model"},
		{"providers", "groq"}, {"providers", "cerebras"},
		{"statuses", "ok"}, {"statuses", "rate_limited"},
		{"error_codes", "http_429"}, {"error_codes", "http_500"},
	} {
		found := false
		for _, v := range res[check.key].([]any) {
			if v.(string) == check.want {
				found = true
			}
		}
		if !found {
			t.Errorf("%s should contain %q: %v", check.key, check.want, res[check.key])
		}
	}

	// Filters: user + error status.
	status, body = e.do(http.MethodGet, fmt.Sprintf("%s/api/admin/usage?days=7&user_id=%d&status=error", e.console.URL, bob.ID), nil, nil)
	if status != http.StatusOK {
		t.Fatalf("filtered usage: %d %s", status, body)
	}
	fres := decodeMap(t, body)
	if jsonNum(fres, "total") != 2 {
		t.Fatalf("expected 2 events for bob+error, got %v", fres["total"])
	}
	fsm := fres["summary"].(map[string]any)
	if jsonNum(fsm, "requests") != 2 || jsonNum(fsm, "errors") != 2 || jsonNum(fsm, "ok") != 0 {
		t.Fatalf("unexpected filtered summary: %v", fsm)
	}
	if len(fres["by_user"].([]any)) != 1 || fres["by_user"].([]any)[0].(map[string]any)["email"] != "bob@example.com" {
		t.Fatalf("by_user should only include bob: %v", fres["by_user"])
	}

	// Filters: provider + model.
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/usage?days=7&provider=groq&model=openai/gpt-oss-120b", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("provider/model filter: %d %s", status, body)
	}
	if decodeMap(t, body)["summary"].(map[string]any)["requests"].(float64) != 2 {
		t.Fatalf("expected 2 groq requests: %s", body)
	}

	// Filter: error code.
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/usage?days=7&error_code=http_429", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("error_code filter: %d %s", status, body)
	}
	er := decodeMap(t, body)
	if jsonNum(er, "total") != 1 {
		t.Fatalf("expected 1 http_429 event, got %v", er["total"])
	}
	ev := er["events"].([]any)[0].(map[string]any)
	if ev["request_id"] != req3.String() || ev["status"] != "rate_limited" || ev["user_email"] != "bob@example.com" {
		t.Fatalf("unexpected error_code event: %v", ev)
	}

	// Filter: exact request id.
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/usage?days=7&request_id="+req4.String(), nil, nil)
	if status != http.StatusOK {
		t.Fatalf("request_id filter: %d %s", status, body)
	}
	rr := decodeMap(t, body)
	if jsonNum(rr, "total") != 1 || rr["events"].([]any)[0].(map[string]any)["error_code"] != "http_500" {
		t.Fatalf("unexpected request_id filter result: %s", body)
	}

	// Pagination.
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/usage?days=7&limit=2&offset=1", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("paged usage: %d %s", status, body)
	}
	pg := decodeMap(t, body)
	if jsonNum(pg, "total") != 5 || len(pg["events"].([]any)) != 2 {
		t.Fatalf("unexpected pagination: total=%v events=%d", pg["total"], len(pg["events"].([]any)))
	}
	if pg["events"].([]any)[0].(map[string]any)["request_id"] != req2.String() {
		t.Fatalf("expected second-newest event at offset 1: %v", pg["events"].([]any)[0])
	}

	// 24-hour window excludes the 3-day-old event.
	status, body = e.do(http.MethodGet, e.console.URL+"/api/admin/usage?days=1", nil, nil)
	if status != http.StatusOK {
		t.Fatalf("1-day usage: %d %s", status, body)
	}
	if decodeMap(t, body)["total"].(float64) != 4 {
		t.Fatalf("expected 4 events in last 24h, got %v", decodeMap(t, body)["total"])
	}

	// Query validation.
	for _, q := range []string{"days=0", "days=91", "user_id=abc", "limit=0", "limit=201", "offset=-1"} {
		status, _ = e.do(http.MethodGet, e.console.URL+"/api/admin/usage?"+q, nil, nil)
		if status != http.StatusBadRequest {
			t.Errorf("query %q: expected 400, got %d", q, status)
		}
	}
}

func mustJar(t *testing.T) *cookiejar.Jar {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return jar
}
