package catalog

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// SeedProviders returns the built-in top-10 free-tier provider catalog.
// Keep this list short and high-signal; the long tail can be added later via
// the admin API or a signed catalog feed.
func SeedProviders() []Provider {
	return []Provider{
		{
			ID: "groq", Name: "Groq", Protocol: "openai", BaseURL: "https://api.groq.com/openai/v1",
			DocsURL: "https://console.groq.com/docs", TosURL: "https://groq.com/terms-of-service/",
			TosStatus: "allowed", FreeTierNote: "Free tier with per-model RPM/RPD/TPM/TPD limits on open models.", Enabled: true,
		},
		{
			ID: "cerebras", Name: "Cerebras", Protocol: "openai", BaseURL: "https://api.cerebras.ai/v1",
			DocsURL: "https://inference-docs.cerebras.ai/", TosURL: "https://www.cerebras.ai/terms-of-service",
			TosStatus: "allowed", FreeTierNote: "Free tier on select open models; rate limits per model.", Enabled: true,
		},
		{
			ID: "openrouter", Name: "OpenRouter", Protocol: "openai", BaseURL: "https://openrouter.ai/api/v1",
			DocsURL: "https://openrouter.ai/docs", TosURL: "https://openrouter.ai/terms",
			TosStatus: "allowed", FreeTierNote: "Models suffixed :free have daily request caps; higher caps after a one-time credit purchase.", Enabled: true,
		},
		{
			ID: "gemini", Name: "Google Gemini", Protocol: "gemini", BaseURL: "https://generativelanguage.googleapis.com/v1beta",
			DocsURL: "https://ai.google.dev/gemini-api/docs", TosURL: "https://ai.google.dev/gemini-api/terms",
			TosStatus: "caution", FreeTierNote: "Free tier rate limits per model; terms restrict some consumer and resale uses.", Enabled: true,
		},
		{
			ID: "mistral", Name: "Mistral AI", Protocol: "openai", BaseURL: "https://api.mistral.ai/v1",
			DocsURL: "https://docs.mistral.ai/", TosURL: "https://mistral.ai/terms/",
			TosStatus: "allowed", FreeTierNote: "Free Experiment plan with rate limits; no resale of API keys.", Enabled: true,
		},
		{
			ID: "nvidia", Name: "NVIDIA NIM", Protocol: "openai", BaseURL: "https://integrate.api.nvidia.com/v1",
			DocsURL: "https://docs.api.nvidia.com/", TosURL: "https://www.nvidia.com/en-us/agreements/terms-of-service/",
			TosStatus: "caution", FreeTierNote: "Free evaluation access (40 RPM); trial terms say evaluation, not production.", Enabled: true,
		},
		{
			ID: "github", Name: "GitHub Models", Protocol: "openai", BaseURL: "https://models.github.ai/inference",
			DocsURL: "https://docs.github.com/en/github-models", TosURL: "https://docs.github.com/en/site-policy/github-terms/github-terms-of-service",
			TosStatus: "caution", FreeTierNote: "Free with a GitHub personal access token; low rate limits, playground/evaluation oriented.", Enabled: true,
		},
		{
			ID: "huggingface", Name: "Hugging Face Router", Protocol: "openai", BaseURL: "https://router.huggingface.co/v1",
			DocsURL: "https://huggingface.co/docs/inference-providers", TosURL: "https://huggingface.co/terms-of-service",
			TosStatus: "caution", FreeTierNote: "Monthly included credits across inference providers; overage may require a paid plan.", Enabled: true,
		},
		{
			ID: "sambanova", Name: "SambaNova", Protocol: "openai", BaseURL: "https://api.sambanova.ai/v1",
			DocsURL: "https://docs.sambanova.ai/", TosURL: "https://sambanova.ai/terms-of-use",
			TosStatus: "caution", FreeTierNote: "Free developer tier with rate limits on open models.", Enabled: true,
		},
		{
			ID: "zai", Name: "Z.ai (GLM)", Protocol: "openai", BaseURL: "https://api.z.ai/api/paas/v4",
			DocsURL: "https://docs.z.ai/", TosURL: "https://z.ai/terms-of-use",
			TosStatus: "caution", FreeTierNote: "Flash models are free with concurrency limits; review the anti-traffic-redirect clause.", Enabled: true,
		},
	}
}

// SeedModels returns the model rows for SeedProviders.
func SeedModels() []Model {
	chat := Capabilities{Chat: true}
	tools := Capabilities{Chat: true, Tools: true}
	vision := Capabilities{Chat: true, Tools: true, Vision: true}
	q := func(rpm, rpd, tpm, tpd int) Quota { return Quota{RPM: rpm, RPD: rpd, TPM: tpm, TPD: tpd} }

	return []Model{
		// Groq
		{ProviderID: "groq", ModelKey: "llama-3.3-70b-versatile", DisplayName: "Llama 3.3 70B (Groq)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(30, 1000, 12000, 100000), Priority: 10},
		{ProviderID: "groq", ModelKey: "llama-3.1-8b-instant", DisplayName: "Llama 3.1 8B Instant (Groq)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(30, 14400, 6000, 500000), Priority: 12},
		{ProviderID: "groq", ModelKey: "openai/gpt-oss-120b", DisplayName: "GPT-OSS 120B (Groq)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(30, 1000, 8000, 200000), Priority: 14},
		{ProviderID: "groq", ModelKey: "openai/gpt-oss-20b", DisplayName: "GPT-OSS 20B (Groq)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(30, 1000, 8000, 200000), Priority: 16},
		{ProviderID: "groq", ModelKey: "qwen/qwen3-32b", DisplayName: "Qwen3 32B (Groq)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(30, 1000, 6000, 200000), Priority: 18},

		// Cerebras
		{ProviderID: "cerebras", ModelKey: "llama3.1-8b", DisplayName: "Llama 3.1 8B (Cerebras)", Capabilities: tools, ContextWindow: 8192, IsFree: true, Quota: q(30, 1000, 60000, 1000000), Priority: 20},
		{ProviderID: "cerebras", ModelKey: "llama-3.3-70b", DisplayName: "Llama 3.3 70B (Cerebras)", Capabilities: tools, ContextWindow: 65536, IsFree: true, Quota: q(30, 1000, 60000, 1000000), Priority: 22},
		{ProviderID: "cerebras", ModelKey: "qwen-3-32b", DisplayName: "Qwen3 32B (Cerebras)", Capabilities: tools, ContextWindow: 65536, IsFree: true, Quota: q(30, 1000, 60000, 1000000), Priority: 24},
		{ProviderID: "cerebras", ModelKey: "gpt-oss-120b", DisplayName: "GPT-OSS 120B (Cerebras)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(30, 1000, 60000, 1000000), Priority: 26},
		{ProviderID: "cerebras", ModelKey: "gpt-oss-20b", DisplayName: "GPT-OSS 20B (Cerebras)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(30, 1000, 60000, 1000000), Priority: 28},

		// OpenRouter (:free models)
		{ProviderID: "openrouter", ModelKey: "meta-llama/llama-3.3-70b-instruct:free", DisplayName: "Llama 3.3 70B Instruct (OpenRouter free)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(20, 50, 0, 0), Priority: 30},
		{ProviderID: "openrouter", ModelKey: "qwen/qwen3-coder:free", DisplayName: "Qwen3 Coder (OpenRouter free)", Capabilities: tools, ContextWindow: 262144, IsFree: true, Quota: q(20, 50, 0, 0), Priority: 32},
		{ProviderID: "openrouter", ModelKey: "mistralai/mistral-small-3.2-24b-instruct:free", DisplayName: "Mistral Small 3.2 24B (OpenRouter free)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(20, 50, 0, 0), Priority: 34},
		{ProviderID: "openrouter", ModelKey: "openai/gpt-oss-20b:free", DisplayName: "GPT-OSS 20B (OpenRouter free)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(20, 50, 0, 0), Priority: 36},
		{ProviderID: "openrouter", ModelKey: "google/gemma-3-27b-it:free", DisplayName: "Gemma 3 27B (OpenRouter free)", Capabilities: vision, ContextWindow: 131072, IsFree: true, Quota: q(20, 50, 0, 0), Priority: 38},

		// Google Gemini (native protocol; tools/vision disabled in MVP adapter)
		{ProviderID: "gemini", ModelKey: "gemini-2.5-flash", DisplayName: "Gemini 2.5 Flash", Capabilities: chat, ContextWindow: 1048576, IsFree: true, Quota: q(10, 250, 250000, 0), Priority: 40},
		{ProviderID: "gemini", ModelKey: "gemini-2.5-flash-lite", DisplayName: "Gemini 2.5 Flash Lite", Capabilities: chat, ContextWindow: 1048576, IsFree: true, Quota: q(15, 1000, 250000, 0), Priority: 42},
		{ProviderID: "gemini", ModelKey: "gemini-2.0-flash", DisplayName: "Gemini 2.0 Flash", Capabilities: chat, ContextWindow: 1048576, IsFree: true, Quota: q(15, 200, 250000, 0), Priority: 44},

		// Mistral
		{ProviderID: "mistral", ModelKey: "mistral-small-latest", DisplayName: "Mistral Small (latest)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(60, 1000, 0, 0), Priority: 50},
		{ProviderID: "mistral", ModelKey: "open-mistral-nemo", DisplayName: "Mistral NeMo", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(60, 1000, 0, 0), Priority: 52},
		{ProviderID: "mistral", ModelKey: "devstral-small-latest", DisplayName: "Devstral Small (latest)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(60, 1000, 0, 0), Priority: 54},

		// NVIDIA NIM
		{ProviderID: "nvidia", ModelKey: "meta/llama-3.3-70b-instruct", DisplayName: "Llama 3.3 70B (NVIDIA NIM)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(40, 0, 0, 0), Priority: 60},
		{ProviderID: "nvidia", ModelKey: "deepseek-ai/deepseek-r1", DisplayName: "DeepSeek R1 (NVIDIA NIM)", Capabilities: chat, ContextWindow: 131072, IsFree: true, Quota: q(40, 0, 0, 0), Priority: 62},
		{ProviderID: "nvidia", ModelKey: "qwen/qwen2.5-coder-32b-instruct", DisplayName: "Qwen2.5 Coder 32B (NVIDIA NIM)", Capabilities: chat, ContextWindow: 32768, IsFree: true, Quota: q(40, 0, 0, 0), Priority: 64},
		{ProviderID: "nvidia", ModelKey: "openai/gpt-oss-120b", DisplayName: "GPT-OSS 120B (NVIDIA NIM)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(40, 0, 0, 0), Priority: 66},

		// GitHub Models
		{ProviderID: "github", ModelKey: "openai/gpt-4o-mini", DisplayName: "GPT-4o mini (GitHub Models)", Capabilities: tools, ContextWindow: 128000, IsFree: true, Quota: q(10, 150, 0, 0), Priority: 70},
		{ProviderID: "github", ModelKey: "meta/Llama-3.3-70B-Instruct", DisplayName: "Llama 3.3 70B (GitHub Models)", Capabilities: tools, ContextWindow: 128000, IsFree: true, Quota: q(10, 150, 0, 0), Priority: 72},
		{ProviderID: "github", ModelKey: "deepseek/DeepSeek-R1", DisplayName: "DeepSeek R1 (GitHub Models)", Capabilities: chat, ContextWindow: 128000, IsFree: true, Quota: q(10, 150, 0, 0), Priority: 74},

		// Hugging Face Router
		{ProviderID: "huggingface", ModelKey: "deepseek-ai/DeepSeek-V3-0324", DisplayName: "DeepSeek V3 (HF Router)", Capabilities: chat, ContextWindow: 131072, IsFree: true, Quota: q(0, 0, 0, 0), Priority: 80},
		{ProviderID: "huggingface", ModelKey: "Qwen/Qwen3-32B", DisplayName: "Qwen3 32B (HF Router)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(0, 0, 0, 0), Priority: 82},
		{ProviderID: "huggingface", ModelKey: "meta-llama/Llama-3.1-8B-Instruct", DisplayName: "Llama 3.1 8B (HF Router)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(0, 0, 0, 0), Priority: 84},
		{ProviderID: "huggingface", ModelKey: "openai/gpt-oss-120b", DisplayName: "GPT-OSS 120B (HF Router)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(0, 0, 0, 0), Priority: 86},

		// SambaNova
		{ProviderID: "sambanova", ModelKey: "Meta-Llama-3.3-70B-Instruct", DisplayName: "Llama 3.3 70B (SambaNova)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(30, 0, 0, 0), Priority: 90},
		{ProviderID: "sambanova", ModelKey: "Llama-4-Maverick-17B-128E-Instruct", DisplayName: "Llama 4 Maverick (SambaNova)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(30, 0, 0, 0), Priority: 92},
		{ProviderID: "sambanova", ModelKey: "DeepSeek-R1", DisplayName: "DeepSeek R1 (SambaNova)", Capabilities: chat, ContextWindow: 131072, IsFree: true, Quota: q(30, 0, 0, 0), Priority: 94},

		// Z.ai (GLM)
		{ProviderID: "zai", ModelKey: "glm-4.5-flash", DisplayName: "GLM-4.5 Flash (Z.ai free)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(30, 0, 0, 0), Priority: 100},
		{ProviderID: "zai", ModelKey: "glm-4.6-flash", DisplayName: "GLM-4.6 Flash (Z.ai free)", Capabilities: tools, ContextWindow: 131072, IsFree: true, Quota: q(30, 0, 0, 0), Priority: 102},
	}
}

// Seed upserts the built-in catalog. It is idempotent and safe to call on
// every boot. Built-in rows are refreshed from code unless an administrator
// has edited them (admin_locked = true) or they were created by an
// administrator (origin = 'admin').
func Seed(ctx context.Context, pool *pgxpool.Pool) error {
	for _, p := range SeedProviders() {
		if _, err := pool.Exec(ctx, `
			insert into providers (id, name, protocol, base_url, docs_url, tos_url, tos_status, free_tier_note, enabled)
			values ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			on conflict (id) do update set
				name = excluded.name,
				protocol = excluded.protocol,
				base_url = excluded.base_url,
				docs_url = excluded.docs_url,
				tos_url = excluded.tos_url,
				tos_status = excluded.tos_status,
				free_tier_note = excluded.free_tier_note,
				updated_at = now()
			where providers.origin = 'seed' and providers.admin_locked = false`,
			p.ID, p.Name, p.Protocol, p.BaseURL, p.DocsURL, p.TosURL, p.TosStatus, p.FreeTierNote, p.Enabled); err != nil {
			return fmt.Errorf("seed provider %s: %w", p.ID, err)
		}
	}

	for _, m := range SeedModels() {
		caps, err := json.Marshal(m.Capabilities)
		if err != nil {
			return fmt.Errorf("marshal capabilities for %s: %w", m.ModelKey, err)
		}
		quota, err := json.Marshal(m.Quota)
		if err != nil {
			return fmt.Errorf("marshal quota for %s: %w", m.ModelKey, err)
		}
		quirks := m.Quirks
		if quirks == nil {
			quirks = map[string]any{}
		}
		quirksJSON, err := json.Marshal(quirks)
		if err != nil {
			return fmt.Errorf("marshal quirks for %s: %w", m.ModelKey, err)
		}
		if _, err := pool.Exec(ctx, `
			insert into models (provider_id, model_key, display_name, capabilities, context_window, is_free, quota, quirks, priority, enabled)
			values ($1, $2, $3, $4::jsonb, $5, $6, $7::jsonb, $8::jsonb, $9, true)
			on conflict (provider_id, model_key) do update set
				display_name = excluded.display_name,
				capabilities = excluded.capabilities,
				context_window = excluded.context_window,
				is_free = excluded.is_free,
				quota = excluded.quota,
				quirks = excluded.quirks,
				priority = excluded.priority
			where models.origin = 'seed' and models.admin_locked = false`,
			m.ProviderID, m.ModelKey, m.DisplayName, string(caps), m.ContextWindow, m.IsFree, string(quota), string(quirksJSON), m.Priority); err != nil {
			return fmt.Errorf("seed model %s/%s: %w", m.ProviderID, m.ModelKey, err)
		}
	}
	return nil
}
