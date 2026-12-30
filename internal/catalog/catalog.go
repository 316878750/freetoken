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
	DocsURL      string `json:"docs_url,omitempty"`
	TosURL       string `json:"tos_url,omitempty"`
	TosStatus    string `json:"tos_status"` // allowed | caution | forbidden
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
	ID            int64        `json:"id"`
	ProviderID    string       `json:"provider_id"`
	ModelKey      string       `json:"model_key"`
	DisplayName   string       `json:"display_name"`
	Capabilities  Capabilities `json:"capabilities"`
	ContextWindow int          `json:"context_window,omitempty"`
	IsFree        bool         `json:"is_free"`
	// PlatformServable reports whether the platform key pool may route and sell
	// this model (free when all prices are zero, otherwise billed to the
	// user's wallet). It is independent of IsFree, which is only a display /
	// pricing hint.
	PlatformServable bool           `json:"platform_servable"`
	Quota            Quota          `json:"quota"`
	Quirks           map[string]any `json:"-"`
	Priority         int            `json:"priority"`
	Enabled          bool           `json:"enabled"`
	// GroupID references model_groups (nil = ungrouped).
	GroupID *int64 `json:"group_id,omitempty"`
	// Pricing in micro-CNY per million tokens; zero price means the platform
	// pool serves this model free of charge.
	PriceInputMicro  int64 `json:"price_input_micro,omitempty"`
	PriceOutputMicro int64 `json:"price_output_micro,omitempty"`
	// Cache prices (micro-CNY per million tokens) for prompt-cache reads and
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

// QualifiedID returns the stable `provider/model_key` identifier used by the
// public /v1/models endpoint.
func (m Model) QualifiedID() string { return m.ProviderID + "/" + m.ModelKey }
