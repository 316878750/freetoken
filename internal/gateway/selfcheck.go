package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/316878750/freetoken/internal/catalog"
	"github.com/316878750/freetoken/internal/store"
)

// SelfCheckItem is one step of the onboarding self-check wizard. Status is
// "ok", "warn" or "fail" (fail = the model cannot serve requests as
// configured; warn = it serves but a recommendation applies).
type SelfCheckItem struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Status    string `json:"status"`
	Detail    string `json:"detail,omitempty"`
	Hint      string `json:"hint,omitempty"`
	LatencyMs int    `json:"latency_ms,omitempty"`
}

// SelfCheckReport is the full onboarding self-check of one model: static
// configuration checks, the live capability probes (chat / tools / vision) and
// consistency checks between declared and probed capabilities.
type SelfCheckReport struct {
	ModelID       int64           `json:"model_id"`
	ProviderID    string          `json:"provider_id"`
	UpstreamModel string          `json:"upstream_model"`
	CallID        string          `json:"call_id"`
	OK            bool            `json:"ok"`
	Items         []SelfCheckItem `json:"items"`
	Suggested     map[string]bool `json:"suggested,omitempty"`
}

// SelfCheck runs the full onboarding self-check for one model: is the channel
// enabled, is the base URL allowed, does a key cover this model via
// model_filter, do chat / tools / vision probes pass, do the declared
// capabilities match the probe results, and does pricing make sense. It never
// bills the wallet or consumes quota.
func (g *Gateway) SelfCheck(ctx context.Context, modelID int64) (*SelfCheckReport, error) {
	m, err := g.store.GetModelByID(ctx, modelID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, &Error{Status: http.StatusNotFound, Code: "model_not_found", Message: "model not found"}
		}
		return nil, err
	}
	rep := &SelfCheckReport{
		ModelID:       m.ID,
		ProviderID:    m.ProviderID,
		UpstreamModel: m.ModelID,
		CallID:        m.CallID(),
		Items:         make([]SelfCheckItem, 0, 12),
	}
	add := func(it SelfCheckItem) { rep.Items = append(rep.Items, it) }

	// 1. Model enabled ------------------------------------------------------
	if m.Enabled {
		add(SelfCheckItem{ID: "model_enabled", Title: "Model enabled", Status: "ok", Detail: m.CallID()})
	} else {
		add(SelfCheckItem{ID: "model_enabled", Title: "Model enabled", Status: "fail", Detail: "this model is disabled",
			Hint: "enable the model on the Models page before calling it"})
	}

	// 2. Channel exists, enabled, adapter present ---------------------------
	providers, err := g.store.ListProviders(ctx)
	if err != nil {
		return nil, err
	}
	var provider *catalog.Provider
	for i := range providers {
		if providers[i].ID == m.ProviderID {
			provider = &providers[i]
			break
		}
	}
	if provider == nil {
		add(SelfCheckItem{ID: "channel", Title: "Channel", Status: "fail", Detail: "channel not found: " + m.ProviderID,
			Hint: "create the channel again or change the model's channel"})
		rep.OK = false
		return rep, nil
	}
	if !provider.Enabled {
		add(SelfCheckItem{ID: "channel", Title: "Channel", Status: "fail", Detail: "channel " + provider.ID + " is disabled",
			Hint: "enable the channel on the Channels page"})
	} else if _, ok := g.adapters[provider.Protocol]; !ok {
		add(SelfCheckItem{ID: "channel", Title: "Channel", Status: "fail", Detail: "protocol not supported: " + provider.Protocol,
			Hint: "use one of the supported protocols: " + strings.Join(g.supportedProtocols(), ", ")})
	} else {
		add(SelfCheckItem{ID: "channel", Title: "Channel", Status: "ok", Detail: provider.ID + " · " + provider.Protocol + " · " + provider.BaseURL})
	}

	// 3. Outbound policy ----------------------------------------------------
	if provider != nil {
		if err := g.checkProviderURL(*provider); err != nil {
			add(SelfCheckItem{ID: "egress", Title: "Outbound policy", Status: "fail", Detail: err.Error(),
				Hint: "the base URL must be HTTPS and not a private/metadata address"})
		} else {
			add(SelfCheckItem{ID: "egress", Title: "Outbound policy", Status: "ok", Detail: "base URL allowed"})
		}
	}

	// 4. Upstream API key coverage (model_filter aware) ---------------------
	keys, err := g.store.ListUsableUpstreamAPIKeys(ctx, m.ProviderID)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		add(SelfCheckItem{ID: "key_scope", Title: "Upstream API key", Status: "fail", Detail: "channel has no enabled upstream API key",
			Hint: "add an upstream API key on the channel's Keys panel"})
	} else {
		matched := 0
		for i := range keys {
			if KeyMatchesModel(keys[i].ModelFilter, m.ModelID) {
				matched++
			}
		}
		if matched == 0 {
			add(SelfCheckItem{ID: "key_scope", Title: "Upstream API key", Status: "fail",
				Detail: fmt.Sprintf("%d usable key(s) on the channel, none scoped to serve %s", len(keys), m.ModelID),
				Hint:   "edit the key's Model filter to include " + m.ModelID + " (or leave it empty to serve all models)"})
		} else {
			add(SelfCheckItem{ID: "key_scope", Title: "Upstream API key", Status: "ok",
				Detail: fmt.Sprintf("%d of %d usable key(s) cover %s", matched, len(keys), m.ModelID)})
		}
	}

	// 5. Live capability probes (chat / tools / vision) ---------------------
	probe, perr := g.ProbeModel(ctx, modelID)
	if perr != nil {
		var ge *Error
		msg := perr.Error()
		if errors.As(perr, &ge) {
			msg = ge.Message
		}
		add(SelfCheckItem{ID: "probe_chat", Title: "Chat probe", Status: "fail", Detail: msg,
			Hint: "fix the channel / key issues above and run the self-check again"})
		add(SelfCheckItem{ID: "probe_tools", Title: "Tools probe", Status: "warn", Detail: "skipped: chat probe did not run"})
		add(SelfCheckItem{ID: "probe_vision", Title: "Vision probe", Status: "warn", Detail: "skipped: chat probe did not run"})
	} else {
		rep.Suggested = probe.Suggested
		add(probeItem("probe_chat", "Chat probe", probe.Chat))
		add(probeItem("probe_tools", "Tools probe", probe.Tools))
		add(probeItem("probe_vision", "Vision probe", probe.Vision))

		// 6. Declared capabilities vs probed capabilities --------------------
		if probe.Chat.OK {
			if declared := m.Capabilities.Tools; declared != probe.Tools.OK {
				add(capMismatchItem("cap_tools", "tools", declared, probe.Tools.OK))
			}
			if declared := m.Capabilities.Vision; declared != probe.Vision.OK {
				add(capMismatchItem("cap_vision", "vision", declared, probe.Vision.OK))
			}
		}
	}

	// 7. Temperature quirk ---------------------------------------------------
	if allowed := TemperatureAllowed(m.Quirks); len(allowed) > 0 {
		add(SelfCheckItem{ID: "quirk_temperature", Title: "Temperature whitelist", Status: "ok",
			Detail: fmt.Sprintf("only %v accepted; other temperatures are snapped to the nearest allowed value (X-Freetoken-Quirks header)", allowed)})
	}

	// 8. Pricing --------------------------------------------------------------
	switch {
	case m.PriceInputMicro == 0 && m.PriceOutputMicro == 0 && m.PriceCacheReadMicro == 0 && m.PriceCacheWriteMicro == 0:
		add(SelfCheckItem{ID: "pricing", Title: "Pricing", Status: "ok", Detail: "free — no wallet charge per call"})
	default:
		add(SelfCheckItem{ID: "pricing", Title: "Pricing", Status: "ok",
			Detail: fmt.Sprintf("billed to the wallet · in %s/1M · out %s/1M · discount %d bps",
				fmtMicro(m.PriceInputMicro), fmtMicro(m.PriceOutputMicro), m.DiscountBps)})
	}

	// OK when no item failed.
	rep.OK = true
	for _, it := range rep.Items {
		if it.Status == "fail" {
			rep.OK = false
			break
		}
	}
	return rep, nil
}

// supportedProtocols lists the protocols this build can actually talk to, so
// self-check hints never advertise a protocol without an adapter.
func (g *Gateway) supportedProtocols() []string {
	out := make([]string, 0, len(g.adapters))
	for p := range g.adapters {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func probeItem(id, title string, chk ProbeCheck) SelfCheckItem {
	if chk.OK {
		return SelfCheckItem{ID: id, Title: title, Status: "ok",
			Detail: fmt.Sprintf("upstream responded in %d ms", chk.LatencyMs), LatencyMs: chk.LatencyMs}
	}
	return SelfCheckItem{ID: id, Title: title, Status: "fail", Detail: chk.Detail,
		Hint: "the upstream rejected this request; check the channel's model name and key", LatencyMs: chk.LatencyMs}
}

func capMismatchItem(id, capName string, declared, probed bool) SelfCheckItem {
	if declared && !probed {
		return SelfCheckItem{ID: id, Title: capName + " capability", Status: "warn",
			Detail: capName + " is declared on the model but the probe failed",
			Hint:   "disable " + capName + " on the model row, or run Probe with apply to update the capabilities automatically"}
	}
	return SelfCheckItem{ID: id, Title: capName + " capability", Status: "warn",
		Detail: capName + " probe succeeded but the model declares " + capName + " disabled",
		Hint:   "enable " + capName + " on the model row (or run Probe with apply) so requests needing it are routed here"}
}

// fmtMicro renders micro-USD as a compact USD string.
func fmtMicro(v int64) string {
	if v == 0 {
		return "0"
	}
	whole := v / 1_000_000
	frac := v % 1_000_000
	if frac == 0 {
		return fmt.Sprintf("$%d", whole)
	}
	return fmt.Sprintf("$%d.%06d", whole, frac)
}
