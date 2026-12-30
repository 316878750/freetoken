package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/316878750/freetoken/internal/catalog"
)

func TestOpenAIAdapterStreamPassThroughAndUsage(t *testing.T) {
	var gotAuth, gotModel string
	var gotStream bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel, _ = body["model"].(string)
		gotStream, _ = body["stream"].(bool)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"x\",\"choices\":[{\"delta\":{\"content\":\"Hel\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"x\",\"choices\":[{\"delta\":{\"content\":\"lo\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"x\",\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7,\"prompt_tokens_details\":{\"cached_tokens\":3}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	adapter := &OpenAIAdapter{}
	resp, err := adapter.Chat(context.Background(), srv.Client(), Request{
		Provider: catalog.Provider{Protocol: "openai", BaseURL: srv.URL + "/v1"},
		Model:    catalog.Model{ProviderID: "groq", ModelKey: "llama-test"},
		APIKey:   "gsk_test",
		RawBody:  map[string]json.RawMessage{"messages": json.RawMessage(`[{"role":"user","content":"hi"}]`)},
		Stream:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	if gotAuth != "Bearer gsk_test" {
		t.Fatalf("authorization header = %q", gotAuth)
	}
	if gotModel != "llama-test" || !gotStream {
		t.Fatalf("model=%q stream=%v", gotModel, gotStream)
	}
	if !strings.Contains(string(data), `"content":"Hel"`) || !strings.Contains(string(data), "[DONE]") {
		t.Fatalf("stream was not passed through: %s", data)
	}
	if resp.Usage.PromptTokens != 5 || resp.Usage.CompletionTokens != 2 || resp.Usage.TotalTokens != 7 {
		t.Fatalf("usage not captured: %+v", resp.Usage)
	}
	if resp.Usage.CacheReadTokens != 3 {
		t.Fatalf("cache read tokens not captured: %+v", resp.Usage)
	}
}

func TestOpenAIAdapterNonStreamAndHTTPError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/ok/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"chatcmpl-1","model":"llama-test","choices":[{"index":0,"message":{"role":"assistant","content":"hello"}}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4,"prompt_tokens_details":{"cached_tokens":2}}}`)
	})
	mux.HandleFunc("/bad/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"rate limited"}}`, http.StatusTooManyRequests)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	adapter := &OpenAIAdapter{}
	resp, err := adapter.Chat(context.Background(), srv.Client(), Request{
		Provider: catalog.Provider{BaseURL: srv.URL + "/ok"},
		Model:    catalog.Model{ModelKey: "llama-test"},
		APIKey:   "k",
		RawBody:  map[string]json.RawMessage{"messages": json.RawMessage(`[]`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(body), `"content":"hello"`) {
		t.Fatalf("unexpected body %s", body)
	}
	if resp.Usage.TotalTokens != 4 || resp.UpstreamModel != "llama-test" {
		t.Fatalf("unexpected response meta: %+v", resp)
	}
	if resp.Usage.CacheReadTokens != 2 {
		t.Fatalf("cache read tokens not captured (non-stream): %+v", resp.Usage)
	}

	_, err = adapter.Chat(context.Background(), srv.Client(), Request{
		Provider: catalog.Provider{BaseURL: srv.URL + "/bad"},
		Model:    catalog.Model{ModelKey: "llama-test"},
		APIKey:   "k",
		RawBody:  map[string]json.RawMessage{"messages": json.RawMessage(`[]`)},
	})
	var he *HTTPError
	if !errors.As(err, &he) || he.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected HTTPError 429, got %v", err)
	}
}

func TestGeminiAdapterStreamConversion(t *testing.T) {
	var gotKey, gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("x-goog-api-key")
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, ok := body["systemInstruction"]; !ok {
			t.Errorf("systemInstruction missing: %v", body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"Hel\"}],\"role\":\"model\"}}],\"modelVersion\":\"gemini-2.5-flash\"}\n\n")
		_, _ = io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"lo\"}],\"role\":\"model\"},\"finishReason\":\"STOP\"}],\"usageMetadata\":{\"promptTokenCount\":4,\"candidatesTokenCount\":2,\"totalTokenCount\":6,\"cachedContentTokenCount\":3}}\n\n")
	}))
	defer srv.Close()

	temp := 0.2
	maxTok := 64
	adapter := &GeminiAdapter{}
	resp, err := adapter.Chat(context.Background(), srv.Client(), Request{
		Provider: catalog.Provider{Protocol: "gemini", BaseURL: srv.URL + "/v1beta"},
		Model:    catalog.Model{ProviderID: "gemini", ModelKey: "gemini-2.5-flash"},
		APIKey:   "AIza-test",
		Chat: ChatRequest{
			Messages: []ChatMessage{
				{Role: "system", Content: json.RawMessage(`"be brief"`)},
				{Role: "user", Content: json.RawMessage(`"hi"`)},
			},
			Temperature: &temp,
			MaxTokens:   &maxTok,
		},
		Stream: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	out := string(data)

	if gotKey != "AIza-test" {
		t.Fatalf("x-goog-api-key = %q", gotKey)
	}
	if gotPath != "/v1beta/models/gemini-2.5-flash:streamGenerateContent" || gotQuery != "alt=sse" {
		t.Fatalf("unexpected upstream url path=%q query=%q", gotPath, gotQuery)
	}
	if !strings.Contains(out, `"content":"Hel"`) || !strings.Contains(out, `"content":"lo"`) {
		t.Fatalf("converted stream missing content: %s", out)
	}
	if !strings.Contains(out, `"finish_reason":"stop"`) {
		t.Fatalf("finish_reason not mapped: %s", out)
	}
	if !strings.Contains(out, "data: [DONE]") {
		t.Fatalf("missing DONE marker: %s", out)
	}
	if !strings.Contains(out, `"object":"chat.completion.chunk"`) {
		t.Fatalf("not OpenAI chunk shape: %s", out)
	}
	if resp.Usage.PromptTokens != 4 || resp.Usage.CompletionTokens != 2 || resp.Usage.TotalTokens != 6 {
		t.Fatalf("usage not captured: %+v", resp.Usage)
	}
	if resp.Usage.CacheReadTokens != 3 {
		t.Fatalf("gemini cache read tokens not captured: %+v", resp.Usage)
	}
	if !strings.Contains(out, `"prompt_tokens_details":{"cached_tokens":3}`) {
		t.Fatalf("gemini stream usage missing cache details: %s", out)
	}
}

func TestGeminiAdapterRejectsTools(t *testing.T) {
	adapter := &GeminiAdapter{}
	_, err := adapter.Chat(context.Background(), http.DefaultClient, Request{
		Provider: catalog.Provider{Protocol: "gemini", BaseURL: "https://example.invalid/v1beta"},
		Model:    catalog.Model{ModelKey: "gemini-2.5-flash"},
		APIKey:   "k",
		Chat: ChatRequest{
			Messages: []ChatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
			Tools:    json.RawMessage(`[{"type":"function","function":{"name":"f"}}]`),
		},
	})
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported, got %v", err)
	}
}
