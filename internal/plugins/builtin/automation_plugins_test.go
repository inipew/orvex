package builtin

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgmock"

	"github.com/inipew/orvex/internal/plugins"
	"github.com/inipew/orvex/internal/runtime"
	"github.com/inipew/orvex/internal/store/appstore"
	"github.com/inipew/orvex/internal/store/migrations"
	"github.com/inipew/orvex/internal/store/sqlite"
)

type autoTestEnv struct {
	store    *appstore.SQLiteStore
	pools    *sqlite.Pools
	dbPath   string
	reg      *plugins.Registry
	afk      *AFKController
	pmpermit *PMPermitController
}

func setupAutomationTest(t *testing.T) *autoTestEnv {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "auto.db")
	pools, err := sqlite.OpenPools(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })

	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase3()); err != nil {
		t.Fatalf("Migrate Phase3: %v", err)
	}
	store, err := appstore.NewSQLiteStore(pools)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}

	reg, err := plugins.NewRegistry(plugins.RegistryConfig{Store: store})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	afkDef, afkCtrl, err := NewAFKPlugin(reg, store, nil)
	if err != nil {
		t.Fatalf("NewAFKPlugin: %v", err)
	}
	pmDef, pmCtrl, err := NewPMPermitPlugin(reg, store, store, nil)
	if err != nil {
		t.Fatalf("NewPMPermitPlugin: %v", err)
	}
	notesDef, err := NewNotesPlugin(store, nil)
	if err != nil {
		t.Fatalf("NewNotesPlugin: %v", err)
	}
	if err := reg.Register(afkDef); err != nil {
		t.Fatalf("Register afk: %v", err)
	}
	if err := reg.Register(pmDef); err != nil {
		t.Fatalf("Register pmpermit: %v", err)
	}
	if err := reg.Register(notesDef); err != nil {
		t.Fatalf("Register notes: %v", err)
	}
	if err := reg.Hydrate(ctx); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}
	return &autoTestEnv{
		store:    store,
		pools:    pools,
		dbPath:   dbPath,
		reg:      reg,
		afk:      afkCtrl,
		pmpermit: pmCtrl,
	}
}

func execAutoCmd(t *testing.T, reg *plugins.Registry, senderID, selfID int64, peer runtime.PeerKey, raw string) (string, error) {
	t.Helper()
	cmdName := runtime.ExtractCommandName("."+raw, []string{"."})
	res, ok := reg.LookupCommand(cmdName)
	if !ok {
		t.Fatalf("LookupCommand(%q) not found", cmdName)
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
		Peer:      peer,
		Command:   parsed.Command,
		Prefix:    parsed.Prefix,
		Args:      parsed.Args,
		Flags:     parsed.Flags,
		RawText:   "." + raw,
		Responder: resp,
	})
	return resp.last(), err
}

func TestAFKPluginLifecycleCooldownPersistenceAndRace(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	ownerPeer := runtime.PeerKey{Kind: runtime.PeerUser, ID: ownerID}

	// 1. Enable, update reason, disable.
	out, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, "afk grabbing coffee")
	if err != nil || !strings.Contains(out, "AFK enabled: grabbing coffee") {
		t.Fatalf("afk enable = (%q, %v)", out, err)
	}
	out, err = execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, "afk in meeting")
	if err != nil || !strings.Contains(out, "AFK enabled: in meeting") {
		t.Fatalf("afk update = (%q, %v)", out, err)
	}

	// 2. Restart persistence.
	st, err := env.store.GetAFK(ctx, ownerID)
	if err != nil || !st.Enabled || st.Reason != "in meeting" {
		t.Fatalf("persisted AFK = (%+v, %v)", st, err)
	}

	// 3. Incoming PM triggers AFK reply once, then cooldown suppresses repeat.
	resp := &fakeResponder{}
	peer201 := runtime.PeerKey{Kind: runtime.PeerUser, ID: 201}
	if err := env.afk.OnIncomingMessage(ctx, ownerID, peer201, func() (runtime.Responder, error) { return resp, nil }); err != nil {
		t.Fatalf("OnIncomingMessage 1: %v", err)
	}
	if !strings.Contains(resp.last(), "in meeting") {
		t.Fatalf("expected AFK reply, got %q", resp.last())
	}
	if err := env.afk.OnIncomingMessage(ctx, ownerID, peer201, func() (runtime.Responder, error) { return resp, nil }); err != nil {
		t.Fatalf("OnIncomingMessage 2: %v", err)
	}
	if len(resp.replies) != 1 {
		t.Fatalf("expected cooldown to suppress 2nd reply, got %d replies", len(resp.replies))
	}

	// 4. Cooldown map is strictly bounded at MaxAFKCooldownEntries (256).
	for i := int64(1000); i < 1000+MaxAFKCooldownEntries+20; i++ {
		_ = env.afk.OnIncomingMessage(ctx, ownerID, runtime.PeerKey{Kind: runtime.PeerUser, ID: i}, func() (runtime.Responder, error) { return &fakeResponder{}, nil })
	}
	env.afk.mu.Lock()
	cooldownLen := len(env.afk.lastSent)
	env.afk.mu.Unlock()
	if cooldownLen > MaxAFKCooldownEntries {
		t.Fatalf("AFK cooldown map grew to %d > %d", cooldownLen, MaxAFKCooldownEntries)
	}

	// 5. Disable via --off.
	out, err = execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, "afk --off")
	if err != nil || !strings.Contains(out, "AFK disabled") {
		t.Fatalf("afk --off = (%q, %v)", out, err)
	}

	// 6. Concurrent AFK mutations under -race.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				_, _ = env.store.SetAFK(ctx, ownerID, "r", int64(idx+1))
			} else {
				env.afk.OnOwnerActivity(ctx, ownerID)
			}
		}(i)
	}
	wg.Wait()
}

func TestPMPermitAndOrchestratorOrdering(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	const strangerID int64 = 501
	const sudoID int64 = 502
	ownerPeer := runtime.PeerKey{Kind: runtime.PeerUser, ID: ownerID}

	if err := env.store.AddSudoUser(ctx, sudoID, 1); err != nil {
		t.Fatalf("AddSudoUser: %v", err)
	}
	if err := env.store.AddSudoCommand(ctx, "notes", 1); err != nil {
		t.Fatalf("AddSudoCommand: %v", err)
	}

	// Enable both PM Permit and AFK.
	if out, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, "pmpermit on"); err != nil || !strings.Contains(out, "enabled") {
		t.Fatalf("pmpermit on = (%q, %v)", out, err)
	}
	if out, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, "afk away"); err != nil || !strings.Contains(out, "AFK enabled") {
		t.Fatalf("afk away = (%q, %v)", out, err)
	}

	// Wire single ClassAHandler orchestrator with tgmock.
	mock := tgmock.NewRequire(t)
	var sentReplies []string
	// Expect:
	// 1) Stranger msg 1 -> PM Permit Warning 1/3 (NOT AFK reply, NOT command execution)
	// 2) Stranger msg 2 -> PM Permit Warning 2/3
	// 3) Stranger msg 3 -> local blocked (silently suppressed: NO RPC)
	// 4) Sudo msg -> bypasses PM Permit, receives AFK reply
	for i := 0; i < 3; i++ {
		mock.ExpectFunc(func(b bin.Encoder) {
			req, ok := b.(*tg.MessagesSendMessageRequest)
			if !ok {
				t.Fatalf("expected MessagesSendMessageRequest, got %T", b)
			}
			sentReplies = append(sentReplies, req.Message)
		}).ThenResult(&tg.UpdateShortSentMessage{ID: 800 + i, Pts: 1, PtsCount: 1, Date: 100})
	}
	mock.ExpectFunc(func(b bin.Encoder) {
		req, ok := b.(*tg.MessagesEditMessageRequest)
		if !ok {
			t.Fatalf("expected MessagesEditMessageRequest for outgoing .afk, got %T", b)
		}
		sentReplies = append(sentReplies, req.Message)
	}).ThenResult(&tg.Updates{})
	api := tg.NewClient(mock)

	handler, err := NewClassAHandler(ClassAOrchestratorConfig{
		SelfID:   ownerID,
		Prefixes: []string{"."},
		Registry: env.reg,
		API:      api,
		AFK:      env.afk,
		PMPermit: env.pmpermit,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler: %v", err)
	}

	sendMsg := func(fromID int64, text string, out bool) {
		t.Helper()
		w := runtime.WorkItem{
			Class: runtime.ClassA,
			Peer:  runtime.PeerKey{Kind: runtime.PeerUser, ID: fromID},
			Entities: runtime.EntityContext{
				Users: []tg.UserClass{
					&tg.User{ID: fromID, AccessHash: 11},
					&tg.User{ID: ownerID, AccessHash: 22},
				},
			},
			Update: &tg.UpdateNewMessage{
				Message: &tg.Message{
					ID:      1,
					Out:     out,
					PeerID:  &tg.PeerUser{UserID: fromID},
					FromID:  &tg.PeerUser{UserID: fromID},
					Message: text,
				},
			},
		}
		if err := handler(ctx, w); err != nil {
			t.Fatalf("handler(%d, %q): %v", fromID, text, err)
		}
	}

	sendMsg(strangerID, "hi 1", false)
	sendMsg(strangerID, "hi 2", false)
	sendMsg(strangerID, "hi 3", false) // Warning 3/3 -> transitions to local blocked; msg 4 is silent.
	// Wait: Warning 3/3 transitions to blocked; let's check what happens on msg 3 vs msg 4!
	// Let's also send sudo message (or check replies).
	if len(sentReplies) != 2 {
		t.Fatalf("expected 2 PM warning replies before silent block on 3rd, got %d (%v)", len(sentReplies), sentReplies)
	}
	if !strings.Contains(sentReplies[0], "Warning 1/3") || !strings.Contains(sentReplies[1], "Warning 2/3") {
		t.Fatalf("unexpected PM Permit warnings: %v", sentReplies)
	}

	// Stranger is now locally blocked -> 4th message must remain silently suppressed.
	sendMsg(strangerID, "hi 4", false)
	if len(sentReplies) != 2 {
		t.Fatalf("blocked peer must be silently suppressed, got %v", sentReplies)
	}

	// Sudo user bypasses PM Permit and receives AFK reply.
	sendMsg(sudoID, "hey sudo", false)
	if len(sentReplies) != 3 || !strings.Contains(sentReplies[2], "away") {
		t.Fatalf("expected AFK reply for sudo user, got %v", sentReplies)
	}

	// Owner outgoing .afk does NOT auto-clear AFK before running, whereas normal outgoing message DOES auto-clear AFK.
	sendMsg(ownerID, ".afk still busy", true)
	if st, err := env.store.GetAFK(ctx, ownerID); err != nil || !st.Enabled || st.Reason != "still busy" {
		t.Fatalf(".afk outgoing must preserve/update AFK, got (%+v, %v)", st, err)
	}
	sendMsg(ownerID, "i am back", true)
	if st, err := env.store.GetAFK(ctx, ownerID); err != nil || st.Enabled {
		t.Fatalf("normal outgoing message must auto-clear AFK, got (%+v, %v)", st, err)
	}

	// Approve/disapprove aliases (a / da / block).
	if out, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, fmt.Sprintf("a %d", strangerID)); err != nil || !strings.Contains(out, "Approved") {
		t.Fatalf("a alias = (%q, %v)", out, err)
	}
	if out, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, fmt.Sprintf("da %d", strangerID)); err != nil || !strings.Contains(out, "Disapproved") {
		t.Fatalf("da alias = (%q, %v)", out, err)
	}
	if out, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, fmt.Sprintf("block %d", strangerID)); err != nil || !strings.Contains(out, "Locally suppressed") {
		t.Fatalf("block alias = (%q, %v)", out, err)
	}
}

func TestNotesPluginSubcommandAuthAliasesAndConcurrency(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	const sudoID int64 = 200
	const plainID int64 = 300
	ownerPeer := runtime.PeerKey{Kind: runtime.PeerUser, ID: ownerID}
	sudoPeer := runtime.PeerKey{Kind: runtime.PeerUser, ID: sudoID}

	if err := env.store.AddSudoUser(ctx, sudoID, 1); err != nil {
		t.Fatalf("AddSudoUser: %v", err)
	}
	if err := env.store.AddSudoCommand(ctx, "notes", 1); err != nil {
		t.Fatalf("AddSudoCommand: %v", err)
	}

	// 1. Owner addnote, overwrite, get, listnote, remnote.
	if out, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, "addnote greet hello world"); err != nil || !strings.Contains(out, "Saved note: greet") {
		t.Fatalf("addnote = (%q, %v)", out, err)
	}
	if out, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, "notes get GREET"); err != nil || !strings.Contains(out, "hello world") {
		t.Fatalf("notes get = (%q, %v)", out, err)
	}

	// 2. Sudo user can get and listnote, MUST be rejected on add/del/addnote/remnote!
	if out, err := execAutoCmd(t, env.reg, sudoID, ownerID, sudoPeer, "notes get greet"); err != nil || !strings.Contains(out, "hello world") {
		t.Fatalf("sudo notes get = (%q, %v)", out, err)
	}
	if out, err := execAutoCmd(t, env.reg, sudoID, ownerID, sudoPeer, "listnote"); err != nil || !strings.Contains(out, "greet") {
		t.Fatalf("sudo listnote = (%q, %v)", out, err)
	}
	for _, mutCmd := range []string{"notes add x y", "notes del greet", "addnote x y", "remnote greet"} {
		if _, err := execAutoCmd(t, env.reg, sudoID, ownerID, sudoPeer, mutCmd); !errors.Is(err, runtime.ErrUnauthorized) {
			t.Fatalf("sudo %q = %v, want ErrUnauthorized", mutCmd, err)
		}
	}

	// 3. Ordinary user rejected by AuthMW.
	if _, err := execAutoCmd(t, env.reg, plainID, ownerID, ownerPeer, "notes get greet"); !errors.Is(err, runtime.ErrUnauthorized) {
		t.Fatalf("plain user notes get = %v, want ErrUnauthorized", err)
	}

	// 4. Owner deletes note and checks missing note.
	if out, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, "remnote greet"); err != nil || !strings.Contains(out, "Deleted note") {
		t.Fatalf("remnote = (%q, %v)", out, err)
	}
	if out, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, "notes get greet"); err != nil || !strings.Contains(out, "Note not found") {
		t.Fatalf("missing note = (%q, %v)", out, err)
	}

	// 5. Concurrent notes mutations & reads under -race.
	errCh := make(chan error, 24)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errCh <- env.reg.ExecuteCommand(&runtime.CommandContext{
				Ctx:       ctx,
				SelfID:    ownerID,
				SenderID:  ownerID,
				Peer:      ownerPeer,
				Command:   "addnote",
				Args:      []string{fmt.Sprintf("k%d", idx), "body"},
				Responder: &fakeResponder{},
			})
			errCh <- env.reg.ExecuteCommand(&runtime.CommandContext{
				Ctx:       ctx,
				SelfID:    ownerID,
				SenderID:  sudoID,
				Peer:      sudoPeer,
				Command:   "listnote",
				Responder: &fakeResponder{},
			})
		}(i)
	}
	wg.Wait()
	close(errCh)
	for gErr := range errCh {
		if gErr != nil {
			t.Fatalf("concurrent notes ExecuteCommand: %v", gErr)
		}
	}
}
