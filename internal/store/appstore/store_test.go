package appstore

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/inipew/orvex/internal/runtime"
	"github.com/inipew/orvex/internal/store/migrations"
	"github.com/inipew/orvex/internal/store/sqlite"
)

func openMigratedAppStore(t *testing.T) (*SQLiteStore, *sqlite.Pools) {
	t.Helper()
	ctx := context.Background()
	pools, err := sqlite.OpenPools(ctx, filepath.Join(t.TempDir(), "appstore.db"))
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })

	// Verify upgrade from Phase 1 to Phase 2 via central migrations package.
	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase1()); err != nil {
		t.Fatalf("Migrate Phase1: %v", err)
	}
	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase2()); err != nil {
		t.Fatalf("Migrate Phase2: %v", err)
	}

	store, err := NewSQLiteStore(pools)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	return store, pools
}

func TestAppStoreNoDDLInConstructorAndCRUD(t *testing.T) {
	ctx := context.Background()

	// Constructor must NOT create tables on an unmigrated database.
	unmigratedPools, err := sqlite.OpenPools(ctx, filepath.Join(t.TempDir(), "unmigrated.db"))
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	defer unmigratedPools.Close()

	unmigrated, err := NewSQLiteStore(unmigratedPools)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	if err := unmigrated.SetPluginEnabled(ctx, "ping", true, 100); err == nil {
		t.Fatal("expected SQLite error on unmigrated database (no DDL in constructor)")
	}

	store, pools := openMigratedAppStore(t)

	// 1. Plugins + CHECK constraint.
	if err := store.SetPluginEnabled(ctx, "ping", true, 100); err != nil {
		t.Fatalf("SetPluginEnabled: %v", err)
	}
	enabled, found, err := store.GetPluginState(ctx, "ping")
	if err != nil || !found || !enabled {
		t.Fatalf("GetPluginState = (%v, %v, %v), want (true, true, nil)", enabled, found, err)
	}
	if err := store.EnsurePluginDefaults(ctx, map[string]bool{"ping": false, "afk": false}, 101); err != nil {
		t.Fatalf("EnsurePluginDefaults: %v", err)
	}
	// Existing "ping" must remain true; new "afk" seeded as false.
	states, err := store.ListPluginStates(ctx)
	if err != nil || !states["ping"] || states["afk"] {
		t.Fatalf("ListPluginStates = (%v, %v), want ping=true afk=false", states, err)
	}
	if _, err := pools.Writer.ExecContext(ctx, `INSERT INTO plugins (name, enabled, updated_at) VALUES ('bad', 2, 1)`); err == nil {
		t.Fatal("expected CHECK constraint to reject enabled=2")
	}

	// 2. Sudo users (idempotent add + remove).
	if err := store.AddSudoUser(ctx, 42, 100); err != nil {
		t.Fatalf("AddSudoUser: %v", err)
	}
	if err := store.AddSudoUser(ctx, 42, 101); err != nil {
		t.Fatalf("duplicate AddSudoUser: %v", err)
	}
	if ok, err := store.IsSudoUser(ctx, 42); err != nil || !ok {
		t.Fatalf("IsSudoUser(42) = (%v, %v)", ok, err)
	}
	if err := store.RemoveSudoUser(ctx, 42); err != nil {
		t.Fatalf("RemoveSudoUser: %v", err)
	}
	if ok, err := store.IsSudoUser(ctx, 42); err != nil || ok {
		t.Fatalf("IsSudoUser(42) after remove = (%v, %v)", ok, err)
	}

	// 3. Sudo commands (case-normalized).
	if err := store.AddSudoCommand(ctx, "PiNg", 100); err != nil {
		t.Fatalf("AddSudoCommand: %v", err)
	}
	if ok, err := store.IsSudoCommandAllowed(ctx, "ping"); err != nil || !ok {
		t.Fatalf("IsSudoCommandAllowed(ping) = (%v, %v)", ok, err)
	}
	if err := store.RemoveSudoCommand(ctx, "PING"); err != nil {
		t.Fatalf("RemoveSudoCommand: %v", err)
	}
	if ok, err := store.IsSudoCommandAllowed(ctx, "ping"); err != nil || ok {
		t.Fatalf("IsSudoCommandAllowed(ping) after remove = (%v, %v)", ok, err)
	}

	// 4. Disabled chats.
	peer := runtime.PeerKey{Kind: runtime.PeerChannel, ID: 9001}
	if err := store.DisableChat(ctx, peer, 100); err != nil {
		t.Fatalf("DisableChat: %v", err)
	}
	if disabled, err := store.IsChatDisabled(ctx, peer); err != nil || !disabled {
		t.Fatalf("IsChatDisabled = (%v, %v)", disabled, err)
	}
	if err := store.EnableChat(ctx, peer); err != nil {
		t.Fatalf("EnableChat: %v", err)
	}
	if disabled, err := store.IsChatDisabled(ctx, peer); err != nil || disabled {
		t.Fatalf("IsChatDisabled after enable = (%v, %v)", disabled, err)
	}

	// 5. Plugin config (ErrPluginNotFound for missing plugin, CRUD for existing).
	if err := store.SetPluginConfig(ctx, "missing", "k", "v", 100); !errors.Is(err, ErrPluginNotFound) {
		t.Fatalf("SetPluginConfig missing plugin = %v, want ErrPluginNotFound", err)
	}
	if err := store.SetPluginConfig(ctx, "ping", "prefix", "!", 100); err != nil {
		t.Fatalf("SetPluginConfig: %v", err)
	}
	val, ok, err := store.GetPluginConfig(ctx, "ping", "prefix")
	if err != nil || !ok || val != "!" {
		t.Fatalf("GetPluginConfig = (%q, %v, %v)", val, ok, err)
	}
	if err := store.DeletePluginConfig(ctx, "ping", "prefix"); err != nil {
		t.Fatalf("DeletePluginConfig: %v", err)
	}
	if _, ok, err := store.GetPluginConfig(ctx, "ping", "prefix"); err != nil || ok {
		t.Fatalf("GetPluginConfig after delete = (%v, %v)", ok, err)
	}

	// 6. Context cancellation propagation.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := store.ListPluginStates(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ListPluginStates = %v, want context.Canceled", err)
	}
}

func TestAppStoreConfigBoundsAndPeerValidation(t *testing.T) {
	ctx := context.Background()
	store, _ := openMigratedAppStore(t)

	if err := store.SetPluginEnabled(ctx, "cfgbound", true, 100); err != nil {
		t.Fatalf("SetPluginEnabled: %v", err)
	}
	oversizedKey := string(make([]byte, MaxConfigKeyBytes+1))
	if err := store.SetPluginConfig(ctx, "cfgbound", oversizedKey, "v", 100); !errors.Is(err, ErrConfigTooLarge) {
		t.Fatalf("oversized key err = %v, want ErrConfigTooLarge", err)
	}
	oversizedVal := string(make([]byte, MaxConfigValueBytes+1))
	if err := store.SetPluginConfig(ctx, "cfgbound", "k", oversizedVal, 100); !errors.Is(err, ErrConfigTooLarge) {
		t.Fatalf("oversized val err = %v, want ErrConfigTooLarge", err)
	}
	if err := store.DisableChat(ctx, runtime.PeerKey{Kind: runtime.PeerGlobal, ID: 0}, 100); err == nil {
		t.Fatal("expected DisableChat to reject PeerGlobal")
	}
	if err := store.DisableChat(ctx, runtime.PeerKey{Kind: runtime.PeerChat, ID: -1}, 100); err == nil {
		t.Fatal("expected DisableChat to reject Peer.ID <= 0")
	}
}

func TestAppStoreTotalConfigBounds(t *testing.T) {
	ctx := context.Background()
	store, _ := openMigratedAppStore(t)

	if err := store.SetPluginEnabled(ctx, "totalbound", true, 100); err != nil {
		t.Fatalf("SetPluginEnabled: %v", err)
	}

	// 1. Total byte budget per plugin (64 KiB).
	chunk := string(make([]byte, MaxConfigValueBytes))
	for i := 0; i < 3; i++ {
		if err := store.SetPluginConfig(ctx, "totalbound", fmt.Sprintf("k%d", i), chunk, 100); err != nil {
			t.Fatalf("SetPluginConfig k%d: %v", i, err)
		}
	}
	// Updating an existing key within total budget must succeed.
	if err := store.SetPluginConfig(ctx, "totalbound", "k0", chunk, 101); err != nil {
		t.Fatalf("updating existing key k0 within budget: %v", err)
	}
	// Adding a 4th 16 KiB value pushes total (key+value) over 64 KiB -> ErrConfigLimitExceeded.
	if err := store.SetPluginConfig(ctx, "totalbound", "k3", chunk, 102); !errors.Is(err, ErrConfigLimitExceeded) {
		t.Fatalf("exceeding total bytes err = %v, want ErrConfigLimitExceeded", err)
	}

	// 2. Entry count budget per plugin (64 entries).
	if err := store.SetPluginEnabled(ctx, "countbound", true, 100); err != nil {
		t.Fatalf("SetPluginEnabled countbound: %v", err)
	}
	for i := 0; i < MaxConfigEntriesPerPlugin; i++ {
		if err := store.SetPluginConfig(ctx, "countbound", fmt.Sprintf("e%d", i), "1", 100); err != nil {
			t.Fatalf("SetPluginConfig e%d: %v", i, err)
		}
	}
	if err := store.SetPluginConfig(ctx, "countbound", "overflow", "1", 101); !errors.Is(err, ErrConfigLimitExceeded) {
		t.Fatalf("exceeding entry count err = %v, want ErrConfigLimitExceeded", err)
	}

	// 3. Legacy DB rows exceeding limits must fail ListAllPluginConfigs (no silent truncation).
	store2, pools2 := openMigratedAppStore(t)
	if err := store2.SetPluginEnabled(ctx, "legacy", true, 100); err != nil {
		t.Fatalf("SetPluginEnabled legacy: %v", err)
	}
	for i := 0; i < MaxConfigEntriesPerPlugin+1; i++ {
		if _, err := pools2.Writer.ExecContext(ctx,
			`INSERT INTO plugin_config (plugin_name, key, value, updated_at) VALUES (?, ?, ?, ?)`,
			"legacy", fmt.Sprintf("leg%d", i), "v", 100,
		); err != nil {
			t.Fatalf("legacy insert %d: %v", i, err)
		}
	}
	if _, err := store2.ListAllPluginConfigs(ctx); !errors.Is(err, ErrConfigLimitExceeded) {
		t.Fatalf("legacy ListAllPluginConfigs err = %v, want ErrConfigLimitExceeded", err)
	}
}

func TestAppStoreBoundedSudoUsersAndConcurrency(t *testing.T) {
	ctx := context.Background()
	store, _ := openMigratedAppStore(t)

	// 1. Add up to MaxSudoUsers (64); duplicate add is idempotent; 65th fails.
	for i := int64(1); i <= MaxSudoUsers; i++ {
		if err := store.AddSudoUser(ctx, i, 100); err != nil {
			t.Fatalf("AddSudoUser(%d): %v", i, err)
		}
	}
	if err := store.AddSudoUser(ctx, 1, 101); err != nil {
		t.Fatalf("idempotent duplicate AddSudoUser(1): %v", err)
	}
	if err := store.AddSudoUser(ctx, MaxSudoUsers+1, 102); !errors.Is(err, ErrSudoUserLimitExceeded) {
		t.Fatalf("65th AddSudoUser = %v, want ErrSudoUserLimitExceeded", err)
	}
	list, err := store.ListSudoUsers(ctx)
	if err != nil || len(list) != MaxSudoUsers {
		t.Fatalf("ListSudoUsers len = %d, err = %v, want %d", len(list), err, MaxSudoUsers)
	}

	// 2. Concurrent additions near capacity cannot exceed MaxSudoUsers.
	store2, _ := openMigratedAppStore(t)
	for i := int64(1); i <= MaxSudoUsers-4; i++ {
		if err := store2.AddSudoUser(ctx, i, 100); err != nil {
			t.Fatalf("seed sudo %d: %v", i, err)
		}
	}
	var wg sync.WaitGroup
	for i := int64(1000); i < 1016; i++ {
		wg.Add(1)
		go func(uid int64) {
			defer wg.Done()
			_ = store2.AddSudoUser(ctx, uid, 101)
		}(i)
	}
	wg.Wait()
	finalList, err := store2.ListSudoUsers(ctx)
	if err != nil || len(finalList) > MaxSudoUsers {
		t.Fatalf("concurrent sudo users exceeded cap: len=%d err=%v", len(finalList), err)
	}
}
