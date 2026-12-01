package tgadapter

import (
	"context"
	"crypto/rand"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"

	"github.com/inipew/orvex/internal/runtime"
	"github.com/inipew/orvex/internal/store/migrations"
	"github.com/inipew/orvex/internal/store/peerstore"
	"github.com/inipew/orvex/internal/store/sessionstore"
	"github.com/inipew/orvex/internal/store/sqlite"
	"github.com/inipew/orvex/internal/store/updatestore"
)

func newTestRunnerDeps(t *testing.T) (*sessionstore.FileStore, *peerstore.SQLiteStorage, *peerstore.BoundedCache, *updatestore.SQLiteStorage) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	pools, err := sqlite.OpenPools(ctx, filepath.Join(dir, "orvex.db"))
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })

	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase2()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	sess, err := sessionstore.NewFileStore(sessionstore.Options{
		SessionPath: filepath.Join(dir, "s.session"),
		PrimaryKey:  key,
	})
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	ps, err := peerstore.NewSQLiteStorage(pools)
	if err != nil {
		t.Fatalf("peerstore.NewSQLiteStorage: %v", err)
	}
	pc := peerstore.NewBoundedCache(64, time.Minute)

	us, err := updatestore.NewSQLiteStorage(pools)
	if err != nil {
		t.Fatalf("updatestore.NewSQLiteStorage: %v", err)
	}
	return sess, ps, pc, us
}

func TestNewRunnerValidationAndConstruction(t *testing.T) {
	sess, ps, pc, us := newTestRunnerDeps(t)
	nopHandler := telegram.UpdateHandlerFunc(func(_ context.Context, _ tg.UpdatesClass) error { return nil })

	// Missing required fields must fail.
	if _, err := NewRunner(RunnerConfig{}); err == nil {
		t.Fatal("expected validation error for empty RunnerConfig")
	}

	// Nil PeerCache must be rejected (no silent fallback to gotd InmemoryCache).
	if _, err := NewRunner(RunnerConfig{
		AppID:          12345,
		AppHash:        "0123456789abcdef",
		SessionStorage: sess,
		PeerStorage:    ps,
		PeerCache:      nil,
		UpdateStorage:  us,
		UpdateHandler:  nopHandler,
	}); err == nil {
		t.Fatal("expected error when PeerCache is nil")
	}

	r, err := NewRunner(RunnerConfig{
		AppID:          12345,
		AppHash:        "0123456789abcdef",
		SessionStorage: sess,
		PeerStorage:    ps,
		PeerCache:      pc,
		UpdateStorage:  us,
		UpdateHandler:  nopHandler,
		FloodWait:      NewFloodWaitMW(FloodWaitOptions{}),
	})
	if err != nil {
		t.Fatalf("NewRunner failed: %v", err)
	}
	if r.Client() == nil || r.UpdatesManager() == nil || r.PeersManager() == nil {
		t.Fatal("expected non-nil Client, UpdatesManager, and PeersManager")
	}

	cfg := NewUpdatesConfig(nopHandler, us, r.PeersManager(), 7)
	if cfg.BeforeRun != updates.BeforeRunDrop {
		t.Fatalf("BeforeRun = %v, want BeforeRunDrop", cfg.BeforeRun)
	}
	if !cfg.StopOnApplyError {
		t.Fatal("expected StopOnApplyError == true")
	}
	if cfg.MaxChannelDifferenceConcurrency != 7 {
		t.Fatalf("MaxChannelDifferenceConcurrency = %d, want 7", cfg.MaxChannelDifferenceConcurrency)
	}
	if cfg.AccessHasher == nil || cfg.UserAccessHasher == nil {
		t.Fatal("expected AccessHasher and UserAccessHasher wired from PeersManager")
	}

	// Nil UpdateStorage (CheckpointStore) must be rejected.
	if _, err := NewRunner(RunnerConfig{
		AppID:          12345,
		AppHash:        "0123456789abcdef",
		SessionStorage: sess,
		PeerStorage:    ps,
		PeerCache:      pc,
		UpdateStorage:  nil,
		UpdateHandler:  nopHandler,
	}); err == nil {
		t.Fatal("expected error when UpdateStorage is nil")
	}
}

func TestUpdatesBeforeRunDropStopOnApplyErrorAndForgetFalseRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sess, ps, pc, us := newTestRunnerDeps(t)

	// Seed existing checkpoint (Pts=10, Date=100, Seq=1) with bootstrap marker and persistent channel access hash.
	const uid int64 = 42
	if err := us.CommitInitialBaseline(ctx, uid, updates.State{Pts: 10, Qts: 0, Date: 100, Seq: 1}, 100); err != nil {
		t.Fatalf("CommitInitialBaseline: %v", err)
	}
	if err := ps.Save(ctx, peers.Key{Prefix: "channel_", ID: 9001}, peers.Value{AccessHash: 555666}); err != nil {
		t.Fatalf("ps.Save: %v", err)
	}

	// Mock API returning updates.differenceEmpty on both startup getDifference calls.
	mock := tgmock.NewRequire(t)
	for i := 0; i < 2; i++ {
		mock.ExpectFunc(func(b bin.Encoder) {
			if _, ok := b.(*tg.UpdatesGetDifferenceRequest); !ok {
				t.Fatalf("unexpected rpc %T", b)
			}
		}).ThenResult(&tg.UpdatesDifferenceEmpty{Date: 100, Seq: 1})
	}
	api := tg.NewClient(mock)

	var applyErr atomic.Bool
	applyErr.Store(true)
	var handled atomic.Int32
	handler := telegram.UpdateHandlerFunc(func(_ context.Context, _ tg.UpdatesClass) error {
		handled.Add(1)
		if applyErr.Load() {
			return errors.New("simulated apply failure")
		}
		return nil
	})

	runner, err := NewRunner(RunnerConfig{
		AppID:           12345,
		AppHash:         "0123456789abcdef",
		SessionStorage:  sess,
		PeerStorage:     ps,
		PeerCache:       pc,
		UpdateStorage:   us,
		UpdateHandler:   handler,
		MaxChannelDiffs: 6,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	mgr := updates.New(NewUpdatesConfig(handler, us, runner.PeersManager(), 6))

	// Pre-Run update must be dropped by BeforeRunDrop (not passed to handler).
	if err := mgr.Handle(ctx, &tg.UpdateShortMessage{ID: 1, Message: "pre-run", Pts: 11, PtsCount: 1, Date: 101}); err != nil {
		t.Fatalf("pre-Run Handle: %v", err)
	}
	if handled.Load() != 0 {
		t.Fatalf("BeforeRunDrop leaked pre-Run update to handler: handled=%d", handled.Load())
	}

	// Start Manager.Run and wait deterministically via OnStart before injecting failure.
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	started := make(chan struct{})
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- mgr.Run(runCtx, api, uid, updates.AuthOptions{
			Forget:  false,
			OnStart: func(_ context.Context) { close(started) },
		})
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial Manager.Run OnStart")
	}

	_ = mgr.Handle(ctx, &tg.UpdateShortMessage{ID: 2, Message: "fail-once", Pts: 11, PtsCount: 1, Date: 102})

	select {
	case err := <-runErrCh:
		if err == nil {
			t.Fatal("expected Manager.Run to stop with error under StopOnApplyError: true")
		}
	case <-time.After(2 * time.Second):
		runCancel()
		t.Fatal("timed out waiting for StopOnApplyError to stop Manager.Run")
	}

	// Checkpoint in updatestore must remain at Pts=10 (not advanced to 11).
	st, found, err := us.GetState(ctx, uid)
	if err != nil || !found || st.Pts != 10 {
		t.Fatalf("expected checkpoint to stay at Pts=10, got (%+v, %v, %v)", st, found, err)
	}

	// Restart via Runner.RestartUpdates (preserving PeersManager, MaxChannelDiffs, BeforeRunDrop, StopOnApplyError, Forget: false).
	applyErr.Store(false)
	restartCtx, restartCancel := context.WithCancel(ctx)
	defer restartCancel()
	restarted := make(chan struct{})
	restartErrCh := make(chan error, 1)
	go func() {
		restartErrCh <- runner.RestartUpdates(restartCtx, api, uid, false, func(_ context.Context) {
			close(restarted)
		})
	}()

	select {
	case <-restarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RestartUpdates OnStart")
	}

	// Verify persistent channel access hash remains intact in peerstore after restart.
	v, ok, err := ps.Find(ctx, peers.Key{Prefix: "channel_", ID: 9001})
	if err != nil || !ok || v.AccessHash != 555666 {
		t.Fatalf("expected persistent channel access hash 555666 after restart, got (%+v, %v, %v)", v, ok, err)
	}

	restartCancel()
	select {
	case err := <-restartErrCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("RestartUpdates unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RestartUpdates cancellation")
	}
}

func newTestRunnerForLifecycle(t *testing.T, handler telegram.UpdateHandler) (*Runner, *updatestore.SQLiteStorage) {
	t.Helper()
	sess, ps, pc, us := newTestRunnerDeps(t)
	if err := us.CommitInitialBaseline(context.Background(), 1, updates.State{Pts: 1, Qts: 0, Date: 100, Seq: 1}, 100); err != nil {
		t.Fatalf("CommitInitialBaseline(uid=1): %v", err)
	}
	if handler == nil {
		handler = telegram.UpdateHandlerFunc(func(_ context.Context, _ tg.UpdatesClass) error { return nil })
	}
	r, err := NewRunner(RunnerConfig{
		AppID:          12345,
		AppHash:        "0123456789abcdef",
		SessionStorage: sess,
		PeerStorage:    ps,
		PeerCache:      pc,
		UpdateStorage:  us,
		UpdateHandler:  handler,
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	return r, us
}

func TestRunnerLifecycleTransitionsAndReadinessSeam(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var handled atomic.Int32
	handler := telegram.UpdateHandlerFunc(func(_ context.Context, _ tg.UpdatesClass) error {
		handled.Add(1)
		return nil
	})
	r, us := newTestRunnerForLifecycle(t, handler)
	const uid int64 = 77
	if err := us.CommitInitialBaseline(ctx, uid, updates.State{Pts: 1, Qts: 0, Date: 100, Seq: 1}, 100); err != nil {
		t.Fatalf("CommitInitialBaseline: %v", err)
	}

	// 1. Initial state is stopped, not ready, generation 0.
	if got := r.State(); got != StateStopped {
		t.Fatalf("initial State() = %q, want %q", got, StateStopped)
	}
	if r.IsReady() {
		t.Fatal("initial IsReady() must be false")
	}
	if got := r.Generation(); got != 0 {
		t.Fatalf("initial Generation() = %d, want 0", got)
	}

	// Updates arriving while stopped must be dropped.
	if err := r.dispatchIncoming(ctx, &tg.UpdateShortMessage{ID: 1, Message: "stopped", Pts: 2, PtsCount: 1, Date: 101}); err != nil {
		t.Fatalf("dispatchIncoming while stopped: %v", err)
	}
	if handled.Load() != 0 {
		t.Fatalf("expected 0 handled updates while stopped, got %d", handled.Load())
	}

	// Gate pre-OnStart execution using channels (no sleeps).
	enteredRun := make(chan struct{})
	allowOnStart := make(chan struct{})
	allowExit := make(chan struct{})
	var seenMgr *updates.Manager

	r.runMgr = func(runCtx context.Context, mgr *updates.Manager, _ updates.API, _ int64, opt updates.AuthOptions) error {
		seenMgr = mgr
		close(enteredRun)
		<-allowOnStart
		if opt.OnStart != nil {
			opt.OnStart(runCtx)
		}
		<-allowExit
		return nil
	}

	r.SetDispatcherAccepting(true)

	startErrCh := make(chan error, 1)
	onStartCalled := make(chan struct{})
	go func() {
		startErrCh <- r.StartUpdates(ctx, tg.NewClient(tgmock.NewRequire(t)), uid, false, func(_ context.Context) {
			close(onStartCalled)
		})
	}()

	<-enteredRun

	// 2 & 3. While in starting (before OnStart): StateStarting, not ready, generation still 0, candidate not published.
	if got := r.State(); got != StateStarting {
		t.Fatalf("State() before OnStart = %q, want %q", got, StateStarting)
	}
	if r.IsReady() {
		t.Fatal("IsReady() must be false while StateStarting")
	}
	if got := r.Generation(); got != 0 {
		t.Fatalf("Generation() before OnStart = %d, want 0", got)
	}
	if r.UpdatesManager() != nil {
		t.Fatal("UpdatesManager() must not publish candidate manager before OnStart")
	}
	if err := r.dispatchIncoming(ctx, &tg.UpdateShortMessage{ID: 2, Message: "starting", Pts: 2, PtsCount: 1, Date: 102}); err != nil {
		t.Fatalf("dispatchIncoming while starting: %v", err)
	}
	if handled.Load() != 0 {
		t.Fatalf("expected 0 handled updates while starting, got %d", handled.Load())
	}

	// 4. Trigger OnStart -> transitions to initialized, increments generation, publishes manager.
	close(allowOnStart)
	<-onStartCalled

	if got := r.State(); got != StateInitialized {
		t.Fatalf("State() after OnStart = %q, want %q", got, StateInitialized)
	}
	if !r.IsReady() {
		t.Fatal("IsReady() must be true when StateInitialized && dispatcherAccepting")
	}
	if got := r.Generation(); got != 1 {
		t.Fatalf("Generation() after OnStart = %d, want 1", got)
	}
	if r.UpdatesManager() != seenMgr || seenMgr == nil {
		t.Fatal("UpdatesManager() did not publish the active manager at OnStart")
	}

	// Verify readiness requires BOTH StateInitialized and dispatcherAccepting.
	r.SetDispatcherAccepting(false)
	if r.IsReady() {
		t.Fatal("IsReady() must be false when dispatcherAccepting is false")
	}
	r.SetDispatcherAccepting(true)
	if !r.IsReady() {
		t.Fatal("IsReady() must be true when dispatcherAccepting is restored")
	}

	close(allowExit)
	if err := <-startErrCh; err != nil {
		t.Fatalf("StartUpdates unexpected error: %v", err)
	}

	// 7. After Run returns, state is stopped and stopped manager is no longer published.
	if got := r.State(); got != StateStopped {
		t.Fatalf("State() after exit = %q, want %q", got, StateStopped)
	}
	if r.IsReady() {
		t.Fatal("IsReady() must be false after exit")
	}
	if r.UpdatesManager() != nil {
		t.Fatal("UpdatesManager() must not return stopped manager after exit")
	}
}

func TestRunnerStartupFailureBeforeOnStart(t *testing.T) {
	ctx := context.Background()
	r, _ := newTestRunnerForLifecycle(t, nil)
	r.SetDispatcherAccepting(true)

	simErr := errors.New("simulated pre-OnStart failure")
	r.runMgr = func(_ context.Context, _ *updates.Manager, _ updates.API, _ int64, _ updates.AuthOptions) error {
		return simErr
	}

	err := r.StartUpdates(ctx, tg.NewClient(tgmock.NewRequire(t)), 1, false, func(_ context.Context) {
		t.Fatal("OnStart must not be called on pre-OnStart failure")
	})
	if !errors.Is(err, simErr) {
		t.Fatalf("StartUpdates error = %v, want %v", err, simErr)
	}
	if got := r.State(); got != StateStopped {
		t.Fatalf("State() after pre-OnStart failure = %q, want %q", got, StateStopped)
	}
	if r.IsReady() {
		t.Fatal("IsReady() must be false after pre-OnStart failure")
	}
	if got := r.Generation(); got != 0 {
		t.Fatalf("Generation() after pre-OnStart failure = %d, want 0", got)
	}
	if r.UpdatesManager() != nil {
		t.Fatal("UpdatesManager() must not publish failed manager")
	}
}

func TestRunnerStopReadinessAndConcurrentCalls(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r, _ := newTestRunnerForLifecycle(t, nil)
	r.SetDispatcherAccepting(true)

	onStartDone := make(chan struct{})
	stoppingObserved := make(chan struct{})
	releaseRun := make(chan struct{})
	r.runMgr = func(runCtx context.Context, _ *updates.Manager, _ updates.API, _ int64, opt updates.AuthOptions) error {
		if opt.OnStart != nil {
			opt.OnStart(runCtx)
		}
		<-runCtx.Done()
		close(stoppingObserved)
		// Stay in Run until test inspects StateStopping & IsReady()==false.
		<-releaseRun
		return runCtx.Err()
	}

	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- r.StartUpdates(ctx, tg.NewClient(tgmock.NewRequire(t)), 1, false, func(_ context.Context) {
			close(onStartDone)
		})
	}()
	<-onStartDone

	// 8. Concurrent StartUpdates must be rejected deterministically with ErrRunnerBusy.
	if err := r.StartUpdates(ctx, tg.NewClient(tgmock.NewRequire(t)), 1, false, nil); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("concurrent StartUpdates = %v, want ErrRunnerBusy", err)
	}

	// 6 & 9. Concurrent StopUpdates calls: readiness becomes false immediately, both wait on activeDone.
	stopErr1 := make(chan error, 1)
	stopErr2 := make(chan error, 1)
	go func() { stopErr1 <- r.StopUpdates(ctx) }()
	go func() { stopErr2 <- r.StopUpdates(ctx) }()

	// Wait deterministically via channel with deadline (no busy-spin).
	select {
	case <-stoppingObserved:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StopUpdates to cancel active manager")
	}
	if got := r.State(); got != StateStopping {
		t.Fatalf("State() during stop = %q, want %q", got, StateStopping)
	}
	if r.IsReady() {
		t.Fatal("IsReady() must become false immediately when stopping begins")
	}

	// Uncooperative timeout check: StopUpdates with expired context must report ErrShutdownTimeout.
	shortCtx, shortCancel := context.WithCancel(ctx)
	shortCancel()
	if err := r.StopUpdates(shortCtx); !errors.Is(err, ErrShutdownTimeout) {
		t.Fatalf("StopUpdates with cancelled ctx = %v, want ErrShutdownTimeout", err)
	}

	close(releaseRun)
	if err := <-stopErr1; err != nil {
		t.Fatalf("stopErr1 = %v, want nil", err)
	}
	if err := <-stopErr2; err != nil {
		t.Fatalf("stopErr2 = %v, want nil", err)
	}
	if err := <-startErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("startErrCh = %v, want context.Canceled", err)
	}
	if got := r.State(); got != StateStopped {
		t.Fatalf("State() after stop = %q, want %q", got, StateStopped)
	}
	// Idempotent stop on already-stopped Runner.
	if err := r.StopUpdates(ctx); err != nil {
		t.Fatalf("StopUpdates on stopped runner = %v, want nil", err)
	}
}

func TestRunnerRestartSerializationFreshManagerAndFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r, _ := newTestRunnerForLifecycle(t, nil)
	r.SetDispatcherAccepting(true)

	var mgr1, mgr2 *updates.Manager
	mgr1Started := make(chan struct{})
	mgr1Stopping := make(chan struct{})
	mgr1CanExit := make(chan struct{})
	mgr1Exited := make(chan struct{})
	mgr2Entered := make(chan struct{})
	mgr2AllowOnStart := make(chan struct{})
	mgr2Started := make(chan struct{})
	mgr2CanExit := make(chan struct{})

	var callCount atomic.Int32
	r.runMgr = func(runCtx context.Context, mgr *updates.Manager, _ updates.API, _ int64, opt updates.AuthOptions) error {
		n := callCount.Add(1)
		switch n {
		case 1:
			mgr1 = mgr
			if opt.OnStart != nil {
				opt.OnStart(runCtx)
			}
			close(mgr1Started)
			<-runCtx.Done()
			close(mgr1Stopping)
			<-mgr1CanExit
			close(mgr1Exited)
			return runCtx.Err()
		case 2:
			// Must not start until mgr1 has exited!
			select {
			case <-mgr1Exited:
			default:
				t.Error("replacement manager started before previous manager Run returned")
			}
			mgr2 = mgr
			close(mgr2Entered)
			<-mgr2AllowOnStart
			if opt.OnStart != nil {
				opt.OnStart(runCtx)
			}
			close(mgr2Started)
			<-mgr2CanExit
			return nil
		default:
			// Case 3: failed restart before OnStart.
			return errors.New("simulated restart failure")
		}
	}

	api := tg.NewClient(tgmock.NewRequire(t))
	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- r.StartUpdates(ctx, api, 1, false, nil)
	}()
	<-mgr1Started

	// 10 & 11. Restart waits for mgr1 exit and constructs a fresh mgr2.
	restartErrCh := make(chan error, 1)
	go func() {
		restartErrCh <- r.RestartUpdates(ctx, api, 1, false, nil)
	}()

	// Wait deterministically via channel until RestartUpdates cancels mgr1 (StateStopping).
	select {
	case <-mgr1Stopping:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RestartUpdates to cancel mgr1")
	}
	if err := r.RestartUpdates(ctx, api, 1, false, nil); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("concurrent RestartUpdates while stopping old mgr = %v, want ErrRunnerBusy", err)
	}

	close(mgr1CanExit)
	select {
	case <-mgr2Entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for replacement manager to enter StateStarting")
	}

	// Second RestartUpdates while replacement manager is in StateStarting must also be rejected!
	if got := r.State(); got != StateStarting {
		t.Fatalf("State() while replacement starting = %q, want %q", got, StateStarting)
	}
	if err := r.RestartUpdates(ctx, api, 1, false, nil); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("concurrent RestartUpdates while replacement starting = %v, want ErrRunnerBusy", err)
	}

	close(mgr2AllowOnStart)
	<-mgr2Started

	// Second RestartUpdates while replacement manager is running inside RestartUpdates #1 must also be rejected!
	if err := r.RestartUpdates(ctx, api, 1, false, nil); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("concurrent RestartUpdates while replacement initialized = %v, want ErrRunnerBusy", err)
	}

	if mgr1 == nil || mgr2 == nil || mgr1 == mgr2 {
		t.Fatalf("expected distinct manager instances across restart, mgr1=%p mgr2=%p", mgr1, mgr2)
	}
	if got := r.UpdatesManager(); got != mgr2 {
		t.Fatalf("UpdatesManager() = %p, want %p", got, mgr2)
	}
	if got := r.Generation(); got != 2 {
		t.Fatalf("Generation() = %d, want 2", got)
	}

	close(mgr2CanExit)
	if err := <-restartErrCh; err != nil {
		t.Fatalf("RestartUpdates unexpected error: %v", err)
	}
	if err := <-startErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("initial StartUpdates error = %v, want context.Canceled", err)
	}

	// 14. Failed restart must not publish a partially initialized manager or bump generation.
	if err := r.RestartUpdates(ctx, api, 1, false, nil); err == nil {
		t.Fatal("expected failed RestartUpdates to return error")
	}
	if got := r.Generation(); got != 2 {
		t.Fatalf("Generation() after failed restart = %d, want 2", got)
	}
	if got := r.UpdatesManager(); got != nil {
		t.Fatalf("UpdatesManager() after failed restart = %p, want nil", got)
	}
	if got := r.State(); got != StateStopped {
		t.Fatalf("State() after failed restart = %q, want %q", got, StateStopped)
	}
}

func TestRunnerLifecycleConcurrentRaceSafety(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r, us := newTestRunnerForLifecycle(t, nil)
	if err := us.CommitInitialBaseline(ctx, 99, updates.State{Pts: 1, Qts: 0, Date: 100, Seq: 1}, 100); err != nil {
		t.Fatalf("CommitInitialBaseline: %v", err)
	}

	r.runMgr = func(runCtx context.Context, _ *updates.Manager, _ updates.API, _ int64, opt updates.AuthOptions) error {
		if opt.OnStart != nil {
			opt.OnStart(runCtx)
		}
		<-runCtx.Done()
		return runCtx.Err()
	}

	api := tg.NewClient(tgmock.NewRequire(t))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20; i++ {
			_ = r.State()
			_ = r.IsReady()
			_ = r.Generation()
			_ = r.UpdatesManager()
			r.SetDispatcherAccepting(i%2 == 0)
			_ = r.dispatchIncoming(ctx, &tg.UpdateShortMessage{ID: i + 1, Message: "race", Pts: 2, PtsCount: 1, Date: 101})
		}
	}()

	for i := 0; i < 5; i++ {
		runCtx, runCancel := context.WithCancel(ctx)
		startedCh := make(chan struct{})
		errCh := make(chan error, 1)
		go func() {
			errCh <- r.StartUpdates(runCtx, api, 99, false, func(_ context.Context) {
				close(startedCh)
			})
		}()
		select {
		case <-startedCh:
		case err := <-errCh:
			t.Fatalf("unexpected early StartUpdates exit: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for StartUpdates OnStart in race test")
		}
		if err := r.StopUpdates(ctx); err != nil {
			t.Fatalf("StopUpdates: %v", err)
		}
		<-errCh
		runCancel()
	}
	<-done
}

func TestRunnerStopDuringRestartPreventsReplacementLaunch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r, _ := newTestRunnerForLifecycle(t, nil)
	r.SetDispatcherAccepting(true)

	mgr1Started := make(chan struct{})
	mgr1Stopping := make(chan struct{})
	mgr1CanExit := make(chan struct{})
	var runCount atomic.Int32

	r.runMgr = func(runCtx context.Context, _ *updates.Manager, _ updates.API, _ int64, opt updates.AuthOptions) error {
		if runCount.Add(1) > 1 {
			t.Error("replacement manager must not start after StopUpdates was requested")
			return errors.New("unexpected replacement start")
		}
		if opt.OnStart != nil {
			opt.OnStart(runCtx)
		}
		close(mgr1Started)
		<-runCtx.Done()
		close(mgr1Stopping)
		<-mgr1CanExit
		return runCtx.Err()
	}

	api := tg.NewClient(tgmock.NewRequire(t))
	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- r.StartUpdates(ctx, api, 1, false, nil)
	}()
	select {
	case <-mgr1Started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for mgr1 start")
	}

	restartErrCh := make(chan error, 1)
	go func() {
		restartErrCh <- r.RestartUpdates(ctx, api, 1, false, nil)
	}()

	select {
	case <-mgr1Stopping:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RestartUpdates to begin stopping mgr1")
	}

	// Deterministically register the stop request before unblocking mgr1 (no scheduler timing race).
	expiredCtx, expiredCancel := context.WithCancel(ctx)
	expiredCancel()
	if err := r.StopUpdates(expiredCtx); !errors.Is(err, ErrShutdownTimeout) {
		t.Fatalf("initial StopUpdates(expiredCtx) = %v, want ErrShutdownTimeout", err)
	}

	// Call blocking StopUpdates concurrently while RestartUpdates is waiting for mgr1 to exit.
	stopErrCh := make(chan error, 1)
	go func() {
		stopErrCh <- r.StopUpdates(ctx)
	}()

	// StopUpdates must not return while mgr1 is still exiting.
	select {
	case err := <-stopErrCh:
		t.Fatalf("StopUpdates returned early while mgr1 still active: %v", err)
	default:
	}

	close(mgr1CanExit)

	select {
	case err := <-stopErrCh:
		if err != nil {
			t.Fatalf("StopUpdates = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StopUpdates")
	}
	select {
	case err := <-restartErrCh:
		if !errors.Is(err, ErrRunnerBusy) {
			t.Fatalf("RestartUpdates = %v, want ErrRunnerBusy", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RestartUpdates to abort")
	}
	<-startErrCh

	if runCount.Load() != 1 {
		t.Fatalf("runCount = %d, want 1 (replacement must not launch)", runCount.Load())
	}
	if got := r.State(); got != StateStopped {
		t.Fatalf("State() = %q, want %q", got, StateStopped)
	}
	if r.IsReady() {
		t.Fatal("IsReady() must be false after StopUpdates")
	}
	if r.UpdatesManager() != nil {
		t.Fatal("UpdatesManager() must be nil after StopUpdates")
	}
}

func TestRunnerStopWhileReplacementStartingBlocksUntilStopped(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r, _ := newTestRunnerForLifecycle(t, nil)
	r.SetDispatcherAccepting(true)

	mgr1Started := make(chan struct{})
	mgr2Entered := make(chan struct{})
	mgr2CanExit := make(chan struct{})
	var runCount atomic.Int32

	r.runMgr = func(runCtx context.Context, _ *updates.Manager, _ updates.API, _ int64, opt updates.AuthOptions) error {
		if runCount.Add(1) == 1 {
			if opt.OnStart != nil {
				opt.OnStart(runCtx)
			}
			close(mgr1Started)
			<-runCtx.Done()
			return runCtx.Err()
		}
		close(mgr2Entered)
		<-runCtx.Done()
		<-mgr2CanExit
		return runCtx.Err()
	}

	api := tg.NewClient(tgmock.NewRequire(t))
	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- r.StartUpdates(ctx, api, 1, false, nil)
	}()
	<-mgr1Started

	restartErrCh := make(chan error, 1)
	go func() {
		restartErrCh <- r.RestartUpdates(ctx, api, 1, false, nil)
	}()
	select {
	case <-mgr2Entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for replacement manager to enter StateStarting")
	}

	stopErrCh := make(chan error, 1)
	go func() {
		stopErrCh <- r.StopUpdates(ctx)
	}()

	// StopUpdates must NOT return while replacement manager is still running/exiting.
	select {
	case err := <-stopErrCh:
		t.Fatalf("StopUpdates returned early while replacement manager still active: %v", err)
	default:
	}

	close(mgr2CanExit)

	select {
	case err := <-stopErrCh:
		if err != nil {
			t.Fatalf("StopUpdates = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StopUpdates")
	}
	<-restartErrCh
	<-startErrCh

	if got := r.State(); got != StateStopped {
		t.Fatalf("State() = %q, want %q", got, StateStopped)
	}
	if r.IsReady() {
		t.Fatal("IsReady() must be false after StopUpdates")
	}
}

func TestRunnerStopDuringRestartFromStoppedRunner(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r, _ := newTestRunnerForLifecycle(t, nil)
	r.SetDispatcherAccepting(true)

	mgrEntered := make(chan struct{})
	mgrCanExit := make(chan struct{})
	r.runMgr = func(runCtx context.Context, _ *updates.Manager, _ updates.API, _ int64, _ updates.AuthOptions) error {
		close(mgrEntered)
		<-runCtx.Done()
		<-mgrCanExit
		return runCtx.Err()
	}

	api := tg.NewClient(tgmock.NewRequire(t))
	restartErrCh := make(chan error, 1)
	go func() {
		restartErrCh <- r.RestartUpdates(ctx, api, 1, false, nil)
	}()

	select {
	case <-mgrEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for restart from stopped to enter StateStarting")
	}

	// StartUpdates and RestartUpdates during active restart must both be rejected.
	if err := r.StartUpdates(ctx, api, 1, false, nil); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("StartUpdates during restart = %v, want ErrRunnerBusy", err)
	}
	if err := r.RestartUpdates(ctx, api, 1, false, nil); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("RestartUpdates during restart = %v, want ErrRunnerBusy", err)
	}

	stopErrCh := make(chan error, 1)
	go func() {
		stopErrCh <- r.StopUpdates(ctx)
	}()

	close(mgrCanExit)
	select {
	case err := <-stopErrCh:
		if err != nil {
			t.Fatalf("StopUpdates = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StopUpdates")
	}
	<-restartErrCh

	if got := r.State(); got != StateStopped {
		t.Fatalf("State() = %q, want %q", got, StateStopped)
	}
	if r.IsReady() {
		t.Fatal("IsReady() must be false after StopUpdates")
	}
}

func TestRunnerConcurrentStopsDuringRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r, _ := newTestRunnerForLifecycle(t, nil)
	mgr1Started := make(chan struct{})
	mgr1Stopping := make(chan struct{})
	mgr1CanExit := make(chan struct{})
	var runCount atomic.Int32

	r.runMgr = func(runCtx context.Context, _ *updates.Manager, _ updates.API, _ int64, opt updates.AuthOptions) error {
		if runCount.Add(1) > 1 {
			t.Error("replacement manager must not launch when concurrent stops arrive")
			return errors.New("unexpected replacement")
		}
		if opt.OnStart != nil {
			opt.OnStart(runCtx)
		}
		close(mgr1Started)
		<-runCtx.Done()
		close(mgr1Stopping)
		<-mgr1CanExit
		return runCtx.Err()
	}

	api := tg.NewClient(tgmock.NewRequire(t))
	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- r.StartUpdates(ctx, api, 1, false, nil)
	}()
	<-mgr1Started

	restartErrCh := make(chan error, 1)
	go func() {
		restartErrCh <- r.RestartUpdates(ctx, api, 1, false, nil)
	}()
	select {
	case <-mgr1Stopping:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for mgr1Stopping")
	}

	// Deterministically register the stop request before launching concurrent StopUpdates waiters.
	expiredCtx, expiredCancel := context.WithCancel(ctx)
	expiredCancel()
	if err := r.StopUpdates(expiredCtx); !errors.Is(err, ErrShutdownTimeout) {
		t.Fatalf("initial StopUpdates(expiredCtx) = %v, want ErrShutdownTimeout", err)
	}

	stopErr1 := make(chan error, 1)
	stopErr2 := make(chan error, 1)
	go func() { stopErr1 <- r.StopUpdates(ctx) }()
	go func() { stopErr2 <- r.StopUpdates(ctx) }()

	// Pending StartUpdates and RestartUpdates must be rejected while stop is pending.
	if err := r.StartUpdates(ctx, api, 1, false, nil); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("StartUpdates while stop pending = %v, want ErrRunnerBusy", err)
	}
	if err := r.RestartUpdates(ctx, api, 1, false, nil); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("RestartUpdates while stop pending = %v, want ErrRunnerBusy", err)
	}

	close(mgr1CanExit)
	for idx, ch := range []chan error{stopErr1, stopErr2} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("stopErr[%d] = %v, want nil", idx, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for stopErr[%d]", idx)
		}
	}
	<-restartErrCh
	<-startErrCh

	if runCount.Load() != 1 {
		t.Fatalf("runCount = %d, want 1", runCount.Load())
	}
	if got := r.State(); got != StateStopped {
		t.Fatalf("State() = %q, want %q", got, StateStopped)
	}
}

func TestRunnerStopTimeoutAndRetryPreservesStopGate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r, _ := newTestRunnerForLifecycle(t, nil)
	mgrStarted := make(chan struct{})
	mgrCanExit := make(chan struct{})

	r.runMgr = func(runCtx context.Context, _ *updates.Manager, _ updates.API, _ int64, opt updates.AuthOptions) error {
		if opt.OnStart != nil {
			opt.OnStart(runCtx)
		}
		close(mgrStarted)
		<-runCtx.Done()
		<-mgrCanExit
		return runCtx.Err()
	}

	api := tg.NewClient(tgmock.NewRequire(t))
	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- r.StartUpdates(ctx, api, 1, false, nil)
	}()
	<-mgrStarted

	// 1. StopUpdates times out while active manager is still blocked.
	expiredCtx, expiredCancel := context.WithCancel(ctx)
	expiredCancel()
	if err := r.StopUpdates(expiredCtx); !errors.Is(err, ErrShutdownTimeout) {
		t.Fatalf("StopUpdates timeout = %v, want ErrShutdownTimeout", err)
	}

	// Stop-request gate must remain active: StartUpdates & RestartUpdates rejected.
	if err := r.StartUpdates(ctx, api, 1, false, nil); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("StartUpdates after stop timeout = %v, want ErrRunnerBusy", err)
	}
	if err := r.RestartUpdates(ctx, api, 1, false, nil); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("RestartUpdates after stop timeout = %v, want ErrRunnerBusy", err)
	}

	// Unblock active manager; stop-request gate must STILL block new starts until StopUpdates retries.
	close(mgrCanExit)
	<-startErrCh

	if err := r.StartUpdates(ctx, api, 1, false, nil); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("StartUpdates before StopUpdates retry = %v, want ErrRunnerBusy", err)
	}

	// Retry StopUpdates succeeds and clears the gate.
	if err := r.StopUpdates(ctx); err != nil {
		t.Fatalf("StopUpdates retry = %v, want nil", err)
	}

	// Subsequent StartUpdates now succeeds.
	assertSubsequentStartAndStopSucceeds(t, r, api)
}

func assertSubsequentStartAndStopSucceeds(t *testing.T, r *Runner, api updates.API) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started2 := make(chan struct{})
	r.runMgr = func(runCtx context.Context, _ *updates.Manager, _ updates.API, _ int64, opt updates.AuthOptions) error {
		if opt.OnStart != nil {
			opt.OnStart(runCtx)
		}
		close(started2)
		<-runCtx.Done()
		return runCtx.Err()
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- r.StartUpdates(ctx, api, 1, false, nil)
	}()
	select {
	case <-started2:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for subsequent StartUpdates after StopUpdates")
	}
	if err := r.StopUpdates(ctx); err != nil {
		t.Fatalf("subsequent StopUpdates = %v, want nil", err)
	}
	<-errCh
}

func TestRunnerStopTimeoutWaitingForRestartAndGatePersistence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r, _ := newTestRunnerForLifecycle(t, nil)
	mgr1Started := make(chan struct{})
	mgr1Stopping := make(chan struct{})
	mgr1CanExit := make(chan struct{})
	var runCount atomic.Int32

	r.runMgr = func(runCtx context.Context, _ *updates.Manager, _ updates.API, _ int64, opt updates.AuthOptions) error {
		if runCount.Add(1) > 1 {
			t.Error("replacement manager must not launch after StopUpdates")
			return errors.New("unexpected replacement")
		}
		if opt.OnStart != nil {
			opt.OnStart(runCtx)
		}
		close(mgr1Started)
		<-runCtx.Done()
		close(mgr1Stopping)
		<-mgr1CanExit
		return runCtx.Err()
	}

	api := tg.NewClient(tgmock.NewRequire(t))
	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- r.StartUpdates(ctx, api, 1, false, nil)
	}()
	<-mgr1Started

	restartErrCh := make(chan error, 1)
	go func() {
		restartErrCh <- r.RestartUpdates(ctx, api, 1, false, nil)
	}()
	select {
	case <-mgr1Stopping:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for mgr1Stopping")
	}

	// StopUpdates times out while waiting for active manager/restart.
	expiredCtx, expiredCancel := context.WithCancel(ctx)
	expiredCancel()
	if err := r.StopUpdates(expiredCtx); !errors.Is(err, ErrShutdownTimeout) {
		t.Fatalf("StopUpdates timeout during restart = %v, want ErrShutdownTimeout", err)
	}

	// Allow mgr1 and RestartUpdates to finish cleanup.
	close(mgr1CanExit)
	<-startErrCh
	select {
	case err := <-restartErrCh:
		if !errors.Is(err, ErrRunnerBusy) {
			t.Fatalf("RestartUpdates = %v, want ErrRunnerBusy", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RestartUpdates exit")
	}

	// CRITICAL regression check: RestartUpdates cleanup MUST NOT clear stopRequested!
	// Before this fix, RestartUpdates cleared stopRequested before closing restartDone.
	if err := r.StartUpdates(ctx, api, 1, false, nil); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("StartUpdates after restart cleanup without StopUpdates completion = %v, want ErrRunnerBusy", err)
	}
	if err := r.RestartUpdates(ctx, api, 1, false, nil); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("RestartUpdates after restart cleanup without StopUpdates completion = %v, want ErrRunnerBusy", err)
	}

	// Completing StopUpdates clears the stop-request gate and allows subsequent StartUpdates.
	if err := r.StopUpdates(ctx); err != nil {
		t.Fatalf("StopUpdates retry = %v, want nil", err)
	}
	assertSubsequentStartAndStopSucceeds(t, r, api)
}

func TestRunnerNormalStopAndRestartTimeoutTruthfulState(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r, _ := newTestRunnerForLifecycle(t, nil)
	r.SetDispatcherAccepting(true)

	mgrStarted := make(chan struct{})
	mgrCanExit := make(chan struct{})
	r.runMgr = func(runCtx context.Context, _ *updates.Manager, _ updates.API, _ int64, opt updates.AuthOptions) error {
		if opt.OnStart != nil {
			opt.OnStart(runCtx)
		}
		close(mgrStarted)
		<-runCtx.Done()
		<-mgrCanExit
		return runCtx.Err()
	}

	api := tg.NewClient(tgmock.NewRequire(t))
	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- r.StartUpdates(ctx, api, 1, false, nil)
	}()
	<-mgrStarted

	// RestartUpdates during active start/initialized that times out waiting for old manager.
	shortCtx, shortCancel := context.WithCancel(ctx)
	shortCancel()
	if err := r.RestartUpdates(shortCtx, api, 1, false, nil); !errors.Is(err, ErrShutdownTimeout) {
		t.Fatalf("RestartUpdates timeout = %v, want ErrShutdownTimeout", err)
	}
	// Runner must be StateStopping and non-ready while old manager is still exiting.
	if got := r.State(); got != StateStopping {
		t.Fatalf("State() after RestartUpdates timeout = %q, want %q", got, StateStopping)
	}
	if r.IsReady() {
		t.Fatal("IsReady() must be false after RestartUpdates timeout")
	}

	close(mgrCanExit)
	<-startErrCh

	if got := r.State(); got != StateStopped {
		t.Fatalf("State() after old manager exit = %q, want %q", got, StateStopped)
	}
	// Normal stop on stopped runner permits subsequent start.
	if err := r.StopUpdates(ctx); err != nil {
		t.Fatalf("StopUpdates = %v, want nil", err)
	}
	assertSubsequentStartAndStopSucceeds(t, r, api)
}

func TestRunnerFinishRestartOrderingInvariant(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r, _ := newTestRunnerForLifecycle(t, nil)
	api := tg.NewClient(tgmock.NewRequire(t))

	// 1. Direct invariant check on finishRestart: restartDone MUST be closed
	// before restartInProgress=false / restartDone=nil becomes observable, and
	// stopRequested MUST NOT be cleared by finishRestart.
	ch := make(chan struct{})
	r.mu.Lock()
	r.state = StateStopped
	r.restartInProgress = true
	r.restartDone = ch
	r.stopRequested = true
	r.mu.Unlock()

	r.finishRestart(ch)

	select {
	case <-ch:
	default:
		t.Fatal("finishRestart must close restartDone before releasing r.mu")
	}

	r.mu.Lock()
	inProgress := r.restartInProgress
	donePtr := r.restartDone
	stopReq := r.stopRequested
	r.mu.Unlock()

	if inProgress {
		t.Fatal("restartInProgress must be false after finishRestart")
	}
	if donePtr != nil {
		t.Fatal("restartDone must be nil after finishRestart")
	}
	if !stopReq {
		t.Fatal("finishRestart must preserve stopRequested until StopUpdates completes")
	}

	// StartUpdates must remain rejected while stopRequested is active.
	if err := r.StartUpdates(ctx, api, 1, false, nil); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("StartUpdates while stopRequested active = %v, want ErrRunnerBusy", err)
	}

	// StopUpdates fast path clears stopRequested once state == StateStopped && !restartInProgress.
	if err := r.StopUpdates(ctx); err != nil {
		t.Fatalf("StopUpdates = %v, want nil", err)
	}
	assertSubsequentStartAndStopSucceeds(t, r, api)

	// 2. While restartDone is still open (restart unfinished), a StopUpdates call
	// cannot take the fast path and multiple StopUpdates callers cannot reopen StartUpdates.
	unfinishedCh := make(chan struct{})
	r.mu.Lock()
	r.state = StateStopped
	r.restartInProgress = true
	r.restartDone = unfinishedCh
	r.stopRequested = false
	r.mu.Unlock()

	stop1Err := make(chan error, 1)
	stop2Err := make(chan error, 1)
	go func() { stop1Err <- r.StopUpdates(ctx) }()
	go func() { stop2Err <- r.StopUpdates(ctx) }()

	// Even before goroutines finish, StartUpdates is rejected because restartInProgress == true.
	if err := r.StartUpdates(ctx, api, 1, false, nil); !errors.Is(err, ErrRunnerBusy) {
		t.Fatalf("StartUpdates while restart unfinished = %v, want ErrRunnerBusy", err)
	}

	// Finalize the restart; both StopUpdates waiters wake up and finish cleanly.
	r.finishRestart(unfinishedCh)
	for idx, errCh := range []chan error{stop1Err, stop2Err} {
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("stop[%d] = %v, want nil", idx, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for stop[%d]", idx)
		}
	}

	// After both restart and StopUpdates complete, subsequent StartUpdates succeeds.
	assertSubsequentStartAndStopSucceeds(t, r, api)
}

func newTestRunnerPhase2Deps(t *testing.T) (*sqlite.Pools, *sessionstore.FileStore, *peerstore.SQLiteStorage, *peerstore.BoundedCache, *updatestore.SQLiteStorage) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	pools, err := sqlite.OpenPools(ctx, filepath.Join(dir, "orvex.db"))
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })

	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase2()); err != nil {
		t.Fatalf("Migrate Phase2: %v", err)
	}

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	sess, err := sessionstore.NewFileStore(sessionstore.Options{
		SessionPath: filepath.Join(dir, "s.session"),
		PrimaryKey:  key,
	})
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	ps, err := peerstore.NewSQLiteStorage(pools)
	if err != nil {
		t.Fatalf("peerstore.NewSQLiteStorage: %v", err)
	}
	pc := peerstore.NewBoundedCache(64, time.Minute)

	us, err := updatestore.NewSQLiteStorage(pools)
	if err != nil {
		t.Fatalf("updatestore.NewSQLiteStorage: %v", err)
	}
	return pools, sess, ps, pc, us
}

func TestRunnerBootstrapGateFreshExistingAndFailClosed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const uid int64 = 5050
	nopHandler := telegram.UpdateHandlerFunc(func(_ context.Context, _ tg.UpdatesClass) error { return nil })

	// 1. Fresh DB: StartUpdates calls UpdatesGetState, commits baseline, then runs Manager.
	t.Run("fresh_commits_baseline_before_manager_run", func(t *testing.T) {
		_, sess, ps, pc, us := newTestRunnerPhase2Deps(t)

		mock := tgmock.NewRequire(t)
		mock.ExpectFunc(func(b bin.Encoder) {
			if _, ok := b.(*tg.UpdatesGetStateRequest); !ok {
				t.Fatalf("expected UpdatesGetStateRequest, got %T", b)
			}
		}).ThenResult(&tg.UpdatesState{Pts: 21, Qts: 3, Date: 1700000100, Seq: 7})
		api := tg.NewClient(mock)

		r, err := NewRunner(RunnerConfig{
			AppID:          12345,
			AppHash:        "0123456789abcdef",
			SessionStorage: sess,
			PeerStorage:    ps,
			PeerCache:      pc,
			UpdateStorage:  us,
			UpdateHandler:  nopHandler,
		})
		if err != nil {
			t.Fatalf("NewRunner: %v", err)
		}

		var runCalled atomic.Bool
		r.runMgr = func(runCtx context.Context, _ *updates.Manager, _ updates.API, _ int64, opt updates.AuthOptions) error {
			runCalled.Store(true)
			// Baseline must already be committed as BootstrapExisting before Manager.Run is entered!
			got, err := us.InspectBootstrapState(runCtx, uid)
			if err != nil || got.Status != updatestore.BootstrapExisting || got.State.Pts != 21 {
				t.Fatalf("expected committed baseline before Manager.Run, got (%+v, %v)", got, err)
			}
			if opt.Forget {
				t.Fatal("expected Forget == false")
			}
			if opt.OnStart != nil {
				opt.OnStart(runCtx)
			}
			return nil
		}

		if err := r.StartUpdates(ctx, api, uid, false, nil); err != nil {
			t.Fatalf("StartUpdates(fresh) = %v, want nil", err)
		}
		if !runCalled.Load() {
			t.Fatal("expected Manager.Run to be called after fresh bootstrap commit")
		}
	})

	// 2. Existing valid DB: StartUpdates does NOT call UpdatesGetState.
	t.Run("existing_skips_remote_get_state", func(t *testing.T) {
		_, sess, ps, pc, us := newTestRunnerPhase2Deps(t)
		if err := us.CommitInitialBaseline(ctx, uid, updates.State{Pts: 30, Qts: 0, Date: 1700000200, Seq: 5}, 1700000201); err != nil {
			t.Fatalf("CommitInitialBaseline: %v", err)
		}

		// Empty tgmock: any unexpected UpdatesGetState RPC fails the test.
		api := tg.NewClient(tgmock.NewRequire(t))

		r, err := NewRunner(RunnerConfig{
			AppID:          12345,
			AppHash:        "0123456789abcdef",
			SessionStorage: sess,
			PeerStorage:    ps,
			PeerCache:      pc,
			UpdateStorage:  us,
			UpdateHandler:  nopHandler,
		})
		if err != nil {
			t.Fatalf("NewRunner: %v", err)
		}

		var runCalled atomic.Bool
		r.runMgr = func(runCtx context.Context, _ *updates.Manager, _ updates.API, _ int64, opt updates.AuthOptions) error {
			runCalled.Store(true)
			if opt.OnStart != nil {
				opt.OnStart(runCtx)
			}
			return nil
		}

		if err := r.StartUpdates(ctx, api, uid, false, nil); err != nil {
			t.Fatalf("StartUpdates(existing) = %v, want nil", err)
		}
		if !runCalled.Load() {
			t.Fatal("expected Manager.Run to be called for valid existing state")
		}
	})

	// 3. Fail-closed states abort BEFORE UpdatesGetState or Manager.Run can ever execute
	// on BOTH StartUpdates and RestartUpdates.
	t.Run("corrupt_state_aborts_before_manager_run_on_start_and_restart", func(t *testing.T) {
		_, sess, ps, pc, us := newTestRunnerPhase2Deps(t)
		// Seed orphaned update_state without bootstrap marker -> ErrCorruptBootstrapState.
		if err := us.SetState(ctx, uid, updates.State{Pts: 99, Qts: 0, Date: 1700000300, Seq: 1}); err != nil {
			t.Fatalf("SetState: %v", err)
		}

		// Empty tgmock: UpdatesGetState RPC must NOT be called for corrupt state.
		api := tg.NewClient(tgmock.NewRequire(t))
		r, err := NewRunner(RunnerConfig{
			AppID:          12345,
			AppHash:        "0123456789abcdef",
			SessionStorage: sess,
			PeerStorage:    ps,
			PeerCache:      pc,
			UpdateStorage:  us,
			UpdateHandler:  nopHandler,
		})
		if err != nil {
			t.Fatalf("NewRunner: %v", err)
		}

		r.runMgr = func(_ context.Context, _ *updates.Manager, _ updates.API, _ int64, _ updates.AuthOptions) error {
			t.Fatal("Manager.Run must NEVER be invoked when bootstrap state is corrupt")
			return nil
		}

		err = r.StartUpdates(ctx, api, uid, false, nil)
		if !errors.Is(err, updatestore.ErrCorruptBootstrapState) {
			t.Fatalf("StartUpdates(corrupt) = %v, want ErrCorruptBootstrapState", err)
		}
		if got := r.State(); got != StateStopped {
			t.Fatalf("State() after StartUpdates fail-closed abort = %q, want %q", got, StateStopped)
		}

		err = r.RestartUpdates(ctx, api, uid, false, nil)
		if !errors.Is(err, updatestore.ErrCorruptBootstrapState) {
			t.Fatalf("RestartUpdates(corrupt) = %v, want ErrCorruptBootstrapState", err)
		}
		if got := r.State(); got != StateStopped {
			t.Fatalf("State() after RestartUpdates fail-closed abort = %q, want %q", got, StateStopped)
		}
	})

	// 4. RestartUpdates from fresh DB also enforces bootstrap before Manager.Run.
	t.Run("restart_from_fresh_commits_baseline_before_manager_run", func(t *testing.T) {
		_, sess, ps, pc, us := newTestRunnerPhase2Deps(t)

		mock := tgmock.NewRequire(t)
		mock.ExpectFunc(func(b bin.Encoder) {
			if _, ok := b.(*tg.UpdatesGetStateRequest); !ok {
				t.Fatalf("expected UpdatesGetStateRequest, got %T", b)
			}
		}).ThenResult(&tg.UpdatesState{Pts: 44, Qts: 1, Date: 1700000400, Seq: 2})
		api := tg.NewClient(mock)

		r, err := NewRunner(RunnerConfig{
			AppID:          12345,
			AppHash:        "0123456789abcdef",
			SessionStorage: sess,
			PeerStorage:    ps,
			PeerCache:      pc,
			UpdateStorage:  us,
			UpdateHandler:  nopHandler,
		})
		if err != nil {
			t.Fatalf("NewRunner: %v", err)
		}

		var runCalled atomic.Bool
		r.runMgr = func(runCtx context.Context, _ *updates.Manager, _ updates.API, _ int64, opt updates.AuthOptions) error {
			runCalled.Store(true)
			got, err := us.InspectBootstrapState(runCtx, uid)
			if err != nil || got.Status != updatestore.BootstrapExisting || got.State.Pts != 44 {
				t.Fatalf("expected committed baseline before replacement Manager.Run, got (%+v, %v)", got, err)
			}
			if opt.OnStart != nil {
				opt.OnStart(runCtx)
			}
			return nil
		}

		if err := r.RestartUpdates(ctx, api, uid, false, nil); err != nil {
			t.Fatalf("RestartUpdates(fresh) = %v, want nil", err)
		}
		if !runCalled.Load() {
			t.Fatal("expected replacement Manager.Run to be called after fresh bootstrap commit")
		}
	})

	// 5. Incomplete bootstrap (init_completed=0) fails closed before Manager.Run on StartUpdates and RestartUpdates.
	t.Run("incomplete_bootstrap_aborts_before_manager_run_on_start_and_restart", func(t *testing.T) {
		pools, sess, ps, pc, us := newTestRunnerPhase2Deps(t)
		if _, err := pools.Writer.Exec(`INSERT INTO update_bootstrap_state (user_id, init_completed, initialized_at) VALUES (?, 0, 1000)`, uid); err != nil {
			t.Fatalf("seed incomplete bootstrap: %v", err)
		}

		api := tg.NewClient(tgmock.NewRequire(t))
		r, err := NewRunner(RunnerConfig{
			AppID:          12345,
			AppHash:        "0123456789abcdef",
			SessionStorage: sess,
			PeerStorage:    ps,
			PeerCache:      pc,
			UpdateStorage:  us,
			UpdateHandler:  nopHandler,
		})
		if err != nil {
			t.Fatalf("NewRunner: %v", err)
		}
		r.runMgr = func(context.Context, *updates.Manager, updates.API, int64, updates.AuthOptions) error {
			t.Fatal("updates.Manager.Run must NOT be called when bootstrap is incomplete")
			return nil
		}

		err = r.StartUpdates(ctx, api, uid, false, nil)
		if !errors.Is(err, updatestore.ErrIncompleteBootstrap) {
			t.Fatalf("StartUpdates(incomplete) = %v, want ErrIncompleteBootstrap", err)
		}
		if got := r.State(); got != StateStopped {
			t.Fatalf("State() after StartUpdates incomplete abort = %q, want %q", got, StateStopped)
		}

		err = r.RestartUpdates(ctx, api, uid, false, nil)
		if !errors.Is(err, updatestore.ErrIncompleteBootstrap) {
			t.Fatalf("RestartUpdates(incomplete) = %v, want ErrIncompleteBootstrap", err)
		}
		if got := r.State(); got != StateStopped {
			t.Fatalf("State() after RestartUpdates incomplete abort = %q, want %q", got, StateStopped)
		}
	})
}

func TestRunnerDispatcherStartupGetDifferenceIntegration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const uid int64 = 6060
	_, sess, ps, pc, us := newTestRunnerPhase2Deps(t)
	if err := us.CommitInitialBaseline(ctx, uid, updates.State{Pts: 10, Qts: 0, Date: 1700000000, Seq: 1}, 1700000001); err != nil {
		t.Fatalf("CommitInitialBaseline: %v", err)
	}

	// Startup getDifference returns one new message (Pts=11) that gotd dispatches
	// synchronously during state.Run(ctx) right after OnStart.
	mock := tgmock.NewRequire(t)
	mock.ExpectFunc(func(b bin.Encoder) {
		if _, ok := b.(*tg.UpdatesGetDifferenceRequest); !ok {
			t.Fatalf("expected UpdatesGetDifferenceRequest, got %T", b)
		}
	}).ThenResult(&tg.UpdatesDifference{
		NewMessages: []tg.MessageClass{
			&tg.Message{
				ID:      99,
				PeerID:  &tg.PeerUser{UserID: 777},
				FromID:  &tg.PeerUser{UserID: 777},
				Message: "startup-diff",
				Date:    1700000010,
			},
		},
		Users: []tg.UserClass{&tg.User{ID: 777, FirstName: "Bob"}},
		State: tg.UpdatesState{Pts: 11, Qts: 0, Date: 1700000010, Seq: 1},
	})
	api := tg.NewClient(mock)

	diffProcessed := make(chan runtime.WorkItem, 1)
	disp, err := runtime.NewDispatcher(runtime.DispatcherConfig{
		NumShards:          2,
		ShardQueueCapacity: 4,
		ClassAAckDeadline:  time.Second,
		ClassAHandler: func(_ context.Context, w runtime.WorkItem) error {
			diffProcessed <- w
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	r, err := NewRunner(RunnerConfig{
		AppID:          12345,
		AppHash:        "0123456789abcdef",
		SessionStorage: sess,
		PeerStorage:    ps,
		PeerCache:      pc,
		UpdateStorage:  us,
		UpdateHandler: telegram.UpdateHandlerFunc(func(hCtx context.Context, u tg.UpdatesClass) error {
			return disp.Handle(hCtx, u)
		}),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	if err := disp.Start(); err != nil {
		t.Fatalf("disp.Start: %v", err)
	}
	r.SetDispatcherAccepting(true)
	defer func() {
		r.SetDispatcherAccepting(false)
		_ = disp.Close(ctx)
	}()

	onStartDone := make(chan struct{})
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- r.StartUpdates(ctx, api, uid, false, func(_ context.Context) {
			close(onStartDone)
		})
	}()

	select {
	case <-onStartDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnStart")
	}

	select {
	case item := <-diffProcessed:
		if item.Peer != (runtime.PeerKey{Kind: runtime.PeerUser, ID: 777}) {
			t.Fatalf("unexpected PeerKey = %+v", item.Peer)
		}
		if len(item.Entities.Users) != 1 {
			t.Fatalf("expected preserved EntityContext.Users, got %d", len(item.Entities.Users))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for startup getDifference update in Dispatcher")
	}

	if err := r.StopUpdates(ctx); err != nil {
		t.Fatalf("StopUpdates: %v", err)
	}
	<-runErrCh
}

func TestRunnerDispatcherReadinessStaleRevisionRejected(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r, _ := newTestRunnerForLifecycle(t, nil)
	onStartDone := make(chan struct{})
	releaseRun := make(chan struct{})
	r.runMgr = func(runCtx context.Context, _ *updates.Manager, _ updates.API, _ int64, opt updates.AuthOptions) error {
		if opt.OnStart != nil {
			opt.OnStart(runCtx)
		}
		<-runCtx.Done()
		<-releaseRun
		return runCtx.Err()
	}

	api := tg.NewClient(tgmock.NewRequire(t))
	startErrCh := make(chan error, 1)
	go func() {
		startErrCh <- r.StartUpdates(ctx, api, 1, false, func(_ context.Context) {
			close(onStartDone)
		})
	}()
	<-onStartDone

	// Force the exact interleaving:
	// 1. Dispatcher.Start passes revision check and enters OnReadyChange(rev=1, true), pausing before Runner update.
	// 2. Dispatcher.Close runs and publishes OnReadyChange(rev=2, false) -> Runner.SetDispatcherAcceptingRev(2, false).
	// 3. Dispatcher.Start resumes and delivers delayed OnReadyChange(rev=1, true) -> Runner.SetDispatcherAcceptingRev(1, true).
	// 4. Runner.IsReady() MUST remain false (stale rev=1 rejected atomically under r.mu).
	startEntered := make(chan struct{})
	allowStartApply := make(chan struct{})
	closePublished := make(chan struct{})

	disp, err := runtime.NewDispatcher(runtime.DispatcherConfig{
		NumShards:          1,
		ShardQueueCapacity: 4,
		ClassAHandler:      func(context.Context, runtime.WorkItem) error { return nil },
		OnReadyChange: func(rev uint64, accepting bool) {
			if accepting {
				close(startEntered)
				<-allowStartApply
				r.SetDispatcherAcceptingRev(rev, true)
				return
			}
			r.SetDispatcherAcceptingRev(rev, false)
			close(closePublished)
		},
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	dispStartDone := make(chan error, 1)
	go func() { dispStartDone <- disp.Start() }()
	<-startEntered

	dispCloseDone := make(chan error, 1)
	go func() { dispCloseDone <- disp.Close(ctx) }()
	<-closePublished

	if r.IsReady() {
		t.Fatal("Runner.IsReady() must be false after Close published false")
	}

	close(allowStartApply)
	if err := <-dispStartDone; err != nil {
		t.Fatalf("disp.Start = %v, want nil", err)
	}
	if err := <-dispCloseDone; err != nil {
		t.Fatalf("disp.Close = %v, want nil", err)
	}

	if r.IsReady() {
		t.Fatal("Runner.IsReady() must remain false when stale Start(rev=1, true) arrives after Close(rev=2, false)")
	}
	if disp.IsAccepting() {
		t.Fatal("disp.IsAccepting() must be false")
	}

	close(releaseRun)
	_ = r.StopUpdates(ctx)
	<-startErrCh
}

func TestRunnerOnAuthenticatedHookOrderingAndFailure(t *testing.T) {
	ctx := context.Background()

	t.Run("invoked after Self and before StartUpdates", func(t *testing.T) {
		mock := tgmock.NewRequire(t)
		mock.ExpectCall(&tg.UpdatesGetStateRequest{}).ThenResult(&tg.UpdatesState{Pts: 1, Date: 1000})
		api := tg.NewClient(mock)

		var events []string
		r, _ := newTestRunnerForLifecycle(t, nil)
		r.cfg.OnAuthenticated = func(_ context.Context, userID int64, isBot bool) error {
			if userID != 42 || isBot {
				t.Fatalf("OnAuthenticated got (%d, %v), want (42, false)", userID, isBot)
			}
			events = append(events, "on_authenticated")
			return nil
		}
		r.runMgr = func(_ context.Context, _ *updates.Manager, _ updates.API, userID int64, _ updates.AuthOptions) error {
			if userID != 42 {
				t.Fatalf("runMgr userID = %d, want 42", userID)
			}
			events = append(events, "start_updates")
			return nil
		}

		err := r.runAuthenticatedSession(
			ctx,
			func(context.Context) error {
				events = append(events, "auth")
				return nil
			},
			func(context.Context) (*tg.User, error) {
				events = append(events, "self")
				return &tg.User{ID: 42, Bot: false}, nil
			},
			api,
		)
		if err != nil {
			t.Fatalf("runAuthenticatedSession = %v, want nil", err)
		}
		want := []string{"auth", "self", "on_authenticated", "start_updates"}
		if len(events) != len(want) {
			t.Fatalf("events = %v, want %v", events, want)
		}
		for i := range want {
			if events[i] != want[i] {
				t.Fatalf("events[%d] = %q, want %q (all=%v)", i, events[i], want[i], events)
			}
		}
	})

	t.Run("hook error aborts before StartUpdates", func(t *testing.T) {
		api := tg.NewClient(tgmock.NewRequire(t))
		hookErr := errors.New("hook failed")
		r, _ := newTestRunnerForLifecycle(t, nil)
		r.cfg.OnAuthenticated = func(context.Context, int64, bool) error {
			return hookErr
		}
		mgrCalled := false
		r.runMgr = func(context.Context, *updates.Manager, updates.API, int64, updates.AuthOptions) error {
			mgrCalled = true
			return nil
		}

		err := r.runAuthenticatedSession(
			ctx,
			func(context.Context) error { return nil },
			func(context.Context) (*tg.User, error) { return &tg.User{ID: 42}, nil },
			api,
		)
		if !errors.Is(err, hookErr) {
			t.Fatalf("err = %v, want %v", err, hookErr)
		}
		if mgrCalled {
			t.Fatal("updates.Manager must not start when OnAuthenticated returns an error")
		}
	})
}

func TestRunnerNonInteractiveUnauthorizedSession(t *testing.T) {
	ctx := context.Background()
	mock := tgmock.NewRequire(t)
	mock.ExpectCall(&tg.UsersGetUsersRequest{
		ID: []tg.InputUserClass{&tg.InputUserSelf{}},
	}).ThenRPCErr(tgerr.New(401, "AUTH_KEY_UNREGISTERED"))

	api := tg.NewClient(mock)
	authClient := auth.NewClient(api, rand.Reader, 12345, "0123456789abcdef")

	r, _ := newTestRunnerForLifecycle(t, nil)
	r.cfg.Authenticator = nil

	selfCalled := false
	onAuthCalled := false
	mgrCalled := false
	r.cfg.OnAuthenticated = func(context.Context, int64, bool) error {
		onAuthCalled = true
		return nil
	}
	r.runMgr = func(context.Context, *updates.Manager, updates.API, int64, updates.AuthOptions) error {
		mgrCalled = true
		return nil
	}

	err := r.runAuthenticatedSession(
		ctx,
		func(c context.Context) error {
			return r.ensureAuthenticated(c, authClient)
		},
		func(context.Context) (*tg.User, error) {
			selfCalled = true
			return &tg.User{ID: 42}, nil
		},
		api,
	)
	if err == nil || !strings.Contains(err.Error(), "not authorized") {
		t.Fatalf("err = %v, want unauthorized authentication error", err)
	}
	if selfCalled {
		t.Fatal("client.Self must not be called when Auth.Status is unauthorized")
	}
	if onAuthCalled {
		t.Fatal("OnAuthenticated must not be called when Auth.Status is unauthorized")
	}
	if mgrCalled {
		t.Fatal("updates.Manager.Run must not be called when Auth.Status is unauthorized")
	}
	if r.State() != StateStopped || r.IsReady() {
		t.Fatalf("Runner must remain stopped and not ready (state=%q, ready=%v)", r.State(), r.IsReady())
	}
	mock.Expect()
}
