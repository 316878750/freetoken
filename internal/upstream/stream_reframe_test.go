package upstream

import (
	"io"
	"strings"
	"testing"
)

// TestOpenAIStreamReframesMissingBlankLines pins the SSE re-framing behavior:
// upstream relays that omit the blank line between events must not leak the
// malformed framing to callers. Per the SSE spec consecutive data lines are
// one event joined with \n, so `data:{e1}\ndata:{e2}\n\n` parses as a single
// event with two JSON payloads and spec-compliant clients reject it.
func TestOpenAIStreamReframesMissingBlankLines(t *testing.T) {
	usage := &Usage{}
	raw := "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n" +
		": keep-alive\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"b\"}}]}\n" + // missing blank line before
		"data: [DONE]\n" // and no trailing newline
	s := newOpenAIStream(io.NopCloser(strings.NewReader(raw)), usage)

	out, err := io.ReadAll(s)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	got := string(out)

	// Every data payload must sit in its own blank-line-delimited event.
	events := strings.Split(strings.TrimSuffix(got, "\n\n"), "\n\n")
	want := []string{
		`data: {"choices":[{"delta":{"role":"assistant"}}]}`,
		`data: {"choices":[{"delta":{"content":"a"}}]}`,
		`data: {"choices":[{"delta":{"content":"b"}}]}`,
		`data: [DONE]`,
	}
	if len(events) != len(want) {
		t.Fatalf("got %d events, want %d; stream:\n%s", len(events), len(want), got)
	}
	for i, e := range events {
		if e != want[i] {
			t.Fatalf("event %d = %q, want %q", i, e, want[i])
		}
	}
	// Usage accounting must survive the re-framing (estimated from content).
	if usage.CompletionTokens == 0 {
		t.Fatalf("usage not estimated: %+v", usage)
	}
}

// TestOpenAIStreamCanonicalInputUnchanged makes sure re-framing is a no-op for
// already-canonical upstream streams (no duplicate blank lines introduced).
func TestOpenAIStreamCanonicalInputUnchanged(t *testing.T) {
	usage := &Usage{}
	raw := "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"content\":\"y\"}}]}\n\n" +
		"data: [DONE]\n\n"
	s := newOpenAIStream(io.NopCloser(strings.NewReader(raw)), usage)
	out, err := io.ReadAll(s)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(out) != raw {
		t.Fatalf("canonical stream changed:\n got %q\nwant %q", out, raw)
	}
}
