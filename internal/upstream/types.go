// Package upstream contains protocol adapters that translate the gateway's
// OpenAI-shaped chat requests to each provider wire format.
package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/316878750/freetoken/internal/catalog"
)

// ErrUnsupported marks a request the adapter cannot translate (for example
// tools sent to a text-only adapter). The gateway maps it to HTTP 400.
var ErrUnsupported = errors.New("upstream: unsupported request feature")

// Usage is token accounting extracted from an upstream response.
//
// PromptTokens is the total prompt token count and includes CacheReadTokens and
// CacheWriteTokens (callers normalize provider payloads into this shape before
// filling Usage). CacheReadTokens are prompt tokens served from the provider's
// prompt cache; CacheWriteTokens are prompt tokens written into the cache.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
}

// PromptTokensDetails is the OpenAI nested prompt-cache breakdown.
type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

// UsagePayload is the OpenAI wire shape. CachedTokens is a subset of
// PromptTokens; DeepSeek-compatible gateways report the same number as
// prompt_cache_hit_tokens.
type UsagePayload struct {
	PromptTokens        int                  `json:"prompt_tokens"`
	CompletionTokens    int                  `json:"completion_tokens"`
	TotalTokens         int                  `json:"total_tokens"`
	PromptTokensDetails *PromptTokensDetails `json:"prompt_tokens_details,omitempty"`
	PromptCacheHit      int                  `json:"prompt_cache_hit_tokens,omitempty"`
}

// cacheRead returns the number of prompt tokens served from the prompt cache.
func (u *UsagePayload) cacheRead() int {
	if u == nil {
		return 0
	}
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
		return u.PromptTokensDetails.CachedTokens
	}
	return u.PromptCacheHit
}

// applyUsagePayload copies an OpenAI-shaped usage payload into Usage.
func applyUsagePayload(u *Usage, p *UsagePayload) {
	if u == nil || p == nil {
		return
	}
	u.PromptTokens = p.PromptTokens
	u.CompletionTokens = p.CompletionTokens
	u.TotalTokens = p.TotalTokens
	u.CacheReadTokens = p.cacheRead()
}

// HTTPError is a non-2xx response from an upstream provider.
type HTTPError struct {
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("upstream returned HTTP %d: %s", e.StatusCode, e.Body)
}

// ChatMessage is an OpenAI chat message. Content is kept raw because it may be
// a string or an array of content parts.
type ChatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	Name       string          `json:"name,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
}

// ChatRequest is the parsed subset of an OpenAI chat completion request used
// for routing and protocol translation.
type ChatRequest struct {
	Model         string          `json:"model"`
	Messages      []ChatMessage   `json:"messages"`
	Stream        bool            `json:"stream"`
	MaxTokens     *int            `json:"max_tokens,omitempty"`
	Temperature   *float64        `json:"temperature,omitempty"`
	TopP          *float64        `json:"top_p,omitempty"`
	Tools         json.RawMessage `json:"tools,omitempty"`
	ToolChoice    json.RawMessage `json:"tool_choice,omitempty"`
	Stop          json.RawMessage `json:"stop,omitempty"`
	StreamOptions json.RawMessage `json:"stream_options,omitempty"`
}

// Request is a single upstream call for one candidate model.
type Request struct {
	Provider catalog.Provider
	Model    catalog.Model
	APIKey   string
	RawBody  map[string]json.RawMessage
	Chat     ChatRequest
	Stream   bool
}

// Response is a normalized upstream response. For streaming calls, Body yields
// OpenAI-compatible SSE and Usage is filled as the body is consumed.
type Response struct {
	StatusCode    int
	ContentType   string
	Body          io.ReadCloser
	Usage         *Usage
	UpstreamModel string
}

// Adapter translates requests for one protocol family.
type Adapter interface {
	Protocol() string
	Chat(ctx context.Context, client *http.Client, req Request) (*Response, error)
}

// EmbeddingsRequest is the parsed subset of an OpenAI-compatible embeddings
// request used for routing and prompt estimation.
type EmbeddingsRequest struct {
	Model string          `json:"model"`
	Input json.RawMessage `json:"input"`
}

// EmbeddingAdapter is implemented by adapters that can translate /embeddings.
type EmbeddingAdapter interface {
	Embeddings(ctx context.Context, client *http.Client, req Request) (*Response, error)
}

// Registry maps protocol names to adapters.
type Registry map[string]Adapter

// NewRegistry returns the adapters available in this build.
func NewRegistry() Registry {
	return Registry{
		"openai":    &OpenAIAdapter{},
		"anthropic": &AnthropicAdapter{},
		"gemini":    &GeminiAdapter{},
	}
}

func applyQuirkHeaders(r *http.Request, quirks map[string]any) {
	if quirks == nil {
		return
	}
	raw, ok := quirks["headers"].(map[string]any)
	if !ok {
		return
	}
	for k, v := range raw {
		if s, ok := v.(string); ok {
			r.Header.Set(k, s)
		}
	}
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, limit))
}

func estimateTokensFromRunes(runes int) int {
	if runes <= 0 {
		return 0
	}
	return runes/4 + 1
}
