package tgadapter

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgmock"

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

	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase1()); err != nil {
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
	if r.Client() == nil || r.UpdatesManager() == nil {
		t.Fatal("expected non-nil Client and UpdatesManager")
	}

	cfg := NewUpdatesConfig(nopHandler, us, nil, 0)
	if cfg.BeforeRun != updates.BeforeRunDrop {
		t.Fatalf("BeforeRun = %v, want BeforeRunDrop", cfg.BeforeRun)
	}
	if !cfg.StopOnApplyError {
		t.Fatal("expected StopOnApplyError == true")
	}
}

func TestUpdatesBeforeRunDropStopOnApplyErrorAndForgetFalseRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, _, _, us := newTestRunnerDeps(t)

	// Seed existing checkpoint (Pts=10, Date=100, Seq=1).
	const uid int64 = 42
	if err := us.SetState(ctx, uid, updates.State{Pts: 10, Qts: 0, Date: 100, Seq: 1}); err != nil {
		t.Fatalf("SetState: %v", err)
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

	mgr := updates.New(NewUpdatesConfig(handler, us, nil, 2))

	// Pre-Run update must be dropped by BeforeRunDrop (not passed to handler).
	if err := mgr.Handle(ctx, &tg.UpdateShortMessage{ID: 1, Message: "pre-run", Pts: 11, PtsCount: 1, Date: 101}); err != nil {
		t.Fatalf("pre-Run Handle: %v", err)
	}
	if handled.Load() != 0 {
		t.Fatalf("BeforeRunDrop leaked pre-Run update to handler: handled=%d", handled.Load())
	}

	// Start Manager.Run; send an update that triggers StopOnApplyError: true.
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	runErrCh := make(chan error, 1)
	go func() {
		runErrCh <- mgr.Run(runCtx, api, uid, updates.AuthOptions{Forget: false})
	}()

	// Give Run a moment to complete startup getDifference and enter active loop.
	time.Sleep(30 * time.Millisecond)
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

	// Restart with Forget: false and handler succeeding; cancel cleanly.
	applyErr.Store(false)
	restartCtx, restartCancel := context.WithCancel(ctx)
	restartErrCh := make(chan error, 1)
	go func() {
		restartErrCh <- RestartUpdatesRun(restartCtx, api, uid, false, handler, us, nil)
	}()

	time.Sleep(30 * time.Millisecond)
	restartCancel()
	select {
	case err := <-restartErrCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("RestartUpdatesRun unexpected error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RestartUpdatesRun cancellation")
	}
}
