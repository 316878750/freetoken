package alerts

import (
	"testing"
	"time"
)

func TestCooldownSuppressionAndPruning(t *testing.T) {
	s := New(nil, "")
	base := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return base }

	if !s.Fire("r", "warning", "m", map[string]string{"k": "1"}, time.Minute) {
		t.Fatal("first fire should pass")
	}
	if s.Fire("r", "warning", "m", map[string]string{"k": "1"}, time.Minute) {
		t.Fatal("second fire within cooldown must be suppressed")
	}

	// Insert a stale entry, then jump 25h forward so pruning runs.
	s.cooldown["stale|k=x"] = base
	base = base.Add(25 * time.Hour)
	s.Fire("r2", "warning", "m", map[string]string{"k": "2"}, time.Minute)

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.cooldown["stale|k=x"]; ok {
		t.Fatalf("stale cooldown entry was not pruned (size=%d)", len(s.cooldown))
	}
	if _, ok := s.cooldown["r2|k=2"]; !ok {
		t.Fatalf("fresh cooldown entry must be kept")
	}
}
