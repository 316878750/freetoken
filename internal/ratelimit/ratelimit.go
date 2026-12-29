// Package ratelimit provides a small in-memory fixed-window limiter used for
// authentication endpoints. It is intentionally process-local: a single
// instance is enough for the MVP and keeps the dependency surface tiny.
package ratelimit

import (
	"sync"
	"time"
)

type bucket struct {
	windowStart time.Time
	count       int
}

// Limiter allows at most Limit events per Window for a key.
type Limiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	buckets map[string]*bucket
	now     func() time.Time
}

// New creates a limiter allowing limit events per window per key.
func New(limit int, window time.Duration) *Limiter {
	return &Limiter{
		limit:   limit,
		window:  window,
		buckets: make(map[string]*bucket),
		now:     time.Now,
	}
}

// Allow records an event for key and reports whether it is within the limit.
func (l *Limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	b, ok := l.buckets[key]
	if !ok || now.Sub(b.windowStart) >= l.window {
		if len(l.buckets) > 10000 {
			for k, v := range l.buckets {
				if now.Sub(v.windowStart) >= l.window {
					delete(l.buckets, k)
				}
			}
		}
		l.buckets[key] = &bucket{windowStart: now, count: 1}
		return l.limit > 0
	}
	if b.count >= l.limit {
		return false
	}
	b.count++
	return true
}

// Reset clears the counter for key (for example after a successful login).
func (l *Limiter) Reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.buckets, key)
}
