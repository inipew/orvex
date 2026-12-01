package observability

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"

	"go.uber.org/zap"
)

func TestRingBufferBoundsAndRedaction(t *testing.T) {
	rb := NewRingBuffer(DefaultRingBufferEntries)

	// 1. Circular capacity bound (200 entries).
	for i := 0; i < DefaultRingBufferEntries+50; i++ {
		_, _ = fmt.Fprintf(rb, "line-%03d\n", i)
	}
	tail := rb.Tail(DefaultRingBufferEntries + 10)
	if len(tail) != DefaultRingBufferEntries {
		t.Fatalf("Tail len = %d, want %d", len(tail), DefaultRingBufferEntries)
	}
	if tail[0] != "line-050" || tail[len(tail)-1] != "line-249" {
		t.Fatalf("unexpected circular bounds: first=%q last=%q", tail[0], tail[len(tail)-1])
	}

	// 1b. Capacity above DefaultRingBufferEntries is clamped to 200.
	rbClamped := NewRingBuffer(DefaultRingBufferEntries + 500)
	for i := 0; i < DefaultRingBufferEntries+50; i++ {
		_, _ = fmt.Fprintf(rbClamped, "clamped-%03d\n", i)
	}
	if clampedTail := rbClamped.Tail(DefaultRingBufferEntries + 50); len(clampedTail) != DefaultRingBufferEntries {
		t.Fatalf("clamped Tail len = %d, want %d", len(clampedTail), DefaultRingBufferEntries)
	}

	// 2. Per-line 512-byte UTF-8-safe truncation.
	rb2 := NewRingBuffer(4)
	longLine := strings.Repeat("a", MaxRingBufferLineBytes+100)
	_, _ = rb2.Write([]byte(longLine + "\n"))
	got := rb2.Tail(1)
	if len(got) != 1 || len(got[0]) > MaxRingBufferLineBytes || !strings.HasSuffix(got[0], "...") {
		t.Fatalf("expected <= %d byte truncated line, got %+v", MaxRingBufferLineBytes, got)
	}

	// 3. NewLogger redacts secrets BEFORE writing to RingBuffer.
	rb3 := NewRingBuffer(16)
	var out bytes.Buffer
	logger, _, err := NewLogger(Options{
		Level:      "info",
		Format:     "json",
		Output:     &out,
		RingBuffer: rb3,
	})
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	logger.Info("diag test",
		zap.String("token", "secret-bot-token-123"),
		zap.String("phone", "+15551234567"),
		zap.String("command", "ping"),
	)
	_ = logger.Sync()

	lines := rb3.Tail(10)
	if len(lines) != 1 {
		t.Fatalf("RingBuffer lines = %d, want 1", len(lines))
	}
	if strings.Contains(lines[0], "secret-bot-token-123") || strings.Contains(lines[0], "+15551234567") {
		t.Fatalf("secret leaked into RingBuffer: %s", lines[0])
	}
	if !strings.Contains(lines[0], `"command":"ping"`) {
		t.Fatalf("expected non-secret field preserved, got: %s", lines[0])
	}
}

func TestRingBufferConcurrentRace(t *testing.T) {
	rb := NewRingBuffer(32)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = fmt.Fprintf(rb, "worker-%d-msg-%d\n", id, j)
				_ = rb.Tail(10)
			}
		}(i)
	}
	wg.Wait()
}
