package updatestore

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"

	"github.com/inipew/orvex/internal/store/migrations"
	"github.com/inipew/orvex/internal/store/sqlite"
)

func openMigratedUpdateStore(t *testing.T, ctx context.Context, name string) (*sqlite.Pools, *SQLiteStorage) {
	t.Helper()
	pools, err := sqlite.OpenPools(ctx, filepath.Join(t.TempDir(), name))
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase1()); err != nil {
		_ = pools.Close()
		t.Fatalf("Migrate: %v", err)
	}
	st, err := NewSQLiteStorage(pools)
	if err != nil {
		_ = pools.Close()
		t.Fatalf("NewSQLiteStorage: %v", err)
	}
	return pools, st
}

func TestSQLiteStorageStateLifecycleAndErrors(t *testing.T) {
	ctx := context.Background()
	pools, st := openMigratedUpdateStore(t, ctx, "updates.db")
	defer pools.Close()

	const uid int64 = 101

	// Missing initial state.
	if _, found, err := st.GetState(ctx, uid); err != nil || found {
		t.Fatalf("expected missing state, got found=%v err=%v", found, err)
	}
	for _, fn := range []func() error{
		func() error { return st.SetPts(ctx, uid, 1) },
		func() error { return st.SetQts(ctx, uid, 1) },
		func() error { return st.SetDate(ctx, uid, 1) },
		func() error { return st.SetSeq(ctx, uid, 1) },
		func() error { return st.SetDateSeq(ctx, uid, 1, 2) },
	} {
		if err := fn(); !errors.Is(err, ErrStateNotFound) {
			t.Fatalf("expected ErrStateNotFound for uninitialized user, got %v", err)
		}
	}

	// SetState + partial updates round-trip.
	want := updates.State{Pts: 10, Qts: 20, Date: 1000, Seq: 30}
	if err := st.SetState(ctx, uid, want); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	_ = st.SetPts(ctx, uid, 11)
	_ = st.SetQts(ctx, uid, 21)
	_ = st.SetDate(ctx, uid, 1005)
	_ = st.SetSeq(ctx, uid, 31)
	_ = st.SetDateSeq(ctx, uid, 1010, 32)

	got, found, err := st.GetState(ctx, uid)
	if err != nil || !found {
		t.Fatalf("GetState = (%+v, %v, %v)", got, found, err)
	}
	if got.Pts != 11 || got.Qts != 21 || got.Date != 1010 || got.Seq != 32 {
		t.Fatalf("unexpected state: %+v", got)
	}

	// Channel pts round-trip & ForEachChannels.
	if _, found, err := st.GetChannelPts(ctx, uid, 500); err != nil || found {
		t.Fatalf("expected missing channel pts, got found=%v err=%v", found, err)
	}
	_ = st.SetChannelPts(ctx, uid, 500, 77)
	_ = st.SetChannelPts(ctx, uid, 501, 88)
	pts, found, err := st.GetChannelPts(ctx, uid, 500)
	if err != nil || !found || pts != 77 {
		t.Fatalf("GetChannelPts = (%d, %v, %v), want (77, true, nil)", pts, found, err)
	}

	seen := map[int64]int{}
	if err := st.ForEachChannels(ctx, uid, func(_ context.Context, chID int64, p int) error {
		seen[chID] = p
		return nil
	}); err != nil {
		t.Fatalf("ForEachChannels: %v", err)
	}
	if seen[500] != 77 || seen[501] != 88 {
		t.Fatalf("unexpected ForEachChannels result: %v", seen)
	}
}

func TestSQLiteStorageConcurrencyAndClosedDBFailure(t *testing.T) {
	ctx := context.Background()
	pools, st := openMigratedUpdateStore(t, ctx, "updates_conc.db")
	_ = st.SetState(ctx, 1, updates.State{Pts: 1, Date: 1, Seq: 1})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			_ = st.SetChannelPts(ctx, 1, int64(100+id), id+1)
			_, _, _ = st.GetState(ctx, 1)
			_, _, _ = st.GetChannelPts(ctx, 1, int64(100+id))
		}(i)
	}
	wg.Wait()

	// Closed DB returns persistence error.
	_ = pools.Close()
	if err := st.SetPts(ctx, 1, 99); err == nil {
		t.Fatal("expected error writing to closed DB, got nil")
	}
}

func TestManagerNegativeSequencePayloadPreserved(t *testing.T) {
	// Verify per R5/R6 that an update with negative Pts/Seq metadata (such as
	// getDifference results) is still delivered to the handler and does not
	// overwrite valid stored positive state when ignored for ordering.
	ctx := context.Background()
	pools, st := openMigratedUpdateStore(t, ctx, "neg_seq.db")
	defer pools.Close()
	if err := st.SetState(ctx, 1, updates.State{Pts: 50, Qts: 10, Date: 100, Seq: 5}); err != nil {
		t.Fatalf("SetState: %v", err)
	}

	var delivered int
	handler := telegram.UpdateHandlerFunc(func(_ context.Context, u tg.UpdatesClass) error {
		delivered++
		return nil
	})
	mgr := updates.New(updates.Config{
		Handler: handler,
		Storage: st,
	})

	// Before Run, BeforeRunPass passes the update with negative PtsCount/Pts
	// to Handler; verify payload is delivered and stored state remains 50.
	if err := mgr.Handle(ctx, &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateNewMessage{
				Message:  &tg.Message{ID: 1, Message: "from-diff"},
				Pts:      -1,
				PtsCount: 0,
			},
		},
		Seq: -1,
	}); err != nil {
		t.Fatalf("mgr.Handle: %v", err)
	}
	if delivered != 1 {
		t.Fatalf("expected payload delivered once, got %d", delivered)
	}
	saved, found, err := st.GetState(ctx, 1)
	if err != nil || !found || saved.Pts != 50 || saved.Seq != 5 {
		t.Fatalf("stored state unexpectedly altered: (%+v, %v, %v)", saved, found, err)
	}
}
