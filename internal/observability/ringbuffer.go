package observability

import (
	"bytes"
	"sync"
	"unicode/utf8"
)

const (
	// DefaultRingBufferEntries is the fixed capacity of the in-memory redacted log buffer.
	DefaultRingBufferEntries = 200
	// MaxRingBufferLineBytes bounds each stored log line in bytes.
	MaxRingBufferLineBytes = 512
)

// RingBuffer is a thread-safe, bounded circular buffer of redacted log lines.
type RingBuffer struct {
	mu      sync.Mutex
	maxSize int
	lines   []string
	next    int
	count   int
}

// NewRingBuffer constructs a RingBuffer with capacity maxEntries, defaulting to
// DefaultRingBufferEntries when <= 0 and clamping to DefaultRingBufferEntries.
func NewRingBuffer(maxEntries int) *RingBuffer {
	if maxEntries <= 0 || maxEntries > DefaultRingBufferEntries {
		maxEntries = DefaultRingBufferEntries
	}
	return &RingBuffer{
		maxSize: maxEntries,
		lines:   make([]string, maxEntries),
	}
}

// Write implements io.Writer, trimming trailing newlines and bounding each line
// to MaxRingBufferLineBytes UTF-8-safely.
func (r *RingBuffer) Write(p []byte) (int, error) {
	if r == nil {
		return len(p), nil
	}
	trimmed := bytes.TrimRight(p, "\r\n")
	if len(trimmed) == 0 {
		return len(p), nil
	}

	line := truncateUTF8(string(trimmed), MaxRingBufferLineBytes)

	r.mu.Lock()
	r.lines[r.next] = line
	r.next = (r.next + 1) % r.maxSize
	if r.count < r.maxSize {
		r.count++
	}
	r.mu.Unlock()
	return len(p), nil
}

// Tail returns up to n most recent log lines in chronological order.
func (r *RingBuffer) Tail(n int) []string {
	if r == nil || n <= 0 {
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.count == 0 {
		return nil
	}
	if n > r.count {
		n = r.count
	}
	out := make([]string, n)
	start := (r.next - n + r.maxSize) % r.maxSize
	for i := 0; i < n; i++ {
		out[i] = r.lines[(start+i)%r.maxSize]
	}
	return out
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		limit := maxBytes
		for limit > 0 && !utf8.RuneStart(s[limit]) {
			limit--
		}
		return s[:limit]
	}
	limit := maxBytes - len(ellipsis)
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + ellipsis
}
