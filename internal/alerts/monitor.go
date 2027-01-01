package alerts

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/316878750/freetoken/internal/store"
)

// Monitor evaluates windowed alert rules against usage_events.
type Monitor struct {
	store        *store.Store
	alerts       *Service
	logger       *slog.Logger
	window       time.Duration
	minRequests  int64
	minErrors5xx int64
	minRatio     float64
	cooldown     time.Duration
	interval     time.Duration
	now          func() time.Time
}

// NewMonitor returns a monitor with the default thresholds: within the last
// 5 minutes a channel must have at least 5 requests, at least 5 upstream 5xx
// responses and a 5xx ratio of at least 25%.
func NewMonitor(st *store.Store, svc *Service, logger *slog.Logger) *Monitor {
	return &Monitor{
		store:        st,
		alerts:       svc,
		logger:       logger,
		window:       5 * time.Minute,
		minRequests:  5,
		minErrors5xx: 5,
		minRatio:     0.25,
		cooldown:     10 * time.Minute,
		interval:     time.Minute,
		now:          time.Now,
	}
}

// Check evaluates the 5xx spike rule once and returns the alerts fired.
func (m *Monitor) Check(ctx context.Context) []Alert {
	if m == nil || m.store == nil || m.alerts == nil {
		return nil
	}
	now := m.now().UTC()
	rows, err := m.store.ProviderErrorRatesSince(ctx, now.Add(-m.window))
	if err != nil {
		if m.logger != nil {
			m.logger.Warn("alert monitor query failed", "error", err)
		}
		return nil
	}
	var fired []Alert
	for _, r := range rows {
		if r.Total < m.minRequests || r.Errors5xx < m.minErrors5xx {
			continue
		}
		ratio := float64(r.Errors5xx) / float64(r.Total)
		if ratio < m.minRatio {
			continue
		}
		msg := fmt.Sprintf("upstream 5xx rate is %.0f%% on channel %s (%d of %d requests in the last %s)",
			ratio*100, r.ProviderID, r.Errors5xx, r.Total, m.window)
		labels := map[string]string{"provider": r.ProviderID, "window": m.window.String()}
		if m.alerts.Fire(RuleUpstream5xxSpike, "critical", msg, labels, m.cooldown) {
			fired = append(fired, m.alerts.List(1)[0])
		}
	}
	return fired
}

// Run evaluates the monitor on a ticker until ctx is cancelled.
func (m *Monitor) Run(ctx context.Context) {
	if m == nil {
		return
	}
	t := time.NewTicker(m.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.Check(ctx)
		}
	}
}
