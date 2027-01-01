package metrics

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

func TestRegistryRender(t *testing.T) {
	r := New()
	r.Inc("freetoken_http_requests_total", map[string]string{"plane": "public", "method": "GET", "route": "/v1/models", "status": "200"})
	r.Add("freetoken_http_requests_total", 2, map[string]string{"status": "200", "route": "/v1/models", "method": "GET", "plane": "public"})
	r.Set("freetoken_users_total", 7, nil)
	r.Inc("custom_total", map[string]string{"msg": "a\"b\\c\nd"})

	out := r.Render()
	for _, want := range []string{
		"# HELP freetoken_http_requests_total ",
		"# TYPE freetoken_http_requests_total counter",
		`freetoken_http_requests_total{method="GET",plane="public",route="/v1/models",status="200"} 3`,
		"# TYPE freetoken_users_total gauge",
		"freetoken_users_total 7",
		`custom_total{msg="a\"b\\c\nd"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing %q:\n%s", want, out)
		}
	}
	// Labels are sorted, so the two Inc/Add calls merged into one series.
	if strings.Count(out, `route="/v1/models"`) != 1 {
		t.Errorf("expected one merged series, got:\n%s", out)
	}
	r.Reset()
	if strings.Contains(r.Render(), `route="/v1/models"`) {
		t.Error("Reset should clear values")
	}
}

func TestAccessMiddlewareMetricsAndLogs(t *testing.T) {
	Default.Reset()
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	router := chi.NewRouter()
	router.Use(middleware.RequestID)
	router.Use(AccessMiddleware("public", logger, false))
	router.Get("/v1/echo/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("hello"))
	})
	router.Get("/v1/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: one\n\n"))
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte("data: two\n\n"))
	})

	req := httptest.NewRequest(http.MethodGet, "/v1/echo/42?x=1", nil)
	req.Header.Set("User-Agent", "metrics-test")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || rec.Body.String() != "hello" {
		t.Fatalf("unexpected response: %d %q", rec.Code, rec.Body.String())
	}

	// The access log line is structured JSON with the expected fields.
	var line map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logBuf.Bytes()), &line); err != nil {
		t.Fatalf("decode access log %q: %v", logBuf.String(), err)
	}
	if line["msg"] != "http_request" || line["plane"] != "public" || line["method"] != "GET" ||
		line["path"] != "/v1/echo/42" || line["route"] != "/v1/echo/{id}" ||
		line["status"] != float64(201) || line["bytes"] != float64(5) ||
		line["user_agent"] != "metrics-test" || line["request_id"] == "" {
		t.Fatalf("unexpected access log fields: %v", line)
	}
	if _, ok := line["duration_ms"].(float64); !ok {
		t.Fatalf("duration_ms missing or not numeric: %v", line)
	}

	// Streaming responses keep http.Flusher through the status recorder.
	streamReq := httptest.NewRequest(http.MethodGet, "/v1/stream", nil)
	streamRec := httptest.NewRecorder()
	router.ServeHTTP(streamRec, streamReq)
	if streamRec.Code != http.StatusOK || !strings.Contains(streamRec.Body.String(), "data: two") {
		t.Fatalf("stream response broken: %d %q", streamRec.Code, streamRec.Body.String())
	}
	if !streamRec.Flushed {
		t.Fatal("expected the middleware writer to forward Flush()")
	}

	rendered := Default.Render()
	if !strings.Contains(rendered, `freetoken_http_requests_total{method="GET",plane="public",route="/v1/echo/{id}",status="201"} 1`) {
		t.Errorf("missing echo request counter:\n%s", rendered)
	}
	if !strings.Contains(rendered, `freetoken_http_requests_total{method="GET",plane="public",route="/v1/stream",status="200"} 1`) {
		t.Errorf("missing stream request counter:\n%s", rendered)
	}
	if !strings.Contains(rendered, `freetoken_http_response_bytes_total{plane="public"} 27`) {
		// 5 bytes ("hello") + 22 bytes ("data: one\n\ndata: two\n\n")
		t.Errorf("unexpected response bytes:\n%s", rendered)
	}
}
