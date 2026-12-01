package builtin

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/inipew/orvex/internal/plugins"
	"github.com/inipew/orvex/internal/runtime"
	"github.com/inipew/orvex/internal/store/appstore"
	"github.com/inipew/orvex/internal/store/migrations"
	"github.com/inipew/orvex/internal/store/sqlite"
)

type failingAdminSudoStore struct {
	SudoStore
	failMutate bool
}

func (f *failingAdminSudoStore) AddSudoUser(ctx context.Context, userID int64, nowUnix int64) error {
	if f.failMutate {
		return errors.New("sqlite write failed")
	}
	return f.SudoStore.AddSudoUser(ctx, userID, nowUnix)
}

func (f *failingAdminSudoStore) AddSudoCommand(ctx context.Context, cmd string, nowUnix int64) error {
	if f.failMutate {
		return errors.New("sqlite write failed")
	}
	return f.SudoStore.AddSudoCommand(ctx, cmd, nowUnix)
}

func setupAdminTest(t *testing.T, sudoOverride SudoStore) (*plugins.Registry, *appstore.SQLiteStore, string) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "admin.db")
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

	ss := SudoStore(store)
	if sudoOverride != nil {
		ss = sudoOverride
	}

	reg, err := plugins.NewRegistry(plugins.RegistryConfig{Store: store})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	coreDef, err := NewCorePlugin(reg, store)
	if err != nil {
		t.Fatalf("NewCorePlugin: %v", err)
	}
	adminDef, err := NewAdminPlugin(reg, ss)
	if err != nil {
		t.Fatalf("NewAdminPlugin: %v", err)
	}
	if err := reg.Register(coreDef); err != nil {
		t.Fatalf("Register core: %v", err)
	}
	if err := reg.Register(adminDef); err != nil {
		t.Fatalf("Register admin: %v", err)
	}
	if err := reg.Register(plugins.PluginDef{
		Name:           "notes",
		Description:    "Optional plugin",
		DefaultEnabled: true,
		Commands: []plugins.CommandDef{
			{
				Name:    "note",
				Policy:  runtime.CommandPolicy{Name: "note", AllowedScopes: runtime.ScopeAll, Public: true},
				Handler: func(*runtime.CommandContext) error { return nil },
			},
		},
	}); err != nil {
		t.Fatalf("Register notes: %v", err)
	}
	if err := reg.Hydrate(ctx); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}
	return reg, store, dbPath
}

func execAdmin(t *testing.T, reg *plugins.Registry, senderID, selfID int64, raw string) (string, error) {
	t.Helper()
	// Extract command flags from registry metadata so --del/-d/--all/-a work identically to runtime.
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		t.Fatal("empty command")
	}
	res, ok := reg.LookupCommand(fields[0])
	if !ok {
		t.Fatalf("LookupCommand(%q) not found", fields[0])
	}
	parsed, err := runtime.ParseCommand("."+raw, []string{"."}, res.Command.Flags)
	if err != nil {
		t.Fatalf("ParseCommand(%q): %v", raw, err)
	}
	resp := &fakeResponder{}
	err = reg.ExecuteCommand(&runtime.CommandContext{
		Ctx:       context.Background(),
		SelfID:    selfID,
		SenderID:  senderID,
		Peer:      runtime.PeerKey{Kind: runtime.PeerUser, ID: senderID},
		Command:   parsed.Command,
		Prefix:    parsed.Prefix,
		Args:      parsed.Args,
		Flags:     parsed.Flags,
		RawText:   "." + raw,
		Responder: resp,
	})
	return resp.last(), err
}

func TestAdminPluginManagementProtectedAndPersistence(t *testing.T) {
	ctx := context.Background()
	reg, store, dbPath := setupAdminTest(t, nil)
	const ownerID int64 = 100

	// 1. status & status -a show protected and enabled states.
	out, err := execAdmin(t, reg, ownerID, ownerID, "status -a")
	if err != nil {
		t.Fatalf("status -a: %v", err)
	}
	if !strings.Contains(out, "admin: enabled [protected]") || !strings.Contains(out, "notes: enabled") {
		t.Fatalf("unexpected status output: %s", out)
	}

	// 2. Protected plugins cannot be disabled.
	out, err = execAdmin(t, reg, ownerID, ownerID, "disable admin")
	if err != nil {
		t.Fatalf("disable admin returned err: %v", err)
	}
	if !strings.Contains(out, "protected") {
		t.Fatalf("expected protected message, got: %s", out)
	}
	out, err = execAdmin(t, reg, ownerID, ownerID, "disable core")
	if err != nil || !strings.Contains(out, "protected") {
		t.Fatalf("disable core = (%q, %v), want protected message", out, err)
	}

	// 3. Disable & enable optional plugin persists to SQLite and survives reopen.
	out, err = execAdmin(t, reg, ownerID, ownerID, "disable notes")
	if err != nil || !strings.Contains(out, "Disabled plugin: notes") {
		t.Fatalf("disable notes = (%q, %v)", out, err)
	}
	if enabled, found, err := store.GetPluginState(ctx, "notes"); err != nil || !found || enabled {
		t.Fatalf("DB state after disable = (%v, %v, %v), want false", enabled, found, err)
	}

	// Reopen DB and verify persisted disabled state is restored.
	pools2, err := sqlite.OpenPools(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen OpenPools: %v", err)
	}
	defer func() { _ = pools2.Close() }()
	store2, err := appstore.NewSQLiteStore(pools2)
	if err != nil {
		t.Fatalf("NewSQLiteStore 2: %v", err)
	}
	reg2, err := plugins.NewRegistry(plugins.RegistryConfig{Store: store2})
	if err != nil {
		t.Fatalf("NewRegistry 2: %v", err)
	}
	_ = reg2.Register(plugins.PluginDef{
		Name:           "notes",
		DefaultEnabled: true,
		Commands:       []plugins.CommandDef{{Name: "note", Handler: func(*runtime.CommandContext) error { return nil }}},
	})
	if err := reg2.Hydrate(ctx); err != nil {
		t.Fatalf("reg2.Hydrate: %v", err)
	}
	if res, ok := reg2.LookupCommand("note"); !ok || res.Enabled {
		t.Fatalf("expected notes disabled after restart, got %+v", res)
	}

	// 4. Enable notes and reject unknown plugin.
	out, err = execAdmin(t, reg, ownerID, ownerID, "enable notes")
	if err != nil || !strings.Contains(out, "Enabled plugin: notes") {
		t.Fatalf("enable notes = (%q, %v)", out, err)
	}
	out, err = execAdmin(t, reg, ownerID, ownerID, "enable nonexistent")
	if err != nil || !strings.Contains(out, "not found") {
		t.Fatalf("enable nonexistent = (%q, %v)", out, err)
	}
}

func TestAdminSudoManagementAndPrivilegeEscalationGuards(t *testing.T) {
	reg, _, _ := setupAdminTest(t, nil)
	const ownerID int64 = 100
	const sudoID int64 = 200
	const plainID int64 = 300

	// 1. Non-owner cannot run any OwnerOnly admin command or unlisted status.
	for _, cmd := range []string{
		"status", "enable notes", "disable notes", "sudo", "vsudo",
		"addsudo 300", "delsudo 200", "addscmd status", "delscmd status",
	} {
		if _, err := execAdmin(t, reg, plainID, ownerID, cmd); !errors.Is(err, runtime.ErrUnauthorized) {
			t.Fatalf("plain user running %q = %v, want ErrUnauthorized", cmd, err)
		}
	}

	// 2. OwnerOnly commands MUST NOT be allowlisted into sudo_commands.
	for _, ownerCmd := range []string{"enable", "disable", "sudo", "vsudo", "addsudo", "delsudo", "addscmd", "delscmd"} {
		out, err := execAdmin(t, reg, ownerID, ownerID, "addscmd "+ownerCmd)
		if err != nil {
			t.Fatalf("addscmd %s returned err: %v", ownerCmd, err)
		}
		if !strings.Contains(out, "Cannot allowlist owner-only") {
			t.Fatalf("addscmd %s = %q, expected rejection", ownerCmd, out)
		}
	}

	// 3. Invalid targets rejected.
	for _, bad := range []string{"addsudo 0", "addsudo -- -5", "addsudo abc", "addsudo 100"} {
		out, err := execAdmin(t, reg, ownerID, ownerID, bad)
		if err != nil {
			t.Fatalf("%s returned err: %v", bad, err)
		}
		if !strings.Contains(out, "Invalid") && !strings.Contains(out, "Cannot modify owner") {
			t.Fatalf("%s = %q, expected rejection", bad, out)
		}
	}
	if out, err := execAdmin(t, reg, ownerID, ownerID, "addscmd unknowncmd"); err != nil || !strings.Contains(out, "Command not found") {
		t.Fatalf("addscmd unknowncmd = (%q, %v)", out, err)
	}

	// 4. Grant sudo user 200 + allowlist "plugins" (alias resolves to canonical "status").
	if out, err := execAdmin(t, reg, ownerID, ownerID, "addsudo 200"); err != nil || !strings.Contains(out, "Added sudo user: 200") {
		t.Fatalf("addsudo 200 = (%q, %v)", out, err)
	}
	// Idempotent duplicate add.
	if _, err := execAdmin(t, reg, ownerID, ownerID, "addsudo 200"); err != nil {
		t.Fatalf("duplicate addsudo 200: %v", err)
	}
	if out, err := execAdmin(t, reg, ownerID, ownerID, "addscmd plugins"); err != nil || !strings.Contains(out, "Added sudo command: status") {
		t.Fatalf("addscmd plugins = (%q, %v)", out, err)
	}

	// vsudo displays canonical state.
	sudoView, err := execAdmin(t, reg, ownerID, ownerID, "vsudo")
	if err != nil || !strings.Contains(sudoView, "200") || !strings.Contains(sudoView, "status") {
		t.Fatalf("vsudo = (%q, %v)", sudoView, err)
	}

	// Sudo user 200 can now invoke status (via alias "plugins"), but still NOT enable/disable/addsudo.
	if _, err := execAdmin(t, reg, sudoID, ownerID, "plugins"); err != nil {
		t.Fatalf("sudo user running plugins: %v", err)
	}
	if _, err := execAdmin(t, reg, sudoID, ownerID, "disable notes"); !errors.Is(err, runtime.ErrUnauthorized) {
		t.Fatalf("sudo user running disable = %v, want ErrUnauthorized", err)
	}

	// 5. Explicit deletion aliases: delscmd and delsudo revoke access.
	if out, err := execAdmin(t, reg, ownerID, ownerID, "delscmd plugins"); err != nil || !strings.Contains(out, "Removed sudo command: status") {
		t.Fatalf("delscmd plugins = (%q, %v)", out, err)
	}
	if _, err := execAdmin(t, reg, sudoID, ownerID, "status"); !errors.Is(err, runtime.ErrUnauthorized) {
		t.Fatalf("sudo user after delscmd = %v, want ErrUnauthorized", err)
	}
	if out, err := execAdmin(t, reg, ownerID, ownerID, "addscmd status"); err != nil || !strings.Contains(out, "Added sudo command: status") {
		t.Fatalf("re-add status = (%q, %v)", out, err)
	}
	if out, err := execAdmin(t, reg, ownerID, ownerID, "delsudo 200"); err != nil || !strings.Contains(out, "Removed sudo user: 200") {
		t.Fatalf("delsudo 200 = (%q, %v)", out, err)
	}
	if _, err := execAdmin(t, reg, sudoID, ownerID, "status"); !errors.Is(err, runtime.ErrUnauthorized) {
		t.Fatalf("sudo user after delsudo = %v, want ErrUnauthorized", err)
	}
}

func TestAdminSQLiteFailureAndConcurrentMutations(t *testing.T) {
	// 1. SQLite failure in SudoStore returns safe redacted message without panicking.
	_, baseStore, _ := setupAdminTest(t, nil)
	failSudo := &failingAdminSudoStore{SudoStore: baseStore, failMutate: true}
	regFail, _, _ := setupAdminTest(t, failSudo)

	out, err := execAdmin(t, regFail, 100, 100, "addsudo 200")
	if err != nil || !strings.Contains(out, "Failed to update sudo users") || strings.Contains(out, "sqlite write failed") {
		t.Fatalf("expected redacted DB error reply, got (%q, %v)", out, err)
	}

	// 2. Concurrent admin mutations & status reads under -race.
	reg, _, _ := setupAdminTest(t, nil)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				_, _ = execAdmin(t, reg, 100, 100, "addsudo 200")
				_, _ = execAdmin(t, reg, 100, 100, "disable notes")
			} else {
				_, _ = execAdmin(t, reg, 100, 100, "delsudo 200")
				_, _ = execAdmin(t, reg, 100, 100, "enable notes")
			}
			_, _ = execAdmin(t, reg, 100, 100, "status")
			_, _ = execAdmin(t, reg, 100, 100, "sudo")
		}(i)
	}
	wg.Wait()
}
