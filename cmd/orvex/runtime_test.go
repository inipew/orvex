package main

import (
	"context"
	"crypto/rand"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"

	"github.com/inipew/orvex/internal/config"
	"github.com/inipew/orvex/internal/runtime"
	"github.com/inipew/orvex/internal/store/migrations"
	"github.com/inipew/orvex/internal/store/sessionstore"
	"github.com/inipew/orvex/internal/store/sqlite"
	"github.com/inipew/orvex/internal/store/updatestore"
	"github.com/inipew/orvex/internal/tgadapter"
)

type fakeResponderAPI struct {
	mu      sync.Mutex
	replies []string
	sentCh  chan struct{}
}

func (f *fakeResponderAPI) MessagesSendMessage(_ context.Context, req *tg.MessagesSendMessageRequest) (tg.UpdatesClass, error) {
	f.mu.Lock()
	f.replies = append(f.replies, req.Message)
	f.mu.Unlock()
	if f.sentCh != nil {
		select {
		case f.sentCh <- struct{}{}:
		default:
		}
	}
	return &tg.Updates{}, nil
}

func (f *fakeResponderAPI) MessagesEditMessage(_ context.Context, req *tg.MessagesEditMessageRequest) (tg.UpdatesClass, error) {
	f.mu.Lock()
	f.replies = append(f.replies, req.Message)
	f.mu.Unlock()
	if f.sentCh != nil {
		select {
		case f.sentCh <- struct{}{}:
		default:
		}
	}
	return &tg.Updates{}, nil
}

func (f *fakeResponderAPI) MessagesSendReaction(_ context.Context, _ *tg.MessagesSendReactionRequest) (tg.UpdatesClass, error) {
	return &tg.Updates{}, nil
}

func (f *fakeResponderAPI) MessagesDeleteMessages(_ context.Context, _ *tg.MessagesDeleteMessagesRequest) (*tg.MessagesAffectedMessages, error) {
	return &tg.MessagesAffectedMessages{}, nil
}

func (f *fakeResponderAPI) ChannelsDeleteMessages(_ context.Context, _ *tg.ChannelsDeleteMessagesRequest) (*tg.MessagesAffectedMessages, error) {
	return &tg.MessagesAffectedMessages{}, nil
}

type fakeManagedRunner struct {
	cfg        tgadapter.RunnerConfig
	runFn      func(ctx context.Context, cfg tgadapter.RunnerConfig) error
	stopFn     func(ctx context.Context) error
	mu         sync.Mutex
	accepting  bool
	readyRev   uint64
	stopCalled bool
}

func (f *fakeManagedRunner) Run(ctx context.Context) error {
	return f.runFn(ctx, f.cfg)
}

func (f *fakeManagedRunner) StopUpdates(ctx context.Context) error {
	f.mu.Lock()
	f.stopCalled = true
	f.accepting = false
	f.mu.Unlock()
	if f.stopFn != nil {
		return f.stopFn(ctx)
	}
	return nil
}

func (f *fakeManagedRunner) SetDispatcherAcceptingRev(rev uint64, accepting bool) {
	f.mu.Lock()
	if rev > f.readyRev {
		f.readyRev = rev
		f.accepting = accepting
	}
	f.mu.Unlock()
}

func (f *fakeManagedRunner) Client() *telegram.Client     { return nil }
func (f *fakeManagedRunner) PeersManager() *peers.Manager { return nil }

func makeTestDeps(t *testing.T, shutdownTimeout time.Duration) (productionDeps, string) {
	t.Helper()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "orvex.db")
	sessDir := filepath.Join(tmp, "session")
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}

	deps := defaultProductionDeps()
	deps.loadConfig = func() (config.Config, error) {
		return config.Config{
			LogLevel:  "error",
			LogFormat: "json",
			DBPath:    dbPath,
		}, nil
	}
	deps.loadTelegramConfig = func() (config.TelegramConfig, error) {
		return config.TelegramConfig{
			APIID:              123456,
			APIHash:            "0123456789abcdef0123456789abcdef",
			SessionDir:         sessDir,
			SessionKeyFile:     filepath.Join(tmp, "session.key"),
			CommandPrefixes:    []string{"."},
			BootstrapTimeout:   time.Second,
			ShutdownTimeout:    shutdownTimeout,
			AuthNonInteractive: true,
		}, nil
	}
	deps.newSessionStore = func(sessionPath string) (*sessionstore.FileStore, error) {
		return sessionstore.NewFileStore(sessionstore.Options{
			SessionPath: sessionPath,
			PrimaryKey:  key,
		})
	}
	return deps, dbPath
}

func TestRunProductionCompositionLivePipelineAndOrderedShutdown(t *testing.T) {
	deps, _ := makeTestDeps(t, 2*time.Second)
	api := &fakeResponderAPI{sentCh: make(chan struct{}, 4)}
	deps.onClassAHandler = func(int64) runtime.TGResponderAPI { return api }

	var events []string
	var evMu sync.Mutex
	record := func(e string) {
		evMu.Lock()
		events = append(events, e)
		evMu.Unlock()
	}

	var realDisp *runtime.Dispatcher
	deps.newDispatcher = func(cfg runtime.DispatcherConfig) (managedDispatcher, error) {
		d, err := runtime.NewDispatcher(cfg)
		if err != nil {
			return nil, err
		}
		realDisp = d
		return &recordingDispatcher{
			inner:   d,
			onClose: func() { record("dispatcher_close") },
		}, nil
	}

	const selfID int64 = 100
	readyCh := make(chan struct{})
	deps.newRunner = func(cfg tgadapter.RunnerConfig) (managedRunner, error) {
		return &fakeManagedRunner{
			cfg: cfg,
			stopFn: func(context.Context) error {
				record("runner_stop_updates")
				return nil
			},
			runFn: func(runCtx context.Context, rCfg tgadapter.RunnerConfig) error {
				if err := rCfg.OnAuthenticated(runCtx, selfID, false); err != nil {
					return err
				}
				close(readyCh)
				// Deliver a live Class A .ping command through UpdateHandler -> Dispatcher -> ClassAHandler -> TGResponder.
				err := rCfg.UpdateHandler.Handle(runCtx, &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdateNewMessage{
							Message: &tg.Message{
								ID:      1,
								Out:     true,
								PeerID:  &tg.PeerUser{UserID: 200},
								FromID:  &tg.PeerUser{UserID: selfID},
								Message: ".ping",
							},
						},
					},
					Users: []tg.UserClass{
						&tg.User{ID: 200, AccessHash: 999},
					},
				})
				if err != nil {
					return err
				}
				<-runCtx.Done()
				record("runner_run_exit")
				return runCtx.Err()
			},
		}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- runProductionWithDeps(ctx, deps)
	}()

	select {
	case <-readyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for OnAuthenticated")
	}

	select {
	case <-api.sentCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for .ping reply")
	}

	api.mu.Lock()
	gotReplies := slices.Clone(api.replies)
	api.mu.Unlock()
	if len(gotReplies) != 1 || !strings.Contains(strings.ToLower(gotReplies[0]), "pong") {
		t.Fatalf("unexpected .ping replies: %v", gotReplies)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runProductionWithDeps = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for production shutdown")
	}

	if realDisp == nil || realDisp.IsAccepting() {
		t.Fatal("expected Dispatcher to be closed after shutdown")
	}

	evMu.Lock()
	gotEvents := slices.Clone(events)
	evMu.Unlock()
	wantEvents := []string{"runner_stop_updates", "runner_run_exit", "dispatcher_close"}
	if !slices.Equal(gotEvents, wantEvents) {
		t.Fatalf("shutdown event order = %v, want %v", gotEvents, wantEvents)
	}
}

func TestRunProductionPostHookFailureClosesDispatcher(t *testing.T) {
	deps, _ := makeTestDeps(t, 2*time.Second)
	deps.onClassAHandler = func(int64) runtime.TGResponderAPI { return &fakeResponderAPI{} }

	var disp *runtime.Dispatcher
	deps.newDispatcher = func(cfg runtime.DispatcherConfig) (managedDispatcher, error) {
		d, err := runtime.NewDispatcher(cfg)
		if err != nil {
			return nil, err
		}
		disp = d
		return d, nil
	}

	startUpdatesErr := errors.New("bootstrap failed after OnAuthenticated")
	deps.newRunner = func(cfg tgadapter.RunnerConfig) (managedRunner, error) {
		return &fakeManagedRunner{
			cfg: cfg,
			runFn: func(runCtx context.Context, rCfg tgadapter.RunnerConfig) error {
				if err := rCfg.OnAuthenticated(runCtx, 100, false); err != nil {
					return err
				}
				return startUpdatesErr
			},
		}, nil
	}

	err := runProductionWithDeps(context.Background(), deps)
	if !errors.Is(err, startUpdatesErr) {
		t.Fatalf("err = %v, want %v", err, startUpdatesErr)
	}
	if disp == nil {
		t.Fatal("expected Dispatcher to have been constructed in OnAuthenticated")
	}
	if disp.IsAccepting() {
		t.Fatal("Dispatcher must be closed when StartUpdates fails after OnAuthenticated")
	}
}

func TestRunProductionPartialStartupFailureCleansUp(t *testing.T) {
	deps, _ := makeTestDeps(t, time.Second)
	runnerInitErr := errors.New("runner init failed")
	deps.newRunner = func(tgadapter.RunnerConfig) (managedRunner, error) {
		return nil, runnerInitErr
	}

	err := runProductionWithDeps(context.Background(), deps)
	if !errors.Is(err, runnerInitErr) {
		t.Fatalf("err = %v, want %v", err, runnerInitErr)
	}
}

type recordingDispatcher struct {
	inner   managedDispatcher
	closeFn func(ctx context.Context) error
	onClose func()
}

func (r *recordingDispatcher) Start() error { return r.inner.Start() }
func (r *recordingDispatcher) Handle(ctx context.Context, u tg.UpdatesClass) error {
	return r.inner.Handle(ctx, u)
}
func (r *recordingDispatcher) Close(ctx context.Context) error {
	if r.onClose != nil {
		r.onClose()
	}
	if r.closeFn != nil {
		return r.closeFn(ctx)
	}
	return r.inner.Close(ctx)
}

type stubTracker struct {
	closeFn func(ctx context.Context) error
	tasks   []runtime.TaskInfo
}

func (s *stubTracker) Close(ctx context.Context) error { return s.closeFn(ctx) }
func (s *stubTracker) Snapshot() []runtime.TaskInfo    { return s.tasks }

func openTestSQLitePools(t *testing.T) *sqlite.Pools {
	t.Helper()
	ctx := context.Background()
	pools, err := sqlite.OpenPools(ctx, filepath.Join(t.TempDir(), "shut.db"))
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase3()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return pools
}

func TestOrderedShutdownSequentialTimeoutsAndSQLiteSafety(t *testing.T) {
	t.Run("StopUpdates timeout still runs Dispatcher and TaskTracker close", func(t *testing.T) {
		pools := openTestSQLitePools(t)
		shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		var dispClosed, trackerClosed atomic.Bool
		runner := &fakeManagedRunner{
			stopFn: func(context.Context) error {
				return context.DeadlineExceeded
			},
		}
		runDone := make(chan error, 1)
		runDone <- context.Canceled

		disp := &recordingDispatcher{
			closeFn: func(context.Context) error {
				dispClosed.Store(true)
				return nil
			},
		}
		tracker := &stubTracker{
			closeFn: func(context.Context) error {
				trackerClosed.Store(true)
				return nil
			},
		}

		err := orderedShutdown(shutCtx, nil, runner, func() {}, runDone, nil, func() managedDispatcher { return disp }, tracker, pools, nil, nil, true)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
		if !dispClosed.Load() || !trackerClosed.Load() {
			t.Fatalf("expected best-effort close: dispClosed=%v trackerClosed=%v", dispClosed.Load(), trackerClosed.Load())
		}
	})

	t.Run("Runner.Run join timeout skips pools.Close and still closes Dispatcher and TaskTracker", func(t *testing.T) {
		pools := openTestSQLitePools(t)
		shutCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()

		var dispClosed, trackerClosed atomic.Bool
		runner := &fakeManagedRunner{}
		neverExits := make(chan error) // intentionally never sends

		disp := &recordingDispatcher{
			closeFn: func(context.Context) error {
				dispClosed.Store(true)
				return nil
			},
		}
		tracker := &stubTracker{
			closeFn: func(context.Context) error {
				trackerClosed.Store(true)
				return nil
			},
		}

		err := orderedShutdown(shutCtx, nil, runner, func() {}, neverExits, nil, func() managedDispatcher { return disp }, tracker, pools, nil, nil, true)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
		if !dispClosed.Load() || !trackerClosed.Load() {
			t.Fatalf("expected best-effort close: dispClosed=%v trackerClosed=%v", dispClosed.Load(), trackerClosed.Load())
		}
		// Pools must NOT have been closed while Runner.Run failed to join.
		if pingErr := pools.Writer.Ping(); pingErr != nil {
			t.Fatalf("pools.Writer was closed prematurely: %v", pingErr)
		}
	})

	t.Run("C-10 Dispatcher.Close timeout skips TaskTracker.Close and pools.Close", func(t *testing.T) {
		pools := openTestSQLitePools(t)
		shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		var trackerClosed atomic.Bool
		disp := &recordingDispatcher{
			closeFn: func(context.Context) error {
				return runtime.ErrShutdownTimeout
			},
		}
		tracker := &stubTracker{
			closeFn: func(context.Context) error {
				trackerClosed.Store(true)
				return nil
			},
		}

		err := orderedShutdown(shutCtx, nil, nil, nil, nil, nil, func() managedDispatcher { return disp }, tracker, pools, nil, nil, true)
		if !errors.Is(err, runtime.ErrShutdownTimeout) {
			t.Fatalf("err = %v, want ErrShutdownTimeout", err)
		}
		if trackerClosed.Load() {
			t.Fatal("TaskTracker.Close must NOT be called when Dispatcher.Close failed/timed out")
		}
		if pingErr := pools.Writer.Ping(); pingErr != nil {
			t.Fatalf("pools.Writer was closed prematurely: %v", pingErr)
		}
	})

	t.Run("TaskTracker.Close timeout skips pools.Close", func(t *testing.T) {
		pools := openTestSQLitePools(t)
		shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		trackerErr := errors.New("tracker timeout")
		tracker := &stubTracker{
			closeFn: func(context.Context) error { return trackerErr },
			tasks:   []runtime.TaskInfo{{ID: 1, Name: "bg-job"}},
		}

		err := orderedShutdown(shutCtx, nil, nil, nil, nil, nil, nil, tracker, pools, nil, nil, true)
		if !errors.Is(err, trackerErr) {
			t.Fatalf("err = %v, want %v", err, trackerErr)
		}
		if pingErr := pools.Writer.Ping(); pingErr != nil {
			t.Fatalf("pools.Writer was closed prematurely: %v", pingErr)
		}
	})

	t.Run("C-12 concurrent repeated shutdown coordinator runs once", func(t *testing.T) {
		var sc shutdownCoordinator
		var calls atomic.Int32
		wantErr := errors.New("shutdown err")
		var wg sync.WaitGroup
		for range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := sc.run(func() error {
					calls.Add(1)
					return wantErr
				})
				if !errors.Is(err, wantErr) {
					t.Errorf("sc.run = %v, want %v", err, wantErr)
				}
			}()
		}
		wg.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("shutdownCoordinator executed %d times, want 1", got)
		}
	})
}

func TestRunProductionShutdownDuringOnAuthenticatedWaitsAndOrdersClose(t *testing.T) {
	deps, _ := makeTestDeps(t, 2*time.Second)
	deps.onClassAHandler = func(int64) runtime.TGResponderAPI { return &fakeResponderAPI{} }

	inNewDispatcher := make(chan struct{})
	stopUpdatesEntered := make(chan struct{})
	releaseNewDispatcher := make(chan struct{})

	var events []string
	var evMu sync.Mutex
	record := func(e string) {
		evMu.Lock()
		events = append(events, e)
		evMu.Unlock()
	}

	var realDisp *runtime.Dispatcher
	var dispClosed atomic.Bool
	deps.newDispatcher = func(cfg runtime.DispatcherConfig) (managedDispatcher, error) {
		close(inNewDispatcher)
		<-releaseNewDispatcher
		d, err := runtime.NewDispatcher(cfg)
		if err != nil {
			return nil, err
		}
		realDisp = d
		return &recordingDispatcher{
			inner:   d,
			onClose: func() { dispClosed.Store(true); record("dispatcher_close") },
		}, nil
	}

	deps.wrapTracker = func(tr managedTracker) managedTracker {
		return &stubTracker{
			closeFn: func(ctx context.Context) error {
				record("tracker_close")
				return tr.Close(ctx)
			},
		}
	}

	deps.newRunner = func(cfg tgadapter.RunnerConfig) (managedRunner, error) {
		return &fakeManagedRunner{
			cfg: cfg,
			stopFn: func(context.Context) error {
				record("runner_stop_updates")
				close(stopUpdatesEntered)
				return nil
			},
			runFn: func(runCtx context.Context, rCfg tgadapter.RunnerConfig) error {
				return rCfg.OnAuthenticated(runCtx, 100, false)
			},
		}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- runProductionWithDeps(ctx, deps)
	}()

	select {
	case <-inNewDispatcher:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting to enter newDispatcher inside OnAuthenticated")
	}

	// Trigger shutdown while OnAuthenticated is blocked inside newDispatcher, wait
	// deterministically until orderedShutdown enters StopUpdates, then release.
	cancel()
	select {
	case <-stopUpdatesEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StopUpdates")
	}
	close(releaseNewDispatcher)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runProductionWithDeps = %v, want nil on signaled shutdown", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for shutdown")
	}

	if realDisp == nil {
		t.Fatal("expected Dispatcher to be constructed")
	}
	if !dispClosed.Load() || realDisp.IsAccepting() {
		t.Fatalf("expected Dispatcher to be closed even when constructed concurrently with shutdown (closed=%v, accepting=%v)",
			dispClosed.Load(), realDisp.IsAccepting())
	}

	evMu.Lock()
	gotEvents := slices.Clone(events)
	evMu.Unlock()
	wantEvents := []string{"runner_stop_updates", "dispatcher_close", "tracker_close"}
	if !slices.Equal(gotEvents, wantEvents) {
		t.Fatalf("shutdown event order = %v, want %v", gotEvents, wantEvents)
	}
}

func TestRunProductionHookTimeoutSkipsTaskTrackerAndSQLiteClose(t *testing.T) {
	deps, _ := makeTestDeps(t, 40*time.Millisecond)
	deps.onClassAHandler = func(int64) runtime.TGResponderAPI { return &fakeResponderAPI{} }

	inNewDispatcher := make(chan struct{})
	releaseHook := make(chan struct{})
	hookFinished := make(chan struct{})

	var realDisp *runtime.Dispatcher
	var dispClosed atomic.Bool
	var trackerClosed atomic.Bool
	var poolsClosed atomic.Bool

	deps.closePools = func(p *sqlite.Pools) error {
		poolsClosed.Store(true)
		return p.Close()
	}

	deps.newDispatcher = func(cfg runtime.DispatcherConfig) (managedDispatcher, error) {
		close(inNewDispatcher)
		<-releaseHook
		d, err := runtime.NewDispatcher(cfg)
		if err != nil {
			return nil, err
		}
		realDisp = d
		return &recordingDispatcher{
			inner:   d,
			onClose: func() { dispClosed.Store(true) },
		}, nil
	}

	deps.wrapTracker = func(tr managedTracker) managedTracker {
		return &stubTracker{
			closeFn: func(ctx context.Context) error {
				trackerClosed.Store(true)
				return tr.Close(ctx)
			},
		}
	}

	deps.newRunner = func(cfg tgadapter.RunnerConfig) (managedRunner, error) {
		return &fakeManagedRunner{
			cfg: cfg,
			runFn: func(runCtx context.Context, rCfg tgadapter.RunnerConfig) error {
				defer close(hookFinished)
				return rCfg.OnAuthenticated(runCtx, 100, false)
			},
		}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- runProductionWithDeps(ctx, deps)
	}()

	select {
	case <-inNewDispatcher:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting to enter newDispatcher")
	}

	// Trigger shutdown while hook is held beyond ShutdownTimeout.
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("runProductionWithDeps = %v, want DeadlineExceeded on hook timeout", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for orderedShutdown hook timeout")
	}

	// TaskTracker and SQLite pools must NOT have been closed while the OnAuthenticated hook was active.
	if trackerClosed.Load() {
		t.Fatal("TaskTracker.Close must not run while in-flight OnAuthenticated hook is still active")
	}
	if poolsClosed.Load() {
		t.Fatal("SQLite pools.Close must not run while in-flight OnAuthenticated hook is still active")
	}

	// Release the late hook and verify it cleans up its unpublished Dispatcher.
	close(releaseHook)
	select {
	case <-hookFinished:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for late OnAuthenticated to finish")
	}

	if realDisp == nil {
		t.Fatal("expected late Dispatcher to be constructed")
	}
	if !dispClosed.Load() || realDisp.IsAccepting() {
		t.Fatalf("late Dispatcher published after hook timeout must still be closed (closed=%v, accepting=%v)",
			dispClosed.Load(), realDisp.IsAccepting())
	}
}

type failingStartDispatcher struct {
	inner   managedDispatcher
	onClose func()
	err     error
}

func (f *failingStartDispatcher) Start() error { return f.err }
func (f *failingStartDispatcher) Handle(ctx context.Context, u tg.UpdatesClass) error {
	return f.inner.Handle(ctx, u)
}
func (f *failingStartDispatcher) Close(ctx context.Context) error {
	if f.onClose != nil {
		f.onClose()
	}
	return f.inner.Close(ctx)
}

func TestRunProductionAuthDispatcherFailureAndPreCallbackShutdown(t *testing.T) {
	t.Run("C-02 duplicate OnAuthenticated rejected", func(t *testing.T) {
		deps, _ := makeTestDeps(t, time.Second)
		deps.onClassAHandler = func(int64) runtime.TGResponderAPI { return &fakeResponderAPI{} }

		var secondErr error
		deps.newRunner = func(cfg tgadapter.RunnerConfig) (managedRunner, error) {
			return &fakeManagedRunner{
				cfg: cfg,
				runFn: func(runCtx context.Context, rCfg tgadapter.RunnerConfig) error {
					if err := rCfg.OnAuthenticated(runCtx, 100, false); err != nil {
						return err
					}
					secondErr = rCfg.OnAuthenticated(runCtx, 100, false)
					return secondErr
				},
			}, nil
		}

		err := runProductionWithDeps(context.Background(), deps)
		if err == nil || secondErr == nil {
			t.Fatalf("expected duplicate OnAuthenticated error, got (%v, %v)", err, secondErr)
		}
	})

	t.Run("C-03 auth failure cleans up without creating Dispatcher", func(t *testing.T) {
		deps, _ := makeTestDeps(t, time.Second)
		dispCalled := false
		deps.newDispatcher = func(runtime.DispatcherConfig) (managedDispatcher, error) {
			dispCalled = true
			return nil, errors.New("should not be called")
		}
		authErr := errors.New("auth failed")
		deps.newRunner = func(cfg tgadapter.RunnerConfig) (managedRunner, error) {
			return &fakeManagedRunner{
				cfg: cfg,
				runFn: func(context.Context, tgadapter.RunnerConfig) error {
					return authErr
				},
			}, nil
		}

		err := runProductionWithDeps(context.Background(), deps)
		if !errors.Is(err, authErr) || dispCalled {
			t.Fatalf("err=%v dispCalled=%v, want %v and false", err, dispCalled, authErr)
		}
	})

	t.Run("C-04 Dispatcher creation failure stops Runner and cleans up", func(t *testing.T) {
		deps, _ := makeTestDeps(t, time.Second)
		deps.onClassAHandler = func(int64) runtime.TGResponderAPI { return &fakeResponderAPI{} }
		createErr := errors.New("dispatcher create failed")
		deps.newDispatcher = func(runtime.DispatcherConfig) (managedDispatcher, error) {
			return nil, createErr
		}
		deps.newRunner = func(cfg tgadapter.RunnerConfig) (managedRunner, error) {
			return &fakeManagedRunner{
				cfg: cfg,
				runFn: func(runCtx context.Context, rCfg tgadapter.RunnerConfig) error {
					return rCfg.OnAuthenticated(runCtx, 100, false)
				},
			}, nil
		}

		err := runProductionWithDeps(context.Background(), deps)
		if !errors.Is(err, createErr) {
			t.Fatalf("err = %v, want %v", err, createErr)
		}
	})

	t.Run("C-05 Dispatcher Start failure closes unpublished Dispatcher", func(t *testing.T) {
		deps, _ := makeTestDeps(t, time.Second)
		deps.onClassAHandler = func(int64) runtime.TGResponderAPI { return &fakeResponderAPI{} }
		startErr := errors.New("dispatcher start failed")
		var dispClosed atomic.Bool
		deps.newDispatcher = func(cfg runtime.DispatcherConfig) (managedDispatcher, error) {
			d, err := runtime.NewDispatcher(cfg)
			if err != nil {
				return nil, err
			}
			return &failingStartDispatcher{
				inner:   d,
				onClose: func() { dispClosed.Store(true) },
				err:     startErr,
			}, nil
		}
		deps.newRunner = func(cfg tgadapter.RunnerConfig) (managedRunner, error) {
			return &fakeManagedRunner{
				cfg: cfg,
				runFn: func(runCtx context.Context, rCfg tgadapter.RunnerConfig) error {
					return rCfg.OnAuthenticated(runCtx, 100, false)
				},
			}, nil
		}

		err := runProductionWithDeps(context.Background(), deps)
		if !errors.Is(err, startErr) || !dispClosed.Load() {
			t.Fatalf("err=%v dispClosed=%v, want %v and true", err, dispClosed.Load(), startErr)
		}
	})

	t.Run("C-06 shutdown before callback rejects OnAuthenticated without creating Dispatcher", func(t *testing.T) {
		deps, _ := makeTestDeps(t, time.Second)
		dispCalled := false
		deps.newDispatcher = func(runtime.DispatcherConfig) (managedDispatcher, error) {
			dispCalled = true
			return nil, errors.New("should not be called")
		}

		inRunner := make(chan struct{})
		stopUpdatesEntered := make(chan struct{})
		var hookErr error
		hookDone := make(chan struct{})
		deps.newRunner = func(cfg tgadapter.RunnerConfig) (managedRunner, error) {
			return &fakeManagedRunner{
				cfg: cfg,
				stopFn: func(context.Context) error {
					close(stopUpdatesEntered)
					return nil
				},
				runFn: func(runCtx context.Context, rCfg tgadapter.RunnerConfig) error {
					close(inRunner)
					<-stopUpdatesEntered
					hookErr = rCfg.OnAuthenticated(runCtx, 100, false)
					close(hookDone)
					return hookErr
				},
			}, nil
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- runProductionWithDeps(ctx, deps)
		}()

		<-inRunner
		cancel()
		<-hookDone
		<-done

		if !errors.Is(hookErr, context.Canceled) {
			t.Fatalf("hookErr = %v, want context.Canceled", hookErr)
		}
		if dispCalled {
			t.Fatal("newDispatcher must not be called after shutdown gate is closed")
		}
	})
}

func TestRunProductionCheckpointPreservedAcrossRestart(t *testing.T) {
	deps, dbPath := makeTestDeps(t, 2*time.Second)
	deps.onClassAHandler = func(int64) runtime.TGResponderAPI { return &fakeResponderAPI{} }

	const selfID int64 = 707
	const channelID int64 = 9001

	// Boot 1: Fresh DB -> commit initial baseline, advance state & channel pts, then shut down.
	boot1Ready := make(chan struct{})
	deps.newRunner = func(cfg tgadapter.RunnerConfig) (managedRunner, error) {
		realRunner, err := tgadapter.NewRunner(cfg)
		if err != nil {
			return nil, err
		}
		return &fakeManagedRunner{
			cfg: cfg,
			stopFn: func(ctx context.Context) error {
				return realRunner.StopUpdates(ctx)
			},
			runFn: func(runCtx context.Context, rCfg tgadapter.RunnerConfig) error {
				if err := rCfg.OnAuthenticated(runCtx, selfID, false); err != nil {
					return err
				}
				ass, err := rCfg.UpdateStorage.InspectBootstrapState(runCtx, selfID)
				if err != nil {
					return err
				}
				if ass.Status != updatestore.BootstrapFresh {
					return errors.New("expected BootstrapFresh on boot 1")
				}
				initial := updates.State{Pts: 100, Qts: 5, Date: 1000, Seq: 2}
				if err := rCfg.UpdateStorage.CommitInitialBaseline(runCtx, selfID, initial, 1000); err != nil {
					return err
				}
				if err := rCfg.UpdateStorage.SetState(runCtx, selfID, updates.State{Pts: 142, Qts: 9, Date: 1050, Seq: 3}); err != nil {
					return err
				}
				if err := rCfg.UpdateStorage.SetChannelPts(runCtx, selfID, channelID, 77); err != nil {
					return err
				}
				close(boot1Ready)
				<-runCtx.Done()
				return runCtx.Err()
			},
		}, nil
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := make(chan error, 1)
	go func() { done1 <- runProductionWithDeps(ctx1, deps) }()
	select {
	case <-boot1Ready:
	case err := <-done1:
		t.Fatalf("boot 1 exited early before ready: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for boot 1 ready")
	}
	cancel1()
	select {
	case err := <-done1:
		if err != nil {
			t.Fatalf("boot 1 shutdown = %v, want nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for boot 1 shutdown")
	}

	// Boot 2: Restart on the exact same dbPath -> BootstrapExisting with persisted pts/qts/date/seq/channel_pts.
	var gotPts, gotQts, gotDate, gotSeq, gotChPts int
	var gotChFound bool
	deps.newRunner = func(cfg tgadapter.RunnerConfig) (managedRunner, error) {
		realRunner, err := tgadapter.NewRunner(cfg)
		if err != nil {
			return nil, err
		}
		return &fakeManagedRunner{
			cfg: cfg,
			stopFn: func(ctx context.Context) error {
				return realRunner.StopUpdates(ctx)
			},
			runFn: func(runCtx context.Context, rCfg tgadapter.RunnerConfig) error {
				if err := rCfg.OnAuthenticated(runCtx, selfID, false); err != nil {
					return err
				}
				ass, err := rCfg.UpdateStorage.InspectBootstrapState(runCtx, selfID)
				if err != nil {
					return err
				}
				if ass.Status != updatestore.BootstrapExisting {
					return errors.New("expected BootstrapExisting on boot 2")
				}
				gotPts, gotQts, gotDate, gotSeq = ass.State.Pts, ass.State.Qts, ass.State.Date, ass.State.Seq
				gotChPts, gotChFound, err = rCfg.UpdateStorage.GetChannelPts(runCtx, selfID, channelID)
				return err
			},
		}, nil
	}

	if err := runProductionWithDeps(context.Background(), deps); err != nil {
		t.Fatalf("boot 2 = %v, want nil", err)
	}
	if gotPts != 142 || gotQts != 9 || gotDate != 1050 || gotSeq != 3 {
		t.Fatalf("boot 2 state = (pts=%d qts=%d date=%d seq=%d), want (142, 9, 1050, 3) on %s",
			gotPts, gotQts, gotDate, gotSeq, dbPath)
	}
	if !gotChFound || gotChPts != 77 {
		t.Fatalf("boot 2 channel_pts = (%d, %v), want (77, true)", gotChPts, gotChFound)
	}
}

func TestRunProductionTerminalErrorsNoRetryLoop(t *testing.T) {
	t.Run("invalid telegram config fails before Runner", func(t *testing.T) {
		deps, _ := makeTestDeps(t, time.Second)
		origLoadTG := deps.loadTelegramConfig
		deps.loadTelegramConfig = func() (config.TelegramConfig, error) {
			c, _ := origLoadTG()
			c.APIID = 0
			return c, c.Validate()
		}
		var attempts atomic.Int32
		deps.newRunner = func(tgadapter.RunnerConfig) (managedRunner, error) {
			attempts.Add(1)
			return nil, errors.New("unexpected")
		}
		if err := runProductionWithDeps(context.Background(), deps); err == nil {
			t.Fatal("expected config error")
		}
		if attempts.Load() != 0 {
			t.Fatalf("Runner attempts = %d, want 0", attempts.Load())
		}
	})

	t.Run("missing session key fails before Runner", func(t *testing.T) {
		deps, _ := makeTestDeps(t, time.Second)
		deps.newSessionStore = func(string) (*sessionstore.FileStore, error) {
			return nil, sessionstore.ErrSessionKeyMissing
		}
		var attempts atomic.Int32
		deps.newRunner = func(tgadapter.RunnerConfig) (managedRunner, error) {
			attempts.Add(1)
			return nil, errors.New("unexpected")
		}
		err := runProductionWithDeps(context.Background(), deps)
		if !errors.Is(err, sessionstore.ErrSessionKeyMissing) {
			t.Fatalf("err = %v, want ErrSessionKeyMissing", err)
		}
		if attempts.Load() != 0 {
			t.Fatalf("Runner attempts = %d, want 0", attempts.Load())
		}
	})

	t.Run("incomplete bootstrap fails closed via Runner.StartUpdates without retry", func(t *testing.T) {
		deps, dbPath := makeTestDeps(t, time.Second)
		// Seed incomplete bootstrap marker (init_completed = 0).
		pools, err := sqlite.OpenPools(context.Background(), dbPath)
		if err != nil {
			t.Fatalf("OpenPools: %v", err)
		}
		if _, err := sqlite.Migrate(context.Background(), pools.Writer, migrations.Phase3()); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		if _, err := pools.Writer.Exec(`INSERT INTO update_bootstrap_state (user_id, init_completed, initialized_at) VALUES (55, 0, 1000)`); err != nil {
			t.Fatalf("seed incomplete bootstrap: %v", err)
		}
		_ = pools.Close()

		var attempts atomic.Int32
		var realRunner *tgadapter.Runner
		deps.newRunner = func(cfg tgadapter.RunnerConfig) (managedRunner, error) {
			r, err := tgadapter.NewRunner(cfg)
			if err != nil {
				return nil, err
			}
			realRunner = r
			return &fakeManagedRunner{
				cfg: cfg,
				stopFn: func(ctx context.Context) error {
					return r.StopUpdates(ctx)
				},
				runFn: func(runCtx context.Context, _ tgadapter.RunnerConfig) error {
					attempts.Add(1)
					// tgmock.NewRequire(t) expects zero RPC calls: prepareBootstrap fails
					// closed before UpdatesGetState or updates.Manager.Run can execute.
					return r.StartUpdates(runCtx, tg.NewClient(tgmock.NewRequire(t)), 55, false, nil)
				},
			}, nil
		}

		err = runProductionWithDeps(context.Background(), deps)
		if !errors.Is(err, updatestore.ErrIncompleteBootstrap) {
			t.Fatalf("err = %v, want ErrIncompleteBootstrap", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("Runner attempts = %d, want 1 (no retry loop)", attempts.Load())
		}
		if realRunner == nil || realRunner.State() != tgadapter.StateStopped || realRunner.IsReady() {
			t.Fatalf("expected Runner stopped and not ready after incomplete bootstrap")
		}
	})

	t.Run("non-interactive unauthorized session fails without retry", func(t *testing.T) {
		deps, _ := makeTestDeps(t, time.Second)
		var attempts atomic.Int32
		hookCalled := false
		deps.newRunner = func(cfg tgadapter.RunnerConfig) (managedRunner, error) {
			if cfg.Authenticator != nil {
				t.Fatal("expected nil Authenticator when AuthNonInteractive=true")
			}
			mock := tgmock.NewRequire(t)
			mock.ExpectCall(&tg.UsersGetUsersRequest{
				ID: []tg.InputUserClass{&tg.InputUserSelf{}},
			}).ThenRPCErr(tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
			authClient := auth.NewClient(tg.NewClient(mock), rand.Reader, cfg.AppID, cfg.AppHash)

			return &fakeManagedRunner{
				cfg: cfg,
				runFn: func(runCtx context.Context, rCfg tgadapter.RunnerConfig) error {
					attempts.Add(1)
					status, err := authClient.Status(runCtx)
					if err != nil {
						return err
					}
					if status.Authorized {
						hookCalled = true
						return errors.New("expected unauthorized status")
					}
					return errors.New("tgadapter: session is not authorized and no Authenticator was provided")
				},
			}, nil
		}

		err := runProductionWithDeps(context.Background(), deps)
		if err == nil || !strings.Contains(err.Error(), "not authorized") {
			t.Fatalf("err = %v, want unauthorized session error", err)
		}
		if hookCalled {
			t.Fatal("OnAuthenticated must not be called for unauthorized session")
		}
		if attempts.Load() != 1 {
			t.Fatalf("Runner attempts = %d, want 1 (no retry loop)", attempts.Load())
		}
	})

	t.Run("fatal updates manager apply error exits without retry", func(t *testing.T) {
		deps, _ := makeTestDeps(t, time.Second)
		fatalErr := errors.New("updates manager apply failed")
		var attempts atomic.Int32
		deps.newRunner = func(cfg tgadapter.RunnerConfig) (managedRunner, error) {
			return &fakeManagedRunner{
				cfg: cfg,
				runFn: func(context.Context, tgadapter.RunnerConfig) error {
					attempts.Add(1)
					return fatalErr
				},
			}, nil
		}

		err := runProductionWithDeps(context.Background(), deps)
		if !errors.Is(err, fatalErr) {
			t.Fatalf("err = %v, want %v", err, fatalErr)
		}
		if attempts.Load() != 1 {
			t.Fatalf("Runner attempts = %d, want 1 (no restart supervisor)", attempts.Load())
		}
	})
}
