package migrations

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/telegram/updates"

	"github.com/inipew/orvex/internal/store/peerstore"
	"github.com/inipew/orvex/internal/store/sqlite"
	"github.com/inipew/orvex/internal/store/updatestore"
)

func TestPhase1MigrationsSingleAuthority(t *testing.T) {
	ctx := context.Background()
	pools, err := sqlite.OpenPools(ctx, filepath.Join(t.TempDir(), "phase1.db"))
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	defer pools.Close()

	// Constructors must NOT create tables on an unmigrated database.
	psUnmigrated, err := peerstore.NewSQLiteStorage(pools)
	if err != nil {
		t.Fatalf("peerstore.NewSQLiteStorage: %v", err)
	}
	if err := psUnmigrated.Save(ctx, peers.Key{Prefix: "users_", ID: 1}, peers.Value{AccessHash: 1}); err == nil {
		t.Fatal("expected peerstore operation to fail on unmigrated database")
	}

	usUnmigrated, err := updatestore.NewSQLiteStorage(pools)
	if err != nil {
		t.Fatalf("updatestore.NewSQLiteStorage: %v", err)
	}
	if err := usUnmigrated.SetState(ctx, 1, updates.State{Pts: 1}); err == nil {
		t.Fatal("expected updatestore operation to fail on unmigrated database")
	}

	// Apply authoritative Phase 1 migrations.
	migs := Phase1()
	applied, err := sqlite.Migrate(ctx, pools.Writer, migs)
	if err != nil || applied != len(migs) {
		t.Fatalf("Migrate = (%d, %v), want (%d, nil)", applied, err, len(migs))
	}

	// Re-running must be idempotent.
	applied2, err := sqlite.Migrate(ctx, pools.Writer, migs)
	if err != nil || applied2 != 0 {
		t.Fatalf("repeat Migrate = (%d, %v), want (0, nil)", applied2, err)
	}

	// Storage operations succeed after migration.
	if err := psUnmigrated.Save(ctx, peers.Key{Prefix: "users_", ID: 1}, peers.Value{AccessHash: 99}); err != nil {
		t.Fatalf("peerstore Save after migrate: %v", err)
	}
	if err := usUnmigrated.SetState(ctx, 1, updates.State{Pts: 5, Date: 10, Seq: 1}); err != nil {
		t.Fatalf("updatestore SetState after migrate: %v", err)
	}
}

func TestPhase2MigrationsUpgradeFromPhase1(t *testing.T) {
	ctx := context.Background()
	pools, err := sqlite.OpenPools(ctx, filepath.Join(t.TempDir(), "phase2.db"))
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	defer pools.Close()

	// Apply Phase 1 first and seed Phase 1 data.
	if _, err := sqlite.Migrate(ctx, pools.Writer, Phase1()); err != nil {
		t.Fatalf("Migrate Phase1: %v", err)
	}
	us, err := updatestore.NewSQLiteStorage(pools)
	if err != nil {
		t.Fatalf("NewSQLiteStorage: %v", err)
	}
	if err := us.SetState(ctx, 42, updates.State{Pts: 7, Qts: 1, Date: 100, Seq: 2}); err != nil {
		t.Fatalf("SetState: %v", err)
	}

	// Upgrade to Phase 2: should apply only the new migration(s) non-destructively.
	applied, err := sqlite.Migrate(ctx, pools.Writer, Phase2())
	if err != nil {
		t.Fatalf("Migrate Phase2: %v", err)
	}
	if applied != len(Phase2())-len(Phase1()) {
		t.Fatalf("Phase2 upgrade applied = %d, want %d", applied, len(Phase2())-len(Phase1()))
	}

	// Phase 1 data remains intact.
	st, found, err := us.GetState(ctx, 42)
	if err != nil || !found || st.Pts != 7 || st.Date != 100 {
		t.Fatalf("Phase 1 state lost after Phase2 upgrade: (%+v, %v, %v)", st, found, err)
	}

	// Re-running Phase2 is idempotent.
	applied2, err := sqlite.Migrate(ctx, pools.Writer, Phase2())
	if err != nil || applied2 != 0 {
		t.Fatalf("repeat Phase2 Migrate = (%d, %v), want (0, nil)", applied2, err)
	}

	// CHECK constraint on update_bootstrap_state rejects init_completed outside {0, 1}.
	if _, err := pools.Writer.ExecContext(ctx,
		`INSERT INTO update_bootstrap_state (user_id, init_completed, initialized_at) VALUES (42, 2, 100)`,
	); err == nil {
		t.Fatal("expected CHECK constraint to reject init_completed = 2")
	}
}
