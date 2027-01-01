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
	"unicode/utf8"

	"github.com/316878750/freetoken/internal/catalog"
)

// OpenAIAdapter handles every OpenAI-compatible provider (Groq, Cerebras,
// OpenRouter, Mistral, NVIDIA NIM, GitHub Models, Hugging Face, SambaNova,
// Z.ai, ...). Requests are forwarded as-is apart from the model ID, so
// provider-specific fields (tools, response_format, reasoning, ...) survive.
type OpenAIAdapter struct{}

// Protocol implements Adapter.
func (a *OpenAIAdapter) Protocol() string { return "openai" }

// Chat implements Adapter.
func (a *OpenAIAdapter) Chat(ctx context.Context, client *http.Client, req Request) (*Response, error) {
	body := make(map[string]any, len(req.RawBody)+2)
	for k, v := range req.RawBody {
		var val any
		if err := json.Unmarshal(v, &val); err != nil {
			return nil, fmt.Errorf("%w: field %s is not valid JSON", ErrUnsupported, k)
		}
		body[k] = val
	}
	body["model"] = req.Model.ModelID
	body["stream"] = req.Stream

	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode upstream request: %w", err)
	}

	endpoint := strings.TrimRight(req.Provider.BaseURL, "/") + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+req.APIKey)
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
			Body:        newOpenAIStream(resp.Body, usage),
			Usage:       usage,
		}, nil
	}

	defer resp.Body.Close()
	data, err := readLimited(resp.Body, 16<<20)
	if err != nil {
		return nil, err
	}
	usage := &Usage{}
	var parsed struct {
		Model string        `json:"model"`
		Usage *UsagePayload `json:"usage"`
	}
	if err := json.Unmarshal(data, &parsed); err == nil {
		applyUsagePayload(usage, parsed.Usage)
	}
	return &Response{
		StatusCode:    resp.StatusCode,
		ContentType:   "application/json",
		Body:          io.NopCloser(bytes.NewReader(data)),
		Usage:         usage,
		UpstreamModel: parsed.Model,
	}, nil
}

// Embeddings implements EmbeddingAdapter by forwarding to /embeddings. The
// request body is forwarded as-is apart from the model ID; the response usage
// (prompt_tokens / total_tokens) is parsed for billing.
func (a *OpenAIAdapter) Embeddings(ctx context.Context, client *http.Client, req Request) (*Response, error) {
	body := make(map[string]any, len(req.RawBody)+1)
	for k, v := range req.RawBody {
		var val any
		if err := json.Unmarshal(v, &val); err != nil {
			return nil, fmt.Errorf("%w: field %s is not valid JSON", ErrUnsupported, k)
		}
		body[k] = val
	}
	body["model"] = req.Model.ModelID
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("encode upstream request: %w", err)
	}
	endpoint := strings.TrimRight(req.Provider.BaseURL, "/") + "/embeddings"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+req.APIKey)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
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
	defer resp.Body.Close()
	data, err := readLimited(resp.Body, 32<<20)
	if err != nil {
		return nil, err
	}
	usage := &Usage{}
	var parsed struct {
		Model string        `json:"model"`
		Usage *UsagePayload `json:"usage"`
	}
	if err := json.Unmarshal(data, &parsed); err == nil {
		applyUsagePayload(usage, parsed.Usage)
	}
	return &Response{
		StatusCode:    resp.StatusCode,
		ContentType:   "application/json",
		Body:          io.NopCloser(bytes.NewReader(data)),
		Usage:         usage,
		UpstreamModel: parsed.Model,
	}, nil
}

// openAIStream passes SSE through unchanged while observing usage and content
// so the gateway can account for tokens even when a provider omits usage.
type openAIStream struct {
	rc      io.ReadCloser
	br      *bufio.Reader
	buf     []byte
	usage   *Usage
	runes   int
	done    bool
	pending error
}

func newOpenAIStream(rc io.ReadCloser, usage *Usage) *openAIStream {
	return &openAIStream{rc: rc, br: bufio.NewReaderSize(rc, 64*1024), usage: usage}
}

func (s *openAIStream) Read(p []byte) (int, error) {
	for len(s.buf) == 0 {
		if s.done {
			if s.pending != nil {
				err := s.pending
				s.pending = nil
				if err == io.EOF {
					return 0, io.EOF
				}
				return 0, err
			}
			return 0, io.EOF
		}
		line, err := s.br.ReadBytes('\n')
		if len(line) > 0 {
			s.observe(line)
			s.buf = s.normalizeLine(s.buf[:0], line)
		}
		if err != nil {
			s.done = true
			s.pending = err
			if s.usage.CompletionTokens == 0 && s.runes > 0 {
				s.usage.CompletionTokens = estimateTokensFromRunes(s.runes)
				s.usage.TotalTokens = s.usage.PromptTokens + s.usage.CompletionTokens
			}
		}
	}
	n := copy(p, s.buf)
	s.buf = s.buf[n:]
	return n, nil
}

// normalizeLine re-frames one upstream SSE line so the relayed stream always
// uses canonical framing: every `data:` line becomes its own event terminated
// by a blank line. Some relays omit the blank line between events, which makes
// spec-compliant clients (per the SSE spec consecutive data lines are one
// event joined with \n) see a single event with two JSON payloads and fail
// with "malformed server-sent event JSON". Blank lines and standalone
// keep-alive comments are dropped; event/id/retry fields are kept so they
// still attach to the following data line.
func (s *openAIStream) normalizeLine(dst, line []byte) []byte {
	trimmed := bytes.TrimRight(line, "\r\n")
	if len(trimmed) == 0 || trimmed[0] == ':' {
		return dst
	}
	dst = append(dst, trimmed...)
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		dst = append(dst, '\n', '\n')
	} else {
		dst = append(dst, '\n')
	}
	return dst
}

func (s *openAIStream) observe(line []byte) {
	trimmed := bytes.TrimSpace(line)
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return
	}
	payload := bytes.TrimSpace(trimmed[5:])
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return
	}
	var chunk struct {
		Usage   *UsagePayload `json:"usage"`
		Choices []struct {
			Delta struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(payload, &chunk); err != nil {
		return
	}
	if chunk.Usage != nil && (chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0) {
		applyUsagePayload(s.usage, chunk.Usage)
	}
	for _, c := range chunk.Choices {
		s.runes += utf8.RuneCountInString(c.Delta.Content) + utf8.RuneCountInString(c.Delta.ReasoningContent)
	}
}

func (s *openAIStream) Close() error { return s.rc.Close() }

var _ Adapter = (*OpenAIAdapter)(nil)
var _ EmbeddingAdapter = (*OpenAIAdapter)(nil)
var _ = catalog.Model{}
