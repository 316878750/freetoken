package gateway

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/316878750/freetoken/internal/upstream"
)

// KeyMatchesModel reports whether an upstream API key's model filter permits
// serving the given upstream model ID. An empty filter matches every model.
// The filter is a comma-separated list of model IDs; an entry ending in `*`
// is a prefix match (e.g. `kimi-*`). Matching is case-insensitive.
func KeyMatchesModel(filter, modelID string) bool {
	filter = strings.TrimSpace(filter)
	if filter == "" {
		return true
	}
	model := strings.ToLower(strings.TrimSpace(modelID))
	for _, raw := range strings.Split(filter, ",") {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}
		if strings.HasSuffix(pat, "*") {
			if strings.HasPrefix(model, strings.TrimSuffix(pat, "*")) {
				return true
			}
			continue
		}
		if model == pat {
			return true
		}
	}
	return false
}

// TemperatureAllowed extracts the temperature whitelist declared by a model's
// quirks: {"temperature": {"allowed": [0, 0.6, 1]}}. Returns nil when the
// model declares no whitelist (temperature passes through untouched).
func TemperatureAllowed(quirks map[string]any) []float64 {
	if quirks == nil {
		return nil
	}
	tq, ok := quirks["temperature"].(map[string]any)
	if !ok {
		return nil
	}
	raw, ok := tq["allowed"].([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make([]float64, 0, len(raw))
	for _, v := range raw {
		switch n := v.(type) {
		case float64:
			out = append(out, n)
		case int:
			out = append(out, float64(n))
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Float64s(out)
	return out
}

// ClampTemperature snaps v to the nearest allowed value. Ties go to the lower
// value. Callers only call this with a non-empty whitelist.
func ClampTemperature(v float64, allowed []float64) float64 {
	if len(allowed) == 0 {
		return v
	}
	best := allowed[0]
	bestDist := math.Abs(v - best)
	for _, a := range allowed[1:] {
		d := math.Abs(v - a)
		if d < bestDist {
			best, bestDist = a, d
		}
	}
	return best
}

// applyModelQuirks adapts one candidate call to the model's declarative quirks
// (the model row's `quirks` JSON). It returns the (possibly rewritten) raw
// request body, chat request and a list of human-readable notes describing
// each rewrite (e.g. "temperature 0.7 -> 0.6"), which surfaces as the
// X-Freetoken-Quirks response header so upstream deviations are observable.
//
// Currently supported:
//   - temperature whitelist: when the request carries a temperature outside
//     the model's allowed set (e.g. Kimi only accepts 0, 0.6, 1), snap it to
//     the nearest allowed value instead of letting the upstream reject it.
func applyModelQuirks(raw map[string]json.RawMessage, chat upstream.ChatRequest, quirks map[string]any) (map[string]json.RawMessage, upstream.ChatRequest, []string) {
	allowed := TemperatureAllowed(quirks)
	if len(allowed) == 0 {
		return raw, chat, nil
	}
	// Read the temperature from the raw body first so a request that carries
	// it only in raw (chat.Temperature nil) is still clamped.
	var requested float64
	has := false
	if chat.Temperature != nil {
		requested, has = *chat.Temperature, true
	} else if rawT, ok := raw["temperature"]; ok {
		var t float64
		if json.Unmarshal(rawT, &t) == nil {
			requested, has = t, true
		}
	}
	if !has {
		return raw, chat, nil
	}
	clamped := ClampTemperature(requested, allowed)
	if math.Abs(clamped-requested) < 1e-9 {
		return raw, chat, nil
	}
	note := fmt.Sprintf("temperature %.4g -> %.4g", requested, clamped)
	newRaw := make(map[string]json.RawMessage, len(raw))
	for k, v := range raw {
		newRaw[k] = v
	}
	encoded, err := json.Marshal(clamped)
	if err != nil {
		return raw, chat, nil
	}
	newRaw["temperature"] = encoded
	newChat := chat
	v := clamped
	newChat.Temperature = &v
	return newRaw, newChat, []string{note}
}
