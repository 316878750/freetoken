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
	ID            int64          `json:"-"`
	ProviderID    string         `json:"provider_id"`
	ModelKey      string         `json:"model_key"`
	DisplayName   string         `json:"display_name"`
	Capabilities  Capabilities   `json:"capabilities"`
	ContextWindow int            `json:"context_window,omitempty"`
	IsFree        bool           `json:"is_free"`
	Quota         Quota          `json:"quota"`
	Quirks        map[string]any `json:"-"`
	Priority      int            `json:"priority"`
	Enabled       bool           `json:"enabled"`
}

// QualifiedID returns the stable `provider/model_key` identifier used by the
// public /v1/models endpoint.
func (m Model) QualifiedID() string { return m.ProviderID + "/" + m.ModelKey }
