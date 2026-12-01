package builtin

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/inipew/orvex/internal/plugins"
	"github.com/inipew/orvex/internal/runtime"
	"github.com/inipew/orvex/internal/store/appstore"
	"github.com/inipew/orvex/internal/store/migrations"
	"github.com/inipew/orvex/internal/store/sqlite"
)

type fakeResponder struct {
	mu      sync.Mutex
	replies []string
}

func (f *fakeResponder) Reply(_ context.Context, text string, _ ...runtime.ReplyOption) (int, error) {
	f.mu.Lock()
	f.replies = append(f.replies, text)
	f.mu.Unlock()
	return 1, nil
}

func (f *fakeResponder) Edit(ctx context.Context, _ int, text string, opts ...runtime.ReplyOption) (int, error) {
	return f.Reply(ctx, text, opts...)
}

func (f *fakeResponder) EditOrReply(ctx context.Context, text string, opts ...runtime.ReplyOption) (int, error) {
	return f.Reply(ctx, text, opts...)
}

func (f *fakeResponder) AutoDelete(context.Context, int, time.Duration) error { return nil }
func (f *fakeResponder) React(context.Context, int, string) error             { return nil }

func (f *fakeResponder) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.replies) == 0 {
		return ""
	}
	return f.replies[len(f.replies)-1]
}

type failingPolicyStore struct {
	runtime.PolicyStore
	failSudo bool
	failCmd  bool
}

func (f *failingPolicyStore) IsSudoUser(ctx context.Context, userID int64) (bool, error) {
	if f.failSudo {
		return false, errors.New("db error")
	}
	return f.PolicyStore.IsSudoUser(ctx, userID)
}

func (f *failingPolicyStore) IsSudoCommandAllowed(ctx context.Context, cmd string) (bool, error) {
	if f.failCmd {
		return false, errors.New("db error")
	}
	return f.PolicyStore.IsSudoCommandAllowed(ctx, cmd)
}

func setupHelpTest(t *testing.T, policyOverride runtime.PolicyStore) (*plugins.Registry, *appstore.SQLiteStore) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "help.db")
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

	ps := runtime.PolicyStore(store)
	if policyOverride != nil {
		ps = policyOverride
	}

	reg, err := plugins.NewRegistry(plugins.RegistryConfig{
		Store:       store,
		PolicyStore: ps,
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	coreDef, err := NewCorePlugin(reg, ps)
	if err != nil {
		t.Fatalf("NewCorePlugin: %v", err)
	}
	if err := reg.Register(coreDef); err != nil {
		t.Fatalf("Register core: %v", err)
	}

	// Register sample commands covering Public, Sudo, OwnerOnly, Hidden, and Disabled plugin.
	if err := reg.Register(plugins.PluginDef{
		Name:           "diag",
		Description:    "Diagnostics",
		DefaultEnabled: true,
		Commands: []plugins.CommandDef{
			{
				Name:        "ping",
				Aliases:     []string{"p"},
				Description: "Check latency",
				Usage:       "ping",
				Policy:      runtime.CommandPolicy{Name: "ping", AllowedScopes: runtime.ScopeAll},
				Handler:     func(*runtime.CommandContext) error { return nil },
			},
			{
				Name:        "pint",
				Description: "Similar name 1",
				Usage:       "pint",
				Policy:      runtime.CommandPolicy{Name: "pint", AllowedScopes: runtime.ScopeAll, Public: true},
				Handler:     func(*runtime.CommandContext) error { return nil },
			},
			{
				Name:        "pong",
				Description: "Similar name 2",
				Usage:       "pong",
				Policy:      runtime.CommandPolicy{Name: "pong", AllowedScopes: runtime.ScopeAll, Public: true},
				Handler:     func(*runtime.CommandContext) error { return nil },
			},
			{
				Name:        "pang",
				Description: "Similar name 3",
				Usage:       "pang",
				Policy:      runtime.CommandPolicy{Name: "pang", AllowedScopes: runtime.ScopeAll, Public: true},
				Handler:     func(*runtime.CommandContext) error { return nil },
			},
			{
				Name:        "pung",
				Description: "Similar name 4",
				Usage:       "pung",
				Policy:      runtime.CommandPolicy{Name: "pung", AllowedScopes: runtime.ScopeAll, Public: true},
				Handler:     func(*runtime.CommandContext) error { return nil },
			},
			{
				Name:        "secretcmd",
				Aliases:     []string{"sc"},
				Description: "Owner only command",
				Usage:       "secretcmd",
				Policy:      runtime.CommandPolicy{Name: "secretcmd", AllowedScopes: runtime.ScopeAll, OwnerOnly: true},
				Handler:     func(*runtime.CommandContext) error { return nil },
			},
			{
				Name:        "stealth",
				Description: "Hidden owner command",
				Usage:       "stealth",
				Hidden:      true,
				Policy:      runtime.CommandPolicy{Name: "stealth", AllowedScopes: runtime.ScopeAll, OwnerOnly: true},
				Handler:     func(*runtime.CommandContext) error { return nil },
			},
		},
	}); err != nil {
		t.Fatalf("Register diag: %v", err)
	}

	if err := reg.Register(plugins.PluginDef{
		Name:           "offplug",
		Description:    "Disabled plugin",
		DefaultEnabled: false,
		Commands: []plugins.CommandDef{
			{
				Name:        "offcmd",
				Description: "Should stay hidden while disabled",
				Usage:       "offcmd",
				Policy:      runtime.CommandPolicy{Name: "offcmd", AllowedScopes: runtime.ScopeAll, Public: true},
				Handler:     func(*runtime.CommandContext) error { return nil },
			},
		},
	}); err != nil {
		t.Fatalf("Register offplug: %v", err)
	}

	if err := reg.Hydrate(ctx); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}
	if err := reg.SetPluginConfig(ctx, "diag", "internal_token", "do-not-leak-token"); err != nil {
		t.Fatalf("SetPluginConfig: %v", err)
	}
	return reg, store
}

func runHelp(t *testing.T, reg *plugins.Registry, senderID, selfID int64, cmdSpell string, args ...string) string {
	t.Helper()
	resp := &fakeResponder{}
	err := reg.ExecuteCommand(&runtime.CommandContext{
		Ctx:       context.Background(),
		SelfID:    selfID,
		SenderID:  senderID,
		Peer:      runtime.PeerKey{Kind: runtime.PeerUser, ID: senderID},
		Command:   cmdSpell,
		Args:      args,
		Responder: resp,
	})
	if err != nil {
		t.Fatalf("ExecuteCommand(%q, %v): %v", cmdSpell, args, err)
	}
	return resp.last()
}

func TestHelpVisibilityAuthorizationAndRedaction(t *testing.T) {
	ctx := context.Background()
	reg, store := setupHelpTest(t, nil)
	const ownerID int64 = 100
	const sudoID int64 = 200
	const plainUserID int64 = 300

	if err := store.AddSudoUser(ctx, sudoID, 1); err != nil {
		t.Fatalf("AddSudoUser: %v", err)
	}
	if err := store.AddSudoCommand(ctx, "ping", 1); err != nil {
		t.Fatalf("AddSudoCommand: %v", err)
	}

	// 1. Ordinary user sees only Public enabled non-hidden commands (no ping, no secretcmd, no offcmd, no stealth).
	plainList := runHelp(t, reg, plainUserID, ownerID, "help")
	if !strings.Contains(plainList, "help") || !strings.Contains(plainList, "pint") {
		t.Fatalf("plain user list missing public commands: %s", plainList)
	}
	for _, forbidden := range []string{"ping", "secretcmd", "offcmd", "stealth", "do-not-leak-token", "internal_token"} {
		if strings.Contains(plainList, forbidden) {
			t.Fatalf("plain user list leaked %q: %s", forbidden, plainList)
		}
	}

	// 2. Sudo user sees Public + allowlisted sudo command ("ping"), still never OwnerOnly or disabled.
	sudoList := runHelp(t, reg, sudoID, ownerID, "h")
	if !strings.Contains(sudoList, "ping") || !strings.Contains(sudoList, "help") {
		t.Fatalf("sudo list missing allowlisted command: %s", sudoList)
	}
	for _, forbidden := range []string{"secretcmd", "offcmd", "stealth"} {
		if strings.Contains(sudoList, forbidden) {
			t.Fatalf("sudo list leaked %q: %s", forbidden, sudoList)
		}
	}

	// 3. Owner sees all enabled non-hidden commands (including secretcmd), still not disabled or hidden.
	ownerList := runHelp(t, reg, ownerID, ownerID, "help")
	if !strings.Contains(ownerList, "secretcmd") || !strings.Contains(ownerList, "ping") {
		t.Fatalf("owner list missing expected commands: %s", ownerList)
	}
	if strings.Contains(ownerList, "offcmd") || strings.Contains(ownerList, "stealth") {
		t.Fatalf("owner list must exclude disabled/hidden commands: %s", ownerList)
	}
	// Deterministic sorted ordering check: help < pang < ping < pint < pong < pung < secretcmd.
	if strings.Index(ownerList, "pang") > strings.Index(ownerList, "ping") ||
		strings.Index(ownerList, "ping") > strings.Index(ownerList, "secretcmd") {
		t.Fatalf("owner list is not deterministically sorted: %s", ownerList)
	}

	// 4. Exact lookup by primary name & alias, including hidden command for authorized owner only.
	detail := runHelp(t, reg, sudoID, ownerID, "help", "p")
	if !strings.Contains(detail, "Command: ping") || !strings.Contains(detail, "Aliases: p") {
		t.Fatalf("alias lookup failed: %s", detail)
	}
	if strings.Contains(detail, "do-not-leak-token") {
		t.Fatalf("detail leaked plugin config: %s", detail)
	}

	hiddenOwner := runHelp(t, reg, ownerID, ownerID, "help", "stealth")
	if !strings.Contains(hiddenOwner, "Command: stealth") {
		t.Fatalf("authorized owner exact lookup for hidden command failed: %s", hiddenOwner)
	}
	hiddenPlain := runHelp(t, reg, plainUserID, ownerID, "help", "stealth")
	if strings.Contains(hiddenPlain, "Command: stealth") {
		t.Fatalf("unauthorized user saw hidden command: %s", hiddenPlain)
	}
}

func TestHelpFuzzyLimitsDisabledAndFailClosedStore(t *testing.T) {
	reg, store := setupHelpTest(t, nil)
	const ownerID int64 = 100
	const plainUserID int64 = 300

	// 1. Fuzzy matching capped at MaxHelpSuggestions (3) and edit distance <= 2.
	// "pxng" is distance 1 from pang, ping, pong, pung (4+ candidates), must cap at 3 deterministic names.
	out := runHelp(t, reg, ownerID, ownerID, "help", "pxng")
	if !strings.Contains(out, "Did you mean: ") {
		t.Fatalf("expected fuzzy suggestions, got: %s", out)
	}
	parts := strings.SplitN(out, "Did you mean: ", 2)
	sugg := strings.Split(strings.TrimSpace(parts[1]), ", ")
	if len(sugg) != MaxHelpSuggestions {
		t.Fatalf("suggestions len = %d (%v), want %d", len(sugg), sugg, MaxHelpSuggestions)
	}
	if sugg[0] != "pang" || sugg[1] != "ping" || sugg[2] != "pong" {
		t.Fatalf("suggestions = %v, want deterministic [pang ping pong]", sugg)
	}

	// 2. Unauthorized user querying "secretcme" (distance 1 from OwnerOnly "secretcmd") must NOT get secretcmd suggested.
	unauthFuzzy := runHelp(t, reg, plainUserID, ownerID, "help", "secretcme")
	if strings.Contains(unauthFuzzy, "secretcmd") {
		t.Fatalf("unauthorized fuzzy lookup leaked OwnerOnly command: %s", unauthFuzzy)
	}

	// 3. Disabled plugin command "offcmd" must not appear in exact lookup or fuzzy suggestions.
	offExact := runHelp(t, reg, ownerID, ownerID, "help", "offcmd")
	if strings.Contains(offExact, "Command: offcmd") {
		t.Fatalf("disabled command shown in exact lookup: %s", offExact)
	}
	offFuzzy := runHelp(t, reg, ownerID, ownerID, "help", "offcme")
	if strings.Contains(offFuzzy, "offcmd") {
		t.Fatalf("disabled command leaked in fuzzy suggestions: %s", offFuzzy)
	}

	// 4. Oversized query (> 64 bytes) rejected cleanly.
	oversized := strings.Repeat("a", MaxHelpQueryBytes+1)
	overOut := runHelp(t, reg, ownerID, ownerID, "help", oversized)
	if !strings.Contains(overOut, "Query too long") {
		t.Fatalf("expected oversized query hint, got: %s", overOut)
	}

	// 5. PolicyStore error fails closed (sudo user loses access to restricted commands).
	_ = store.AddSudoUser(context.Background(), 200, 1)
	_ = store.AddSudoCommand(context.Background(), "ping", 1)
	failReg, _ := setupHelpTest(t, &failingPolicyStore{PolicyStore: store, failCmd: true})
	failOut := runHelp(t, failReg, 200, ownerID, "help", "ping")
	if strings.Contains(failOut, "Command: ping") {
		t.Fatalf("PolicyStore error must fail closed, got: %s", failOut)
	}
}

func TestHelpOutputTruncationAndConcurrentRace(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "help_large.db")
	pools, err := sqlite.OpenPools(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })
	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase2()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	store, err := appstore.NewSQLiteStore(pools)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	reg, err := plugins.NewRegistry(plugins.RegistryConfig{Store: store})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	coreDef, err := NewCorePlugin(reg, store)
	if err != nil {
		t.Fatalf("NewCorePlugin: %v", err)
	}
	if err := reg.Register(coreDef); err != nil {
		t.Fatalf("Register core: %v", err)
	}

	// Register enough commands to exceed MaxHelpOutputBytes (3500).
	cmds := make([]plugins.CommandDef, 0, 60)
	for i := 0; i < 60; i++ {
		name := fmt.Sprintf("cmd%02d", i)
		cmds = append(cmds, plugins.CommandDef{
			Name:        name,
			Description: strings.Repeat("description ", 6),
			Policy:      runtime.CommandPolicy{Name: name, AllowedScopes: runtime.ScopeAll, Public: true},
			Handler:     func(*runtime.CommandContext) error { return nil },
		})
	}
	if err := reg.Register(plugins.PluginDef{
		Name:           "many",
		DefaultEnabled: true,
		Commands:       cmds,
	}); err != nil {
		t.Fatalf("Register many: %v", err)
	}
	if err := reg.Hydrate(ctx); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}

	out := runHelp(t, reg, 1, 1, "help")
	if len(out) > MaxHelpOutputBytes || !strings.HasSuffix(out, truncatedSuffix) {
		t.Fatalf("expected truncated output <= %d bytes, got len=%d", MaxHelpOutputBytes, len(out))
	}

	// Concurrent help reads while toggling plugin enabled state under -race.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				_ = reg.DisablePlugin(ctx, "many")
			} else {
				_ = reg.EnablePlugin(ctx, "many")
			}
			_ = runHelp(t, reg, 1, 1, "help")
			_ = runHelp(t, reg, 1, 1, "help", "cmd01")
		}(i)
	}
	wg.Wait()
}
