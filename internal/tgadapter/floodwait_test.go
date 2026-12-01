package tgadapter

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tgerr"
)

type testMethod struct {
	id uint32
}

func (m testMethod) TypeID() uint32             { return m.id }
func (m testMethod) Encode(_ *bin.Buffer) error { return nil }

func TestFloodWaitMWMethodScopingAndConcurrency(t *testing.T) {
	mw := NewFloodWaitMW(FloodWaitOptions{
		MaxSleep:   5 * time.Second,
		MaxMethods: 16,
	})

	var methodACalls atomic.Int32
	var methodBCalls atomic.Int32
	invoker := telegram.InvokeFunc(func(_ context.Context, input bin.Encoder, _ bin.Decoder) error {
		switch extractTypeID(input) {
		case 0xAAAA:
			if methodACalls.Add(1) == 1 {
				return tgerr.New(420, "FLOOD_WAIT_1")
			}
			return nil
		case 0xBBBB:
			methodBCalls.Add(1)
			return nil
		default:
			return nil
		}
	})
	wrapped := mw.Handle(invoker)

	// Trigger FLOOD_WAIT_1 on method A.
	if err := wrapped.Invoke(context.Background(), testMethod{id: 0xAAAA}, nil); err == nil {
		t.Fatal("expected initial FLOOD_WAIT error on method A")
	}

	// Unrelated method B must succeed immediately without waiting.
	startB := time.Now()
	if err := wrapped.Invoke(context.Background(), testMethod{id: 0xBBBB}, nil); err != nil {
		t.Fatalf("method B failed: %v", err)
	}
	if time.Since(startB) > 100*time.Millisecond {
		t.Fatalf("unrelated method B blocked unexpectedly: %v", time.Since(startB))
	}

	// Concurrent callers for method A must observe the active cooldown.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			if err := wrapped.Invoke(context.Background(), testMethod{id: 0xAAAA}, nil); err != nil {
				t.Errorf("concurrent method A failed: %v", err)
			}
			if time.Since(start) < 500*time.Millisecond {
				t.Errorf("concurrent method A bypassed cooldown (%v)", time.Since(start))
			}
		}()
	}
	wg.Wait()
}

func TestFloodWaitMWContextCancellationAndMaxSleep(t *testing.T) {
	now := time.Unix(1000, 0)
	mw := NewFloodWaitMW(FloodWaitOptions{
		MaxSleep:   5 * time.Second,
		MaxMethods: 8,
		Now:        func() time.Time { return now },
	})

	// Seed a 3s cooldown on 0x1111; caller cancels after 20ms.
	mw.recordFloodWait(0x1111, 3*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	wrapped := mw.Handle(telegram.InvokeFunc(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		t.Fatal("invoker should not be called while canceled during cooldown")
		return nil
	}))
	if err := wrapped.Invoke(ctx, testMethod{id: 0x1111}, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}

	// Seed a 10s cooldown (> MaxSleep=5s) on 0x2222 -> fail fast.
	mw.recordFloodWait(0x2222, 10*time.Second)
	err := wrapped.Invoke(context.Background(), testMethod{id: 0x2222}, nil)
	if !errors.Is(err, ErrFloodWaitExceeded) {
		t.Fatalf("expected ErrFloodWaitExceeded, got %v", err)
	}
}

func TestFloodWaitMWCapacityOverflowNoActiveEvictionAndRecovery(t *testing.T) {
	var mux sync.Mutex
	now := time.Unix(2000, 0)
	getNow := func() time.Time {
		mux.Lock()
		defer mux.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mux.Lock()
		defer mux.Unlock()
		now = now.Add(d)
	}

	const maxMethods = 4
	mw := NewFloodWaitMW(FloodWaitOptions{
		MaxSleep:   2 * time.Second, // > 1s triggers fail-fast in preflight without real sleep
		MaxMethods: maxMethods,
		Now:        getNow,
	})

	// Race 8 distinct methods simultaneously through preflight at near/full capacity,
	// all returning FLOOD_WAIT_5 (> MaxSleep=2s so subsequent preflights fail fast).
	wrapped := mw.Handle(telegram.InvokeFunc(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		return tgerr.New(420, "FLOOD_WAIT_5")
	}))

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id uint32) {
			defer wg.Done()
			_ = wrapped.Invoke(context.Background(), testMethod{id: 0x5000 + id}, nil)
		}(uint32(i))
	}
	wg.Wait()

	// Exactly maxMethods active cooldowns retained (no active eviction) AND overflowUntil active.
	if got := mw.ActiveCount(); got != maxMethods {
		t.Fatalf("ActiveCount() = %d, want %d", got, maxMethods)
	}
	if !mw.OverflowActive() {
		t.Fatal("expected OverflowActive() == true when capacity saturated by active cooldowns")
	}

	// Unrecorded method 0x9999 must be blocked by overflowUntil (fail-fast ErrFloodWaitExceeded).
	if err := wrapped.Invoke(context.Background(), testMethod{id: 0x9999}, nil); !errors.Is(err, ErrFloodWaitExceeded) {
		t.Fatalf("expected ErrFloodWaitExceeded for unrecorded method during overflow, got %v", err)
	}

	// Advance clock past 5s cooldown -> overflow and expired entries recover cleanly.
	advance(6 * time.Second)
	if mw.OverflowActive() {
		t.Fatal("expected OverflowActive() == false after expiry")
	}
	if got := mw.ActiveCount(); got != 0 {
		t.Fatalf("ActiveCount() after expiry = %d, want 0", got)
	}

	okWrapped := mw.Handle(telegram.InvokeFunc(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		return nil
	}))
	if err := okWrapped.Invoke(context.Background(), testMethod{id: 0x9999}, nil); err != nil {
		t.Fatalf("expected recovery after expiry, got %v", err)
	}
}
