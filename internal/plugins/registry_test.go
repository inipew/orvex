package plugins

import (
	"context"
	"errors"
	"fmt"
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

	reg, err := NewRegistry(RegistryConfig{Store: store, PolicyStore: store})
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
			Policy:  runtime.CommandPolicy{AllowedScopes: runtime.ScopeAll},
			Handler: func(_ *runtime.CommandContext) error { pingRan++; return nil },
		}},
	}); err != nil {
		t.Fatalf("Register core: %v", err)
	}

	// Public && OwnerOnly rejected at Register.
	if err := reg.Register(PluginDef{
		Name: "bad_policy",
		Commands: []CommandDef{{
			Name:    "bad1",
			Policy:  runtime.CommandPolicy{Public: true, OwnerOnly: true, AllowedScopes: runtime.ScopeAll},
			Handler: func(*runtime.CommandContext) error { return nil },
		}},
	}); !errors.Is(err, runtime.ErrInvalidCommandPolicy) {
		t.Fatalf("Public&&OwnerOnly Register = %v, want ErrInvalidCommandPolicy", err)
	}

	// Mismatched Policy.Name rejected at Register.
	if err := reg.Register(PluginDef{
		Name: "bad_policy_name",
		Commands: []CommandDef{{
			Name:    "deleteall",
			Policy:  runtime.CommandPolicy{Name: "ping", AllowedScopes: runtime.ScopeAll},
			Handler: func(*runtime.CommandContext) error { return nil },
		}},
	}); !errors.Is(err, runtime.ErrInvalidCommandPolicy) {
		t.Fatalf("mismatched Policy.Name Register = %v, want ErrInvalidCommandPolicy", err)
	}

	// Invalid FlagSpec rejected at Register.
	if err := reg.Register(PluginDef{
		Name: "bad_flags",
		Commands: []CommandDef{{
			Name:    "badf",
			Flags:   []runtime.FlagSpec{{Name: "dup", Kind: runtime.FlagBool}, {Name: "dup", Kind: runtime.FlagBool}},
			Policy:  runtime.CommandPolicy{AllowedScopes: runtime.ScopeAll},
			Handler: func(*runtime.CommandContext) error { return nil },
		}},
	}); !errors.Is(err, runtime.ErrInvalidFlagSpec) {
		t.Fatalf("invalid FlagSpec Register = %v, want ErrInvalidFlagSpec", err)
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

	// Execute enabled command as owner succeeds through middleware.
	ownerCtx := &runtime.CommandContext{
		Ctx:      ctx,
		SelfID:   1,
		SenderID: 1,
		Peer:     runtime.PeerKey{Kind: runtime.PeerUser, ID: 1},
		Command:  "p",
	}
	if err := reg.ExecuteCommand(ownerCtx); err != nil || pingRan != 1 {
		t.Fatalf("ExecuteCommand(p) = %v, pingRan=%d", err, pingRan)
	}

	// Non-owner unauthorized caller is rejected by middleware (cannot bypass via ExecuteCommand).
	unauthCtx := &runtime.CommandContext{
		Ctx:      ctx,
		SelfID:   1,
		SenderID: 55,
		Peer:     runtime.PeerKey{Kind: runtime.PeerUser, ID: 55},
		Command:  "p",
	}
	if err := reg.ExecuteCommand(unauthCtx); !errors.Is(err, runtime.ErrUnauthorized) {
		t.Fatalf("ExecuteCommand(unauth) = %v, want ErrUnauthorized", err)
	}

	// Sudo user with canonical "ping" in sudo_commands can execute alias "p".
	if err := store.AddSudoUser(ctx, 55, 100); err != nil {
		t.Fatalf("AddSudoUser: %v", err)
	}
	if err := store.AddSudoCommand(ctx, "ping", 100); err != nil {
		t.Fatalf("AddSudoCommand: %v", err)
	}
	if err := reg.ExecuteCommand(unauthCtx); err != nil || pingRan != 2 {
		t.Fatalf("ExecuteCommand(sudo alias p) = %v, pingRan=%d", err, pingRan)
	}

	// Disable plugin -> ExecuteCommand rejected with ErrPluginDisabled.
	if err := reg.DisablePlugin(ctx, "core"); err != nil {
		t.Fatalf("DisablePlugin: %v", err)
	}
	if err := reg.ExecuteCommand(ownerCtx); !errors.Is(err, ErrPluginDisabled) {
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
	badReg, _ := NewRegistry(RegistryConfig{Store: badStore, PolicyStore: badStore})
	if err := badReg.Hydrate(ctx); err == nil {
		t.Fatal("expected Hydrate to fail on unmigrated DB")
	}
	if badReg.IsHydrated() {
		t.Fatal("IsHydrated() must remain false on hydration failure")
	}

	// 2. DB write failure leaves in-memory Registry and Revision unchanged.
	fStore := &failingStore{Store: store}
	reg, _ := NewRegistry(RegistryConfig{Store: fStore, PolicyStore: store})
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
	reg2, _ := NewRegistry(RegistryConfig{Store: reopenedStore, PolicyStore: reopenedStore})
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

func TestRegistryPolicyStoreRequirementAndAutoWire(t *testing.T) {
	store, _, _ := openRegistryDeps(t)

	// Store implements runtime.PolicyStore, so PolicyStore: nil auto-wires.
	reg, err := NewRegistry(RegistryConfig{Store: store})
	if err != nil {
		t.Fatalf("NewRegistry auto-wire: %v", err)
	}
	if reg.policyStore == nil {
		t.Fatal("expected PolicyStore to be auto-wired from Store")
	}

	// Store that does NOT implement runtime.PolicyStore with PolicyStore: nil must fail.
	fStore := &failingStore{}
	if _, err := NewRegistry(RegistryConfig{Store: fStore}); err == nil {
		t.Fatal("expected NewRegistry to reject nil PolicyStore when Store does not implement runtime.PolicyStore")
	}
}

func TestRegistryHydrateFailsOnLegacyOverLimitConfig(t *testing.T) {
	ctx := context.Background()
	store, pools, _ := openRegistryDeps(t)

	reg, err := NewRegistry(RegistryConfig{Store: store})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if err := reg.Register(PluginDef{
		Name:           "legacy",
		DefaultEnabled: true,
		Commands: []CommandDef{{
			Name:    "ping",
			Handler: func(*runtime.CommandContext) error { return nil },
		}},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	if err := store.SetPluginEnabled(ctx, "legacy", true, 100); err != nil {
		t.Fatalf("SetPluginEnabled: %v", err)
	}
	// Insert > MaxConfigEntriesPerPlugin rows directly to simulate legacy DB state.
	for i := 0; i < appstore.MaxConfigEntriesPerPlugin+1; i++ {
		if _, err := pools.Writer.ExecContext(ctx,
			`INSERT INTO plugin_config (plugin_name, key, value, updated_at) VALUES (?, ?, ?, ?)`,
			"legacy", fmt.Sprintf("k%d", i), "v", 100,
		); err != nil {
			t.Fatalf("insert legacy row %d: %v", i, err)
		}
	}

	if err := reg.Hydrate(ctx); !errors.Is(err, appstore.ErrConfigLimitExceeded) {
		t.Fatalf("Hydrate on legacy over-limit config = %v, want ErrConfigLimitExceeded", err)
	}
	if err := reg.ExecuteCommand(&runtime.CommandContext{Ctx: ctx, SelfID: 1, SenderID: 1, Peer: runtime.PeerKey{Kind: runtime.PeerUser, ID: 1}, Command: "ping"}); !errors.Is(err, ErrRegistryNotHydrated) {
		t.Fatalf("expected registry to remain unhydrated after failed Hydrate, got %v", err)
	}
}

func TestRegistryListCommandsCanonicalDefensiveNoConfig(t *testing.T) {
	ctx := context.Background()
	store, _, _ := openRegistryDeps(t)

	reg, err := NewRegistry(RegistryConfig{Store: store})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if err := reg.Register(PluginDef{
		Name:           "alpha",
		DefaultEnabled: true,
		Commands: []CommandDef{
			{
				Name:        "zeta",
				Aliases:     []string{"z1", "z2"},
				Description: "zeta desc",
				Usage:       "zeta [arg]",
				Hidden:      true,
				Flags:       []runtime.FlagSpec{{Name: "flag", Short: "f", Kind: runtime.FlagBool}},
				Policy:      runtime.CommandPolicy{Name: "zeta", AllowedScopes: runtime.ScopeAll, OwnerOnly: true},
				Handler:     func(*runtime.CommandContext) error { return nil },
			},
			{
				Name:        "alpha",
				Aliases:     []string{"a1"},
				Description: "alpha desc",
				Usage:       "alpha",
				Policy:      runtime.CommandPolicy{Name: "alpha", AllowedScopes: runtime.ScopeAll, Public: true},
				Handler:     func(*runtime.CommandContext) error { return nil },
			},
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := reg.Hydrate(ctx); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}
	if err := reg.SetPluginConfig(ctx, "alpha", "api_secret", "super-secret-value"); err != nil {
		t.Fatalf("SetPluginConfig: %v", err)
	}

	list := reg.ListCommands()
	if len(list) != 2 {
		t.Fatalf("ListCommands len = %d, want 2 (no duplicate alias entries)", len(list))
	}
	if list[0].Command.Name != "alpha" || list[1].Command.Name != "zeta" {
		t.Fatalf("ListCommands order = [%s, %s], want [alpha, zeta]", list[0].Command.Name, list[1].Command.Name)
	}
	if list[0].Config != nil || list[1].Config != nil {
		t.Fatalf("ListCommands must leave Config nil, got %+v / %+v", list[0].Config, list[1].Config)
	}
	if list[1].Command.Description != "zeta desc" || list[1].Command.Usage != "zeta [arg]" || !list[1].Command.Hidden {
		t.Fatalf("metadata not preserved: %+v", list[1].Command)
	}

	// Mutating returned slices must not affect Registry internal state.
	list[1].Command.Aliases[0] = "mutated"
	list[1].Command.Flags[0].Name = "mutated"
	again := reg.ListCommands()
	if again[1].Command.Aliases[0] != "z1" || again[1].Command.Flags[0].Name != "flag" {
		t.Fatalf("ListCommands returned non-defensive slice: %+v", again[1].Command)
	}
}

func TestRegistryProtectedPluginCannotBeDisabled(t *testing.T) {
	ctx := context.Background()
	store, _, _ := openRegistryDeps(t)

	reg, err := NewRegistry(RegistryConfig{Store: store})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if err := reg.Register(PluginDef{
		Name:           "core",
		DefaultEnabled: true,
		Protected:      true,
		Commands: []CommandDef{{
			Name:    "help",
			Handler: func(*runtime.CommandContext) error { return nil },
		}},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := reg.Hydrate(ctx); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}
	revBefore := reg.Revision()

	if err := reg.DisablePlugin(ctx, "core"); !errors.Is(err, ErrPluginProtected) {
		t.Fatalf("DisablePlugin(protected) = %v, want ErrPluginProtected", err)
	}
	if reg.Revision() != revBefore {
		t.Fatalf("revision changed on rejected disable: got %d, want %d", reg.Revision(), revBefore)
	}
	snaps := reg.Snapshot()
	if len(snaps) != 1 || !snaps[0].Enabled || !snaps[0].Protected {
		t.Fatalf("unexpected protected snapshot: %+v", snaps)
	}
}
