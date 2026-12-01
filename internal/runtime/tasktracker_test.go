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

func TestTaskTrackerLifecycleCapacityCancelSnapshotAndClose(t *testing.T) {
	ctx := context.Background()

	if _, err := NewTaskTracker(TaskTrackerConfig{MaxConcurrentTasks: 0}); err == nil {
		t.Fatal("expected error when MaxConcurrentTasks <= 0")
	}

	doneCh := make(chan TaskID, 4)
	tt, err := NewTaskTracker(TaskTrackerConfig{
		MaxConcurrentTasks: 2,
		RootCtx:            ctx,
		OnTaskDone: func(info TaskInfo, _ time.Duration, _ error) {
			doneCh <- info.ID
		},
	})
	if err != nil {
		t.Fatalf("NewTaskTracker: %v", err)
	}

	task1Entered := make(chan struct{})
	task1Release := make(chan struct{})
	task2Entered := make(chan struct{})

	id1, err := tt.Go("task-one", PeerKey{Kind: PeerUser, ID: 10}, func(tCtx context.Context) error {
		close(task1Entered)
		select {
		case <-task1Release:
			return nil
		case <-tCtx.Done():
			return tCtx.Err()
		}
	})
	if err != nil {
		t.Fatalf("Go task1: %v", err)
	}
	<-task1Entered

	id2, err := tt.Go("task-two", PeerKey{Kind: PeerChat, ID: 20}, func(tCtx context.Context) error {
		close(task2Entered)
		<-tCtx.Done()
		return tCtx.Err()
	})
	if err != nil {
		t.Fatalf("Go task2: %v", err)
	}
	<-task2Entered

	// Capacity exhausted -> ErrTooManyTasks.
	if _, err := tt.Go("task-three", PeerKey{Kind: PeerGlobal, ID: 0}, func(context.Context) error { return nil }); !errors.Is(err, ErrTooManyTasks) {
		t.Fatalf("3rd task err = %v, want ErrTooManyTasks", err)
	}

	// Snapshot returns sorted active tasks without exposing mutable internals.
	snap := tt.Snapshot()
	if len(snap) != 2 || snap[0].ID != id1 || snap[1].ID != id2 {
		t.Fatalf("Snapshot = %+v, want 2 tasks [%d, %d]", snap, id1, id2)
	}
	snap[0].Name = "mutated"
	snap2 := tt.Snapshot()
	if snap2[0].Name != "task-one" {
		t.Fatal("Snapshot mutated internal task state")
	}

	// Individual cancellation by TaskID cancels task2 and cleans up active map.
	if !tt.Cancel(id2) {
		t.Fatal("Cancel(id2) returned false")
	}
	select {
	case finishedID := <-doneCh:
		if finishedID != id2 {
			t.Fatalf("finishedID = %d, want %d", finishedID, id2)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for task2 cleanup, active=%d", tt.ActiveCount())
	}
	if got := tt.ActiveCount(); got != 1 {
		t.Fatalf("ActiveCount = %d, want 1", got)
	}

	// Cooperative shutdown cancels task1 and returns nil.
	if err := tt.Close(ctx); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	if tt.ActiveCount() != 0 {
		t.Fatalf("ActiveCount after Close = %d, want 0", tt.ActiveCount())
	}

	// Subsequent Go after Close returns ErrTaskTrackerClosed.
	if _, err := tt.Go("post-close", PeerKey{Kind: PeerGlobal}, func(context.Context) error { return nil }); !errors.Is(err, ErrTaskTrackerClosed) {
		t.Fatalf("Go after Close = %v, want ErrTaskTrackerClosed", err)
	}

	// Repeated Close is idempotent.
	if err := tt.Close(ctx); err != nil {
		t.Fatalf("repeat Close = %v, want nil", err)
	}
}

func TestTaskTrackerGoCloseRaceAndShutdownTimeout(t *testing.T) {
	ctx := context.Background()

	// 1. Concurrent Go calls racing with Close under -race.
	for iter := 0; iter < 20; iter++ {
		tt, err := NewTaskTracker(TaskTrackerConfig{MaxConcurrentTasks: 8})
		if err != nil {
			t.Fatalf("NewTaskTracker: %v", err)
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for g := 0; g < 6; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_, _ = tt.Go("race-task", PeerKey{Kind: PeerUser, ID: 1}, func(tCtx context.Context) error {
					<-tCtx.Done()
					return tCtx.Err()
				})
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_ = tt.Close(ctx)
		}()
		close(start)
		wg.Wait()
		if err := tt.Close(ctx); err != nil {
			t.Fatalf("final Close iter %d: %v", iter, err)
		}
	}

	// 2. Uncooperative task ignoring ctx causes Close(shortCtx) to return ErrShutdownTimeout.
	tt2, _ := NewTaskTracker(TaskTrackerConfig{MaxConcurrentTasks: 2})
	entered := make(chan struct{})
	unblock := make(chan struct{})
	_, err := tt2.Go("stuck", PeerKey{Kind: PeerUser, ID: 1}, func(context.Context) error {
		close(entered)
		<-unblock
		return nil
	})
	if err != nil {
		t.Fatalf("Go stuck: %v", err)
	}
	<-entered

	shortCtx, shortCancel := context.WithCancel(ctx)
	shortCancel()
	if err := tt2.Close(shortCtx); !errors.Is(err, ErrShutdownTimeout) {
		t.Fatalf("Close timeout = %v, want ErrShutdownTimeout", err)
	}
	close(unblock)
	if err := tt2.Close(ctx); err != nil {
		t.Fatalf("retry Close = %v, want nil", err)
	}
}

func TestResponderAutoDeleteWithTaskTracker(t *testing.T) {
	ctx := context.Background()
	taskDoneCh := make(chan error, 4)
	tt, err := NewTaskTracker(TaskTrackerConfig{
		MaxConcurrentTasks: 1,
		OnTaskDone: func(_ TaskInfo, _ time.Duration, err error) {
			taskDoneCh <- err
		},
	})
	if err != nil {
		t.Fatalf("NewTaskTracker: %v", err)
	}
	defer func() { _ = tt.Close(ctx) }()

	// 1. User/Chat peer delayed deletion via MessagesDeleteMessages + cleanup.
	deletedCh := make(chan int, 2)
	api := &fakeTGResponderAPI{deletedCh: deletedCh}
	rUser, err := NewTGResponder(TGResponderConfig{
		API:         api,
		InputPeer:   &tg.InputPeerUser{UserID: 10, AccessHash: 20},
		Peer:        PeerKey{Kind: PeerUser, ID: 10},
		TaskTracker: tt,
	})
	if err != nil {
		t.Fatalf("NewTGResponder user: %v", err)
	}

	// Invalid msgID and negative delay rejected.
	if err := rUser.AutoDelete(ctx, 0, time.Millisecond); err == nil {
		t.Fatal("expected error for msgID <= 0")
	}
	if err := rUser.AutoDelete(ctx, 1, -time.Millisecond); err == nil {
		t.Fatal("expected error for delay < 0")
	}

	if err := rUser.AutoDelete(ctx, 123, time.Millisecond); err != nil {
		t.Fatalf("AutoDelete user: %v", err)
	}
	select {
	case id := <-deletedCh:
		if id != 123 {
			t.Fatalf("deleted id = %d, want 123", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for MessagesDeleteMessages")
	}
	select {
	case err := <-taskDoneCh:
		if err != nil {
			t.Fatalf("AutoDelete user task err = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for AutoDelete task completion")
	}
	if tt.ActiveCount() != 0 {
		t.Fatalf("AutoDelete task not cleaned up, active=%d", tt.ActiveCount())
	}

	// 2. Channel peer uses ChannelsDeleteMessages.
	rChan, err := NewTGResponder(TGResponderConfig{
		API:         api,
		InputPeer:   &tg.InputPeerChannel{ChannelID: 99, AccessHash: 88},
		Peer:        PeerKey{Kind: PeerChannel, ID: 99},
		TaskTracker: tt,
	})
	if err != nil {
		t.Fatalf("NewTGResponder channel: %v", err)
	}
	if err := rChan.AutoDelete(ctx, 456, 0); err != nil {
		t.Fatalf("AutoDelete channel: %v", err)
	}
	select {
	case id := <-deletedCh:
		if id != 456 {
			t.Fatalf("channel deleted id = %d, want 456", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ChannelsDeleteMessages")
	}
	if api.chanDelCalls.Load() != 1 {
		t.Fatalf("chanDelCalls = %d, want 1", api.chanDelCalls.Load())
	}

	// 3. Wait deterministically for channel AutoDelete task completion, then test
	// capacity exhaustion, RPC error observability, and shutdown cancellation.
	select {
	case err := <-taskDoneCh:
		if err != nil {
			t.Fatalf("AutoDelete channel task err = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for channel AutoDelete task completion")
	}

	// Verify RPC failure in AutoDelete is captured by TaskTracker metrics and OnTaskDone.
	rpcErrAPI := &fakeTGResponderAPI{deleteErr: errors.New("delete rpc failed")}
	rFail, _ := NewTGResponder(TGResponderConfig{
		API:         rpcErrAPI,
		InputPeer:   &tg.InputPeerUser{UserID: 1, AccessHash: 2},
		Peer:        PeerKey{Kind: PeerUser, ID: 1},
		TaskTracker: tt,
	})
	if err := rFail.AutoDelete(ctx, 111, 0); err != nil {
		t.Fatalf("AutoDelete scheduling: %v", err)
	}
	select {
	case err := <-taskDoneCh:
		if err == nil {
			t.Fatal("expected AutoDelete RPC error to be reported via TaskTracker")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for AutoDelete failure report")
	}
	if tt.Metrics().TasksFailed.Load() != 1 {
		t.Fatalf("TasksFailed = %d, want 1", tt.Metrics().TasksFailed.Load())
	}

	var delCalled atomic.Bool
	// Schedule a long delay (1 hour) and cancel via TaskTracker.Close -> must NOT call delete.
	apiNoDel := &fakeTGResponderAPI{}
	rLong, _ := NewTGResponder(TGResponderConfig{
		API:         apiNoDel,
		InputPeer:   &tg.InputPeerUser{UserID: 1, AccessHash: 2},
		Peer:        PeerKey{Kind: PeerUser, ID: 1},
		TaskTracker: tt,
	})
	if err := rLong.AutoDelete(ctx, 777, time.Hour); err != nil {
		t.Fatalf("AutoDelete long delay: %v", err)
	}
	// MaxConcurrentTasks=1 -> second AutoDelete fails with ErrTooManyTasks.
	if err := rLong.AutoDelete(ctx, 778, time.Hour); !errors.Is(err, ErrTooManyTasks) {
		t.Fatalf("AutoDelete at capacity = %v, want ErrTooManyTasks", err)
	}

	if err := tt.Close(ctx); err != nil {
		t.Fatalf("tt.Close = %v, want nil", err)
	}
	if apiNoDel.deleteCalls.Load() != 0 || delCalled.Load() {
		t.Fatal("cancelled AutoDelete must not execute delete RPC")
	}
	if err := rLong.AutoDelete(ctx, 779, time.Millisecond); !errors.Is(err, ErrTaskTrackerClosed) {
		t.Fatalf("AutoDelete after Close = %v, want ErrTaskTrackerClosed", err)
	}
}

func TestTaskTrackerPanicRecoveryAndOutcomeMetrics(t *testing.T) {
	ctx := context.Background()
	doneCh := make(chan error, 1)
	tt, err := NewTaskTracker(TaskTrackerConfig{
		MaxConcurrentTasks: 2,
		OnTaskDone: func(_ TaskInfo, _ time.Duration, err error) {
			doneCh <- err
		},
	})
	if err != nil {
		t.Fatalf("NewTaskTracker: %v", err)
	}
	defer func() { _ = tt.Close(ctx) }()

	if _, err := tt.Go("panicker", PeerKey{Kind: PeerUser, ID: 1}, func(context.Context) error {
		panic("boom")
	}); err != nil {
		t.Fatalf("Go panicker: %v", err)
	}

	select {
	case err := <-doneCh:
		if !errors.Is(err, ErrTaskPanicked) {
			t.Fatalf("panic task err = %v, want ErrTaskPanicked", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for panic recovery")
	}
	if tt.Metrics().TasksPanicked.Load() != 1 || tt.ActiveCount() != 0 {
		t.Fatalf("TasksPanicked=%d ActiveCount=%d, want (1, 0)", tt.Metrics().TasksPanicked.Load(), tt.ActiveCount())
	}
}

func TestTaskTrackerOnTaskDonePanicIsolation(t *testing.T) {
	ctx := context.Background()
	callbackEntered := make(chan struct{})
	tt, err := NewTaskTracker(TaskTrackerConfig{
		MaxConcurrentTasks: 2,
		OnTaskDone: func(_ TaskInfo, _ time.Duration, _ error) {
			close(callbackEntered)
			panic("callback boom")
		},
	})
	if err != nil {
		t.Fatalf("NewTaskTracker: %v", err)
	}

	if _, err := tt.Go("ok-task", PeerKey{Kind: PeerUser, ID: 1}, func(context.Context) error {
		return nil
	}); err != nil {
		t.Fatalf("Go: %v", err)
	}

	select {
	case <-callbackEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnTaskDone")
	}

	if err := tt.Close(ctx); err != nil {
		t.Fatalf("Close after callback panic: %v", err)
	}
	if tt.Metrics().TasksSucceeded.Load() != 1 {
		t.Fatalf("TasksSucceeded = %d, want 1", tt.Metrics().TasksSucceeded.Load())
	}
	if tt.Metrics().CallbackPanicked.Load() != 1 {
		t.Fatalf("CallbackPanicked = %d, want 1", tt.Metrics().CallbackPanicked.Load())
	}
}
