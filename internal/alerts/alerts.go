// Package alerts implements lightweight operational alerting: rule events are
// recorded in memory (exposed to admins and /metrics), logged as structured
// warnings, and optionally POSTed to a webhook.
package alerts

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/316878750/freetoken/internal/metrics"
)

// Alert rules.
const (
	RuleUpstreamKeyInvalid = "upstream_key_invalid"
	RuleQuotaExhausted     = "quota_exhausted"
	RuleUpstream5xxSpike   = "upstream_5xx_spike"
)

// Alert is one fired alert.
type Alert struct {
	ID       int64             `json:"id"`
	Rule     string            `json:"rule"`
	Severity string            `json:"severity"`
	Message  string            `json:"message"`
	Labels   map[string]string `json:"labels,omitempty"`
	FiredAt  time.Time         `json:"fired_at"`
}

// Notifier receives fired alerts (for example an email sender).
type Notifier func(Alert)

// Service stores recent alerts and delivers them to the optional webhook.
type Service struct {
	mu        sync.Mutex
	logger    *slog.Logger
	webhook   string
	notifier  Notifier
	client    *http.Client
	alerts    []Alert
	cooldown  map[string]time.Time
	lastPrune time.Time
	nextID    int64
	now       func() time.Time
}

const (
	maxAlerts             = 200
	cooldownPruneInterval = 10 * time.Minute
	// cooldownRetention exceeds every rule cooldown used in the codebase (max
	// 1h) so pruning never shortens an active cooldown window.
	cooldownRetention = 24 * time.Hour
)

// New returns an alert service. webhook may be empty to disable webhook
// delivery.
func New(logger *slog.Logger, webhook string) *Service {
	return &Service{
		logger:   logger,
		webhook:  strings.TrimSpace(webhook),
		client:   &http.Client{Timeout: 5 * time.Second},
		cooldown: map[string]time.Time{},
		now:      time.Now,
	}
}

// SetWebhook updates the webhook URL at runtime (used by tests).
func (s *Service) SetWebhook(url string) {
	s.mu.Lock()
	s.webhook = strings.TrimSpace(url)
	s.mu.Unlock()
}

// SetNotifier installs an additional delivery channel (e.g. email). Passing
// nil removes it.
func (s *Service) SetNotifier(fn Notifier) {
	s.mu.Lock()
	s.notifier = fn
	s.mu.Unlock()
}

// Fire records an alert unless the same rule+labels fired within cooldown.
// It reports whether the alert was actually fired.
func (s *Service) Fire(rule, severity, message string, labels map[string]string, cooldown time.Duration) bool {
	if s == nil {
		return false
	}
	key := rule + "|" + canonicalLabels(labels)
	now := s.now().UTC()
	s.mu.Lock()
	if last, ok := s.cooldown[key]; ok && cooldown > 0 && now.Sub(last) < cooldown {
		s.mu.Unlock()
		return false
	}
	s.cooldown[key] = now
	if s.lastPrune.IsZero() || now.Sub(s.lastPrune) >= cooldownPruneInterval {
		s.pruneCooldownLocked(now)
	}
	s.nextID++
	alert := Alert{
		ID:       s.nextID,
		Rule:     rule,
		Severity: severity,
		Message:  message,
		Labels:   cloneLabels(labels),
		FiredAt:  now,
	}
	s.alerts = append([]Alert{alert}, s.alerts...)
	if len(s.alerts) > maxAlerts {
		s.alerts = s.alerts[:maxAlerts]
	}
	webhook := s.webhook
	notifier := s.notifier
	s.mu.Unlock()

	if s.logger != nil {
		s.logger.Warn("alert fired", "rule", rule, "severity", severity, "message", message, "labels", labels)
	}
	metrics.Default.Inc("freetoken_alerts_total", map[string]string{"rule": rule, "severity": severity})
	metrics.Default.Set("freetoken_alerts_last_fired_timestamp_seconds", float64(now.Unix()), map[string]string{"rule": rule})
	if webhook != "" {
		payload, _ := json.Marshal(alert)
		go s.postWebhook(webhook, alert.Rule, payload)
	}
	if notifier != nil {
		go notifier(alert)
	}
	return true
}

func (s *Service) postWebhook(url, rule string, payload []byte) {
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		s.logWebhookError(err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "freetoken-alerts/1")
	req.Header.Set("X-Freetoken-Alert", rule)
	resp, err := s.client.Do(req)
	if err != nil {
		s.logWebhookError(err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if s.logger != nil {
			s.logger.Warn("alert webhook returned non-2xx", "status", resp.StatusCode, "rule", rule)
		}
	}
}

func (s *Service) logWebhookError(err error) {
	if s.logger != nil {
		s.logger.Warn("alert webhook delivery failed", "error", err)
	}
}

// List returns recent alerts, newest first.
func (s *Service) List(limit int) []Alert {
	if s == nil {
		return []Alert{}
	}
	if limit <= 0 || limit > maxAlerts {
		limit = 100
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.alerts) < limit {
		limit = len(s.alerts)
	}
	out := make([]Alert, limit)
	copy(out, s.alerts[:limit])
	return out
}

// Count returns the number of stored alerts.
func (s *Service) Count() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.alerts)
}

// pruneCooldownLocked removes expired cooldown entries so high-cardinality
// label combinations cannot grow the map indefinitely. Caller holds s.mu.
func (s *Service) pruneCooldownLocked(now time.Time) {
	for k, last := range s.cooldown {
		if now.Sub(last) > cooldownRetention {
			delete(s.cooldown, k)
		}
	}
	s.lastPrune = now
}

func canonicalLabels(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(labels[k])
	}
	return b.String()
}

func cloneLabels(labels map[string]string) map[string]string {
	if len(labels) == 0 {
		return nil
	}
	out := make(map[string]string, len(labels))
	for k, v := range labels {
		out[k] = v
	}
	return out
}
