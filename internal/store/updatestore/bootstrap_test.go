package updatestore

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/gotd/td/telegram/updates"

	"github.com/inipew/orvex/internal/store/migrations"
	"github.com/inipew/orvex/internal/store/sqlite"
)

func openMigratedBootstrapStore(t *testing.T) (*SQLiteStorage, *sqlite.Pools) {
	t.Helper()
	ctx := context.Background()
	pools, err := sqlite.OpenPools(ctx, filepath.Join(t.TempDir(), "bootstrap.db"))
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })

	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase2()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	store, err := NewSQLiteStorage(pools)
	if err != nil {
		t.Fatalf("NewSQLiteStorage: %v", err)
	}
	return store, pools
}

func TestInspectBootstrapStateSixRowTruthTable(t *testing.T) {
	ctx := context.Background()
	const uid int64 = 1001

	// Row 1: No marker + No checkpoint -> BootstrapFresh.
	t.Run("row1_fresh", func(t *testing.T) {
		store, _ := openMigratedBootstrapStore(t)
		got, err := store.InspectBootstrapState(ctx, uid)
		if err != nil {
			t.Fatalf("InspectBootstrapState = %v, want nil", err)
		}
		if got.Status != BootstrapFresh {
			t.Fatalf("Status = %v, want BootstrapFresh", got.Status)
		}
	})

	// Row 2: No marker + Checkpoint exists (update_state OR update_channel_pts) -> ErrCorruptBootstrapState.
	t.Run("row2_no_marker_with_update_state", func(t *testing.T) {
		store, _ := openMigratedBootstrapStore(t)
		if err := store.SetState(ctx, uid, updates.State{Pts: 1, Qts: 0, Date: 10, Seq: 1}); err != nil {
			t.Fatalf("SetState: %v", err)
		}
		if _, err := store.InspectBootstrapState(ctx, uid); !errors.Is(err, ErrCorruptBootstrapState) {
			t.Fatalf("InspectBootstrapState = %v, want ErrCorruptBootstrapState", err)
		}
	})

	t.Run("row2_no_marker_with_channel_pts", func(t *testing.T) {
		store, _ := openMigratedBootstrapStore(t)
		if err := store.SetChannelPts(ctx, uid, 500, 3); err != nil {
			t.Fatalf("SetChannelPts: %v", err)
		}
		if _, err := store.InspectBootstrapState(ctx, uid); !errors.Is(err, ErrCorruptBootstrapState) {
			t.Fatalf("InspectBootstrapState = %v, want ErrCorruptBootstrapState", err)
		}
	})

	// Row 3: Marker init_completed=0 -> ErrIncompleteBootstrap.
	t.Run("row3_incomplete_marker", func(t *testing.T) {
		store, pools := openMigratedBootstrapStore(t)
		if _, err := pools.Writer.ExecContext(ctx,
			`INSERT INTO update_bootstrap_state (user_id, init_completed, initialized_at) VALUES (?, 0, 123)`,
			uid,
		); err != nil {
			t.Fatalf("insert marker: %v", err)
		}
		if _, err := store.InspectBootstrapState(ctx, uid); !errors.Is(err, ErrIncompleteBootstrap) {
			t.Fatalf("InspectBootstrapState = %v, want ErrIncompleteBootstrap", err)
		}
	})

	// Row 4: Marker init_completed=1 + update_state missing -> ErrMissingCheckpoint.
	t.Run("row4_missing_checkpoint", func(t *testing.T) {
		store, pools := openMigratedBootstrapStore(t)
		if _, err := pools.Writer.ExecContext(ctx,
			`INSERT INTO update_bootstrap_state (user_id, init_completed, initialized_at) VALUES (?, 1, 123)`,
			uid,
		); err != nil {
			t.Fatalf("insert marker: %v", err)
		}
		if _, err := store.InspectBootstrapState(ctx, uid); !errors.Is(err, ErrMissingCheckpoint) {
			t.Fatalf("InspectBootstrapState = %v, want ErrMissingCheckpoint", err)
		}
	})

	// Row 5: Marker init_completed=1 + invalid update_state OR invalid channel_pts -> ErrInvalidCheckpoint.
	t.Run("row5_invalid_update_state", func(t *testing.T) {
		store, pools := openMigratedBootstrapStore(t)
		if _, err := pools.Writer.ExecContext(ctx,
			`INSERT INTO update_bootstrap_state (user_id, init_completed, initialized_at) VALUES (?, 1, 123)`,
			uid,
		); err != nil {
			t.Fatalf("insert marker: %v", err)
		}
		// Date == 0 violates Date > 0.
		if err := store.SetState(ctx, uid, updates.State{Pts: 1, Qts: 0, Date: 0, Seq: 1}); err != nil {
			t.Fatalf("SetState: %v", err)
		}
		if _, err := store.InspectBootstrapState(ctx, uid); !errors.Is(err, ErrInvalidCheckpoint) {
			t.Fatalf("InspectBootstrapState = %v, want ErrInvalidCheckpoint", err)
		}
	})

	t.Run("row5_invalid_channel_pts", func(t *testing.T) {
		store, pools := openMigratedBootstrapStore(t)
		if _, err := pools.Writer.ExecContext(ctx,
			`INSERT INTO update_bootstrap_state (user_id, init_completed, initialized_at) VALUES (?, 1, 123)`,
			uid,
		); err != nil {
			t.Fatalf("insert marker: %v", err)
		}
		if err := store.SetState(ctx, uid, updates.State{Pts: 1, Qts: 0, Date: 100, Seq: 1}); err != nil {
			t.Fatalf("SetState: %v", err)
		}
		if err := store.SetChannelPts(ctx, uid, 777, -1); err != nil {
			t.Fatalf("SetChannelPts: %v", err)
		}
		if _, err := store.InspectBootstrapState(ctx, uid); !errors.Is(err, ErrInvalidCheckpoint) {
			t.Fatalf("InspectBootstrapState = %v, want ErrInvalidCheckpoint", err)
		}
	})

	// Row 6: Marker init_completed=1 + valid update_state & channel_pts -> BootstrapExisting.
	t.Run("row6_existing_valid", func(t *testing.T) {
		store, _ := openMigratedBootstrapStore(t)
		want := updates.State{Pts: 15, Qts: 2, Date: 1700000000, Seq: 4}
		if err := store.CommitInitialBaseline(ctx, uid, want, 1700000001); err != nil {
			t.Fatalf("CommitInitialBaseline: %v", err)
		}
		if err := store.SetChannelPts(ctx, uid, 888, 0); err != nil {
			t.Fatalf("SetChannelPts: %v", err)
		}
		got, err := store.InspectBootstrapState(ctx, uid)
		if err != nil {
			t.Fatalf("InspectBootstrapState = %v, want nil", err)
		}
		if got.Status != BootstrapExisting || got.State != want {
			t.Fatalf("InspectBootstrapState = %+v, want BootstrapExisting with %+v", got, want)
		}
	})
}

func TestCommitInitialBaselineAtomicityAndFailureRollback(t *testing.T) {
	ctx := context.Background()
	const uid int64 = 2002

	store, pools := openMigratedBootstrapStore(t)

	// Invalid initial baseline must be rejected before opening a transaction.
	if err := store.CommitInitialBaseline(ctx, uid, updates.State{Pts: 1, Date: 0}, 100); !errors.Is(err, ErrInvalidCheckpoint) {
		t.Fatalf("CommitInitialBaseline invalid state = %v, want ErrInvalidCheckpoint", err)
	}

	// Inject a SQLite failure after update_state insert via trigger on update_bootstrap_state.
	if _, err := pools.Writer.ExecContext(ctx, `
		CREATE TRIGGER inject_bootstrap_fail
		BEFORE INSERT ON update_bootstrap_state
		BEGIN
			SELECT RAISE(ABORT, 'injected_bootstrap_failure');
		END;
	`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	err := store.CommitInitialBaseline(ctx, uid, updates.State{Pts: 5, Qts: 0, Date: 100, Seq: 1}, 101)
	if err == nil {
		t.Fatal("expected CommitInitialBaseline to fail on injected trigger error")
	}
	if errors.Is(err, ErrBootstrapConflict) {
		t.Fatalf("non-conflict DB error must not be mislabeled as ErrBootstrapConflict: %v", err)
	}

	// Verify update_state was rolled back atomically: InspectBootstrapState must still see BootstrapFresh.
	got, err := store.InspectBootstrapState(ctx, uid)
	if err != nil || got.Status != BootstrapFresh {
		t.Fatalf("expected BootstrapFresh after rollback, got (%+v, %v)", got, err)
	}
}

func TestCommitInitialBaselineConcurrentRace(t *testing.T) {
	ctx := context.Background()
	const uid int64 = 3003
	store, _ := openMigratedBootstrapStore(t)

	startBarrier := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, 2)

	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startBarrier
			errs[idx] = store.CommitInitialBaseline(ctx, uid, updates.State{
				Pts:  10 + idx,
				Qts:  0,
				Date: 1700000000,
				Seq:  1,
			}, 1700000001)
		}(i)
	}
	close(startBarrier)
	wg.Wait()

	var okCount, conflictCount int
	for _, err := range errs {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, ErrBootstrapConflict):
			conflictCount++
		default:
			t.Fatalf("unexpected error in concurrent bootstrap: %v", err)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("expected 1 success and 1 ErrBootstrapConflict, got ok=%d conflict=%d (errs=%v)", okCount, conflictCount, errs)
	}
}
