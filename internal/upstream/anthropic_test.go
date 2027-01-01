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

func TestAnthropicAdapterNonStreamTranslation(t *testing.T) {
	var gotPath, gotKey, gotVersion string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("x-api-key")
		gotVersion = r.Header.Get("anthropic-version")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-20250514",
			"content":[
				{"type":"text","text":"Let me check."},
				{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"Paris"}}
			],
			"stop_reason":"tool_use",
			"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":3,"cache_creation_input_tokens":2}
		}`)
	}))
	defer srv.Close()

	maxTok := 512
	temp := 0.2
	adapter := &AnthropicAdapter{}
	resp, err := adapter.Chat(context.Background(), srv.Client(), Request{
		Provider: catalog.Provider{Protocol: "anthropic", BaseURL: srv.URL},
		Model:    catalog.Model{ProviderID: "anthropic", ModelID: "claude-sonnet-4-20250514"},
		APIKey:   "sk-ant-test",
		RawBody:  map[string]json.RawMessage{},
		Chat: ChatRequest{
			Messages: []ChatMessage{
				{Role: "system", Content: json.RawMessage(`"be brief"`)},
				{Role: "user", Content: json.RawMessage(`"weather in paris?"`)},
				{Role: "assistant", Content: json.RawMessage(`null`), ToolCalls: json.RawMessage(`[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Paris\"}"}}]`)},
				{Role: "tool", ToolCallID: "call_1", Content: json.RawMessage(`"sunny"`)},
			},
			MaxTokens:   &maxTok,
			Temperature: &temp,
			Tools:       json.RawMessage(`[{"type":"function","function":{"name":"get_weather","description":"weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]`),
			ToolChoice:  json.RawMessage(`"auto"`),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if gotPath != "/v1/messages" {
		t.Fatalf("path = %q, want /v1/messages", gotPath)
	}
	if gotKey != "sk-ant-test" || gotVersion != anthropicVersion {
		t.Fatalf("headers: key=%q version=%q", gotKey, gotVersion)
	}
	if gotBody["model"] != "claude-sonnet-4-20250514" || gotBody["max_tokens"].(float64) != 512 {
		t.Fatalf("model/max_tokens wrong: %v", gotBody)
	}
	if gotBody["system"] != "be brief" {
		t.Fatalf("system not hoisted: %v", gotBody["system"])
	}
	msgs, _ := gotBody["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("expected 3 anthropic messages (user, assistant, tool_result user), got %d: %v", len(msgs), gotBody["messages"])
	}
	// assistant tool_use block
	assistant := msgs[1].(map[string]any)
	blocks := assistant["content"].([]any)
	if len(blocks) != 1 || blocks[0].(map[string]any)["type"] != "tool_use" {
		t.Fatalf("assistant tool_use not translated: %v", blocks)
	}
	input := blocks[0].(map[string]any)["input"].(map[string]any)
	if input["city"] != "Paris" {
		t.Fatalf("tool_use input wrong: %v", input)
	}
	// tool result message
	toolMsg := msgs[2].(map[string]any)
	if toolMsg["role"] != "user" {
		t.Fatalf("tool result must be a user message: %v", toolMsg)
	}
	tr := toolMsg["content"].([]any)[0].(map[string]any)
	if tr["type"] != "tool_result" || tr["tool_use_id"] != "call_1" {
		t.Fatalf("tool_result wrong: %v", tr)
	}
	// tools translation
	tools, _ := gotBody["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools missing: %v", gotBody["tools"])
	}
	tool := tools[0].(map[string]any)
	if tool["name"] != "get_weather" || tool["input_schema"] == nil {
		t.Fatalf("tool translation wrong: %v", tool)
	}
	if tc, _ := gotBody["tool_choice"].(map[string]any); tc["type"] != "auto" {
		t.Fatalf("tool_choice wrong: %v", gotBody["tool_choice"])
	}

	// response conversion
	var out struct {
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Role      string `json:"role"`
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			TotalTokens      int `json:"total_tokens"`
			PromptDetails    struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("response is not OpenAI JSON: %v: %s", err, data)
	}
	if out.Object != "chat.completion" || out.Model != "claude-sonnet-4-20250514" {
		t.Fatalf("unexpected object/model: %s", data)
	}
	if out.Choices[0].Message.Content != "Let me check." || out.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("unexpected choice: %s", data)
	}
	if len(out.Choices[0].Message.ToolCalls) != 1 || out.Choices[0].Message.ToolCalls[0].Function.Name != "get_weather" ||
		out.Choices[0].Message.ToolCalls[0].Function.Arguments != `{"city":"Paris"}` {
		t.Fatalf("tool_calls not translated: %s", data)
	}
	// input_tokens excludes cached tokens: prompt = 10 + 3 + 2 = 15
	if resp.Usage.PromptTokens != 15 || resp.Usage.CompletionTokens != 5 || resp.Usage.TotalTokens != 20 {
		t.Fatalf("usage wrong: %+v", resp.Usage)
	}
	if resp.Usage.CacheReadTokens != 3 || resp.Usage.CacheWriteTokens != 2 {
		t.Fatalf("cache usage wrong: %+v", resp.Usage)
	}
	if out.Usage.PromptTokens != 15 || out.Usage.PromptDetails.CachedTokens != 3 {
		t.Fatalf("wire usage wrong: %s", data)
	}
}

func TestAnthropicAdapterStreamConversion(t *testing.T) {
	var gotPath string
	var gotStream bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotStream, _ = body["stream"].(bool)
		w.Header().Set("Content-Type", "text/event-stream")
		events := []string{
			`event: message_start
data: {"type":"message_start","message":{"id":"msg_9","type":"message","role":"assistant","model":"claude-test","content":[],"usage":{"input_tokens":6,"output_tokens":0,"cache_read_input_tokens":4}}}`,
			`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}`,
			`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}`,
			`event: content_block_stop
data: {"type":"content_block_stop","index":0}`,
			`event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_2","name":"lookup","input":{}}}`,
			`event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"q\":"}}`,
			`event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"x\"}"}}`,
			`event: content_block_stop
data: {"type":"content_block_stop","index":1}`,
			`event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`,
			`event: message_stop
data: {"type":"message_stop"}`,
		}
		for _, ev := range events {
			_, _ = io.WriteString(w, ev+"\n\n")
		}
	}))
	defer srv.Close()

	adapter := &AnthropicAdapter{}
	resp, err := adapter.Chat(context.Background(), srv.Client(), Request{
		Provider: catalog.Provider{Protocol: "anthropic", BaseURL: srv.URL + "/v1"},
		Model:    catalog.Model{ProviderID: "anthropic", ModelID: "claude-test"},
		APIKey:   "sk-ant-test",
		RawBody:  map[string]json.RawMessage{},
		Chat: ChatRequest{
			Messages: []ChatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		},
		Stream: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	out := string(data)

	if gotPath != "/v1/messages" || !gotStream {
		t.Fatalf("path=%q stream=%v", gotPath, gotStream)
	}
	if !strings.Contains(out, `"content":"Hel"`) || !strings.Contains(out, `"content":"lo"`) {
		t.Fatalf("text deltas missing: %s", out)
	}
	if !strings.Contains(out, `"name":"lookup"`) || !strings.Contains(out, `"arguments":"{\"q\":"`) {
		t.Fatalf("tool call deltas missing: %s", out)
	}
	if !strings.Contains(out, `"finish_reason":"tool_calls"`) {
		t.Fatalf("finish_reason not mapped: %s", out)
	}
	if !strings.Contains(out, `"object":"chat.completion.chunk"`) {
		t.Fatalf("not OpenAI chunk shape: %s", out)
	}
	if !strings.Contains(out, `"prompt_tokens":10`) || !strings.Contains(out, `"cached_tokens":4`) {
		t.Fatalf("usage chunk wrong (prompt = input 6 + cache read 4): %s", out)
	}
	if !strings.Contains(out, "data: [DONE]") {
		t.Fatalf("missing DONE marker: %s", out)
	}
	if strings.Count(out, `"finish_reason":"tool_calls"`) != 1 {
		t.Fatalf("finish chunk must be emitted exactly once: %s", out)
	}
	if resp.Usage.PromptTokens != 10 || resp.Usage.CompletionTokens != 9 || resp.Usage.CacheReadTokens != 4 {
		t.Fatalf("usage not captured: %+v", resp.Usage)
	}
}

func TestAnthropicAdapterRejectsUnsupportedRole(t *testing.T) {
	adapter := &AnthropicAdapter{}
	_, err := adapter.Chat(context.Background(), http.DefaultClient, Request{
		Provider: catalog.Provider{Protocol: "anthropic", BaseURL: "https://example.invalid"},
		Model:    catalog.Model{ModelID: "claude-test"},
		APIKey:   "k",
		Chat: ChatRequest{
			Messages: []ChatMessage{{Role: "function", Content: json.RawMessage(`"x"`)}},
		},
	})
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported, got %v", err)
	}
}

func TestAnthropicAdapterImageTranslation(t *testing.T) {
	blocks, err := anthropicBlocks(json.RawMessage(`[{"type":"text","text":"what is this"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},{"type":"image_url","image_url":{"url":"https://example.com/a.jpg"}}]`))
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 3 {
		t.Fatalf("expected 3 blocks, got %d", len(blocks))
	}
	img := blocks[1].(map[string]any)["source"].(map[string]any)
	if img["type"] != "base64" || img["media_type"] != "image/png" || img["data"] != "AAAA" {
		t.Fatalf("data URL image wrong: %v", img)
	}
	remote := blocks[2].(map[string]any)["source"].(map[string]any)
	if remote["type"] != "url" || remote["url"] != "https://example.com/a.jpg" {
		t.Fatalf("remote image wrong: %v", remote)
	}
}
