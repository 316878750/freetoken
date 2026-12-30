package upstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// GeminiAdapter talks to Google's native generateContent API. In this build it
// translates text-only chat; tools and image parts are rejected with
// ErrUnsupported so the router can avoid them via model capabilities.
type GeminiAdapter struct{}

// Protocol implements Adapter.
func (a *GeminiAdapter) Protocol() string { return "gemini" }

// Chat implements Adapter.
func (a *GeminiAdapter) Chat(ctx context.Context, client *http.Client, req Request) (*Response, error) {
	body, err := buildGeminiBody(req.Chat)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode gemini request: %w", err)
	}

	action := ":generateContent"
	if req.Stream {
		action = ":streamGenerateContent"
	}
	endpoint := strings.TrimRight(req.Provider.BaseURL, "/") + "/models/" + url.PathEscape(req.Model.ModelKey) + action
	if req.Stream {
		endpoint += "?alt=sse"
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", req.APIKey)
	if req.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	} else {
		httpReq.Header.Set("Accept", "application/json")
	}

	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := readLimited(resp.Body, 4096)
		_ = resp.Body.Close()
		return nil, &HTTPError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(b))}
	}

	if req.Stream {
		usage := &Usage{}
		return &Response{
			StatusCode:  resp.StatusCode,
			ContentType: "text/event-stream",
			Body:        newGeminiStream(resp.Body, usage, req.Model.ModelKey),
			Usage:       usage,
		}, nil
	}

	defer resp.Body.Close()
	data, err := readLimited(resp.Body, 16<<20)
	if err != nil {
		return nil, err
	}
	var gr geminiResponse
	if err := json.Unmarshal(data, &gr); err != nil {
		return nil, fmt.Errorf("decode gemini response: %w", err)
	}
	usage := &Usage{}
	applyGeminiUsage(usage, gr.UsageMetadata)
	completion, err := geminiToOpenAICompletion(&gr, req.Model.ModelKey, usage)
	if err != nil {
		return nil, err
	}
	return &Response{
		StatusCode:    resp.StatusCode,
		ContentType:   "application/json",
		Body:          io.NopCloser(bytes.NewReader(completion)),
		Usage:         usage,
		UpstreamModel: gr.ModelVersion,
	}, nil
}

func buildGeminiBody(chat ChatRequest) (map[string]any, error) {
	if len(chat.Tools) > 0 && string(chat.Tools) != "null" {
		return nil, fmt.Errorf("%w: tools are not supported for Gemini models in this build", ErrUnsupported)
	}
	var systemParts []string
	contents := make([]any, 0, len(chat.Messages))
	for _, m := range chat.Messages {
		switch m.Role {
		case "system", "developer":
			text, err := contentText(m.Content)
			if err != nil {
				return nil, err
			}
			if text != "" {
				systemParts = append(systemParts, text)
			}
		case "user", "assistant":
			if m.Role == "assistant" && len(m.ToolCalls) > 0 && string(m.ToolCalls) != "null" {
				return nil, fmt.Errorf("%w: assistant tool_calls are not supported for Gemini models in this build", ErrUnsupported)
			}
			text, err := contentText(m.Content)
			if err != nil {
				return nil, err
			}
			role := "user"
			if m.Role == "assistant" {
				role = "model"
			}
			contents = append(contents, map[string]any{
				"role":  role,
				"parts": []any{map[string]any{"text": text}},
			})
		default:
			return nil, fmt.Errorf("%w: message role %q is not supported for Gemini models in this build", ErrUnsupported, m.Role)
		}
	}
	if len(contents) == 0 {
		return nil, fmt.Errorf("%w: at least one user or assistant message is required", ErrUnsupported)
	}

	body := map[string]any{"contents": contents}
	if len(systemParts) > 0 {
		body["systemInstruction"] = map[string]any{
			"parts": []any{map[string]any{"text": strings.Join(systemParts, "\n\n")}},
		}
	}
	gen := map[string]any{}
	if chat.Temperature != nil {
		gen["temperature"] = *chat.Temperature
	}
	if chat.TopP != nil {
		gen["topP"] = *chat.TopP
	}
	if chat.MaxTokens != nil {
		gen["maxOutputTokens"] = *chat.MaxTokens
	}
	if stops := parseStop(chat.Stop); len(stops) > 0 {
		gen["stopSequences"] = stops
	}
	if len(gen) > 0 {
		body["generationConfig"] = gen
	}
	return body, nil
}

func parseStop(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil && one != "" {
		return []string{one}
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		return many
	}
	return nil
}

func contentText(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parts); err == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "" || p.Type == "text" {
				b.WriteString(p.Text)
				continue
			}
			return "", fmt.Errorf("%w: gemini adapter only supports text content (got %s)", ErrUnsupported, p.Type)
		}
		return b.String(), nil
	}
	return "", fmt.Errorf("%w: unsupported message content", ErrUnsupported)
}

type geminiUsage struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	CandidatesTokenCount    int `json:"candidatesTokenCount"`
	TotalTokenCount         int `json:"totalTokenCount"`
	CachedContentTokenCount int `json:"cachedContentTokenCount"`
}

type geminiResponse struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
			Role string `json:"role"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	UsageMetadata *geminiUsage `json:"usageMetadata"`
	ModelVersion  string       `json:"modelVersion"`
}

func applyGeminiUsage(u *Usage, m *geminiUsage) {
	if m == nil {
		return
	}
	u.PromptTokens = m.PromptTokenCount
	u.CompletionTokens = m.CandidatesTokenCount
	u.TotalTokens = m.TotalTokenCount
	u.CacheReadTokens = m.CachedContentTokenCount
	if u.TotalTokens == 0 {
		u.TotalTokens = u.PromptTokens + u.CompletionTokens
	}
}

// openAIUsageMap renders Usage in the OpenAI wire shape, including the
// prompt_tokens_details.cached_tokens breakdown when cache reads were reported.
func openAIUsageMap(u *Usage) map[string]any {
	m := map[string]any{
		"prompt_tokens":     u.PromptTokens,
		"completion_tokens": u.CompletionTokens,
		"total_tokens":      u.TotalTokens,
	}
	if u.CacheReadTokens > 0 {
		m["prompt_tokens_details"] = map[string]any{"cached_tokens": u.CacheReadTokens}
	}
	return m
}

func mapFinishReason(r string) string {
	switch r {
	case "":
		return ""
	case "MAX_TOKENS":
		return "length"
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII":
		return "content_filter"
	default:
		return "stop"
	}
}

func geminiToOpenAICompletion(gr *geminiResponse, modelKey string, usage *Usage) ([]byte, error) {
	var text strings.Builder
	finish := "stop"
	for _, c := range gr.Candidates {
		for _, p := range c.Content.Parts {
			text.WriteString(p.Text)
		}
		if c.FinishReason != "" {
			finish = mapFinishReason(c.FinishReason)
		}
	}
	out := map[string]any{
		"id":      "chatcmpl-" + uuid.NewString(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   modelKey,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": text.String()},
			"finish_reason": finish,
		}},
		"usage": openAIUsageMap(usage),
	}
	return json.Marshal(out)
}

// geminiStream converts Gemini SSE events into OpenAI chat.completion.chunk
// events followed by a terminating [DONE] marker.
type geminiStream struct {
	rc      io.ReadCloser
	br      *bufio.Reader
	buf     []byte
	usage   *Usage
	model   string
	id      string
	created int64
	runes   int
	done    bool
	err     error
}

func newGeminiStream(rc io.ReadCloser, usage *Usage, modelKey string) *geminiStream {
	return &geminiStream{
		rc:      rc,
		br:      bufio.NewReaderSize(rc, 64*1024),
		usage:   usage,
		model:   modelKey,
		id:      "chatcmpl-" + uuid.NewString(),
		created: time.Now().Unix(),
	}
}

func (s *geminiStream) Read(p []byte) (int, error) {
	for len(s.buf) == 0 {
		if s.done {
			if s.err != nil {
				err := s.err
				s.err = nil
				return 0, err
			}
			return 0, io.EOF
		}
		line, err := s.br.ReadBytes('\n')
		if err != nil {
			s.done = true
			if err != io.EOF {
				s.err = err
			}
			if s.usage.CompletionTokens == 0 && s.runes > 0 {
				s.usage.CompletionTokens = estimateTokensFromRunes(s.runes)
				s.usage.TotalTokens = s.usage.PromptTokens + s.usage.CompletionTokens
			}
			s.buf = append(s.buf, []byte("data: [DONE]\n\n")...)
			break
		}
		trimmed := bytes.TrimSpace(line)
		if !bytes.HasPrefix(trimmed, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(trimmed[5:])
		if len(payload) == 0 {
			continue
		}
		var gr geminiResponse
		if json.Unmarshal(payload, &gr) != nil {
			continue
		}
		s.appendChunk(&gr)
	}
	n := copy(p, s.buf)
	s.buf = s.buf[n:]
	return n, nil
}

func (s *geminiStream) appendChunk(gr *geminiResponse) {
	var text strings.Builder
	finish := ""
	for _, c := range gr.Candidates {
		for _, p := range c.Content.Parts {
			text.WriteString(p.Text)
		}
		if c.FinishReason != "" {
			finish = mapFinishReason(c.FinishReason)
		}
	}
	if gr.UsageMetadata != nil {
		applyGeminiUsage(s.usage, gr.UsageMetadata)
	}
	delta := map[string]any{}
	if text.Len() > 0 {
		delta["content"] = text.String()
		s.runes += utf8.RuneCountInString(text.String())
	}
	choice := map[string]any{"index": 0, "delta": delta, "finish_reason": nil}
	if finish != "" {
		choice["finish_reason"] = finish
	}
	chunk := map[string]any{
		"id":      s.id,
		"object":  "chat.completion.chunk",
		"created": s.created,
		"model":   s.model,
		"choices": []any{choice},
	}
	if gr.UsageMetadata != nil {
		chunk["usage"] = openAIUsageMap(s.usage)
	}
	raw, err := json.Marshal(chunk)
	if err != nil {
		return
	}
	s.buf = append(s.buf, []byte("data: ")...)
	s.buf = append(s.buf, raw...)
	s.buf = append(s.buf, []byte("\n\n")...)
}

func (s *geminiStream) Close() error { return s.rc.Close() }

var _ Adapter = (*GeminiAdapter)(nil)
