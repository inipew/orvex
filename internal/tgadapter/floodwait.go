// Package tgadapter provides thin ORVEX policy adapters and lifecycle wiring
// around gotd/td.
package tgadapter

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

const (
	// DefaultMaxFloodWaitSleep is the maximum FLOOD_WAIT duration the middleware
	// will sleep out before failing fast.
	DefaultMaxFloodWaitSleep = 30 * time.Second
	// DefaultMaxFloodWaitMethods bounds the number of tracked method cooldowns.
	DefaultMaxFloodWaitMethods = 256
)

// ErrFloodWaitExceeded is returned when an active cooldown or FLOOD_WAIT exceeds
// MaxFloodWaitSleep.
var ErrFloodWaitExceeded = errors.New("tgadapter: flood wait exceeds max sleep")

// FloodWaitError describes a fail-fast rejection due to an active cooldown
// exceeding MaxFloodWaitSleep.
type FloodWaitError struct {
	MethodID uint32
	Wait     time.Duration
}

func (e *FloodWaitError) Error() string {
	return fmt.Sprintf("tgadapter: method 0x%x cooldown %s exceeds max sleep", e.MethodID, e.Wait)
}

func (e *FloodWaitError) Unwrap() error {
	return ErrFloodWaitExceeded
}

// FloodWaitOptions configures FloodWaitMW.
type FloodWaitOptions struct {
	MaxSleep   time.Duration
	MaxMethods int
	Now        func() time.Time
}

// FloodWaitMW implements a thin, method-scoped FLOOD_WAIT cooldown policy
// without duplicating gotd's RPC engine or retry loop.
type FloodWaitMW struct {
	maxSleep   time.Duration
	maxMethods int
	now        func() time.Time

	mux           sync.Mutex
	cooldowns     map[uint32]time.Time
	overflowUntil time.Time
}

var _ telegram.Middleware = (*FloodWaitMW)(nil)

// NewFloodWaitMW creates a bounded method-scoped FLOOD_WAIT middleware.
func NewFloodWaitMW(opts FloodWaitOptions) *FloodWaitMW {
	maxSleep := opts.MaxSleep
	if maxSleep <= 0 {
		maxSleep = DefaultMaxFloodWaitSleep
	}
	maxMethods := opts.MaxMethods
	if maxMethods <= 0 {
		maxMethods = DefaultMaxFloodWaitMethods
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &FloodWaitMW{
		maxSleep:   maxSleep,
		maxMethods: maxMethods,
		now:        now,
		cooldowns:  make(map[uint32]time.Time),
	}
}

// Handle implements telegram.Middleware.
func (m *FloodWaitMW) Handle(next tg.Invoker) telegram.InvokeFunc {
	return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		methodID := extractTypeID(input)

		if err := m.waitIfNeeded(ctx, methodID); err != nil {
			return err
		}

		err := next.Invoke(ctx, input, output)
		if err != nil {
			if wait, ok := tgerr.AsFloodWait(err); ok {
				if wait <= 0 {
					wait = time.Second
				}
				m.recordFloodWait(methodID, wait)
			}
		}
		return err
	}
}

func (m *FloodWaitMW) waitIfNeeded(ctx context.Context, methodID uint32) error {
	for {
		now := m.now()
		m.mux.Lock()
		until := m.overflowUntil
		if methodUntil, ok := m.cooldowns[methodID]; ok && methodUntil.After(until) {
			until = methodUntil
		}
		m.mux.Unlock()

		if !now.Before(until) {
			return nil
		}

		wait := until.Sub(now)
		if wait > m.maxSleep {
			return &FloodWaitError{MethodID: methodID, Wait: wait}
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (m *FloodWaitMW) recordFloodWait(methodID uint32, wait time.Duration) {
	now := m.now()
	until := now.Add(wait)

	m.mux.Lock()
	defer m.mux.Unlock()

	for id, exp := range m.cooldowns {
		if !now.Before(exp) {
			delete(m.cooldowns, id)
		}
	}

	if cur, ok := m.cooldowns[methodID]; ok {
		if until.After(cur) {
			m.cooldowns[methodID] = until
		}
		return
	}

	if len(m.cooldowns) < m.maxMethods {
		m.cooldowns[methodID] = until
		return
	}

	// Capacity full of active cooldowns: never evict active entries; engage
	// monotonic fail-closed overflowUntil instead.
	if until.After(m.overflowUntil) {
		m.overflowUntil = until
	}
}

// ActiveCount returns the number of currently active method cooldowns.
func (m *FloodWaitMW) ActiveCount() int {
	now := m.now()
	m.mux.Lock()
	defer m.mux.Unlock()

	count := 0
	for _, exp := range m.cooldowns {
		if now.Before(exp) {
			count++
		}
	}
	return count
}

// OverflowActive reports whether the fail-closed overflow cooldown is active.
func (m *FloodWaitMW) OverflowActive() bool {
	now := m.now()
	m.mux.Lock()
	defer m.mux.Unlock()
	return now.Before(m.overflowUntil)
}

func extractTypeID(input bin.Encoder) uint32 {
	if t, ok := input.(interface{ TypeID() uint32 }); ok {
		return t.TypeID()
	}
	return 0
}
