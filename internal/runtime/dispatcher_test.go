package runtime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/tg"
)

func newMsgUpdate(peer tg.PeerClass, id int, text string) *tg.UpdateNewMessage {
	return &tg.UpdateNewMessage{
		Message: &tg.Message{
			ID:      id,
			PeerID:  peer,
			Message: text,
			Date:    1700000000,
		},
		Pts:      id,
		PtsCount: 1,
	}
}

func TestDispatcherValidationAndPeerKeyIsolation(t *testing.T) {
	if _, err := NewDispatcher(DispatcherConfig{}); err == nil {
		t.Fatal("expected error when ClassAHandler is nil")
	}
	if _, err := NewDispatcher(DispatcherConfig{
		ShardQueueCapacity: 3,
		ClassAHandler:      func(context.Context, WorkItem) error { return nil },
	}); err == nil {
		t.Fatal("expected error when ShardQueueCapacity < 4")
	}
	if _, err := NewDispatcher(DispatcherConfig{
		NumShards:     maxNumShards + 1,
		ClassAHandler: func(context.Context, WorkItem) error { return nil },
	}); err == nil {
		t.Fatal("expected error when NumShards > maxNumShards")
	}
	if _, err := NewDispatcher(DispatcherConfig{
		ShardQueueCapacity: maxShardQueueCapacity + 1,
		ClassAHandler:      func(context.Context, WorkItem) error { return nil },
	}); err == nil {
		t.Fatal("expected error when ShardQueueCapacity > maxShardQueueCapacity")
	}

	// Peer type collision check (#15): PeerUser(42), PeerChat(42), PeerChannel(42) are distinct keys.
	u := PeerKey{Kind: PeerUser, ID: 42}
	c := PeerKey{Kind: PeerChat, ID: 42}
	ch := PeerKey{Kind: PeerChannel, ID: 42}
	if u == c || u == ch || c == ch {
		t.Fatalf("PeerKey collision across kinds: %+v %+v %+v", u, c, ch)
	}
	g1 := PeerKey{Kind: PeerGlobal, ID: 1}
	g2 := PeerKey{Kind: PeerGlobal, ID: 99}
	if g1.ShardIndex(16) != g2.ShardIndex(16) {
		t.Fatalf("PeerGlobal must normalize ID to 0 for shard routing")
	}
}

func TestDispatcherBatchesEnvelopesAndOrdering(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var gotOrder []int
	var gotEntities []EntityContext

	d, err := NewDispatcher(DispatcherConfig{
		NumShards:          4,
		ShardQueueCapacity: 8,
		ClassAAckDeadline:  time.Second,
		ClassAHandler: func(_ context.Context, w WorkItem) error {
			mu.Lock()
			defer mu.Unlock()
			if upd, ok := w.Update.(*tg.UpdateNewMessage); ok {
				gotOrder = append(gotOrder, upd.Message.(*tg.Message).ID)
			}
			gotEntities = append(gotEntities, w.Entities)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	if err := d.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = d.Close(ctx) }()

	// #10, #12, #13, #16: Mixed batch with same-peer Class A items + Class B item + Users/Chats context.
	user := &tg.User{ID: 101, FirstName: "Alice"}
	chat := &tg.Chat{ID: 202, Title: "TestGroup"}
	peer := &tg.PeerUser{UserID: 101}

	batch := &tg.Updates{
		Users: []tg.UserClass{user},
		Chats: []tg.ChatClass{chat},
		Date:  1700000123,
		Seq:   55,
		Updates: []tg.UpdateClass{
			newMsgUpdate(peer, 1, "first"),
			&tg.UpdateUserTyping{UserID: 101, Action: &tg.SendMessageTypingAction{}},
			newMsgUpdate(peer, 2, "second"),
			newMsgUpdate(peer, 3, "third"),
		},
	}

	if err := d.Handle(ctx, batch); err != nil {
		t.Fatalf("Handle mixed batch: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotOrder) != 3 || gotOrder[0] != 1 || gotOrder[1] != 2 || gotOrder[2] != 3 {
		t.Fatalf("Class A same-peer order = %v, want [1 2 3]", gotOrder)
	}
	for i, ent := range gotEntities {
		if len(ent.Users) != 1 || len(ent.Chats) != 1 || ent.Date != 1700000123 || ent.Seq != 55 {
			t.Fatalf("item %d lost EntityContext: %+v", i, ent)
		}
	}

	// #11: Pure Class B batch returns nil immediately.
	pureB := &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateUserTyping{UserID: 101, Action: &tg.SendMessageTypingAction{}},
			&tg.UpdateUserStatus{UserID: 101, Status: &tg.UserStatusOnline{}},
		},
	}
	if err := d.Handle(ctx, pureB); err != nil {
		t.Fatalf("Handle pure Class B: %v", err)
	}
}

func TestDispatcherUpdatesTooLongControlSignal(t *testing.T) {
	ctx := context.Background()
	d, err := NewDispatcher(DispatcherConfig{
		NumShards:          2,
		ShardQueueCapacity: 4,
		ClassAHandler:      func(context.Context, WorkItem) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	if err := d.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = d.Close(ctx) }()

	// #28: UpdatesTooLong must never enter Class B shedding lane.
	if err := d.Handle(ctx, &tg.UpdatesTooLong{}); err != nil {
		t.Fatalf("Handle(UpdatesTooLong) = %v, want nil", err)
	}
	if got := d.Metrics().UnexpectedUpdatesTooLong.Load(); got != 1 {
		t.Fatalf("UnexpectedUpdatesTooLong = %d, want 1", got)
	}
	if got := d.Metrics().ClassBShed.Load(); got != 0 {
		t.Fatalf("ClassBShed = %d, want 0 (UpdatesTooLong must not shed as Class B)", got)
	}
	if got := d.Metrics().ClassBAdmitted.Load(); got != 0 {
		t.Fatalf("ClassBAdmitted = %d, want 0", got)
	}
}

func TestDispatcherClassBQuotaPriorityHeadroomAndBoundary(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Single shard with Q=4 -> classBMax = floor(0.75 * 4) = 3, Class A headroom = 1.
	workerGate := make(chan struct{})
	inFlightEntered := make(chan struct{})
	var orderMu sync.Mutex
	var execOrder []string

	d, err := NewDispatcher(DispatcherConfig{
		NumShards:          1,
		ShardQueueCapacity: 4,
		ClassAAckDeadline:  time.Second,
		ClassAHandler: func(_ context.Context, w WorkItem) error {
			upd := w.Update.(*tg.UpdateNewMessage)
			msg := upd.Message.(*tg.Message)
			if msg.Message == "hold" {
				close(inFlightEntered)
				<-workerGate
			}
			orderMu.Lock()
			execOrder = append(execOrder, msg.Message)
			orderMu.Unlock()
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	if err := d.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = d.Close(ctx) }()

	// Occupy the single shard worker with "hold" so queues fill deterministically.
	holdErrCh := make(chan error, 1)
	go func() {
		holdErrCh <- d.Handle(ctx, &tg.UpdateShortMessage{ID: 1, UserID: 1, Message: "hold"})
	}()
	<-inFlightEntered

	// #18 & #34: Admit 4 Class B items; only 3 (classBMax) fit, 4th is shed.
	pureB := &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateUserTyping{UserID: 1, Action: &tg.SendMessageTypingAction{}},
			&tg.UpdateUserTyping{UserID: 2, Action: &tg.SendMessageTypingAction{}},
			&tg.UpdateUserTyping{UserID: 3, Action: &tg.SendMessageTypingAction{}},
			&tg.UpdateUserTyping{UserID: 4, Action: &tg.SendMessageTypingAction{}},
		},
	}
	if err := d.Handle(ctx, pureB); err != nil {
		t.Fatalf("Handle Class B burst: %v", err)
	}
	if got := d.Metrics().ClassBAdmitted.Load(); got != 3 {
		t.Fatalf("ClassBAdmitted = %d, want 3", got)
	}
	if got := d.Metrics().ClassBShed.Load(); got != 1 {
		t.Fatalf("ClassBShed = %d, want 1", got)
	}

	// #26: Even with 3 Class B items queued, Class A still admits into reserved headroom (Q - classBMax = 1)
	// and executes BEFORE the queued Class B items due to strict priority dequeue.
	priorityDone := make(chan error, 1)
	go func() {
		priorityDone <- d.Handle(ctx, &tg.UpdateShortMessage{ID: 2, UserID: 2, Message: "priority-A"})
	}()

	// Wait until Class A is admitted into the shard before releasing workerGate.
	waitAdmitted2(t, d, priorityDone)

	close(workerGate)
	if err := <-holdErrCh; err != nil {
		t.Fatalf("holdErrCh: %v", err)
	}
	if err := <-priorityDone; err != nil {
		t.Fatalf("priorityDone: %v", err)
	}

	orderMu.Lock()
	defer orderMu.Unlock()
	if len(execOrder) != 2 || execOrder[0] != "hold" || execOrder[1] != "priority-A" {
		t.Fatalf("execOrder = %v, want [hold priority-A]", execOrder)
	}
}

func TestDispatcherPreExecExpirationGuardAndSharedBatchDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// #19: Pre-execution expiration guard: queued Class A whose ackCtx expires before dequeue
	// must NEVER run its handler.
	gate := make(chan struct{})
	entered := make(chan struct{})
	var secondCalled atomic.Bool

	d, err := NewDispatcher(DispatcherConfig{
		NumShards:          1,
		ShardQueueCapacity: 4,
		ClassAAckDeadline:  50 * time.Millisecond,
		ClassAHandler: func(_ context.Context, w WorkItem) error {
			msg := w.Update.(*tg.UpdateNewMessage).Message.(*tg.Message)
			if msg.ID == 1 {
				close(entered)
				<-gate
				return nil
			}
			secondCalled.Store(true)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	if err := d.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = d.Close(ctx) }()

	// Use a long parent context for item 1, short deadline for item 2 via cancelled ctx.
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- d.Handle(ctx, &tg.UpdateShortMessage{ID: 1, UserID: 1, Message: "block"})
	}()
	<-entered

	item2Ctx, item2Cancel := context.WithCancel(ctx)
	secondDone := make(chan error, 1)
	go func() {
		secondDone <- d.Handle(item2Ctx, &tg.UpdateShortMessage{ID: 2, UserID: 2, Message: "expired-in-queue"})
	}()

	waitAdmitted2(t, d, secondDone)
	item2Cancel()

	if err := <-secondDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("secondDone = %v, want context.Canceled", err)
	}

	close(gate)
	<-firstDone

	if secondCalled.Load() {
		t.Fatal("expired queued Class A handler must NEVER be invoked")
	}
	if got := d.Metrics().ClassAQueueExpired.Load(); got != 1 {
		t.Fatalf("ClassAQueueExpired = %d, want 1", got)
	}
}

func TestDispatcherSharedBatchDeadlineAndConcurrentShards(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// #14 & #17: Distinct PeerKeys execute concurrently across shards under ONE shared ClassAAckDeadline.
	var active atomic.Int32
	bothRunning := make(chan struct{})
	release := make(chan struct{})

	d, err := NewDispatcher(DispatcherConfig{
		NumShards:          8,
		ShardQueueCapacity: 4,
		ClassAAckDeadline:  30 * time.Millisecond,
		ClassAHandler: func(hCtx context.Context, _ WorkItem) error {
			if active.Add(1) == 2 {
				close(bothRunning)
			}
			select {
			case <-release:
				return nil
			case <-hCtx.Done():
				return hCtx.Err()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	if err := d.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = d.Close(ctx) }()

	// Choose two peers that map to distinct shards.
	p1 := PeerKey{Kind: PeerUser, ID: 1}
	p2 := PeerKey{Kind: PeerChannel, ID: 2}
	for p2.ShardIndex(8) == p1.ShardIndex(8) {
		p2.ID++
	}

	batch := &tg.Updates{
		Updates: []tg.UpdateClass{
			newMsgUpdate(&tg.PeerUser{UserID: p1.ID}, 1, "a"),
			newMsgUpdate(&tg.PeerChannel{ChannelID: p2.ID}, 2, "b"),
		},
	}

	err = d.Handle(ctx, batch)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Handle shared deadline = %v, want context.DeadlineExceeded", err)
	}
	select {
	case <-bothRunning:
	default:
		t.Fatal("expected distinct-shard Class A items to execute concurrently")
	}
	close(release)
}

func TestDispatcherCooperativeAndUncooperativeShutdown(t *testing.T) {
	// #20: Cooperative shutdown discards queued Class B, fails queued Class A, joins workers.
	t.Run("cooperative_shutdown", func(t *testing.T) {
		ctx := context.Background()
		entered := make(chan struct{})
		release := make(chan struct{})

		d, err := NewDispatcher(DispatcherConfig{
			NumShards:          1,
			ShardQueueCapacity: 4,
			ClassAAckDeadline:  time.Second,
			ClassAHandler: func(hCtx context.Context, w WorkItem) error {
				msg := w.Update.(*tg.UpdateNewMessage).Message.(*tg.Message)
				if msg.ID == 1 {
					close(entered)
					select {
					case <-hCtx.Done():
						return hCtx.Err()
					case <-release:
						return nil
					}
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("NewDispatcher: %v", err)
		}
		if err := d.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}

		h1 := make(chan error, 1)
		go func() { h1 <- d.Handle(ctx, &tg.UpdateShortMessage{ID: 1, UserID: 1, Message: "in-flight"}) }()
		<-entered

		_ = d.Handle(ctx, &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateUserTyping{UserID: 1, Action: &tg.SendMessageTypingAction{}}}})
		h2 := make(chan error, 1)
		go func() { h2 <- d.Handle(ctx, &tg.UpdateShortMessage{ID: 2, UserID: 2, Message: "queued"}) }()
		waitAdmitted2(t, d, h2)

		closeCtx, closeCancel := context.WithTimeout(ctx, time.Second)
		defer closeCancel()
		if err := d.Close(closeCtx); err != nil {
			t.Fatalf("cooperative Close = %v, want nil", err)
		}
		if err := <-h2; !errors.Is(err, ErrDispatcherClosed) {
			t.Fatalf("queued Class A after Close = %v, want ErrDispatcherClosed", err)
		}
		<-h1
		if a, b := d.QueueDepths(); a != 0 || b != 0 {
			t.Fatalf("expected 0 queued depths after Close, got A=%d B=%d", a, b)
		}
		if err := d.Handle(ctx, &tg.UpdateShortMessage{ID: 3, UserID: 3, Message: "post-close"}); !errors.Is(err, ErrDispatcherClosed) {
			t.Fatalf("Handle after Close = %v, want ErrDispatcherClosed", err)
		}
	})

	// #21: Uncooperative handler ignoring ctx causes Close(ctx) to return ErrShutdownTimeout.
	t.Run("uncooperative_shutdown_timeout", func(t *testing.T) {
		ctx := context.Background()
		entered := make(chan struct{})
		unblock := make(chan struct{})

		d, err := NewDispatcher(DispatcherConfig{
			NumShards:          1,
			ShardQueueCapacity: 4,
			ClassAAckDeadline:  time.Second,
			ClassAHandler: func(_ context.Context, _ WorkItem) error {
				close(entered)
				<-unblock
				return nil
			},
		})
		if err != nil {
			t.Fatalf("NewDispatcher: %v", err)
		}
		if err := d.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}

		go func() { _ = d.Handle(ctx, &tg.UpdateShortMessage{ID: 1, UserID: 1, Message: "stuck"}) }()
		<-entered

		expiredCtx, cancel := context.WithCancel(ctx)
		cancel()
		if err := d.Close(expiredCtx); !errors.Is(err, ErrShutdownTimeout) {
			t.Fatalf("uncooperative Close = %v, want ErrShutdownTimeout", err)
		}
		close(unblock)
	})
}

func TestDispatcherConcurrentSamePeerRace(t *testing.T) {
	ctx := context.Background()
	var count atomic.Int32
	d, err := NewDispatcher(DispatcherConfig{
		NumShards:          4,
		ShardQueueCapacity: 8,
		ClassAAckDeadline:  time.Second,
		ClassAHandler: func(_ context.Context, _ WorkItem) error {
			count.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	if err := d.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = d.Close(ctx) }()

	// #29: Concurrent Handle calls targeting the same PeerKey under -race.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_ = d.Handle(ctx, &tg.UpdateShortMessage{ID: id + 1, UserID: 42, Message: "concurrent"})
		}(i)
	}
	wg.Wait()
	if count.Load() != 16 {
		t.Fatalf("count = %d, want 16", count.Load())
	}
}

func TestDispatcherConcurrentCloseAndTimeoutRetry(t *testing.T) {
	ctx := context.Background()
	entered := make(chan struct{})
	unblock := make(chan struct{})

	d, err := NewDispatcher(DispatcherConfig{
		NumShards:          1,
		ShardQueueCapacity: 4,
		ClassAAckDeadline:  5 * time.Second,
		ClassAHandler: func(_ context.Context, _ WorkItem) error {
			close(entered)
			<-unblock
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	if err := d.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	handleDone := make(chan error, 1)
	go func() {
		handleDone <- d.Handle(ctx, &tg.UpdateShortMessage{ID: 1, UserID: 1, Message: "hold"})
	}()
	<-entered

	// 1. First Close times out while worker is still blocked.
	t1Ctx, t1Cancel := context.WithCancel(ctx)
	t1Cancel()
	if err := d.Close(t1Ctx); !errors.Is(err, ErrShutdownTimeout) {
		t.Fatalf("first Close timeout = %v, want ErrShutdownTimeout", err)
	}

	// 2. Concurrent Close calls AFTER first Close returned ErrShutdownTimeout must
	// STILL wait for the blocked worker (never return nil early!).
	c2Err := make(chan error, 1)
	c3Err := make(chan error, 1)
	go func() { c2Err <- d.Close(ctx) }()
	go func() { c3Err <- d.Close(ctx) }()

	select {
	case err := <-c2Err:
		t.Fatalf("concurrent Close #2 returned early while worker still active: %v", err)
	default:
	}

	// 3. Unblock worker; all waiting Close callers return nil.
	close(unblock)
	for idx, ch := range []chan error{c2Err, c3Err} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("Close #%d = %v, want nil", idx+2, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for Close #%d", idx+2)
		}
	}
	<-handleDone
}

func TestDispatcherStartCloseReadinessOrdering(t *testing.T) {
	// 1. Forced interleaving via revision ordering: delayed Start(true) publication
	// arriving AFTER Close(false) must be suppressed.
	var mu sync.Mutex
	var readyHistory []bool
	var currentReady bool

	d, err := NewDispatcher(DispatcherConfig{
		NumShards:          1,
		ShardQueueCapacity: 4,
		ClassAHandler:      func(context.Context, WorkItem) error { return nil },
		OnReadyChange: func(_ uint64, accepting bool) {
			mu.Lock()
			readyHistory = append(readyHistory, accepting)
			currentReady = accepting
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	// Simulate Start(rev=1) delayed until after Close(rev=2) won the lifecycle transition.
	d.mu.Lock()
	d.started = true
	d.closed = true
	d.accepting = false
	d.readyRev = 2
	d.mu.Unlock()
	d.publishReadiness(2, false)
	d.publishReadiness(1, true)

	mu.Lock()
	if currentReady || len(readyHistory) != 1 || readyHistory[0] != false {
		t.Fatalf("expected only [false] published, got history=%v current=%v", readyHistory, currentReady)
	}
	mu.Unlock()

	// 2. Forced interleaving with blocked OnReadyChange(true) inside Start():
	// Close() called concurrently must publish false AFTER Start() unblocks,
	// leaving external readiness == false and IsAccepting() == false.
	startCallbackEntered := make(chan struct{})
	releaseStartCallback := make(chan struct{})
	var extMu sync.Mutex
	var extRev uint64
	var extReady bool

	d2, err := NewDispatcher(DispatcherConfig{
		NumShards:          1,
		ShardQueueCapacity: 4,
		ClassAHandler:      func(context.Context, WorkItem) error { return nil },
		OnReadyChange: func(rev uint64, accepting bool) {
			if accepting {
				close(startCallbackEntered)
				<-releaseStartCallback
			}
			extMu.Lock()
			if rev > extRev {
				extRev = rev
				extReady = accepting
			}
			extMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher d2: %v", err)
	}

	startDone := make(chan error, 1)
	go func() { startDone <- d2.Start() }()
	<-startCallbackEntered

	closeDone := make(chan error, 1)
	go func() { closeDone <- d2.Close(context.Background()) }()

	// Release Start's OnReadyChange(true); Close's OnReadyChange(false) must win last.
	close(releaseStartCallback)
	if err := <-startDone; err != nil {
		t.Fatalf("d2.Start = %v, want nil", err)
	}
	if err := <-closeDone; err != nil {
		t.Fatalf("d2.Close = %v, want nil", err)
	}
	if d2.IsAccepting() {
		t.Fatal("d2.IsAccepting() must be false after Close")
	}
	extMu.Lock()
	gotExtReady := extReady
	extMu.Unlock()
	if gotExtReady {
		t.Fatal("external readiness must be false after concurrent Start/Close")
	}

	// 3. Concurrent Start/Close stress across 50 iterations.
	for i := 0; i < 50; i++ {
		var rMu sync.Mutex
		var rRev uint64
		var rState bool
		ds, err := NewDispatcher(DispatcherConfig{
			NumShards:          1,
			ShardQueueCapacity: 4,
			ClassAHandler:      func(context.Context, WorkItem) error { return nil },
			OnReadyChange: func(rev uint64, a bool) {
				rMu.Lock()
				if rev > rRev {
					rRev = rev
					rState = a
				}
				rMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewDispatcher iter %d: %v", i, err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _ = ds.Start() }()
		go func() { defer wg.Done(); _ = ds.Close(context.Background()) }()
		wg.Wait()
		rMu.Lock()
		gotRState := rState
		rMu.Unlock()
		if ds.IsAccepting() || gotRState {
			t.Fatalf("iter %d: expected accepting=false and extReady=false, got (%v, %v)", i, ds.IsAccepting(), gotRState)
		}
	}
}

func TestDispatcherReadinessReentrantCloseAndBoundedTimeout(t *testing.T) {
	// 1. Re-entrant Close() inside OnReadyChange(true) must not deadlock, and
	// final internal + external readiness must both be false.
	var reentrantDisp *Dispatcher
	var extMu sync.Mutex
	var extRev uint64
	var extReady bool
	var closeErr error

	d, err := NewDispatcher(DispatcherConfig{
		NumShards:          1,
		ShardQueueCapacity: 4,
		ClassAHandler:      func(context.Context, WorkItem) error { return nil },
		OnReadyChange: func(rev uint64, accepting bool) {
			extMu.Lock()
			if rev > extRev {
				extRev = rev
				extReady = accepting
			}
			extMu.Unlock()
			if accepting {
				closeErr = reentrantDisp.Close(context.Background())
			}
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	reentrantDisp = d

	if err := d.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if closeErr != nil {
		t.Fatalf("re-entrant Close = %v, want nil", closeErr)
	}
	extMu.Lock()
	gotExt := extReady
	extMu.Unlock()
	if d.IsAccepting() || gotExt {
		t.Fatalf("expected both IsAccepting and extReady false after re-entrant Close, got (%v, %v)", d.IsAccepting(), gotExt)
	}

	// 2. Close(ctx) with bounded deadline must NOT hang on a blocked Start callback
	// and must return ErrShutdownTimeout if a worker is blocked.
	cbEntered := make(chan struct{})
	cbRelease := make(chan struct{})
	workerEntered := make(chan struct{})
	workerRelease := make(chan struct{})

	d2, err := NewDispatcher(DispatcherConfig{
		NumShards:          1,
		ShardQueueCapacity: 4,
		ClassAAckDeadline:  5 * time.Second,
		ClassAHandler: func(_ context.Context, _ WorkItem) error {
			close(workerEntered)
			<-workerRelease
			return nil
		},
		OnReadyChange: func(_ uint64, accepting bool) {
			if accepting {
				close(cbEntered)
				<-cbRelease
			}
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher d2: %v", err)
	}

	startDone := make(chan error, 1)
	go func() { startDone <- d2.Start() }()
	<-cbEntered

	// Enqueue an item directly while worker is running (Handle checks accepting==true).
	handleDone := make(chan error, 1)
	go func() {
		handleDone <- d2.Handle(context.Background(), &tg.UpdateShortMessage{ID: 1, UserID: 1, Message: "hold"})
	}()
	<-workerEntered

	// Close with expired ctx while Start's OnReadyChange(true) AND worker are both blocked:
	// Close must return ErrShutdownTimeout immediately without blocking on OnReadyChange(true).
	shortCtx, shortCancel := context.WithCancel(context.Background())
	shortCancel()
	if err := d2.Close(shortCtx); !errors.Is(err, ErrShutdownTimeout) {
		t.Fatalf("Close(shortCtx) = %v, want ErrShutdownTimeout", err)
	}

	close(cbRelease)
	close(workerRelease)
	<-startDone
	<-handleDone
	if err := d2.Close(context.Background()); err != nil {
		t.Fatalf("final d2.Close = %v, want nil", err)
	}
}

func waitAdmitted2(t *testing.T, d *Dispatcher, earlyErr <-chan error) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	deadline := time.After(2 * time.Second)
	for d.Metrics().ClassAAdmitted.Load() < 2 {
		select {
		case err := <-earlyErr:
			t.Fatalf("queued Class A exited unexpectedly early: %v", err)
		case <-ticker.C:
		case <-deadline:
			t.Fatal("timed out waiting for 2nd Class A admission")
		}
	}
}

type unknownUpdatesEnvelope struct {
	tg.UpdatesClass
}

func TestDispatcherAckDeadlinePostHandlerGuardAndUnknownEnvelope(t *testing.T) {
	ctx := context.Background()

	// 1. Handler ignores cancellation and returns nil AFTER ClassAAckDeadline ->
	// Dispatcher must still fail with DeadlineExceeded (never ack nil!).
	handlerDone := make(chan struct{})
	releaseHandler := make(chan struct{})
	d, err := NewDispatcher(DispatcherConfig{
		NumShards:          1,
		ShardQueueCapacity: 4,
		ClassAAckDeadline:  20 * time.Millisecond,
		ClassAHandler: func(_ context.Context, _ WorkItem) error {
			<-releaseHandler
			close(handlerDone)
			return nil // Intentionally ignores ctx cancellation and returns nil!
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	if err := d.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = d.Close(ctx) }()

	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Handle(ctx, &tg.UpdateShortMessage{ID: 1, UserID: 1, Message: "ignore-cancel"})
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Handle after ignored deadline = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Handle deadline failure")
	}
	close(releaseHandler)
	<-handlerDone

	// 2. Unknown tg.UpdatesClass envelope fails closed with ErrUnknownUpdatesEnvelope.
	if err := d.Handle(ctx, &unknownUpdatesEnvelope{}); !errors.Is(err, ErrUnknownUpdatesEnvelope) {
		t.Fatalf("unknown envelope err = %v, want ErrUnknownUpdatesEnvelope", err)
	}
	if d.Metrics().UnexpectedEnvelope.Load() != 1 {
		t.Fatalf("UnexpectedEnvelope = %d, want 1", d.Metrics().UnexpectedEnvelope.Load())
	}

	// 3. Dispatcher closed while handler ignores cancellation and returns nil -> ErrDispatcherClosed.
	entered := make(chan struct{})
	var execCancelled <-chan struct{}
	release2 := make(chan struct{})
	d2, _ := NewDispatcher(DispatcherConfig{
		NumShards:          1,
		ShardQueueCapacity: 4,
		ClassAAckDeadline:  5 * time.Second,
		ClassAHandler: func(hctx context.Context, _ WorkItem) error {
			execCancelled = hctx.Done()
			close(entered)
			<-release2
			return nil
		},
	})
	_ = d2.Start()
	h2Err := make(chan error, 1)
	go func() {
		h2Err <- d2.Handle(ctx, &tg.UpdateShortMessage{ID: 2, UserID: 2, Message: "close-ignore"})
	}()
	<-entered

	closeDone := make(chan error, 1)
	go func() { closeDone <- d2.Close(ctx) }()
	<-execCancelled
	close(release2)
	if err := <-closeDone; err != nil {
		t.Fatalf("d2.Close = %v, want nil", err)
	}
	if err := <-h2Err; !errors.Is(err, ErrDispatcherClosed) {
		t.Fatalf("Handle during Close = %v, want ErrDispatcherClosed", err)
	}

	// 4. Partial admission failure in multi-item Class A batch returns error.
	entered3 := make(chan struct{})
	release3 := make(chan struct{})
	d3, _ := NewDispatcher(DispatcherConfig{
		NumShards:          1,
		ShardQueueCapacity: 4,
		ClassAAckDeadline:  30 * time.Millisecond,
		ClassAHandler: func(_ context.Context, w WorkItem) error {
			msg := w.Update.(*tg.UpdateNewMessage).Message.(*tg.Message)
			if msg.ID == 100 {
				close(entered3)
				<-release3
			}
			return nil
		},
	})
	_ = d3.Start()
	defer func() { _ = d3.Close(ctx) }()

	// Occupy worker with ID=100.
	go func() { _ = d3.Handle(ctx, &tg.UpdateShortMessage{ID: 100, UserID: 1, Message: "busy"}) }()
	<-entered3

	// Batch with 5 Class A items on Q=4 saturates shard and fails admission partway through.
	largeBatch := &tg.Updates{
		Updates: []tg.UpdateClass{
			newMsgUpdate(&tg.PeerUser{UserID: 1}, 101, "a"),
			newMsgUpdate(&tg.PeerUser{UserID: 1}, 102, "b"),
			newMsgUpdate(&tg.PeerUser{UserID: 1}, 103, "c"),
			newMsgUpdate(&tg.PeerUser{UserID: 1}, 104, "d"),
			newMsgUpdate(&tg.PeerUser{UserID: 1}, 105, "e"),
		},
	}
	if err := d3.Handle(ctx, largeBatch); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("partial admission failure err = %v, want context.DeadlineExceeded", err)
	}
	close(release3)
}

func TestDispatcherUnknownInnerUpdateClassifiedAndIgnored(t *testing.T) {
	ctx := context.Background()
	var classACalls atomic.Int32
	d, err := NewDispatcher(DispatcherConfig{
		NumShards:          2,
		ShardQueueCapacity: 4,
		ClassAAckDeadline:  time.Second,
		ClassAHandler: func(_ context.Context, _ WorkItem) error {
			classACalls.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	if err := d.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = d.Close(ctx) }()

	// Direct classification must return ClassUnknown for unsupported inner updates.
	if got := classifyUpdate(&tg.UpdateConfig{}); got != ClassUnknown {
		t.Fatalf("classifyUpdate(UpdateConfig) = %v, want ClassUnknown", got)
	}

	// 1. All-unknown inner updates (*tg.Updates and *tg.UpdateShort) fail closed.
	if err := d.Handle(ctx, &tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateConfig{}},
	}); !errors.Is(err, ErrUnknownInnerUpdate) {
		t.Fatalf("Handle(*tg.Updates with UpdateConfig) = %v, want ErrUnknownInnerUpdate", err)
	}
	if err := d.Handle(ctx, &tg.UpdateShort{
		Update: &tg.UpdateConfig{},
	}); !errors.Is(err, ErrUnknownInnerUpdate) {
		t.Fatalf("Handle(*tg.UpdateShort with UpdateConfig) = %v, want ErrUnknownInnerUpdate", err)
	}

	// 2. Mixed Class A + unknown batch fails closed without invoking ClassAHandler.
	if err := d.Handle(ctx, &tg.Updates{
		Updates: []tg.UpdateClass{
			newMsgUpdate(&tg.PeerUser{UserID: 1}, 1, "hello"),
			&tg.UpdateConfig{},
		},
	}); !errors.Is(err, ErrUnknownInnerUpdate) {
		t.Fatalf("Handle(mixed ClassA + unknown) = %v, want ErrUnknownInnerUpdate", err)
	}

	// 3. Mixed Class B + unknown batch fails closed without admitting ClassB.
	if err := d.Handle(ctx, &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateUserTyping{UserID: 1, Action: &tg.SendMessageTypingAction{}},
			&tg.UpdateConfig{},
		},
	}); !errors.Is(err, ErrUnknownInnerUpdate) {
		t.Fatalf("Handle(mixed ClassB + unknown) = %v, want ErrUnknownInnerUpdate", err)
	}

	if classACalls.Load() != 0 {
		t.Fatalf("ClassAHandler called %d times for batches with unknown inner updates, want 0", classACalls.Load())
	}
	if got := d.Metrics().UnknownInnerUpdates.Load(); got != 4 {
		t.Fatalf("UnknownInnerUpdates = %d, want 4", got)
	}
	if d.Metrics().ClassAAdmitted.Load() != 0 || d.Metrics().ClassBAdmitted.Load() != 0 {
		t.Fatalf("unexpected admissions: A=%d B=%d", d.Metrics().ClassAAdmitted.Load(), d.Metrics().ClassBAdmitted.Load())
	}
}
