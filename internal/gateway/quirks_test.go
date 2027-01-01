package gateway

import (
	"encoding/json"
	"testing"

	"github.com/316878750/freetoken/internal/upstream"
)

// TestKeyMatchesModel pins the model_filter matching rules: empty serves all,
// exact match, prefix match with `*`, case-insensitive, multi-entry.
func TestKeyMatchesModel(t *testing.T) {
	cases := []struct {
		filter string
		model  string
		want   bool
	}{
		{"", "anything", true},
		{"   ", "anything", true},
		{"kimi-k3.2-flash", "kimi-k3.2-flash", true},
		{"kimi-k3.2-flash", "kimi-k3.2-pro", false},
		{"kimi-*", "kimi-k3.2-flash", true},
		{"kimi-*", "gpt-4o", false},
		{"kimi-k3.2-flash, kimi-k3.2-pro", "kimi-k3.2-pro", true},
		{"Kimi-K3.2-Flash", "kimi-k3.2-flash", true},
		{"kimi-*", "KIMI-K3.2", true},
		{"kimi-k3.2-flash", "kimi-k3.2-flash-extra", false},
	}
	for _, c := range cases {
		if got := KeyMatchesModel(c.filter, c.model); got != c.want {
			t.Errorf("KeyMatchesModel(%q, %q) = %v, want %v", c.filter, c.model, got, c.want)
		}
	}
}

// TestTemperatureAllowedAndClamp pins the temperature whitelist quirk: the
// whitelist is read from quirks.temperature.allowed and the nearest allowed
// value is picked (ties go lower).
func TestTemperatureAllowedAndClamp(t *testing.T) {
	quirks := map[string]any{
		"temperature": map[string]any{"allowed": []any{0.0, 0.6, 1.0}},
	}
	allowed := TemperatureAllowed(quirks)
	if len(allowed) != 3 || allowed[0] != 0 || allowed[1] != 0.6 || allowed[2] != 1 {
		t.Fatalf("temperature whitelist = %v, want [0 0.6 1]", allowed)
	}
	if TemperatureAllowed(nil) != nil {
		t.Fatalf("nil quirks must yield no whitelist")
	}

	cases := []struct{ in, want float64 }{
		{0.7, 0.6},  // nearest is 0.6
		{0.2, 0.0},  // nearest is 0
		{0.3, 0.0},  // tie -> lower
		{0.9, 1.0},  // nearest is 1
		{1.4, 1.0},  // out of range above -> 1
		{-0.5, 0.0}, // out of range below -> 0
		{0.6, 0.6},  // already allowed
	}
	for _, c := range cases {
		if got := ClampTemperature(c.in, allowed); got != c.want {
			t.Errorf("ClampTemperature(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

// TestApplyModelQuirksTemperature pins that applyModelQuirks rewrites both the
// raw body and the parsed chat request, leaves acceptable temperatures alone,
// and reports a human-readable note for the rewrite.
func TestApplyModelQuirksTemperature(t *testing.T) {
	quirks := map[string]any{
		"temperature": map[string]any{"allowed": []any{0.0, 0.6, 1.0}},
	}
	raw := map[string]json.RawMessage{
		"temperature": json.RawMessage(`0.7`),
		"model":       json.RawMessage(`"kimi-k3.2-flash"`),
	}
	chat := upstream.ChatRequest{Model: "kimi-k3.2-flash"}
	tv := 0.7
	chat.Temperature = &tv

	newRaw, newChat, notes := applyModelQuirks(raw, chat, quirks)
	if len(notes) != 1 || notes[0] != "temperature 0.7 -> 0.6" {
		t.Fatalf("quirk notes = %v, want [temperature 0.7 -> 0.6]", notes)
	}
	if newChat.Temperature == nil || *newChat.Temperature != 0.6 {
		t.Fatalf("chat temperature = %v, want 0.6", newChat.Temperature)
	}
	var rawT float64
	if err := json.Unmarshal(newRaw["temperature"], &rawT); err != nil || rawT != 0.6 {
		t.Fatalf("raw temperature = %v (err %v), want 0.6", rawT, err)
	}
	// The caller's original map must not be mutated.
	if string(raw["temperature"]) != "0.7" {
		t.Fatalf("original raw map mutated: %s", raw["temperature"])
	}
	// Allowed value passes through untouched, with no notes.
	raw2 := map[string]json.RawMessage{"temperature": json.RawMessage(`0.6`)}
	tv2 := 0.6
	chat2 := upstream.ChatRequest{Model: "kimi-k3.2-flash", Temperature: &tv2}
	_, newChat2, notes2 := applyModelQuirks(raw2, chat2, quirks)
	if len(notes2) != 0 || *newChat2.Temperature != 0.6 {
		t.Fatalf("allowed temperature rewritten: notes=%v temp=%v", notes2, newChat2.Temperature)
	}
	// A model without a whitelist leaves the request untouched.
	chat3 := upstream.ChatRequest{Model: "plain", Temperature: &tv}
	_, newChat3, notes3 := applyModelQuirks(raw, chat3, nil)
	if len(notes3) != 0 || *newChat3.Temperature != 0.7 {
		t.Fatalf("model without whitelist rewritten: notes=%v temp=%v", notes3, newChat3.Temperature)
	}
}
