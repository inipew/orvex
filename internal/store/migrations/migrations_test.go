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
