// Package health periodically probes every enabled upstream API key through
// the gateway's /models check, records results, updates the key status and
// fires alerts when a key becomes invalid.
package health

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/316878750/freetoken/internal/alerts"
	"github.com/316878750/freetoken/internal/gateway"
	"github.com/316878750/freetoken/internal/metrics"
	"github.com/316878750/freetoken/internal/store"
)

// Result is the outcome of probing one upstream API key.
type Result struct {
	KeyID          string    `json:"key_id"`
	ProviderID     string    `json:"provider_id"`
	Label          string    `json:"label"`
	KeyHint        string    `json:"key_hint"`
	PreviousStatus string    `json:"previous_status"`
	Status         string    `json:"status"`
	Detail         string    `json:"detail,omitempty"`
	LatencyMS      int       `json:"latency_ms"`
	CheckedAt      time.Time `json:"checked_at"`
}

// Report is the summary of one health-check sweep.
type Report struct {
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	DurationMS int64     `json:"duration_ms"`
	Total      int       `json:"total"`
	OK         int       `json:"ok"`
	Invalid    int       `json:"invalid"`
	Other      int       `json:"other"`
	Results    []Result  `json:"results"`
}

// Checker runs periodic health checks over the upstream API key pool.
type Checker struct {
	store    *store.Store
	gw       *gateway.Gateway
	alerts   *alerts.Service
	logger   *slog.Logger
	interval time.Duration
	now      func() time.Time

	mu      sync.Mutex
	running bool
	last    *Report
}

// New constructs a Checker. interval <= 0 disables the background loop but
// manual checks remain available.
func New(st *store.Store, gw *gateway.Gateway, svc *alerts.Service, logger *slog.Logger, interval time.Duration) *Checker {
	return &Checker{store: st, gw: gw, alerts: svc, logger: logger, interval: interval, now: time.Now}
}

// Interval returns the configured background check interval.
func (c *Checker) Interval() time.Duration { return c.interval }

// Last returns the most recent report, or nil when no check has run yet.
func (c *Checker) Last() *Report {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last == nil {
		return nil
	}
	cp := *c.last
	cp.Results = append([]Result(nil), c.last.Results...)
	return &cp
}

// Check probes every enabled upstream API key once. Concurrent calls return
// the previous report instead of piling up probes.
func (c *Checker) Check(ctx context.Context) *Report {
	if c == nil || c.store == nil || c.gw == nil {
		return nil
	}
	c.mu.Lock()
	if c.running {
		c.mu.Unlock()
		return c.Last()
	}
	c.running = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.running = false
		c.mu.Unlock()
	}()

	started := c.now().UTC()
	report := &Report{StartedAt: started, Results: []Result{}}
	keys, err := c.store.ListEnabledUpstreamAPIKeys(ctx)
	if err != nil {
		if c.logger != nil {
			c.logger.Warn("health check list keys failed", "error", err)
		}
		report.FinishedAt = c.now().UTC()
		report.DurationMS = report.FinishedAt.Sub(started).Milliseconds()
		c.storeReport(report)
		return report
	}
	for _, key := range keys {
		if ctx.Err() != nil {
			break
		}
		probeStart := c.now()
		status, detail := c.gw.TestUpstreamAPIKey(ctx, key)
		latency := int(c.now().Sub(probeStart).Milliseconds())
		checkedAt := c.now().UTC()
		res := Result{
			KeyID:          key.ID.String(),
			ProviderID:     key.ProviderID,
			Label:          key.Label,
			KeyHint:        key.KeyHint,
			PreviousStatus: key.Status,
			Status:         status,
			Detail:         detail,
			LatencyMS:      latency,
			CheckedAt:      checkedAt,
		}
		report.Results = append(report.Results, res)
		report.Total++
		switch status {
		case "ok":
			report.OK++
		case "invalid":
			report.Invalid++
		default:
			report.Other++
		}
		bg, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = c.store.InsertUpstreamKeyCheck(bg, key.ID, key.ProviderID, status, detail, latency)
		cancel()
		metrics.Default.Inc("freetoken_health_checks_total", map[string]string{"provider": key.ProviderID, "status": status})

		if status == "invalid" && key.Status != "invalid" && c.alerts != nil {
			c.alerts.Fire(alerts.RuleUpstreamKeyInvalid, "critical",
				fmt.Sprintf("scheduled health check marked upstream API key %s (%s) on channel %s as invalid: %s", key.KeyHint, key.Label, key.ProviderID, detail),
				map[string]string{"provider": key.ProviderID, "key_id": key.ID.String(), "source": "health_check"}, 30*time.Minute)
		}
		if status == "ok" && key.Status == "invalid" && c.logger != nil {
			c.logger.Info("upstream API key recovered", "provider", key.ProviderID, "key_id", key.ID.String(), "key_hint", key.KeyHint)
		}
	}
	report.FinishedAt = c.now().UTC()
	report.DurationMS = report.FinishedAt.Sub(started).Milliseconds()
	metrics.Default.Set("freetoken_health_keys_total", float64(report.Total), nil)
	metrics.Default.Set("freetoken_health_keys_ok", float64(report.OK), nil)
	metrics.Default.Set("freetoken_health_keys_invalid", float64(report.Invalid), nil)
	c.storeReport(report)
	if c.logger != nil {
		c.logger.Info("upstream key health check finished", "total", report.Total, "ok", report.OK, "invalid", report.Invalid, "duration_ms", report.DurationMS)
	}
	return c.Last()
}

func (c *Checker) storeReport(r *Report) {
	c.mu.Lock()
	c.last = r
	c.mu.Unlock()
}

// Run performs an initial check and then re-checks on the configured interval
// until ctx is cancelled.
func (c *Checker) Run(ctx context.Context) {
	if c == nil || c.interval <= 0 {
		return
	}
	c.Check(ctx)
	t := time.NewTicker(c.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.Check(ctx)
		}
	}
}
