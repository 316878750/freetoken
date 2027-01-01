// Package catalog holds the provider/model catalog types and the built-in
// seed for the top 10 free-tier providers.
//
// The catalog is data, not code: adding an OpenAI-compatible provider is a row
// in `providers` plus rows in `models`. Quota numbers are best-effort snapshots
// of each provider's published free tier and should be reviewed regularly.
package catalog

// Provider describes an upstream LLM provider.
type Provider struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Protocol     string `json:"protocol"` // openai | gemini | anthropic
	BaseURL      string `json:"base_url"`
	FreeTierNote string `json:"free_tier_note,omitempty"`
	Enabled      bool   `json:"enabled"`
	// Origin is "seed" for built-in providers and "admin" for providers created
	// through the admin console. AdminLocked is set once an administrator edits
	// the row so the boot seed stops overwriting it.
	Origin      string `json:"origin,omitempty"`
	AdminLocked bool   `json:"admin_locked,omitempty"`
}

// Capabilities declares what a model can do so the router can filter.
type Capabilities struct {
	Chat      bool `json:"chat"`
	Tools     bool `json:"tools"`
	Vision    bool `json:"vision"`
	Embedding bool `json:"embedding"`
}

// Quota is the free-tier rate limit snapshot for a model. Zero means the
// provider publishes no limit we track.
type Quota struct {
	RPM int `json:"rpm,omitempty"`
	RPD int `json:"rpd,omitempty"`
	TPM int `json:"tpm,omitempty"`
	TPD int `json:"tpd,omitempty"`
}

// Model is a provider/model pair exposed through the gateway.
type Model struct {
	ID          int64  `json:"id"`
	ProviderID  string `json:"provider_id"`
	ModelID     string `json:"model_id"`
	DisplayName string `json:"display_name"`
	// PublicID is the caller-facing alias (empty = none). Models sharing an
	// alias are exposed once on /v1/models and tried in priority order, so a
	// single public name can fall back across channels.
	PublicID      string         `json:"public_id,omitempty"`
	Capabilities  Capabilities   `json:"capabilities"`
	ContextWindow int            `json:"context_window,omitempty"`
	IsFree        bool           `json:"is_free"`
	Quota         Quota          `json:"quota"`
	Quirks        map[string]any `json:"-"`
	// TemperatureAllowed is the declared temperature whitelist of the model
	// (quirks.temperature.allowed, e.g. [0, 0.6, 1]); requests carrying a
	// temperature outside it are snapped to the nearest allowed value. Empty
	// means no whitelist. It is a serialized projection of Quirks for the
	// admin API so the console can display and edit it without exposing the
	// raw quirks blob.
	TemperatureAllowed []float64 `json:"temperature_allowed,omitempty"`
	Priority           int       `json:"priority"`
	Enabled            bool      `json:"enabled"`
	// GroupID references model_groups (nil = ungrouped).
	GroupID *int64 `json:"group_id,omitempty"`
	// Pricing in micro-USD per million tokens; zero price means the platform
	// pool serves this model free of charge.
	PriceInputMicro  int64 `json:"price_input_micro,omitempty"`
	PriceOutputMicro int64 `json:"price_output_micro,omitempty"`
	// Cache prices (micro-USD per million tokens) for prompt-cache reads and
	// cache writes. Zero means "no separate cache price": cached tokens are
	// billed at the input price.
	PriceCacheReadMicro  int64 `json:"price_cache_read_micro,omitempty"`
	PriceCacheWriteMicro int64 `json:"price_cache_write_micro,omitempty"`
	// DiscountBps is the model-level discount: 10000 = 1.0000 (list price).
	DiscountBps int `json:"discount_bps,omitempty"`
	// Origin/AdminLocked mirror Provider: seeded rows are not overwritten once
	// an administrator has edited them.
	Origin      string `json:"origin,omitempty"`
	AdminLocked bool   `json:"admin_locked,omitempty"`
}

// QualifiedID returns the stable `provider/model_id` identifier used by the
// public /v1/models endpoint.
func (m Model) QualifiedID() string { return m.ProviderID + "/" + m.ModelID }

// CallID returns the id callers pass as `model`: the public alias when one is
// configured, otherwise the qualified `provider/model_id` id.
func (m Model) CallID() string {
	if m.PublicID != "" {
		return m.PublicID
	}
	return m.QualifiedID()
}
