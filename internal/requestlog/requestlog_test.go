package requestlog

import (
	"strings"
	"testing"

	"github.com/316878750/freetoken/internal/metrics"
)

func TestQueueOverflowExportedToMetrics(t *testing.T) {
	w := NewWriter(nil, nil)
	// Fill the 4096-slot buffer without a running consumer, then overflow it.
	for i := 0; i < 4096+7; i++ {
		w.Enqueue(metrics.RequestLog{Path: "/x"})
	}
	if w.Dropped() != 7 {
		t.Fatalf("dropped = %d, want 7", w.Dropped())
	}
	out := metrics.Default.Render()
	if !strings.Contains(out, "freetoken_request_logs_dropped_total") {
		t.Fatalf("metric missing from exposition:\n%s", out)
	}
}
