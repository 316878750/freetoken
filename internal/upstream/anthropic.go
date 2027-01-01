package upstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// AnthropicAdapter talks to the native Anthropic Messages API
// (POST {base}/v1/messages). It translates OpenAI-shaped chat requests
// (system prompts, text, images, tools, tool_calls, tool results) to the
// Anthropic wire format and converts responses and SSE streams back to the
// OpenAI shapes the gateway relays to callers.
type AnthropicAdapter struct{}

// Protocol implements Adapter.
func (a *AnthropicAdapter) Protocol() string { return "anthropic" }

const anthropicVersion = "2023-06-01"

// anthropicMessagesEndpoint appends /messages to a base URL that may or may
// not already end with /v1 (both https://api.anthropic.com and
// https://api.anthropic.com/v1 are common in the wild).
func anthropicMessagesEndpoint(base string) string {
	b := strings.TrimRight(base, "/")
	if strings.HasSuffix(b, "/v1") {
		return b + "/messages"
	}
	return b + "/v1/messages"
}

// Chat implements Adapter.
func (a *AnthropicAdapter) Chat(ctx context.Context, client *http.Client, req Request) (*Response, error) {
	body, err := buildAnthropicBody(req)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode anthropic request: %w", err)
	}

	endpoint := anthropicMessagesEndpoint(req.Provider.BaseURL)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("x-api-key", req.APIKey)
	httpReq.Header.Set("anthropic-version", anthropicVersion)
	httpReq.Header.Set("Content-Type", "application/json")
	if req.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	} else {
		httpReq.Header.Set("Accept", "application/json")
	}
	applyQuirkHeaders(httpReq, req.Model.Quirks)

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
			Body:        newAnthropicStream(resp.Body, usage, req.Model.ModelID),
			Usage:       usage,
		}, nil
	}

	defer resp.Body.Close()
	data, err := readLimited(resp.Body, 16<<20)
	if err != nil {
		return nil, err
	}
	var msg anthropicMessage
	if err := json.Unmarshal(data, &msg); err != nil {
		return nil, fmt.Errorf("decode anthropic response: %w", err)
	}
	usage := &Usage{}
	applyAnthropicUsage(usage, msg.Usage)
	completion, err := anthropicToOpenAICompletion(&msg, req.Model.ModelID, usage)
	if err != nil {
		return nil, err
	}
	return &Response{
		StatusCode:    resp.StatusCode,
		ContentType:   "application/json",
		Body:          io.NopCloser(bytes.NewReader(completion)),
		Usage:         usage,
		UpstreamModel: msg.Model,
	}, nil
}

// ---------------------------------------------------------------- request

func buildAnthropicBody(req Request) (map[string]any, error) {
	chat := req.Chat

	// Max tokens is mandatory for the Anthropic API. Callers using the newer
	// OpenAI field max_completion_tokens are honoured when max_tokens is unset.
	maxTokens := 1024
	if chat.MaxTokens != nil && *chat.MaxTokens > 0 {
		maxTokens = *chat.MaxTokens
	} else if raw, ok := req.RawBody["max_completion_tokens"]; ok {
		var v int
		if json.Unmarshal(raw, &v) == nil && v > 0 {
			maxTokens = v
		}
	}

	body := map[string]any{
		"model":      req.Model.ModelID,
		"max_tokens": maxTokens,
	}
	if req.Stream {
		body["stream"] = true
	}
	if chat.Temperature != nil {
		body["temperature"] = *chat.Temperature
	}
	if chat.TopP != nil {
		body["top_p"] = *chat.TopP
	}
	if stops := parseStop(chat.Stop); len(stops) > 0 {
		body["stop_sequences"] = stops
	}

	// System prompt: Anthropic carries it as a top-level field, not a message.
	var systemParts []string
	type anthropicMsg struct {
		role   string
		blocks []any
	}
	var messages []anthropicMsg
	appendBlocks := func(role string, blocks []any) {
		if len(blocks) == 0 {
			return
		}
		if n := len(messages); n > 0 && messages[n-1].role == role {
			messages[n-1].blocks = append(messages[n-1].blocks, blocks...)
			return
		}
		messages = append(messages, anthropicMsg{role: role, blocks: blocks})
	}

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
		case "user":
			blocks, err := anthropicBlocks(m.Content)
			if err != nil {
				return nil, err
			}
			appendBlocks("user", blocks)
		case "assistant":
			var blocks []any
			text, err := contentText(m.Content)
			if err != nil {
				return nil, err
			}
			if text != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": text})
			}
			if len(m.ToolCalls) > 0 && string(m.ToolCalls) != "null" {
				var calls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				}
				if err := json.Unmarshal(m.ToolCalls, &calls); err != nil {
					return nil, fmt.Errorf("%w: assistant tool_calls is not a valid array", ErrUnsupported)
				}
				for _, c := range calls {
					input := map[string]any{}
					if strings.TrimSpace(c.Function.Arguments) != "" {
						if err := json.Unmarshal([]byte(c.Function.Arguments), &input); err != nil {
							return nil, fmt.Errorf("%w: tool_call arguments for %s are not a JSON object", ErrUnsupported, c.Function.Name)
						}
					}
					blocks = append(blocks, map[string]any{
						"type":  "tool_use",
						"id":    c.ID,
						"name":  c.Function.Name,
						"input": input,
					})
				}
			}
			appendBlocks("assistant", blocks)
		case "tool":
			text, err := contentText(m.Content)
			if err != nil {
				return nil, err
			}
			appendBlocks("user", []any{map[string]any{
				"type":        "tool_result",
				"tool_use_id": m.ToolCallID,
				"content":     text,
			}})
		default:
			return nil, fmt.Errorf("%w: message role %q is not supported for Anthropic models", ErrUnsupported, m.Role)
		}
	}
	if len(messages) == 0 {
		return nil, fmt.Errorf("%w: at least one user or assistant message is required", ErrUnsupported)
	}
	out := make([]any, 0, len(messages))
	for _, m := range messages {
		out = append(out, map[string]any{"role": m.role, "content": m.blocks})
	}
	body["messages"] = out
	if len(systemParts) > 0 {
		body["system"] = strings.Join(systemParts, "\n\n")
	}

	// Tools: OpenAI {type:"function", function:{name, description, parameters}}
	// → Anthropic {name, description, input_schema}.
	if len(chat.Tools) > 0 && string(chat.Tools) != "null" && string(chat.Tools) != "[]" {
		var tools []struct {
			Type     string `json:"type"`
			Function struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
		}
		if err := json.Unmarshal(chat.Tools, &tools); err != nil {
			return nil, fmt.Errorf("%w: tools is not a valid array", ErrUnsupported)
		}
		outTools := make([]any, 0, len(tools))
		for _, t := range tools {
			if t.Type != "" && t.Type != "function" {
				return nil, fmt.Errorf("%w: tool type %q is not supported for Anthropic models", ErrUnsupported, t.Type)
			}
			var schema any = map[string]any{"type": "object", "properties": map[string]any{}}
			if len(t.Function.Parameters) > 0 && string(t.Function.Parameters) != "null" {
				var parsed any
				if err := json.Unmarshal(t.Function.Parameters, &parsed); err != nil {
					return nil, fmt.Errorf("%w: tool %s parameters is not valid JSON", ErrUnsupported, t.Function.Name)
				}
				schema = parsed
			}
			tool := map[string]any{
				"name":         t.Function.Name,
				"input_schema": schema,
			}
			if t.Function.Description != "" {
				tool["description"] = t.Function.Description
			}
			outTools = append(outTools, tool)
		}
		body["tools"] = outTools
		if tc := anthropicToolChoice(chat.ToolChoice); tc != nil {
			body["tool_choice"] = tc
		}
	}
	return body, nil
}

// anthropicBlocks converts OpenAI message content (a string or an array of
// content parts) into Anthropic content blocks. Images given as data URLs are
// sent as base64 sources, remote URLs as url sources.
func anthropicBlocks(raw json.RawMessage) ([]any, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s == "" {
			return nil, nil
		}
		return []any{map[string]any{"type": "text", "text": s}}, nil
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, fmt.Errorf("%w: unsupported message content", ErrUnsupported)
	}
	blocks := make([]any, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case "", "text":
			if p.Text != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": p.Text})
			}
		case "image_url":
			url := p.ImageURL.URL
			if url == "" {
				continue
			}
			if mediaType, data, ok := parseDataURL(url); ok {
				blocks = append(blocks, map[string]any{
					"type": "image",
					"source": map[string]any{
						"type":       "base64",
						"media_type": mediaType,
						"data":       data,
					},
				})
			} else {
				blocks = append(blocks, map[string]any{
					"type":   "image",
					"source": map[string]any{"type": "url", "url": url},
				})
			}
		default:
			return nil, fmt.Errorf("%w: Anthropic adapter does not support content part type %q", ErrUnsupported, p.Type)
		}
	}
	return blocks, nil
}

// parseDataURL splits a data:image/png;base64,... URL into media type and data.
func parseDataURL(u string) (mediaType, data string, ok bool) {
	if !strings.HasPrefix(u, "data:") {
		return "", "", false
	}
	rest := strings.TrimPrefix(u, "data:")
	comma := strings.IndexByte(rest, ',')
	if comma < 0 {
		return "", "", false
	}
	meta, payload := rest[:comma], rest[comma+1:]
	parts := strings.Split(meta, ";")
	if len(parts) < 2 || parts[len(parts)-1] != "base64" {
		return "", "", false
	}
	return parts[0], payload, true
}

func anthropicToolChoice(raw json.RawMessage) any {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch s {
		case "auto":
			return map[string]any{"type": "auto"}
		case "required":
			return map[string]any{"type": "any"}
		case "none":
			return map[string]any{"type": "none"}
		}
		return nil
	}
	var obj struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.Function.Name != "" {
		return map[string]any{"type": "tool", "name": obj.Function.Name}
	}
	return nil
}

// ---------------------------------------------------------------- response

type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

type anthropicBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Thinking string          `json:"thinking"`
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Input    json.RawMessage `json:"input"`
}

type anthropicMessage struct {
	ID         string           `json:"id"`
	Type       string           `json:"type"`
	Role       string           `json:"role"`
	Model      string           `json:"model"`
	Content    []anthropicBlock `json:"content"`
	StopReason string           `json:"stop_reason"`
	Usage      *anthropicUsage  `json:"usage"`
}

// applyAnthropicUsage normalizes Anthropic usage into the gateway shape. The
// Anthropic input_tokens field excludes cached prompt tokens, while the
// gateway's PromptTokens includes them (cache tokens are a subset of the
// prompt), so the three input counters are summed.
func applyAnthropicUsage(u *Usage, au *anthropicUsage) {
	if u == nil || au == nil {
		return
	}
	u.CacheReadTokens = au.CacheReadInputTokens
	u.CacheWriteTokens = au.CacheCreationInputTokens
	u.PromptTokens = au.InputTokens + au.CacheReadInputTokens + au.CacheCreationInputTokens
	u.CompletionTokens = au.OutputTokens
	u.TotalTokens = u.PromptTokens + u.CompletionTokens
}

func mapAnthropicStopReason(r string) string {
	switch r {
	case "end_turn", "stop_sequence", "pause_turn":
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	case "":
		return ""
	default:
		return "stop"
	}
}

func anthropicToOpenAICompletion(msg *anthropicMessage, modelKey string, usage *Usage) ([]byte, error) {
	var text strings.Builder
	var toolCalls []any
	for _, b := range msg.Content {
		switch b.Type {
		case "text":
			text.WriteString(b.Text)
		case "tool_use":
			args := "{}"
			if len(b.Input) > 0 && string(b.Input) != "null" {
				args = string(b.Input)
			}
			toolCalls = append(toolCalls, map[string]any{
				"id":   b.ID,
				"type": "function",
				"function": map[string]any{
					"name":      b.Name,
					"arguments": args,
				},
			})
		}
	}
	finish := mapAnthropicStopReason(msg.StopReason)
	if finish == "" {
		if len(toolCalls) > 0 {
			finish = "tool_calls"
		} else {
			finish = "stop"
		}
	}
	message := map[string]any{"role": "assistant"}
	if toolCalls != nil {
		message["content"] = nil
		if text.Len() > 0 {
			message["content"] = text.String()
		}
		message["tool_calls"] = toolCalls
	} else {
		message["content"] = text.String()
	}
	out := map[string]any{
		"id":      "chatcmpl-" + uuid.NewString(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   modelKey,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finish,
		}},
		"usage": openAIUsageMap(usage),
	}
	return json.Marshal(out)
}

// ---------------------------------------------------------------- stream

// anthropicStream converts Anthropic Messages SSE events into OpenAI
// chat.completion.chunk events followed by a terminating [DONE] marker.
type anthropicStream struct {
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

	started       bool
	blockTypes    map[int]string
	blockToolIdx  map[int]int
	nextTool      int
	finishReason  string
	finishEmitted bool
	finalized     bool
}

func newAnthropicStream(rc io.ReadCloser, usage *Usage, modelKey string) *anthropicStream {
	return &anthropicStream{
		rc:           rc,
		br:           bufio.NewReaderSize(rc, 64*1024),
		usage:        usage,
		model:        modelKey,
		id:           "chatcmpl-" + uuid.NewString(),
		created:      time.Now().Unix(),
		blockTypes:   map[int]string{},
		blockToolIdx: map[int]int{},
	}
}

func (s *anthropicStream) Read(p []byte) (int, error) {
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
		if len(line) > 0 {
			s.observe(line)
		}
		if err != nil {
			s.done = true
			if err != io.EOF {
				s.err = err
			}
			s.finalize()
		}
	}
	n := copy(p, s.buf)
	s.buf = s.buf[n:]
	return n, nil
}

func (s *anthropicStream) observe(line []byte) {
	trimmed := bytes.TrimSpace(line)
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return
	}
	payload := bytes.TrimSpace(trimmed[5:])
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return
	}
	var ev struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message struct {
			ID    string          `json:"id"`
			Model string          `json:"model"`
			Usage *anthropicUsage `json:"usage"`
		} `json:"message"`
		ContentBlock anthropicBlock `json:"content_block"`
		Delta        struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage *anthropicUsage `json:"usage"`
	}
	if json.Unmarshal(payload, &ev) != nil {
		return
	}
	switch ev.Type {
	case "message_start":
		if ev.Message.ID != "" {
			s.id = ev.Message.ID
		}
		if ev.Message.Usage != nil {
			applyAnthropicUsage(s.usage, ev.Message.Usage)
		}
		s.emitStart()
	case "content_block_start":
		s.blockTypes[ev.Index] = ev.ContentBlock.Type
		if ev.ContentBlock.Type == "tool_use" {
			idx := s.nextTool
			s.nextTool++
			s.blockToolIdx[ev.Index] = idx
			s.emitChunk(map[string]any{
				"tool_calls": []any{map[string]any{
					"index": idx,
					"id":    ev.ContentBlock.ID,
					"type":  "function",
					"function": map[string]any{
						"name":      ev.ContentBlock.Name,
						"arguments": "",
					},
				}},
			}, nil)
		} else if ev.ContentBlock.Type == "text" && ev.ContentBlock.Text != "" {
			s.emitText(ev.ContentBlock.Text)
		}
	case "content_block_delta":
		switch ev.Delta.Type {
		case "text_delta":
			if ev.Delta.Text != "" {
				s.emitText(ev.Delta.Text)
			}
		case "input_json_delta":
			if idx, ok := s.blockToolIdx[ev.Index]; ok && ev.Delta.PartialJSON != "" {
				s.emitChunk(map[string]any{
					"tool_calls": []any{map[string]any{
						"index":    idx,
						"function": map[string]any{"arguments": ev.Delta.PartialJSON},
					}},
				}, nil)
			}
		}
	case "message_delta":
		if ev.Delta.StopReason != "" {
			s.finishReason = mapAnthropicStopReason(ev.Delta.StopReason)
		}
		if ev.Usage != nil {
			if ev.Usage.OutputTokens > 0 {
				s.usage.CompletionTokens = ev.Usage.OutputTokens
			}
			if ev.Usage.InputTokens > 0 || ev.Usage.CacheReadInputTokens > 0 || ev.Usage.CacheCreationInputTokens > 0 {
				// message_delta normally only carries output_tokens, but some
				// relays resend the full usage block; trust it when present.
				applyAnthropicUsage(s.usage, ev.Usage)
			}
			s.usage.TotalTokens = s.usage.PromptTokens + s.usage.CompletionTokens
		}
	case "message_stop":
		s.finalize()
	}
}

func (s *anthropicStream) emitStart() {
	if s.started {
		return
	}
	s.started = true
	s.emitChunk(map[string]any{"role": "assistant", "content": ""}, nil)
}

func (s *anthropicStream) emitText(text string) {
	if !s.started {
		s.emitStart()
	}
	s.runes += utf8.RuneCountInString(text)
	s.emitChunk(map[string]any{"content": text}, nil)
}

// emitChunk appends one chat.completion.chunk SSE event carrying delta.
func (s *anthropicStream) emitChunk(delta map[string]any, finishReason any) {
	choice := map[string]any{"index": 0, "delta": delta, "finish_reason": finishReason}
	chunk := map[string]any{
		"id":      s.id,
		"object":  "chat.completion.chunk",
		"created": s.created,
		"model":   s.model,
		"choices": []any{choice},
	}
	raw, err := json.Marshal(chunk)
	if err != nil {
		return
	}
	s.buf = append(s.buf, []byte("data: ")...)
	s.buf = append(s.buf, raw...)
	s.buf = append(s.buf, []byte("\n\n")...)
}

// finalize emits the finish chunk, the usage chunk and [DONE] exactly once.
func (s *anthropicStream) finalize() {
	if s.finalized {
		return
	}
	s.finalized = true
	if s.usage.CompletionTokens == 0 && s.runes > 0 {
		s.usage.CompletionTokens = estimateTokensFromRunes(s.runes)
	}
	if s.usage.TotalTokens == 0 {
		s.usage.TotalTokens = s.usage.PromptTokens + s.usage.CompletionTokens
	}
	if !s.started {
		s.emitStart()
	}
	if !s.finishEmitted {
		s.finishEmitted = true
		finish := s.finishReason
		if finish == "" {
			finish = "stop"
		}
		s.emitChunk(map[string]any{}, finish)
	}
	// Final usage chunk in the OpenAI stream_options.include_usage shape.
	chunk := map[string]any{
		"id":      s.id,
		"object":  "chat.completion.chunk",
		"created": s.created,
		"model":   s.model,
		"choices": []any{},
		"usage":   openAIUsageMap(s.usage),
	}
	raw, err := json.Marshal(chunk)
	if err == nil {
		s.buf = append(s.buf, []byte("data: ")...)
		s.buf = append(s.buf, raw...)
		s.buf = append(s.buf, []byte("\n\n")...)
	}
	s.buf = append(s.buf, []byte("data: [DONE]\n\n")...)
}

func (s *anthropicStream) Close() error { return s.rc.Close() }

var _ Adapter = (*AnthropicAdapter)(nil)
