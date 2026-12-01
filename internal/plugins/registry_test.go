package plugins

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/inipew/orvex/internal/runtime"
	"github.com/inipew/orvex/internal/store/appstore"
	"github.com/inipew/orvex/internal/store/migrations"
	"github.com/inipew/orvex/internal/store/sqlite"
)

func openRegistryDeps(t *testing.T) (*appstore.SQLiteStore, *sqlite.Pools, string) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "registry.db")
	pools, err := sqlite.OpenPools(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })

	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase2()); err != nil {
		t.Fatalf("Migrate Phase2: %v", err)
	}
	store, err := appstore.NewSQLiteStore(pools)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	return store, pools, dbPath
}

func TestRegistryRegistrationDuplicatesLookupAndDisabledGuard(t *testing.T) {
	ctx := context.Background()
	store, _, _ := openRegistryDeps(t)

	reg, err := NewRegistry(store)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	var pingRan int
	if err := reg.Register(PluginDef{
		Name:           "core",
		Description:    "Core plugin",
		DefaultEnabled: true,
		Commands: []CommandDef{{
			Name:    "ping",
			Aliases: []string{"p"},
			Handler: func(_ *runtime.CommandContext) error { pingRan++; return nil },
		}},
	}); err != nil {
		t.Fatalf("Register core: %v", err)
	}

	// Duplicate plugin name rejected.
	if err := reg.Register(PluginDef{Name: "core"}); !errors.Is(err, ErrDuplicatePlugin) {
		t.Fatalf("duplicate plugin err = %v, want ErrDuplicatePlugin", err)
	}

	// Duplicate primary command rejected.
	if err := reg.Register(PluginDef{
		Name: "other1",
		Commands: []CommandDef{{
			Name:    "ping",
			Handler: func(*runtime.CommandContext) error { return nil },
		}},
	}); !errors.Is(err, ErrDuplicateCommand) {
		t.Fatalf("duplicate primary cmd err = %v, want ErrDuplicateCommand", err)
	}

	// Duplicate alias rejected.
	if err := reg.Register(PluginDef{
		Name: "other2",
		Commands: []CommandDef{{
			Name:    "pong",
			Aliases: []string{"p"},
			Handler: func(*runtime.CommandContext) error { return nil },
		}},
	}); !errors.Is(err, ErrDuplicateCommand) {
		t.Fatalf("duplicate alias err = %v, want ErrDuplicateCommand", err)
	}

	// Execution before Hydrate fails closed.
	if err := reg.ExecuteCommand(&runtime.CommandContext{Command: "ping"}); !errors.Is(err, ErrRegistryNotHydrated) {
		t.Fatalf("ExecuteCommand before Hydrate = %v, want ErrRegistryNotHydrated", err)
	}

	if err := reg.Hydrate(ctx); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}

	// Lookup by primary and alias works; Snapshot returns defensive copy.
	if res, ok := reg.LookupCommand("p"); !ok || res.PluginName != "core" || !res.Enabled {
		t.Fatalf("LookupCommand(p) = (%+v, %v)", res, ok)
	}
	snap := reg.Snapshot()
	snap[0].Config["injected"] = "bad"
	if res, _ := reg.LookupCommand("ping"); res.Config["injected"] != "" {
		t.Fatal("Snapshot mutated internal Registry config")
	}

	// Execute enabled command succeeds.
	if err := reg.ExecuteCommand(&runtime.CommandContext{Command: "p"}); err != nil || pingRan != 1 {
		t.Fatalf("ExecuteCommand(p) = %v, pingRan=%d", err, pingRan)
	}

	// Disable plugin -> ExecuteCommand rejected with ErrPluginDisabled.
	if err := reg.DisablePlugin(ctx, "core"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if err := reg.ExecuteCommand(&runtime.CommandContext{Command: "ping"}); !errors.Is(err, ErrPluginDisabled) {
		t.Fatalf("ExecuteCommand disabled = %v, want ErrPluginDisabled", err)
	}

	// Unknown plugin rejected.
	if err := reg.EnablePlugin(ctx, "unknown"); !errors.Is(err, ErrPluginNotFound) {
		t.Fatalf("EnablePlugin unknown = %v, want ErrPluginNotFound", err)
	}
}

type failingStore struct {
	Store
	failWrites bool
}

func (f *failingStore) SetPluginEnabled(ctx context.Context, name string, enabled bool, nowUnix int64) error {
	if f.failWrites {
		return errors.New("simulated sqlite failure")
	}
	return f.Store.SetPluginEnabled(ctx, name, enabled, nowUnix)
}

func (f *failingStore) SetPluginConfig(ctx context.Context, pluginName, key, value string, nowUnix int64) error {
	if f.failWrites {
		return errors.New("simulated sqlite failure")
	}
	return f.Store.SetPluginConfig(ctx, pluginName, key, value, nowUnix)
}

func TestRegistryHydrationFailurePersistenceAndConcurrentMutations(t *testing.T) {
	ctx := context.Background()
	store, _, dbPath := openRegistryDeps(t)

	// 1. Hydration failure leaves IsHydrated() == false (fail-closed before Dispatcher readiness).
	unmigratedPools, err := sqlite.OpenPools(ctx, filepath.Join(t.TempDir(), "bad.db"))
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	defer unmigratedPools.Close()
	badStore, _ := appstore.NewSQLiteStore(unmigratedPools)
	badReg, _ := NewRegistry(badStore)
	if err := badReg.Hydrate(ctx); err == nil {
		t.Fatal("expected Hydrate to fail on unmigrated DB")
	}
	if badReg.IsHydrated() {
		t.Fatal("IsHydrated() must remain false on hydration failure")
	}

	// 2. DB write failure leaves in-memory Registry and Revision unchanged.
	fStore := &failingStore{Store: store}
	reg, _ := NewRegistry(fStore)
	_ = reg.Register(PluginDef{
		Name:           "core",
		DefaultEnabled: true,
		Commands: []CommandDef{{
			Name:    "ping",
			Handler: func(*runtime.CommandContext) error { return nil },
		}},
	})
	if err := reg.Hydrate(ctx); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}

	revBefore := reg.Revision()
	fStore.failWrites = true
	if err := reg.DisablePlugin(ctx, "core"); err == nil {
		t.Fatal("expected DisablePlugin to fail on DB error")
	}
	if err := reg.SetPluginConfig(ctx, "core", "k", "v"); err == nil {
		t.Fatal("expected SetPluginConfig to fail on DB error")
	}
	if reg.Revision() != revBefore {
		t.Fatalf("Revision changed on failed DB write: got %d, want %d", reg.Revision(), revBefore)
	}
	if res, _ := reg.LookupCommand("ping"); !res.Enabled {
		t.Fatal("Registry enabled state changed despite DB failure")
	}

	// 3. Concurrent EnablePlugin/DisablePlugin and SetPluginConfig never diverge from SQLite.
	fStore.failWrites = false
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				_ = reg.EnablePlugin(ctx, "core")
			} else {
				_ = reg.DisablePlugin(ctx, "core")
			}
			_ = reg.SetPluginConfig(ctx, "core", "mode", "fast")
		}(i)
	}
	wg.Wait()

	// Verify DB state matches in-memory Registry state exactly.
	dbEnabled, found, err := store.GetPluginState(ctx, "core")
	if err != nil || !found {
		t.Fatalf("GetPluginState = (%v, %v, %v)", dbEnabled, found, err)
	}
	res, _ := reg.LookupCommand("ping")
	if res.Enabled != dbEnabled {
		t.Fatalf("DB/Registry divergence: Registry=%v SQLite=%v", res.Enabled, dbEnabled)
	}
	if res.Config["mode"] != "fast" {
		t.Fatalf("expected config mode=fast, got %q", res.Config["mode"])
	}

	// 4. Persisted state survives reopening the database.
	_ = reg.DisablePlugin(ctx, "core")
	reopenedPools, err := sqlite.OpenPools(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen OpenPools: %v", err)
	}
	defer reopenedPools.Close()
	reopenedStore, _ := appstore.NewSQLiteStore(reopenedPools)
	reg2, _ := NewRegistry(reopenedStore)
	_ = reg2.Register(PluginDef{
		Name:           "core",
		DefaultEnabled: true,
		Commands: []CommandDef{{
			Name:    "ping",
			Handler: func(*runtime.CommandContext) error { return nil },
		}},
	})
	if err := reg2.Hydrate(ctx); err != nil {
		t.Fatalf("reg2.Hydrate: %v", err)
	}
	if res2, _ := reg2.LookupCommand("ping"); res2.Enabled || res2.Config["mode"] != "fast" {
		t.Fatalf("persisted state not restored after DB reopen: %+v", res2)
	}
}
