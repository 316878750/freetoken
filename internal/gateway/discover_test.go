package gateway

import (
	"encoding/json"
	"testing"
)

// TestDiscoverPrefillsCapabilitiesFromMetadata pins that OpenRouter-style
// /models metadata survives parsing and de-duplication: the console pre-fills
// tools/vision from these hints, so normalizeDiscoveredModels must not drop
// them.
func TestDiscoverPrefillsCapabilitiesFromMetadata(t *testing.T) {
	raw := []json.RawMessage{
		json.RawMessage(`{
			"id": "kimi-k3.2-flash:free",
			"supported_parameters": ["temperature", "tools", "max_tokens"],
			"architecture": {"input_modalities": ["text", "image"]},
			"pricing": {"prompt": "0", "completion": "0"}
		}`),
		// Duplicate id without metadata: the hinted entry must win.
		json.RawMessage(`{"id": "kimi-k3.2-flash:free"}`),
		// No metadata at all: tools/vision stay nil so the probe decides.
		json.RawMessage(`{"id": "plain-model"}`),
	}
	var parsed []DiscoveredModel
	for _, r := range raw {
		m, ok := parseDiscoveredModel(r, false)
		if !ok {
			t.Fatalf("parse failed for %s", r)
		}
		parsed = append(parsed, m)
	}
	out := normalizeDiscoveredModels(parsed)
	if len(out) != 2 {
		t.Fatalf("expected 2 unique models, got %d: %+v", len(out), out)
	}
	first := out[0]
	if first.Free == nil || !*first.Free {
		t.Fatalf("free hint lost: %+v", first)
	}
	if first.Tools == nil || !*first.Tools {
		t.Fatalf("tools hint lost in normalization: %+v", first)
	}
	if first.Vision == nil || !*first.Vision {
		t.Fatalf("vision hint lost in normalization: %+v", first)
	}
	if out[1].Tools != nil || out[1].Vision != nil {
		t.Fatalf("plain model must not get capability hints: %+v", out[1])
	}
}

// TestDiscoverHintsAbsentWhenMetadataMissing pins nil (unknown) rather than
// false when the upstream does not advertise capabilities: the console shows
// "tools?" and asks for a probe instead of silently disabling the feature.
func TestDiscoverHintsAbsentWhenMetadataMissing(t *testing.T) {
	tools, vision := capabilityHints(nil, nil)
	if tools != nil || vision != nil {
		t.Fatalf("expected nil hints, got tools=%v vision=%v", tools, vision)
	}
	// Supported parameters present but no "tools" entry -> nil (unknown), not false.
	t2, v2 := capabilityHints(json.RawMessage(`{"input_modalities":["text"]}`), json.RawMessage(`["temperature"]`))
	if t2 != nil || v2 != nil {
		t.Fatalf("expected nil hints for non-matching metadata, got tools=%v vision=%v", t2, v2)
	}
}
