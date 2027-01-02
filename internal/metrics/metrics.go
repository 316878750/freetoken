// Package metrics is a tiny dependency-free Prometheus text-format registry
// plus HTTP access-log middleware shared by the public and console planes.
package metrics

import (
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Kind is the Prometheus metric type.
type Kind string

const (
	KindCounter Kind = "counter"
	KindGauge   Kind = "gauge"
)

type family struct {
	kind   Kind
	help   string
	values map[string]float64
}

// Registry holds counters and gauges keyed by name and rendered labels.
type Registry struct {
	mu       sync.Mutex
	families map[string]*family
}

// New returns a registry pre-populated with the metric descriptions used by
// freetoken.
func New() *Registry {
	r := &Registry{families: map[string]*family{}}
	r.describeDefaults()
	return r
}

// Default is the process-wide registry.
var Default = New()

func (r *Registry) describeDefaults() {
	r.describe("freetoken_build_info", KindGauge, "Build information.")
	r.describe("freetoken_http_requests_total", KindCounter, "Total HTTP requests handled by plane, method, route and status.")
	r.describe("freetoken_http_request_duration_seconds_sum", KindCounter, "Total HTTP request duration in seconds by plane and route.")
	r.describe("freetoken_http_request_duration_seconds_count", KindCounter, "Total HTTP requests timed by plane and route.")
	r.describe("freetoken_http_response_bytes_total", KindCounter, "Total HTTP response bytes written by plane.")
	r.describe("freetoken_usage_events_total", KindCounter, "Gateway usage events by provider, model and status.")
	r.describe("freetoken_tokens_total", KindCounter, "Tokens processed by provider, model and kind (input/output).")
	r.describe("freetoken_cost_micro_total", KindCounter, "Settled usage cost in micro-USD by provider and model.")
	r.describe("freetoken_upstream_errors_total", KindCounter, "Upstream failures by provider and error code.")
	r.describe("freetoken_billing_errors_total", KindCounter, "Wallet settlement, hold release and usage persistence failures after retries by operation.")
	r.describe("freetoken_request_logs_dropped_total", KindCounter, "Request log records lost due to queue overflow or database write failures.")
	r.describe("freetoken_request_logs_queue_depth", KindGauge, "Buffered request log records waiting to be persisted.")
	r.describe("freetoken_alerts_total", KindCounter, "Alerts fired by rule and severity.")
	r.describe("freetoken_alerts_last_fired_timestamp_seconds", KindGauge, "Unix timestamp of the most recent alert per rule.")
	r.describe("freetoken_users_total", KindGauge, "Registered users.")
	r.describe("freetoken_api_tokens_active", KindGauge, "Active API keys.")
	r.describe("freetoken_providers_enabled", KindGauge, "Enabled providers.")
	r.describe("freetoken_models_enabled", KindGauge, "Enabled models on enabled providers.")
	r.describe("freetoken_payment_orders_pending", KindGauge, "Pending payment orders.")
	r.describe("freetoken_usage_requests_24h", KindGauge, "Requests recorded in the last 24 hours.")
	r.describe("freetoken_usage_errors_24h", KindGauge, "Failed requests recorded in the last 24 hours.")
}

func (r *Registry) describe(name string, kind Kind, help string) {
	if f, ok := r.families[name]; ok {
		f.kind = kind
		f.help = help
		return
	}
	r.families[name] = &family{kind: kind, help: help, values: map[string]float64{}}
}

func (r *Registry) family(name string) *family {
	f, ok := r.families[name]
	if !ok {
		f = &family{kind: KindCounter, values: map[string]float64{}}
		r.families[name] = f
	}
	return f
}

// Inc adds 1 to a counter.
func (r *Registry) Inc(name string, labels map[string]string) { r.Add(name, 1, labels) }

// Add adds delta to a counter or gauge.
func (r *Registry) Add(name string, delta float64, labels map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.family(name)
	f.values[labelKey(labels)] += delta
}

// Set assigns a gauge value.
func (r *Registry) Set(name string, value float64, labels map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.family(name)
	f.values[labelKey(labels)] = value
}

// Reset clears all values while keeping metric descriptions (used in tests).
func (r *Registry) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.families {
		f.values = map[string]float64{}
	}
}

// Render returns the Prometheus text exposition of all metrics.
func (r *Registry) Render() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, 0, len(r.families))
	for name := range r.families {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, name := range names {
		f := r.families[name]
		if len(f.values) == 0 && f.help == "" {
			continue
		}
		if f.help != "" {
			b.WriteString("# HELP " + name + " " + f.help + "\n")
		}
		kind := f.kind
		if kind == "" {
			kind = KindCounter
		}
		b.WriteString("# TYPE " + name + " " + string(kind) + "\n")
		keys := make([]string, 0, len(f.values))
		for k := range f.values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString(name)
			b.WriteString(k)
			b.WriteByte(' ')
			b.WriteString(strconv.FormatFloat(f.values[k], 'g', -1, 64))
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// Write writes Render() to w.
func (r *Registry) Write(w io.Writer) error {
	_, err := io.WriteString(w, r.Render())
	return err
}

// labelKey renders labels as `{a="b",c="d"}` (sorted by key) or "".
func labelKey(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(labels[k]))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

func escapeLabelValue(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	return v
}
