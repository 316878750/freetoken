package httpapi

import (
	"errors"
	"io"
	"testing"
	"time"
)

func TestIdleTimeoutBody(t *testing.T) {
	// A stalled reader must unblock with errStreamIdleTimeout.
	pr, pw := io.Pipe()
	defer pr.Close()
	defer pw.Close()
	b := &idleTimeoutBody{rc: pr, d: 80 * time.Millisecond}
	start := time.Now()
	_, err := b.Read(make([]byte, 16))
	if !errors.Is(err, errStreamIdleTimeout) {
		t.Fatalf("expected errStreamIdleTimeout, got %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("idle timeout took too long")
	}

	// Active stream delivering data before timeout must read normally.
	pr2, pw2 := io.Pipe()
	defer pr2.Close()
	go func() {
		_, _ = pw2.Write([]byte("data: {}\n\n"))
		_ = pw2.Close()
	}()
	b2 := &idleTimeoutBody{rc: pr2, d: time.Second}
	buf := make([]byte, 64)
	n, err := b2.Read(buf)
	if n != len("data: {}\n\n") || (err != nil && !errors.Is(err, io.EOF)) {
		t.Fatalf("active read got n=%d err=%v", n, err)
	}
}

func TestDebugSSEForcedOffInProduction(t *testing.T) {
	t.Setenv("FREETOKEN_DEBUG_SSE", "1")
	s := &Server{env: "production"}
	if s.debugSSE() {
		t.Fatal("debug SSE must be disabled in production")
	}
	s.env = "development"
	if !s.debugSSE() {
		t.Fatal("debug SSE should be enabled in development when opted in")
	}
}
