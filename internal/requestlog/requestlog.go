// Package requestlog persists HTTP access log records to PostgreSQL using a
// bounded buffer and background batch writer so hot requests never block on
// database writes.
package requestlog

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/316878750/freetoken/internal/metrics"
	"github.com/316878750/freetoken/internal/store"
)

// Writer buffers request log records and flushes them in batches.
type Writer struct {
	st      *store.Store
	logger  *slog.Logger
	ch      chan metrics.RequestLog
	done    chan struct{}
	stopped atomic.Bool
	dropped atomic.Int64
}

// NewWriter creates a buffered writer. Call Run in a goroutine to start it.
func NewWriter(st *store.Store, logger *slog.Logger) *Writer {
	metrics.Default.Set("freetoken_request_logs_dropped_total", 0, nil)
	return &Writer{
		st:     st,
		logger: logger,
		ch:     make(chan metrics.RequestLog, 4096),
		done:   make(chan struct{}),
	}
}

// Enqueue is non-blocking and safe to pass to metrics.SetRequestLogSink.
func (w *Writer) Enqueue(l metrics.RequestLog) {
	if w == nil || w.stopped.Load() {
		return
	}
	select {
	case w.ch <- l:
	default:
		d := w.dropped.Add(1)
		metrics.Default.Set("freetoken_request_logs_dropped_total", float64(d), nil)
	}
}

// Dropped returns how many records were dropped because the buffer was full.
func (w *Writer) Dropped() int64 { return w.dropped.Load() }

// Run consumes records until ctx is cancelled, then flushes what is left.
func (w *Writer) Run(ctx context.Context) {
	if w == nil {
		return
	}
	defer close(w.done)
	batch := make([]metrics.RequestLog, 0, 100)
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	flush := func() {
		if len(batch) == 0 {
			return
		}
		bctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		rows := make([]store.RequestLogInput, 0, len(batch))
		for _, l := range batch {
			rows = append(rows, store.RequestLogInput{
				RequestID: l.RequestID, Plane: l.Plane, Method: l.Method, Path: l.Path, Route: l.Route,
				Status: l.Status, DurationMS: l.DurationMS, Bytes: l.Bytes, IP: l.IP, UserAgent: l.UserAgent,
				UserID: l.UserID, ProviderID: l.ProviderID, ModelID: l.ModelID, ErrorCode: l.ErrorCode, CreatedAt: l.CreatedAt,
			})
		}
		if err := w.st.InsertRequestLogs(bctx, rows); err != nil {
			// A failed batch is dropped from the buffer; count it as lost so the
			// drop metric reflects both queue overflow and DB write failures.
			d := w.dropped.Add(int64(len(rows)))
			metrics.Default.Set("freetoken_request_logs_dropped_total", float64(d), nil)
			if w.logger != nil {
				w.logger.Warn("persist request logs failed", "count", len(rows), "dropped_total", d, "error", err)
			}
		}
		cancel()
		batch = batch[:0]
		metrics.Default.Set("freetoken_request_logs_queue_depth", float64(len(w.ch)), nil)
	}
	for {
		select {
		case <-ctx.Done():
			w.stopped.Store(true)
			// Drain remaining queued items (bounded) and flush.
			for {
				select {
				case l := <-w.ch:
					batch = append(batch, l)
				default:
					flush()
					return
				}
			}
		case l := <-w.ch:
			batch = append(batch, l)
			if len(batch) >= 100 {
				flush()
			}
		case <-t.C:
			flush()
		}
	}
}
