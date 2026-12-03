package builtin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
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
	env.pmpermit.nowFn = func() time.Time { return time.Unix(3000, 0) }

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
				_, _, _ = env.afk.OnOwnerActivity(ctx, ownerID)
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
	// 3) Stranger msg 3 -> PM Permit Warning 3/3
	// 4) Stranger msg 4 -> local blocked (silently suppressed: NO RPC)
	// 5) Sudo msg -> bypasses PM Permit, receives AFK reply
	for i := 0; i < 5; i++ {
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

	nextMsgID := 0
	sendMsg := func(fromID int64, text string, out bool) {
		t.Helper()
		nextMsgID++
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
					ID:      nextMsgID,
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
	sendMsg(strangerID, "hi 3", false)
	if len(sentReplies) != 3 {
		t.Fatalf("expected 3 PM warning replies before block, got %d (%v)", len(sentReplies), sentReplies)
	}
	if !strings.Contains(sentReplies[0], "Warning 1/3") || !strings.Contains(sentReplies[1], "Warning 2/3") || !strings.Contains(sentReplies[2], "Warning 3/3") {
		t.Fatalf("unexpected PM Permit warnings: %v", sentReplies)
	}

	// 4th message transitions to local blocked and is silently suppressed.
	sendMsg(strangerID, "hi 4", false)
	if len(sentReplies) != 4 || !strings.Contains(sentReplies[3], "Block Notice") {
		t.Fatalf("expected 3 warnings + 1 final block notice, got %v", sentReplies)
	}

	// Sudo user bypasses PM Permit and receives AFK reply.
	sendMsg(sudoID, "hey sudo", false)
	if len(sentReplies) != 5 || !strings.Contains(sentReplies[4], "away") {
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

	// Approve/disapprove aliases (a / da / block) on a clean peer.
	const aliasPeerID int64 = 599
	if out, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, fmt.Sprintf("a %d", aliasPeerID)); err != nil || !strings.Contains(out, "Approved") {
		t.Fatalf("a alias = (%q, %v)", out, err)
	}
	if out, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, fmt.Sprintf("da %d", aliasPeerID)); err != nil || !strings.Contains(out, "Disapproved") {
		t.Fatalf("da alias = (%q, %v)", out, err)
	}
	if out, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, fmt.Sprintf("block %d", aliasPeerID)); err != nil || !strings.Contains(out, "Locally suppressed") {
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

type failingReplyResponder struct {
	fakeResponder
	failNext bool
}

func (f *failingReplyResponder) Reply(ctx context.Context, text string, opts ...runtime.ReplyOption) (int, error) {
	if f.failNext {
		return 0, errors.New("rpc failed")
	}
	return f.fakeResponder.Reply(ctx, text, opts...)
}

func TestAFKReplyToOwnerAndCooldownFailureRetry(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	const strangerID int64 = 505
	groupPeer := runtime.PeerKey{Kind: runtime.PeerChat, ID: 777}

	// 1. F2: Failed responder delivery must NOT consume cooldown, and stale release
	// must not erase a newer generation's cooldown.
	if _, err := env.store.SetAFK(ctx, ownerID, "busy", 1000); err != nil {
		t.Fatalf("SetAFK: %v", err)
	}
	failResp := &failingReplyResponder{failNext: true}
	pmPeer := runtime.PeerKey{Kind: runtime.PeerUser, ID: strangerID}
	if err := env.afk.OnIncomingMessage(ctx, ownerID, pmPeer, func() (runtime.Responder, error) { return failResp, nil }); err == nil {
		t.Fatal("expected error from failing responder")
	}
	failResp.failNext = false
	if err := env.afk.OnIncomingMessage(ctx, ownerID, pmPeer, func() (runtime.Responder, error) { return failResp, nil }); err != nil {
		t.Fatalf("retry after failed delivery: %v", err)
	}
	if len(failResp.replies) != 1 {
		t.Fatalf("expected retry to deliver AFK reply after failure, got %d", len(failResp.replies))
	}
	// Stale releaseCooldown with old generation must not delete committed cooldown.
	env.afk.releaseCooldown(pmPeer, 1)
	if err := env.afk.OnIncomingMessage(ctx, ownerID, pmPeer, func() (runtime.Responder, error) { return failResp, nil }); err != nil {
		t.Fatalf("post-commit cooldown check: %v", err)
	}
	if len(failResp.replies) != 1 {
		t.Fatalf("stale releaseCooldown must not erase active cooldown, got %d replies", len(failResp.replies))
	}

	// 1b. In-flight saturation: when all MaxAFKCooldownEntries are inFlight, new
	// reservation is rejected and map size never exceeds MaxAFKCooldownEntries.
	satEnv := setupAutomationTest(t)
	now := satEnv.afk.nowFn()
	for i := int64(1); i <= MaxAFKCooldownEntries; i++ {
		if _, ok := satEnv.afk.tryBeginCooldown(runtime.PeerKey{Kind: runtime.PeerUser, ID: i}, now); !ok {
			t.Fatalf("expected reservation %d to succeed", i)
		}
	}
	if _, ok := satEnv.afk.tryBeginCooldown(runtime.PeerKey{Kind: runtime.PeerUser, ID: MaxAFKCooldownEntries + 1}, now); ok {
		t.Fatal("expected reservation above MaxAFKCooldownEntries when all entries are inFlight to be rejected")
	}
	satEnv.afk.mu.Lock()
	satLen := len(satEnv.afk.lastSent)
	satEnv.afk.mu.Unlock()
	if satLen != MaxAFKCooldownEntries {
		t.Fatalf("saturated lastSent len = %d, want %d", satLen, MaxAFKCooldownEntries)
	}

	// 2. F1: Group reply-to-owner triggers AFK via NewClassAHandler, while reply
	// to non-owner message or ReplyToPeerID-only does NOT trigger AFK.
	mock := tgmock.NewRequire(t)
	var groupReplies []string
	// Expect:
	// 1) Owner outgoing .afk busy (ID=10) -> MessagesEditMessageRequest
	// 2) Reply to owner msg ID=10 (ReplyFrom unset) -> MessagesSendMessageRequest
	// 3) Reply with ReplyFrom.FromID=ownerID in group 778 -> MessagesSendMessageRequest
	mock.ExpectFunc(func(b bin.Encoder) {
		if _, ok := b.(*tg.MessagesEditMessageRequest); !ok {
			t.Fatalf("expected MessagesEditMessageRequest for outgoing .afk, got %T", b)
		}
	}).ThenResult(&tg.Updates{})
	for i := 0; i < 2; i++ {
		mock.ExpectFunc(func(b bin.Encoder) {
			req, ok := b.(*tg.MessagesSendMessageRequest)
			if !ok {
				t.Fatalf("expected MessagesSendMessageRequest, got %T", b)
			}
			groupReplies = append(groupReplies, req.Message)
		}).ThenResult(&tg.UpdateShortSentMessage{ID: 901 + i, Pts: 1, PtsCount: 1, Date: 100})
	}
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

	// Owner sends outgoing .afk busy (ID=10) through NewClassAHandler -> recorded automatically.
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  groupPeer,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{
				ID:      10,
				Out:     true,
				PeerID:  &tg.PeerChat{ChatID: 777},
				FromID:  &tg.PeerUser{UserID: ownerID},
				Message: ".afk busy",
			},
		},
	}); err != nil {
		t.Fatalf("owner outgoing .afk: %v", err)
	}
	if !env.afk.IsOwnerMessage(groupPeer, 10) {
		t.Fatal("expected NewClassAHandler to record owner message ID=10")
	}

	// Stranger replies to stranger msg ID=20 (ReplyFrom unset) -> MUST NOT trigger AFK.
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  groupPeer,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{
				ID:      49,
				PeerID:  &tg.PeerChat{ChatID: 777},
				FromID:  &tg.PeerUser{UserID: strangerID},
				ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 20},
				Message: "replying to someone else",
			},
		},
	}); err != nil {
		t.Fatalf("reply-to-stranger: %v", err)
	}
	// Reply with ReplyToPeerID=ownerID only (ReplyFrom unset, msg ID=21 unknown) -> MUST NOT trigger AFK.
	hdrPeerOnly := &tg.MessageReplyHeader{ReplyToMsgID: 21}
	hdrPeerOnly.SetReplyToPeerID(&tg.PeerUser{UserID: ownerID})
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  groupPeer,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{
				ID:      491,
				PeerID:  &tg.PeerChat{ChatID: 777},
				FromID:  &tg.PeerUser{UserID: strangerID},
				ReplyTo: hdrPeerOnly,
				Message: "replyToPeerID only",
			},
		},
	}); err != nil {
		t.Fatalf("replyToPeerID-only: %v", err)
	}
	if len(groupReplies) != 0 {
		t.Fatalf("reply to stranger / ReplyToPeerID-only must not trigger AFK, got %v", groupReplies)
	}

	// Stranger replies to owner msg ID=10 (ReplyFrom unset) -> MUST trigger AFK!
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  groupPeer,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{
				ID:      50,
				PeerID:  &tg.PeerChat{ChatID: 777},
				FromID:  &tg.PeerUser{UserID: strangerID},
				ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 10},
				Message: "replying to owner",
			},
		},
	}); err != nil {
		t.Fatalf("reply-to-owner: %v", err)
	}
	if len(groupReplies) != 1 || !strings.Contains(groupReplies[0], "busy") {
		t.Fatalf("expected AFK reply for reply-to-owner, got %v", groupReplies)
	}

	// Reply with explicit ReplyFrom.FromID=ownerID in another group (778) -> MUST trigger AFK!
	hdrFrom := &tg.MessageReplyHeader{ReplyToMsgID: 99}
	hdrFrom.SetReplyFrom(tg.MessageFwdHeader{FromID: &tg.PeerUser{UserID: ownerID}})
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  runtime.PeerKey{Kind: runtime.PeerChat, ID: 778},
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{
				ID:      51,
				PeerID:  &tg.PeerChat{ChatID: 778},
				FromID:  &tg.PeerUser{UserID: strangerID},
				ReplyTo: hdrFrom,
				Message: "replying with ReplyFrom",
			},
		},
	}); err != nil {
		t.Fatalf("reply-with-ReplyFrom: %v", err)
	}
	if len(groupReplies) != 2 || !strings.Contains(groupReplies[1], "busy") {
		t.Fatalf("expected AFK reply for ReplyFrom=owner, got %v", groupReplies)
	}
}

type failingRecordPMStore struct {
	*appstore.SQLiteStore
	err error
}

func (f *failingRecordPMStore) RecordPMWarning(
	ctx context.Context,
	ownerUserID, peerID int64,
	msgID, maxWarns int,
	nowUnix int64,
	ttl time.Duration,
) (appstore.PMPeerState, bool, error) {
	return appstore.PMPeerState{}, false, f.err
}

func TestPMPermitReplayRPCDeliveryAndFailureIdempotency(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	if err := env.store.SetPMConfig(ctx, ownerID, true, 3, "Please wait for approval.", 1000); err != nil {
		t.Fatalf("SetPMConfig: %v", err)
	}

	// 1. Successful RPC delivery: replaying the same msgID suppresses duplicate Reply RPC.
	const peer1 int64 = 301
	peerKey1 := runtime.PeerKey{Kind: runtime.PeerUser, ID: peer1}
	resp1 := &failingReplyResponder{}
	allowed, err := env.pmpermit.CheckIncomingPM(ctx, ownerID, peer1, 10, false, peerKey1, func() (runtime.Responder, error) {
		return resp1, nil
	})
	if err != nil || allowed {
		t.Fatalf("initial warn = (%v, %v), want (false, nil)", allowed, err)
	}
	if len(resp1.replies) != 1 {
		t.Fatalf("expected 1 warning reply, got %d", len(resp1.replies))
	}
	allowed, err = env.pmpermit.CheckIncomingPM(ctx, ownerID, peer1, 10, false, peerKey1, func() (runtime.Responder, error) {
		return resp1, nil
	})
	if err != nil || allowed {
		t.Fatalf("replay after delivered warn = (%v, %v), want (false, nil)", allowed, err)
	}
	if len(resp1.replies) != 1 {
		t.Fatalf("replay must suppress duplicate Reply RPC, got %d replies", len(resp1.replies))
	}
	st1, found, err := env.store.GetPMPeer(ctx, ownerID, peer1, 1001)
	if err != nil || !found || st1.WarnCount != 1 || !st1.LastWarnSent {
		t.Fatalf("peer1 state = (%+v, %v, %v), want warn_count=1 LastWarnSent=true", st1, found, err)
	}

	// 2. Failed RPC delivery: 1st call returns RPC error (warn_count=1, LastWarnSent=false);
	// replay delivers warning without incrementing warn_count; 3rd replay suppresses duplicate RPC.
	const peer2 int64 = 302
	peerKey2 := runtime.PeerKey{Kind: runtime.PeerUser, ID: peer2}
	resp2 := &failingReplyResponder{failNext: true}
	allowed, err = env.pmpermit.CheckIncomingPM(ctx, ownerID, peer2, 11, false, peerKey2, func() (runtime.Responder, error) {
		return resp2, nil
	})
	if err == nil || allowed {
		t.Fatalf("failed RPC warn = (%v, %v), want (false, rpc error)", allowed, err)
	}
	if len(resp2.replies) != 0 {
		t.Fatalf("expected 0 delivered replies on RPC failure, got %d", len(resp2.replies))
	}
	st2, found, err := env.store.GetPMPeer(ctx, ownerID, peer2, 1002)
	if err != nil || !found || st2.WarnCount != 1 || st2.LastWarnSent {
		t.Fatalf("peer2 state after RPC failure = (%+v, %v, %v), want warn_count=1 LastWarnSent=false", st2, found, err)
	}

	resp2.failNext = false
	allowed, err = env.pmpermit.CheckIncomingPM(ctx, ownerID, peer2, 11, false, peerKey2, func() (runtime.Responder, error) {
		return resp2, nil
	})
	if err != nil || allowed {
		t.Fatalf("replay after failed RPC = (%v, %v), want (false, nil)", allowed, err)
	}
	if len(resp2.replies) != 1 {
		t.Fatalf("expected replay to deliver missed warning once, got %d replies", len(resp2.replies))
	}
	st2, found, err = env.store.GetPMPeer(ctx, ownerID, peer2, 1003)
	if err != nil || !found || st2.WarnCount != 1 || !st2.LastWarnSent {
		t.Fatalf("peer2 state after replay delivery = (%+v, %v, %v), want warn_count=1 LastWarnSent=true", st2, found, err)
	}

	allowed, err = env.pmpermit.CheckIncomingPM(ctx, ownerID, peer2, 11, false, peerKey2, func() (runtime.Responder, error) {
		return resp2, nil
	})
	if err != nil || allowed {
		t.Fatalf("3rd replay after delivery = (%v, %v), want (false, nil)", allowed, err)
	}
	if len(resp2.replies) != 1 {
		t.Fatalf("3rd replay must suppress duplicate RPC, got %d replies", len(resp2.replies))
	}

	// 3. Persistence failure in RecordPMWarning returns distinguishable error.
	persistErr := errors.New("sqlite busy")
	_, failCtrl, err := NewPMPermitPlugin(env.reg, &failingRecordPMStore{SQLiteStore: env.store, err: persistErr}, env.store, nil)
	if err != nil {
		t.Fatalf("NewPMPermitPlugin: %v", err)
	}
	allowed, err = failCtrl.CheckIncomingPM(ctx, ownerID, 303, 12, false, runtime.PeerKey{Kind: runtime.PeerUser, ID: 303}, func() (runtime.Responder, error) {
		return &failingReplyResponder{}, nil
	})
	if !errors.Is(err, persistErr) || allowed {
		t.Fatalf("persistence error = (%v, %v), want (false, %v)", allowed, err, persistErr)
	}

	// 4. Persistence failure in MarkPMWarningSent after successful RPC must NOT be swallowed:
	// CheckIncomingPM returns the error, leaves LastWarnSent=false, and replay does not increment warn_count.
	markErr := errors.New("mark sent failed")
	const peer4 int64 = 304
	peerKey4 := runtime.PeerKey{Kind: runtime.PeerUser, ID: peer4}
	resp4 := &failingReplyResponder{}
	markFailCtrl := &PMPermitController{
		reg:         env.reg,
		store:       &failingMarkSentStore{SQLiteStore: env.store, err: markErr},
		policyStore: env.store,
		nowFn:       time.Now,
	}
	allowed, err = markFailCtrl.CheckIncomingPM(ctx, ownerID, peer4, 13, false, peerKey4, func() (runtime.Responder, error) {
		return resp4, nil
	})
	if !errors.Is(err, markErr) || allowed {
		t.Fatalf("MarkPMWarningSent failure = (%v, %v), want (false, %v)", allowed, err, markErr)
	}
	if len(resp4.replies) != 1 {
		t.Fatalf("expected 1 RPC reply before MarkPMWarningSent failure, got %d", len(resp4.replies))
	}
	st4, found, err := env.store.GetPMPeer(ctx, ownerID, peer4, 1004)
	if err != nil || !found || st4.WarnCount != 1 || st4.LastWarnSent {
		t.Fatalf("peer4 state after MarkPMWarningSent failure = (%+v, %v, %v), want warn_count=1 LastWarnSent=false", st4, found, err)
	}
	// Subsequent replay when DB recovers does not increment warn_count and persists LastWarnSent=true.
	allowed, err = env.pmpermit.CheckIncomingPM(ctx, ownerID, peer4, 13, false, peerKey4, func() (runtime.Responder, error) {
		return resp4, nil
	})
	if err != nil || allowed {
		t.Fatalf("replay after MarkPMWarningSent recovery = (%v, %v), want (false, nil)", allowed, err)
	}
	st4, found, err = env.store.GetPMPeer(ctx, ownerID, peer4, 1005)
	if err != nil || !found || st4.WarnCount != 1 || !st4.LastWarnSent {
		t.Fatalf("peer4 state after recovery replay = (%+v, %v, %v), want warn_count=1 LastWarnSent=true", st4, found, err)
	}

	// 5. getResponder() returning (nil, nil) must return an explicit error and leave LastWarnSent=false
	// so replay can deliver the warning without incrementing warn_count.
	const peer5 int64 = 305
	peerKey5 := runtime.PeerKey{Kind: runtime.PeerUser, ID: peer5}
	allowed, err = env.pmpermit.CheckIncomingPM(ctx, ownerID, peer5, 14, false, peerKey5, func() (runtime.Responder, error) {
		return nil, nil
	})
	if err == nil || allowed {
		t.Fatalf("nil responder = (%v, %v), want (false, non-nil error)", allowed, err)
	}
	st5, found, err := env.store.GetPMPeer(ctx, ownerID, peer5, 1006)
	if err != nil || !found || st5.WarnCount != 1 || st5.LastWarnSent {
		t.Fatalf("peer5 state after nil responder = (%+v, %v, %v), want warn_count=1 LastWarnSent=false", st5, found, err)
	}
	resp5 := &failingReplyResponder{}
	allowed, err = env.pmpermit.CheckIncomingPM(ctx, ownerID, peer5, 14, false, peerKey5, func() (runtime.Responder, error) {
		return resp5, nil
	})
	if err != nil || allowed {
		t.Fatalf("replay with valid responder = (%v, %v), want (false, nil)", allowed, err)
	}
	if len(resp5.replies) != 1 {
		t.Fatalf("expected 1 warning reply on replay after nil responder, got %d", len(resp5.replies))
	}
	st5, found, err = env.store.GetPMPeer(ctx, ownerID, peer5, 1007)
	if err != nil || !found || st5.WarnCount != 1 || !st5.LastWarnSent {
		t.Fatalf("peer5 state after replay = (%+v, %v, %v), want warn_count=1 LastWarnSent=true", st5, found, err)
	}
}

type failingMarkSentStore struct {
	*appstore.SQLiteStore
	err error
}

func (f *failingMarkSentStore) MarkPMWarningSent(ctx context.Context, ownerUserID, peerID int64, msgID int, nowUnix int64) error {
	return f.err
}

func TestOrchestratorSupergroupChannelMessageAndAFK(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	const channelID int64 = 9001

	mock := tgmock.NewRequire(t)
	// Expect edits for .ping and .afk in supergroup, plus reply for stranger mention while AFK.
	var calls int
	mock.ExpectFunc(func(b bin.Encoder) {
		calls++
	}).ThenResult(&tg.Updates{})
	mock.ExpectFunc(func(b bin.Encoder) {
		calls++
	}).ThenResult(&tg.Updates{})
	mock.ExpectFunc(func(b bin.Encoder) {
		calls++
	}).ThenResult(&tg.Updates{})

	handler, err := NewClassAHandler(ClassAOrchestratorConfig{
		SelfID:   ownerID,
		Prefixes: []string{"."},
		Registry: env.reg,
		API:      tg.NewClient(mock),
		AFK:      env.afk,
		PMPermit: env.pmpermit,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler: %v", err)
	}

	channelPeer := runtime.PeerKey{Kind: runtime.PeerChannel, ID: channelID}
	entities := runtime.EntityContext{
		Chats: []tg.ChatClass{
			&tg.Channel{ID: channelID, AccessHash: 555, Megagroup: true, Title: "Test Supergroup"},
		},
	}

	// 1. Owner command in supergroup (UpdateNewChannelMessage) must execute.
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     channelPeer,
		Entities: entities,
		Update: &tg.UpdateNewChannelMessage{
			Message: &tg.Message{
				ID:      10,
				Out:     true,
				PeerID:  &tg.PeerChannel{ChannelID: channelID},
				FromID:  &tg.PeerUser{UserID: ownerID},
				Message: ".notes add sg hello",
			},
		},
	}); err != nil {
		t.Fatalf("supergroup .notes: %v", err)
	}

	// 2. Enable AFK via .afk in supergroup and receive a mention -> must trigger AFK reply.
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     channelPeer,
		Entities: entities,
		Update: &tg.UpdateNewChannelMessage{
			Message: &tg.Message{
				ID:      11,
				Out:     true,
				PeerID:  &tg.PeerChannel{ChannelID: channelID},
				FromID:  &tg.PeerUser{UserID: ownerID},
				Message: ".afk away in supergroup",
			},
		},
	}); err != nil {
		t.Fatalf("supergroup .afk: %v", err)
	}
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     channelPeer,
		Entities: entities,
		Update: &tg.UpdateNewChannelMessage{
			Message: &tg.Message{
				ID:        12,
				PeerID:    &tg.PeerChannel{ChannelID: channelID},
				FromID:    &tg.PeerUser{UserID: 777},
				Mentioned: true,
				Message:   "hello owner",
			},
		},
	}); err != nil {
		t.Fatalf("supergroup AFK mention: %v", err)
	}

	if calls != 3 {
		t.Fatalf("RPC calls = %d, want 3", calls)
	}
}

func TestPMPermitAutoApproveResetListAndSuppressionUX(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	const peerA int64 = 201
	const peerB int64 = 202

	mock := tgmock.NewRequire(t)
	// Expect edits for: .pmpermit on, .pmpermit status, .pmpermit list, .pmpermit reset, .pmpermit autoapprove off,
	// plus 1 reply for peerB warning when autoapprove is off.
	var rpcCalls int
	for i := 0; i < 6; i++ {
		mock.ExpectFunc(func(bin.Encoder) { rpcCalls++ }).ThenResult(&tg.Updates{})
	}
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

	execOwnerCmd := func(peer runtime.PeerKey, msgID int, text string) {
		t.Helper()
		if err := handler(ctx, runtime.WorkItem{
			Class: runtime.ClassA,
			Peer:  peer,
			Entities: runtime.EntityContext{
				Users: []tg.UserClass{&tg.User{ID: peer.ID, AccessHash: 111}},
			},
			Update: &tg.UpdateNewMessage{
				Message: &tg.Message{
					ID:      msgID,
					Out:     true,
					PeerID:  &tg.PeerUser{UserID: peer.ID},
					FromID:  &tg.PeerUser{UserID: ownerID},
					Message: text,
				},
			},
		}); err != nil {
			t.Fatalf("execOwnerCmd(%q): %v", text, err)
		}
	}

	ownerPeer := runtime.PeerKey{Kind: runtime.PeerUser, ID: ownerID}
	peerAKey := runtime.PeerKey{Kind: runtime.PeerUser, ID: peerA}
	peerBKey := runtime.PeerKey{Kind: runtime.PeerUser, ID: peerB}

	// 1. Enable PMPermit (autoapprove=on by default).
	execOwnerCmd(ownerPeer, 1, ".pmpermit on")

	// 2. Suppress peerA locally first, then owner sends an outgoing PM to peerA -> auto-approves & clears suppression.
	if err := env.store.SetPMPeerStatus(ctx, ownerID, peerA, appstore.PMStatusBlocked, 1000, 0); err != nil {
		t.Fatalf("SetPMPeerStatus(blocked): %v", err)
	}
	execOwnerCmd(peerAKey, 2, "hey peerA")

	stA, found, err := env.store.GetPMPeer(ctx, ownerID, peerA, 1001)
	if err != nil || !found || stA.Status != appstore.PMStatusBlocked || stA.WarnCount != 0 {
		t.Fatalf("peerA after outgoing owner PM = (%+v, %v, %v), want blocked warns=0", stA, found, err)
	}
	// Replay outgoing update is idempotent.
	execOwnerCmd(peerAKey, 2, "hey peerA")

	// Incoming PM from peerA now proceeds without warning.
	allowed, err := env.pmpermit.CheckIncomingPM(ctx, ownerID, peerA, 3, false, peerAKey, func() (runtime.Responder, error) {
		t.Fatal("approved peer must not trigger responder")
		return nil, nil
	})
	if err != nil || allowed {
		t.Fatalf("CheckIncomingPM(peerA) = (%v, %v), want (false, nil)", allowed, err)
	}

	// 3. Non-private peers and self-chat must never auto-approve.
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  runtime.PeerKey{Kind: runtime.PeerChat, ID: 888},
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 4, Out: true, PeerID: &tg.PeerChat{ChatID: 888}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "hi group"},
		},
	}); err != nil {
		t.Fatalf("group outgoing: %v", err)
	}
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  runtime.PeerKey{Kind: runtime.PeerChannel, ID: 889},
		Update: &tg.UpdateNewChannelMessage{
			Message: &tg.Message{ID: 5, Out: true, PeerID: &tg.PeerChannel{ChannelID: 889}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "hi channel"},
		},
	}); err != nil {
		t.Fatalf("channel outgoing: %v", err)
	}
	execOwnerCmd(ownerPeer, 6, "note to self")
	if _, foundSelf, err := env.store.GetPMPeer(ctx, ownerID, ownerID, 1002); err == nil && foundSelf {
		t.Fatal("self-chat must not create pmpermit peer row")
	}
	if _, foundGroup, err := env.store.GetPMPeer(ctx, ownerID, 888, 1002); err == nil && foundGroup {
		t.Fatal("PeerChat must not create pmpermit peer row")
	}

	// 4. Status, list, reset, and suppressed UX wording.
	if out, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, fmt.Sprintf("pmpermit block %d", peerB)); err != nil || !strings.Contains(out, "local suppression") {
		t.Fatalf("block output = (%q, %v), want local suppression wording", out, err)
	}
	execOwnerCmd(ownerPeer, 7, fmt.Sprintf(".pmpermit status %d", peerB))
	execOwnerCmd(ownerPeer, 8, ".pmpermit list")
	execOwnerCmd(ownerPeer, 9, fmt.Sprintf(".pmpermit reset %d", peerB))

	stB, foundB, err := env.store.GetPMPeer(ctx, ownerID, peerB, 1003)
	if err != nil || !foundB || stB.Status != appstore.PMStatusPending || stB.WarnCount != 0 {
		t.Fatalf("peerB after reset = (%+v, %v, %v), want pending warns=0", stB, foundB, err)
	}

	// 5. Disable autoapprove: outgoing PM to peerB does NOT approve peerB; incoming PM triggers warning.
	execOwnerCmd(ownerPeer, 10, ".pmpermit autoapprove off")
	execOwnerCmd(peerBKey, 11, "outgoing while autoapprove off")
	stB, foundB, err = env.store.GetPMPeer(ctx, ownerID, peerB, 1004)
	if err != nil || !foundB || stB.Status != appstore.PMStatusPending {
		t.Fatalf("peerB while autoapprove off = (%+v, %v, %v), want still pending", stB, foundB, err)
	}
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  peerBKey,
		Entities: runtime.EntityContext{
			Users: []tg.UserClass{&tg.User{ID: peerB, AccessHash: 222}},
		},
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 12, Out: false, PeerID: &tg.PeerUser{UserID: peerB}, FromID: &tg.PeerUser{UserID: peerB}, Message: "ping"},
		},
	}); err != nil {
		t.Fatalf("incoming peerB: %v", err)
	}

	if rpcCalls != 6 {
		t.Fatalf("rpcCalls = %d, want 6", rpcCalls)
	}
}

func TestAFKNotifyOnReturnAndSilentAutoClear(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100

	mock := tgmock.NewRequire(t)
	var rpcCalls int
	// Expect: .afk, .afk notify on, .afk (2nd time), and 1 return notification in PeerUser.
	for i := 0; i < 4; i++ {
		mock.ExpectFunc(func(bin.Encoder) { rpcCalls++ }).ThenResult(&tg.Updates{})
	}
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

	pmPeer := runtime.PeerKey{Kind: runtime.PeerUser, ID: 555}
	channelPeer := runtime.PeerKey{Kind: runtime.PeerChannel, ID: 777}
	entities := runtime.EntityContext{
		Users: []tg.UserClass{&tg.User{ID: 555, AccessHash: 333}},
		Chats: []tg.ChatClass{&tg.Channel{ID: 777, AccessHash: 444, Megagroup: true}},
	}

	// 1. Default notify is off: outgoing message clears AFK silently.
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA, Peer: pmPeer, Entities: entities,
		Update: &tg.UpdateNewMessage{Message: &tg.Message{ID: 1, Out: true, PeerID: &tg.PeerUser{UserID: 555}, FromID: &tg.PeerUser{UserID: ownerID}, Message: ".afk brb"}},
	}); err != nil {
		t.Fatalf(".afk brb: %v", err)
	}
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA, Peer: pmPeer, Entities: entities,
		Update: &tg.UpdateNewMessage{Message: &tg.Message{ID: 2, Out: true, PeerID: &tg.PeerUser{UserID: 555}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "back silently"}},
	}); err != nil {
		t.Fatalf("silent return: %v", err)
	}

	// 2. Enable notify on: PeerChannel clears silently (no notify); PeerUser emits exactly 1 notify per transition.
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA, Peer: pmPeer, Entities: entities,
		Update: &tg.UpdateNewMessage{Message: &tg.Message{ID: 3, Out: true, PeerID: &tg.PeerUser{UserID: 555}, FromID: &tg.PeerUser{UserID: ownerID}, Message: ".afk notify on"}},
	}); err != nil {
		t.Fatalf(".afk notify on: %v", err)
	}
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA, Peer: pmPeer, Entities: entities,
		Update: &tg.UpdateNewMessage{Message: &tg.Message{ID: 4, Out: true, PeerID: &tg.PeerUser{UserID: 555}, FromID: &tg.PeerUser{UserID: ownerID}, Message: ".afk lunch"}},
	}); err != nil {
		t.Fatalf(".afk lunch: %v", err)
	}
	// Outgoing message in PeerUser clears AFK and emits 1 notification; replay must NOT emit a second one.
	for i := 0; i < 2; i++ {
		if err := handler(ctx, runtime.WorkItem{
			Class: runtime.ClassA, Peer: pmPeer, Entities: entities,
			Update: &tg.UpdateNewMessage{Message: &tg.Message{ID: 5, Out: true, PeerID: &tg.PeerUser{UserID: 555}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "back with notify"}},
		}); err != nil {
			t.Fatalf("return with notify #%d: %v", i, err)
		}
	}

	// 3. Channel outgoing post clears AFK without sending any notification.
	if _, err := env.store.SetAFK(ctx, ownerID, "away again", 2000); err != nil {
		t.Fatalf("SetAFK: %v", err)
	}
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA, Peer: channelPeer, Entities: entities,
		Update: &tg.UpdateNewChannelMessage{Message: &tg.Message{ID: 6, Out: true, PeerID: &tg.PeerChannel{ChannelID: 777}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "channel post"}},
	}); err != nil {
		t.Fatalf("channel clear: %v", err)
	}
	st, err := env.store.GetAFK(ctx, ownerID)
	if err != nil || st.Enabled {
		t.Fatalf("expected AFK disabled after channel post, got %+v (err=%v)", st, err)
	}

	if rpcCalls != 4 {
		t.Fatalf("rpcCalls = %d, want 4", rpcCalls)
	}

	// 4. Failed SendReturnNotification never restores AFK.
	if _, err := env.store.SetAFK(ctx, ownerID, "away3", 2001); err != nil {
		t.Fatalf("SetAFK: %v", err)
	}
	cleared, notify, err := env.afk.OnOwnerActivity(ctx, ownerID)
	if err != nil || !cleared || !notify {
		t.Fatalf("OnOwnerActivity = (%v, %v, %v), want (true, true, nil)", cleared, notify, err)
	}
	env.afk.SendReturnNotification(ctx, pmPeer, func() (runtime.Responder, error) {
		return &failingReplyResponder{failNext: true}, nil
	})
	st, err = env.store.GetAFK(ctx, ownerID)
	if err != nil || st.Enabled {
		t.Fatalf("failed SendReturnNotification must not restore AFK, got %+v (err=%v)", st, err)
	}
}

func TestPMPermitPaginationAndCapReachedNonFatal(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	ownerPeer := runtime.PeerKey{Kind: runtime.PeerUser, ID: ownerID}
	env.pmpermit.nowFn = func() time.Time { return time.Unix(3000, 0) }

	if err := env.store.SetPMConfig(ctx, ownerID, true, 3, "wait", 1000); err != nil {
		t.Fatalf("SetPMConfig: %v", err)
	}

	// 1. Seed 55 peers and verify .pmpermit list pagination (page 1 = 50 + next hint, page 2 = 5).
	for i := 0; i < 55; i++ {
		if err := env.store.SetPMPeerStatus(ctx, ownerID, int64(2000+i), appstore.PMStatusApproved, int64(1000+i), time.Hour); err != nil {
			t.Fatalf("SetPMPeerStatus(%d): %v", i, err)
		}
	}
	out1, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, "pmpermit list")
	if err != nil || !strings.Contains(out1, "page 1, showing 50") || !strings.Contains(out1, ".pmpermit list 2") {
		t.Fatalf("list page 1 = (%q, %v)", out1, err)
	}
	out2, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, "pmpermit list 2")
	if err != nil || !strings.Contains(out2, "page 2, showing 5") || strings.Contains(out2, ".pmpermit list 3") {
		t.Fatalf("list page 2 = (%q, %v)", out2, err)
	}
	for _, badPage := range []string{"0", "21", "9223372036854775807"} {
		outBad, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, "pmpermit list "+badPage)
		if err != nil || !strings.Contains(outBad, "page 1-20") || strings.Contains(outBad, "Tracked PM peers") {
			t.Fatalf("list page %s = (%q, %v), want page 1-20 usage", badPage, outBad, err)
		}
	}

	// 2. Fill up to MaxPMPeerEntriesPerOwner (1000), including a suppressed peer.
	if err := env.store.SetPMPeerStatus(ctx, ownerID, 9000, appstore.PMStatusBlocked, 2000, 0); err != nil {
		t.Fatalf("SetPMPeerStatus(suppressed): %v", err)
	}
	for i := 56; i < appstore.MaxPMPeerEntriesPerOwner; i++ {
		if err := env.store.SetPMPeerStatus(ctx, ownerID, int64(2000+i), appstore.PMStatusApproved, int64(2000+i), time.Hour); err != nil {
			t.Fatalf("SetPMPeerStatus(%d): %v", i, err)
		}
	}

	// Outgoing PM to peer 99999 when cap=1000 is nonfatal (returns nil), does NOT evict 9000,
	// does NOT approve 99999, and 99999 still hits normal incoming PMPermit warning.
	const overflowPeer int64 = 99999
	overflowKey := runtime.PeerKey{Kind: runtime.PeerUser, ID: overflowPeer}
	if err := env.pmpermit.OnOutgoingPM(ctx, ownerID, overflowKey); err != nil {
		t.Fatalf("OnOutgoingPM at cap = %v, want nil (nonfatal)", err)
	}
	if stSup, ok, err := env.store.GetPMPeer(ctx, ownerID, 9000, 3000); err != nil || !ok || stSup.Status != appstore.PMStatusBlocked {
		t.Fatalf("suppressed peer 9000 must not be evicted: (%+v, %v, %v)", stSup, ok, err)
	}
	if _, ok, err := env.store.GetPMPeer(ctx, ownerID, overflowPeer, 3000); err != nil || ok {
		t.Fatalf("overflow peer must not be approved: (ok=%v, err=%v)", ok, err)
	}
	respOverflow := &failingReplyResponder{}
	allowed, err := env.pmpermit.CheckIncomingPM(ctx, ownerID, overflowPeer, 500, false, overflowKey, func() (runtime.Responder, error) {
		return respOverflow, nil
	})
	if err != nil || allowed {
		t.Fatalf("CheckIncomingPM(overflow) = (%v, %v), want (false, nil) fail-closed local suppression", allowed, err)
	}
	if len(respOverflow.replies) != 0 {
		t.Fatalf("overflow peer must not receive unrecorded warning, got %d replies", len(respOverflow.replies))
	}
}

type failingAFKStore struct {
	AFKStore
	clearErr error
}

func (f *failingAFKStore) ClearAFKWithNotify(context.Context, int64, int64) (bool, bool, error) {
	return false, false, f.clearErr
}

func TestAFKPeerChatNotifyAndClearStorageErrorPropagated(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100

	// 1. PeerChat outgoing owner message with notify on sends 1 return notification.
	if err := env.store.SetAFKNotify(ctx, ownerID, true, 1000); err != nil {
		t.Fatalf("SetAFKNotify: %v", err)
	}
	if _, err := env.store.SetAFK(ctx, ownerID, "away", 1001); err != nil {
		t.Fatalf("SetAFK: %v", err)
	}
	mock := tgmock.NewRequire(t)
	var chatNotifies int
	mock.ExpectFunc(func(bin.Encoder) { chatNotifies++ }).ThenResult(&tg.Updates{})

	handler, err := NewClassAHandler(ClassAOrchestratorConfig{
		SelfID:   ownerID,
		Prefixes: []string{"."},
		Registry: env.reg,
		API:      tg.NewClient(mock),
		AFK:      env.afk,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler: %v", err)
	}
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  runtime.PeerKey{Kind: runtime.PeerChat, ID: 444},
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 1, Out: true, PeerID: &tg.PeerChat{ChatID: 444}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "back in group"},
		},
	}); err != nil {
		t.Fatalf("PeerChat return notify: %v", err)
	}
	if chatNotifies != 1 {
		t.Fatalf("chatNotifies = %d, want 1", chatNotifies)
	}

	// 2. ClearAFKWithNotify storage failure propagates through ClassAHandler (update NOT acked).
	dbErr := errors.New("sqlite disk full")
	_, failAFK, err := NewAFKPlugin(env.reg, &failingAFKStore{AFKStore: env.store, clearErr: dbErr}, nil)
	if err != nil {
		t.Fatalf("NewAFKPlugin: %v", err)
	}
	failHandler, err := NewClassAHandler(ClassAOrchestratorConfig{
		SelfID:   ownerID,
		Prefixes: []string{"."},
		Registry: env.reg,
		API:      tg.NewClient(tgmock.NewRequire(t)),
		AFK:      failAFK,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler(fail): %v", err)
	}
	err = failHandler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  runtime.PeerKey{Kind: runtime.PeerUser, ID: 555},
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 2, Out: true, PeerID: &tg.PeerUser{UserID: 555}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "hello"},
		},
	})
	if !errors.Is(err, dbErr) {
		t.Fatalf("ClassAHandler on ClearAFKWithNotify failure = %v, want %v", err, dbErr)
	}
}

func TestPMPermitBotSentProvenanceAndManualOwnerReply(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	st := env.store

	const ownerID int64 = 100
	const peerBID int64 = 2001
	const peerCID int64 = 2002

	if err := st.SetPMConfig(ctx, ownerID, true, 3, "Please wait for approval.", 1000); err != nil {
		t.Fatalf("SetPMConfig: %v", err)
	}

	var sendCount int
	mock := tgmock.NewRequire(t)
	mock.ExpectFunc(func(bin.Encoder) { sendCount++ }).ThenResult(&tg.UpdateShortSentMessage{ID: 5001, Out: true})
	mock.ExpectFunc(func(bin.Encoder) { sendCount++ }).ThenResult(&tg.UpdateShortSentMessage{ID: 5002, Out: true})
	mock.ExpectFunc(func(bin.Encoder) { sendCount++ }).ThenResult(&tg.UpdateShortSentMessage{ID: 5003, Out: true})

	handler, err := NewClassAHandler(ClassAOrchestratorConfig{
		SelfID:   ownerID,
		Prefixes: []string{"."},
		Registry: env.reg,
		API:      tg.NewClient(mock),
		PMPermit: env.pmpermit,
		AFK:      env.afk,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler: %v", err)
	}

	peerB := runtime.PeerKey{Kind: runtime.PeerUser, ID: peerBID}
	peerC := runtime.PeerKey{Kind: runtime.PeerUser, ID: peerCID}

	entities := runtime.EntityContext{
		Users: []tg.UserClass{
			&tg.User{ID: peerBID, AccessHash: 1},
			&tg.User{ID: peerCID, AccessHash: 2},
		},
	}

	// 1. B sends incoming PM -> ORVEX sends warning (ID 5001) and records provenance.
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     peerB,
		Entities: entities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 1, Out: false, PeerID: &tg.PeerUser{UserID: peerBID}, FromID: &tg.PeerUser{UserID: peerBID}, Message: "hi"},
		},
	}); err != nil {
		t.Fatalf("incoming PM 1: %v", err)
	}
	if sendCount != 1 {
		t.Fatalf("sendCount after incoming PM 1 = %d, want 1", sendCount)
	}

	// 2. ORVEX's own warning Out=true update (ID 5001) and its replay do NOT auto-approve B.
	for _, attempt := range []string{"initial", "replay"} {
		if err := handler(ctx, runtime.WorkItem{
			Class: runtime.ClassA,
			Peer:  peerB,
			Update: &tg.UpdateNewMessage{
				Message: &tg.Message{ID: 5001, Out: true, PeerID: &tg.PeerUser{UserID: peerBID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "warning"},
			},
		}); err != nil {
			t.Fatalf("bot-sent Out=true (%s): %v", attempt, err)
		}
	}
	recB, ok, err := st.GetPMPeer(ctx, ownerID, peerBID, 1001)
	if err != nil || !ok {
		t.Fatalf("GetPMPeer(B) = (%+v, %v, %v)", recB, ok, err)
	}
	if recB.Status != appstore.PMStatusPending || recB.WarnCount != 1 {
		t.Fatalf("peer B after bot-sent Out=true = (%s, warns=%d), want (pending, 1)", recB.Status, recB.WarnCount)
	}

	// 3. B sends 2nd incoming PM -> still treated as unapproved and warned again.
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     peerB,
		Entities: entities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 2, Out: false, PeerID: &tg.PeerUser{UserID: peerBID}, FromID: &tg.PeerUser{UserID: peerBID}, Message: "hi again"},
		},
	}); err != nil {
		t.Fatalf("incoming PM 2: %v", err)
	}
	if sendCount != 2 {
		t.Fatalf("sendCount after incoming PM 2 = %d, want 2", sendCount)
	}
	recB, _, err = st.GetPMPeer(ctx, ownerID, peerBID, 1002)
	if err != nil {
		t.Fatalf("GetPMPeer(B) after PM 2: %v", err)
	}
	if recB.Status != appstore.PMStatusPending || recB.WarnCount != 2 {
		t.Fatalf("peer B after PM 2 = (%s, warns=%d), want (pending, 2)", recB.Status, recB.WarnCount)
	}

	// 4. Manual owner outgoing PM (ID 9001, not sent via TGResponder) DOES auto-approve B.
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  peerB,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 9001, Out: true, PeerID: &tg.PeerUser{UserID: peerBID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "manual reply"},
		},
	}); err != nil {
		t.Fatalf("manual owner Out=true: %v", err)
	}
	recB, _, err = st.GetPMPeer(ctx, ownerID, peerBID, 1003)
	if err != nil {
		t.Fatalf("GetPMPeer(B) after manual reply: %v", err)
	}
	if recB.Status != appstore.PMStatusApproved {
		t.Fatalf("peer B status after manual owner reply = %s, want %s", recB.Status, appstore.PMStatusApproved)
	}

	// 5. ORVEX AFK + warning replies sent to unapproved peer C do NOT auto-approve C.
	if err := st.SetAFKNotify(ctx, ownerID, true, 1004); err != nil {
		t.Fatalf("SetAFKNotify: %v", err)
	}
	if _, err := st.SetAFK(ctx, ownerID, "brb", 1005); err != nil {
		t.Fatalf("SetAFK: %v", err)
	}
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     peerC,
		Entities: entities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 3, Out: false, PeerID: &tg.PeerUser{UserID: peerCID}, FromID: &tg.PeerUser{UserID: peerCID}, Message: "ping C"},
		},
	}); err != nil {
		t.Fatalf("incoming PM C: %v", err)
	}
	// 5003 (warning) was sent by TGResponder to peer C.
	for _, botMsgID := range []int{5003} {
		if err := handler(ctx, runtime.WorkItem{
			Class: runtime.ClassA,
			Peer:  peerC,
			Update: &tg.UpdateNewMessage{
				Message: &tg.Message{ID: botMsgID, Out: true, PeerID: &tg.PeerUser{UserID: peerCID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "bot reply"},
			},
		}); err != nil {
			t.Fatalf("bot-sent Out=true to C (id=%d): %v", botMsgID, err)
		}
	}
	recC, ok, err := st.GetPMPeer(ctx, ownerID, peerCID, 1006)
	if err != nil || !ok {
		t.Fatalf("GetPMPeer(C) = (%+v, %v, %v)", recC, ok, err)
	}
	if recC.Status != appstore.PMStatusPending {
		t.Fatalf("peer C status after bot-sent replies = %s, want %s", recC.Status, appstore.PMStatusPending)
	}
}

func TestAFKReplyProvenanceAndOwnerMessageExclusion(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	const peerID int64 = 3001
	const groupID int64 = 4001

	if _, err := env.store.SetAFK(ctx, ownerID, "away", 1000); err != nil {
		t.Fatalf("SetAFK: %v", err)
	}

	mock := tgmock.NewRequire(t)
	// AFK reply to incoming PM returns *tg.UpdatesCombined.
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdatesCombined{
		Updates: []tg.UpdateClass{&tg.UpdateMessageID{ID: 6001}},
	})

	handler, err := NewClassAHandler(ClassAOrchestratorConfig{
		SelfID:   ownerID,
		Prefixes: []string{"."},
		Registry: env.reg,
		API:      tg.NewClient(mock),
		PMPermit: env.pmpermit,
		AFK:      env.afk,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler: %v", err)
	}

	peer := runtime.PeerKey{Kind: runtime.PeerUser, ID: peerID}
	entities := runtime.EntityContext{
		Users: []tg.UserClass{
			&tg.User{ID: ownerID, AccessHash: 1},
			&tg.User{ID: peerID, AccessHash: 1},
		},
	}

	// 1. Incoming PM triggers AFK reply (ID 6001).
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     peer,
		Entities: entities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 1, Out: false, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: peerID}, Message: "hello"},
		},
	}); err != nil {
		t.Fatalf("incoming PM: %v", err)
	}

	// 2. Out=true echo and replay of AFK reply (6001) must NOT clear AFK.
	for _, attempt := range []string{"echo", "replay"} {
		if err := handler(ctx, runtime.WorkItem{
			Class: runtime.ClassA,
			Peer:  peer,
			Update: &tg.UpdateNewMessage{
				Message: &tg.Message{ID: 6001, Out: true, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "AFK"},
			},
		}); err != nil {
			t.Fatalf("AFK reply Out=true (%s): %v", attempt, err)
		}
	}
	afkState, err := env.store.GetAFK(ctx, ownerID)
	if err != nil {
		t.Fatalf("GetAFK: %v", err)
	}
	if !afkState.Enabled || afkState.Reason != "away" {
		t.Fatalf("AFK after bot-sent Out=true = %+v, want Enabled=true", afkState)
	}

	// 3. Replying to bot-sent message ID 6001 in a group must NOT be treated as replying to owner's manual message.
	groupPeer := runtime.PeerKey{Kind: runtime.PeerChat, ID: groupID}
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  groupPeer,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{
				ID:      2,
				Out:     false,
				PeerID:  &tg.PeerChat{ChatID: groupID},
				FromID:  &tg.PeerUser{UserID: peerID},
				ReplyTo: &tg.MessageReplyHeader{ReplyToMsgID: 6001},
				Message: "replying to bot",
			},
		},
	}); err != nil {
		t.Fatalf("group reply to bot message: %v", err)
	}
}

func TestBotSentProvenanceUpdatesContainersAndEviction(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	const peerID int64 = 3002

	if err := env.store.SetPMConfig(ctx, ownerID, true, 5, "wait", 1000); err != nil {
		t.Fatalf("SetPMConfig: %v", err)
	}

	mock := tgmock.NewRequire(t)
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.Updates{
		Updates: []tg.UpdateClass{&tg.UpdateNewMessage{Message: &tg.Message{ID: 7001, PeerID: &tg.PeerUser{UserID: peerID}}}},
	})
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdatesCombined{
		Updates: []tg.UpdateClass{&tg.UpdateNewChannelMessage{Message: &tg.Message{ID: 7002, PeerID: &tg.PeerUser{UserID: peerID}}}},
	})

	handler, err := NewClassAHandler(ClassAOrchestratorConfig{
		SelfID:   ownerID,
		Prefixes: []string{"."},
		Registry: env.reg,
		API:      tg.NewClient(mock),
		PMPermit: env.pmpermit,
		AFK:      env.afk,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler: %v", err)
	}

	peer := runtime.PeerKey{Kind: runtime.PeerUser, ID: peerID}
	entities := runtime.EntityContext{
		Users: []tg.UserClass{
			&tg.User{ID: ownerID, AccessHash: 1},
			&tg.User{ID: peerID, AccessHash: 1},
		},
	}

	for i, botMsgID := range []int{7001, 7002} {
		if err := handler(ctx, runtime.WorkItem{
			Class:    runtime.ClassA,
			Peer:     peer,
			Entities: entities,
			Update: &tg.UpdateNewMessage{
				Message: &tg.Message{ID: i + 1, Out: false, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: peerID}, Message: "hi"},
			},
		}); err != nil {
			t.Fatalf("incoming PM %d: %v", i+1, err)
		}
		if err := handler(ctx, runtime.WorkItem{
			Class: runtime.ClassA,
			Peer:  peer,
			Update: &tg.UpdateNewMessage{
				Message: &tg.Message{ID: botMsgID, Out: true, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "warn"},
			},
		}); err != nil {
			t.Fatalf("Out=true for container msg %d: %v", botMsgID, err)
		}
	}

	rec, ok, err := env.store.GetPMPeer(ctx, ownerID, peerID, 1001)
	if err != nil || !ok || rec.Status != appstore.PMStatusPending {
		t.Fatalf("peer after Updates & UpdatesCombined bot replies = (%+v, %v, %v), want pending", rec, ok, err)
	}

	// Verify bounded eviction in botSentTracker.
	tracker := newBotSentTracker(3)
	tracker.Record(peer, 1)
	tracker.Record(peer, 2)
	tracker.Record(peer, 3)
	tracker.Record(peer, 4)
	if tracker.IsBotSent(peer, 1) {
		t.Fatalf("expected oldest entry (1) to be evicted")
	}
	for _, id := range []int{2, 3, 4} {
		if !tracker.IsBotSent(peer, id) {
			t.Fatalf("expected entry %d to remain in tracker", id)
		}
	}
}

func TestBotSentProvenanceSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	const peerID int64 = 3003

	if err := env.store.SetPMConfig(ctx, ownerID, true, 3, "wait", 1000); err != nil {
		t.Fatalf("SetPMConfig: %v", err)
	}

	mock1 := tgmock.NewRequire(t)
	mock1.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 8001, Out: true})

	handler1, err := NewClassAHandler(ClassAOrchestratorConfig{
		SelfID:     ownerID,
		Prefixes:   []string{"."},
		Registry:   env.reg,
		API:        tg.NewClient(mock1),
		PMPermit:   env.pmpermit,
		AFK:        env.afk,
		Provenance: env.store,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler(1): %v", err)
	}

	peer := runtime.PeerKey{Kind: runtime.PeerUser, ID: peerID}
	entities := runtime.EntityContext{
		Users: []tg.UserClass{
			&tg.User{ID: ownerID, AccessHash: 1},
			&tg.User{ID: peerID, AccessHash: 1},
		},
	}

	if err := handler1(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     peer,
		Entities: entities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 1, Out: false, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: peerID}, Message: "hi"},
		},
	}); err != nil {
		t.Fatalf("incoming PM: %v", err)
	}

	// Simulate process restart: new handler with empty in-memory botSentTracker, same durable store.
	handler2, err := NewClassAHandler(ClassAOrchestratorConfig{
		SelfID:     ownerID,
		Prefixes:   []string{"."},
		Registry:   env.reg,
		API:        tg.NewClient(tgmock.NewRequire(t)),
		PMPermit:   env.pmpermit,
		AFK:        env.afk,
		Provenance: env.store,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler(2): %v", err)
	}

	if err := handler2(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  peer,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 8001, Out: true, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "wait"},
		},
	}); err != nil {
		t.Fatalf("replayed Out=true after restart: %v", err)
	}

	rec, ok, err := env.store.GetPMPeer(ctx, ownerID, peerID, 1001)
	if err != nil || !ok || rec.Status != appstore.PMStatusPending {
		t.Fatalf("peer after restart replay = (%+v, %v, %v), want pending", rec, ok, err)
	}
}

func TestBotSentProvenanceConcurrentAccess(t *testing.T) {
	tracker := newBotSentTracker(64)
	peer := runtime.PeerKey{Kind: runtime.PeerUser, ID: 9999}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 1; i <= 200; i++ {
			tracker.Record(peer, i)
		}
	}()

	for i := 1; i <= 200; i++ {
		_ = tracker.IsBotSent(peer, i)
	}
	<-done

	if !tracker.IsBotSent(peer, 200) {
		t.Fatalf("expected latest recorded message 200 to be present")
	}
}

type fakePMBlocker struct {
	blockCalls      int
	unblockCalls    int
	lastBlockPeer   tg.InputPeerClass
	lastUnblockPeer tg.InputPeerClass
	blockErr        error
	unblockErr      error
}

func (f *fakePMBlocker) BlockUser(_ context.Context, peer tg.InputPeerClass) error {
	f.blockCalls++
	f.lastBlockPeer = peer
	return f.blockErr
}

func (f *fakePMBlocker) UnblockUser(_ context.Context, peer tg.InputPeerClass) error {
	f.unblockCalls++
	f.lastUnblockPeer = peer
	return f.unblockErr
}

func TestPMPermitTelegramBlockRetryUnblockAndIdempotency(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	const peerID int64 = 7777

	if err := env.store.SetPMConfig(ctx, ownerID, true, 1, "wait", 1000); err != nil {
		t.Fatalf("SetPMConfig: %v", err)
	}

	blocker := &fakePMBlocker{blockErr: errors.New("network timeout")}
	env.pmpermit.SetTelegramBlocker(blocker)
	env.pmpermit.SetUserPeerResolver(func(_ context.Context, uid int64) (tg.InputPeerClass, error) {
		return &tg.InputPeerUser{UserID: uid, AccessHash: 777001}, nil
	})

	mock := tgmock.NewRequire(t)
	// 1st incoming PM (max_warns=1) sends warning 1; 2nd incoming PM reaches threshold -> final notice -> blocked + block_pending -> BlockUser.
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9100, Out: true})
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9106, Out: true})
	handler, err := NewClassAHandler(ClassAOrchestratorConfig{
		SelfID:     ownerID,
		Prefixes:   []string{"."},
		Registry:   env.reg,
		API:        tg.NewClient(mock),
		PMPermit:   env.pmpermit,
		AFK:        env.afk,
		Provenance: env.store,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler: %v", err)
	}

	peer := runtime.PeerKey{Kind: runtime.PeerUser, ID: peerID}
	entities := runtime.EntityContext{
		Users: []tg.UserClass{
			&tg.User{ID: ownerID, AccessHash: 1},
			&tg.User{ID: peerID, AccessHash: 1},
		},
	}

	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     peer,
		Entities: entities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 1, Out: false, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: peerID}, Message: "hi"},
		},
	}); err != nil {
		t.Fatalf("incoming PM 1: %v", err)
	}
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     peer,
		Entities: entities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 2, Out: false, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: peerID}, Message: "hi 2"},
		},
	}); err != nil {
		t.Fatalf("threshold incoming PM 2: %v", err)
	}
	if blocker.blockCalls != 1 {
		t.Fatalf("blockCalls = %d, want 1", blocker.blockCalls)
	}
	rec, ok, err := env.store.GetPMPeer(ctx, ownerID, peerID, 1001)
	if err != nil || !ok {
		t.Fatalf("GetPMPeer: (%+v, %v, %v)", rec, ok, err)
	}
	if rec.Status != appstore.PMStatusBlocked || rec.TelegramBlockStatus != appstore.TGBlockFailed {
		t.Fatalf("after failed block = (%s, %s), want (blocked, block_failed)", rec.Status, rec.TelegramBlockStatus)
	}

	// Non-PeerUser never triggers Telegram block.
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  runtime.PeerKey{Kind: runtime.PeerChat, ID: 8888},
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 2, Out: false, PeerID: &tg.PeerChat{ChatID: 8888}, FromID: &tg.PeerUser{UserID: peerID}, Message: "group"},
		},
	}); err != nil {
		t.Fatalf("group PM: %v", err)
	}
	if blocker.blockCalls != 1 {
		t.Fatalf("group message must not trigger blockCalls, got %d", blocker.blockCalls)
	}

	// Retry succeeds -> telegram_blocked.
	blocker.blockErr = nil
	ownerPeer := runtime.PeerKey{Kind: runtime.PeerUser, ID: ownerID}
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9101, Out: true})
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     ownerPeer,
		Entities: entities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 10, Out: true, PeerID: &tg.PeerUser{UserID: ownerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: ".pmpermit retry 7777"},
		},
	}); err != nil {
		t.Fatalf(".pmpermit retry: %v", err)
	}
	if blocker.blockCalls != 2 {
		t.Fatalf("blockCalls after retry = %d, want 2", blocker.blockCalls)
	}
	if u, ok := blocker.lastBlockPeer.(*tg.InputPeerUser); !ok || u.AccessHash != 777001 {
		t.Fatalf("lastBlockPeer = %#v, want InputPeerUser with AccessHash=777001", blocker.lastBlockPeer)
	}
	rec, _, err = env.store.GetPMPeer(ctx, ownerID, peerID, 1002)
	if err != nil || rec.TelegramBlockStatus != appstore.TGBlockBlocked {
		t.Fatalf("after retry = (%+v, %v), want telegram_blocked", rec, err)
	}

	// Manual outgoing owner message to blocked peer must NOT auto-approve.
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  peer,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 15, Out: true, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "manual msg"},
		},
	}); err != nil {
		t.Fatalf("manual outgoing to blocked peer: %v", err)
	}
	rec, _, err = env.store.GetPMPeer(ctx, ownerID, peerID, 1002)
	if err != nil || rec.Status != appstore.PMStatusBlocked {
		t.Fatalf("blocked peer after manual outgoing = (%+v, %v), want still blocked", rec, err)
	}

	// Unblock fails on PEER_ID_INVALID and CONTACT_ID_INVALID -> local suppression remains active.
	for _, code := range []string{"PEER_ID_INVALID", "CONTACT_ID_INVALID"} {
		blocker.unblockErr = tgerr.New(400, code)
		mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9102, Out: true})
		if err := handler(ctx, runtime.WorkItem{
			Class:    runtime.ClassA,
			Peer:     ownerPeer,
			Entities: entities,
			Update: &tg.UpdateNewMessage{
				Message: &tg.Message{ID: 11, Out: true, PeerID: &tg.PeerUser{UserID: ownerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: ".pmpermit unblock 7777"},
			},
		}); err != nil {
			t.Fatalf(".pmpermit unblock (%s): %v", code, err)
		}
		rec, _, err = env.store.GetPMPeer(ctx, ownerID, peerID, 1003)
		if err != nil || rec.Status != appstore.PMStatusBlocked || rec.TelegramBlockStatus != appstore.TGUnblockFailed {
			t.Fatalf("after %s unblock = (%+v, %v), want (blocked, unblock_failed)", code, rec, err)
		}
	}

	// Unblock idempotent when Telegram reports USER_NOT_BLOCKED -> resets to pending + not_requested.
	blocker.unblockErr = tgerr.New(400, "USER_NOT_BLOCKED")
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9103, Out: true})
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     ownerPeer,
		Entities: entities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 12, Out: true, PeerID: &tg.PeerUser{UserID: ownerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: ".pmpermit unblock 7777"},
		},
	}); err != nil {
		t.Fatalf(".pmpermit unblock (idempotent): %v", err)
	}
	if u, ok := blocker.lastUnblockPeer.(*tg.InputPeerUser); !ok || u.AccessHash != 777001 {
		t.Fatalf("lastUnblockPeer = %#v, want InputPeerUser with AccessHash=777001", blocker.lastUnblockPeer)
	}
	rec, _, err = env.store.GetPMPeer(ctx, ownerID, peerID, 1004)
	if err != nil || rec.Status != appstore.PMStatusPending || rec.WarnCount != 0 || rec.TelegramBlockStatus != appstore.TGBlockNotRequested {
		t.Fatalf("after idempotent unblock = (%+v, %v), want (pending, warns=0, not_requested)", rec, err)
	}

	// Block fails when peer cannot be resolved (no RPC called, status=block_failed).
	env.pmpermit.SetUserPeerResolver(func(_ context.Context, _ int64) (tg.InputPeerClass, error) {
		return nil, errors.New("peer not in cache")
	})
	prevCalls := blocker.blockCalls
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9104, Out: true})
	for _, msgID := range []int{20, 21} {
		ent := entities
		if msgID == 21 {
			ent = runtime.EntityContext{}
		}
		if err := handler(ctx, runtime.WorkItem{
			Class:    runtime.ClassA,
			Peer:     peer,
			Entities: ent,
			Update: &tg.UpdateNewMessage{
				Message: &tg.Message{ID: msgID, Out: false, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: peerID}, Message: "hi"},
			},
		}); err != nil {
			t.Fatalf("unresolvable block PM %d: %v", msgID, err)
		}
	}
	if blocker.blockCalls != prevCalls {
		t.Fatalf("expected no BlockUser RPC when peer resolution fails, got %d -> %d", prevCalls, blocker.blockCalls)
	}
	rec, _, err = env.store.GetPMPeer(ctx, ownerID, peerID, 1005)
	if err != nil || rec.Status != appstore.PMStatusBlocked || rec.BlockNoticeStatus != appstore.BlockNoticeFailed || rec.TelegramBlockStatus != appstore.TGBlockPending {
		t.Fatalf("after unresolvable block = (%+v, %v), want (blocked, notice_failed, block_pending)", rec, err)
	}

	// PB-8: manual .pmpermit approve on a blocked peer must be rejected.
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9105, Out: true})
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     ownerPeer,
		Entities: entities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 22, Out: true, PeerID: &tg.PeerUser{UserID: ownerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: ".pmpermit approve 7777"},
		},
	}); err != nil {
		t.Fatalf(".pmpermit approve on blocked peer: %v", err)
	}
	rec, _, err = env.store.GetPMPeer(ctx, ownerID, peerID, 1006)
	if err != nil || rec.Status != appstore.PMStatusBlocked {
		t.Fatalf("blocked peer after manual approve = (%+v, %v), want still blocked", rec, err)
	}

	// PB-7: concurrent BeginPMUnblock — only one caller wins.
	type unblockRes struct {
		err error
	}
	ch := make(chan unblockRes, 2)
	for i := 0; i < 2; i++ {
		idx := i
		go func() {
			_, bErr := env.store.BeginPMUnblock(ctx, ownerID, peerID, 1007, fmt.Sprintf("conc-%d", idx))
			ch <- unblockRes{err: bErr}
		}()
	}
	r1, r2 := <-ch, <-ch
	wins := 0
	if r1.err == nil {
		wins++
	}
	if r2.err == nil {
		wins++
	}
	if wins != 1 {
		t.Fatalf("concurrent BeginPMUnblock wins = %d (errs: %v, %v), want 1", wins, r1.err, r2.err)
	}
}

func TestPMPermitCP1ToCP4SafetyAndRecovery(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	const peerID int64 = 8801

	if err := env.store.SetPMConfig(ctx, ownerID, true, 1, "wait", 1000); err != nil {
		t.Fatalf("SetPMConfig: %v", err)
	}

	// 1. Zero AccessHash from both Entities/responder and resolver must be rejected (no BlockUser RPC).
	blocker := &fakePMBlocker{}
	env.pmpermit.SetTelegramBlocker(blocker)
	env.pmpermit.SetUserPeerResolver(func(_ context.Context, uid int64) (tg.InputPeerClass, error) {
		return &tg.InputPeerUser{UserID: uid, AccessHash: 0}, nil
	})

	mock := tgmock.NewRequire(t)
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9601, Out: true})
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9603, Out: true}) // final notice for peer 8801
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9604, Out: true}) // final notice for crash peer 8802
	handler, err := NewClassAHandler(ClassAOrchestratorConfig{
		SelfID:     ownerID,
		Prefixes:   []string{"."},
		Registry:   env.reg,
		API:        tg.NewClient(mock),
		PMPermit:   env.pmpermit,
		AFK:        env.afk,
		Provenance: env.store,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler: %v", err)
	}

	peer := runtime.PeerKey{Kind: runtime.PeerUser, ID: peerID}
	zeroEntities := runtime.EntityContext{
		Users: []tg.UserClass{
			&tg.User{ID: ownerID, AccessHash: 1},
			&tg.User{ID: peerID, AccessHash: 0},
		},
	}
	for _, msgID := range []int{1, 2} {
		if err := handler(ctx, runtime.WorkItem{
			Class:    runtime.ClassA,
			Peer:     peer,
			Entities: zeroEntities,
			Update: &tg.UpdateNewMessage{
				Message: &tg.Message{ID: msgID, Out: false, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: peerID}, Message: "hi"},
			},
		}); err != nil {
			t.Fatalf("zero-hash PM %d: %v", msgID, err)
		}
	}
	if blocker.blockCalls != 0 {
		t.Fatalf("expected 0 BlockUser calls for zero AccessHash, got %d", blocker.blockCalls)
	}
	rec, _, err := env.store.GetPMPeer(ctx, ownerID, peerID, 1001)
	if err != nil || rec.Status != appstore.PMStatusBlocked || rec.TelegramBlockStatus != appstore.TGBlockFailed {
		t.Fatalf("after zero AccessHash = (%+v, %v), want (blocked, block_failed)", rec, err)
	}

	// 2. Concurrent ClaimPMTelegramBlock: only 1 caller wins; FinishPMTelegramBlock with stale token is rejected.
	env.pmpermit.SetUserPeerResolver(func(_ context.Context, uid int64) (tg.InputPeerClass, error) {
		return &tg.InputPeerUser{UserID: uid, AccessHash: 880101}, nil
	})
	c1, err := env.store.ClaimPMTelegramBlock(ctx, ownerID, peerID, 2000, "tok-1")
	if err != nil || !c1 {
		t.Fatalf("first ClaimPMTelegramBlock = (%v, %v), want (true, nil)", c1, err)
	}
	c2, err := env.store.ClaimPMTelegramBlock(ctx, ownerID, peerID, 2001, "tok-2")
	if err != nil || c2 {
		t.Fatalf("concurrent ClaimPMTelegramBlock = (%v, %v), want (false, nil)", c2, err)
	}
	staleUpdated, err := env.store.FinishPMTelegramBlock(ctx, ownerID, peerID, "tok-wrong", appstore.TGBlockBlocked, 2002, "")
	if err != nil || staleUpdated {
		t.Fatalf("stale FinishPMTelegramBlock = (%v, %v), want (false, nil)", staleUpdated, err)
	}

	// 3. Replay after crash while block_pending completes BlockUser without incrementing warn_count.
	const peerCrashID int64 = 8802
	crashPeer := runtime.PeerKey{Kind: runtime.PeerUser, ID: peerCrashID}
	crashEntities := runtime.EntityContext{
		Users: []tg.UserClass{
			&tg.User{ID: ownerID, AccessHash: 1},
			&tg.User{ID: peerCrashID, AccessHash: 880201},
		},
	}
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, peerCrashID, 10, 1, 3000, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning 1: %v", err)
	}
	stCrash, _, err := env.store.RecordPMWarning(ctx, ownerID, peerCrashID, 11, 1, 3001, appstore.DefaultPMPeerTTL)
	if err != nil || stCrash.Status != appstore.PMStatusBlocked || stCrash.TelegramBlockStatus != appstore.TGBlockPending {
		t.Fatalf("RecordPMWarning 2 = (%+v, %v), want (blocked, block_pending)", stCrash, err)
	}
	// Process "crashed" before BlockUser ran; replay of msgID=11 arrives on restart.
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     crashPeer,
		Entities: crashEntities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 11, Out: false, PeerID: &tg.PeerUser{UserID: peerCrashID}, FromID: &tg.PeerUser{UserID: peerCrashID}, Message: "replay"},
		},
	}); err != nil {
		t.Fatalf("replay after crash: %v", err)
	}
	if blocker.blockCalls != 1 {
		t.Fatalf("expected 1 BlockUser call on crash replay, got %d", blocker.blockCalls)
	}
	recCrash, _, err := env.store.GetPMPeer(ctx, ownerID, peerCrashID, 3002)
	if err != nil || recCrash.TelegramBlockStatus != appstore.TGBlockBlocked || recCrash.WarnCount != stCrash.WarnCount {
		t.Fatalf("after crash replay = (%+v, %v), want (telegram_blocked, warn_count=%d)", recCrash, err, stCrash.WarnCount)
	}

	// 4. Unblock RPC succeeds but CompletePMUnblock fails -> MarkPMUnblockPersistFailed keeps unblock_pending
	// and allows explicit .pmpermit unblock recovery.
	if _, err := env.store.BeginPMUnblock(ctx, ownerID, peerCrashID, 3010, "tok-unblock-1"); err != nil {
		t.Fatalf("BeginPMUnblock: %v", err)
	}
	if okMark, err := env.store.MarkPMUnblockPersistFailed(ctx, ownerID, peerCrashID, "tok-unblock-1", 3011); err != nil || !okMark {
		t.Fatalf("MarkPMUnblockPersistFailed = (%v, %v), want (true, nil)", okMark, err)
	}
	// Verify unblock-specific resolver is used when normal resolver fails.
	env.pmpermit.SetUserPeerResolver(func(_ context.Context, _ int64) (tg.InputPeerClass, error) {
		return nil, errors.New("not in normal cache")
	})
	env.pmpermit.SetBlockedUserPeerResolver(func(_ context.Context, uid int64) (tg.InputPeerClass, error) {
		return &tg.InputPeerUser{UserID: uid, AccessHash: 880201}, nil
	})
	blocker.unblockErr = tgerr.New(400, "USER_NOT_BLOCKED")
	ownerPeer := runtime.PeerKey{Kind: runtime.PeerUser, ID: ownerID}
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9602, Out: true})
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     ownerPeer,
		Entities: crashEntities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 30, Out: true, PeerID: &tg.PeerUser{UserID: ownerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: ".pmpermit unblock 8802"},
		},
	}); err != nil {
		t.Fatalf("recovery .pmpermit unblock: %v", err)
	}
	recCrash, _, err = env.store.GetPMPeer(ctx, ownerID, peerCrashID, 3012)
	if err != nil || recCrash.Status != appstore.PMStatusPending || recCrash.TelegramBlockStatus != appstore.TGBlockNotRequested {
		t.Fatalf("after unblock recovery = (%+v, %v), want (pending, not_requested)", recCrash, err)
	}

	// 5. Deterministic barrier test: Unblock A exceeds lease -> Unblock B takes over ->
	// A finishes with error and must NOT overwrite B's unblock_pending state.
	const peerRaceID int64 = 8803
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, peerRaceID, 40, 1, 4000, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning race 1: %v", err)
	}
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, peerRaceID, 41, 1, 4001, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning race 2: %v", err)
	}

	aStarted := make(chan struct{})
	bTookOver := make(chan struct{})
	aDone := make(chan bool, 1)
	bDone := make(chan bool, 1)

	go func() {
		if _, bErr := env.store.BeginPMUnblock(ctx, ownerID, peerRaceID, 4010, "tok-A"); bErr != nil {
			t.Errorf("BeginPMUnblock A: %v", bErr)
			aDone <- false
			return
		}
		close(aStarted)
		<-bTookOver
		// A's RPC fails late and tries to mark TGUnblockFailed with stale token A.
		updated, fErr := env.store.FailPMUnblock(ctx, ownerID, peerRaceID, "tok-A", 4050, "rpc_error")
		if fErr != nil {
			t.Errorf("FailPMUnblock A: %v", fErr)
		}
		aDone <- updated
	}()

	<-aStarted
	if _, bErr := env.store.BeginPMUnblock(ctx, ownerID, peerRaceID, 4045, "tok-B"); bErr != nil {
		t.Fatalf("BeginPMUnblock B (lease takeover): %v", bErr)
	}
	close(bTookOver)

	if <-aDone {
		t.Fatalf("stale Unblock A must not overwrite B's unblock_pending state")
	}
	if updated, err := env.store.FailPMUnblock(ctx, ownerID, peerRaceID, "tok-A", 4051, "stale_error"); err != nil || updated {
		t.Fatalf("stale FailPMUnblock = (%v, %v), want (false, nil)", updated, err)
	}
	if marked, err := env.store.MarkPMUnblockPersistFailed(ctx, ownerID, peerRaceID, "tok-A", 4052); err != nil || marked {
		t.Fatalf("stale MarkPMUnblockPersistFailed = (%v, %v), want (false, nil)", marked, err)
	}
	if completed, err := env.store.CompletePMUnblock(ctx, ownerID, peerRaceID, "tok-A", 4053); err != nil || completed {
		t.Fatalf("stale CompletePMUnblock = (%v, %v), want (false, nil)", completed, err)
	}
	recRace, _, err := env.store.GetPMPeer(ctx, ownerID, peerRaceID, 4054)
	if err != nil || recRace.Status != appstore.PMStatusBlocked || recRace.TelegramBlockStatus != appstore.TGUnblockPending {
		t.Fatalf("state after stale A failure = (%+v, %v), want (blocked, unblock_pending)", recRace, err)
	}

	// B completes successfully with tok-B.
	completed, cErr := env.store.CompletePMUnblock(ctx, ownerID, peerRaceID, "tok-B", 4055)
	if cErr != nil || !completed {
		t.Fatalf("CompletePMUnblock B = (%v, %v), want (true, nil)", completed, cErr)
	}
	bDone <- completed
	<-bDone

	recRace, _, err = env.store.GetPMPeer(ctx, ownerID, peerRaceID, 4056)
	if err != nil || recRace.Status != appstore.PMStatusPending || recRace.TelegramBlockStatus != appstore.TGBlockNotRequested {
		t.Fatalf("final state after B completion = (%+v, %v), want (pending, not_requested)", recRace, err)
	}
}

func TestPMPermitFinalBlockNoticeOrderFailureAndRetry(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	const peerID int64 = 9901

	if err := env.store.SetPMConfig(ctx, ownerID, true, 1, "wait", 1000); err != nil {
		t.Fatalf("SetPMConfig: %v", err)
	}

	blocker := &fakePMBlocker{}
	env.pmpermit.SetTelegramBlocker(blocker)
	env.pmpermit.SetUserPeerResolver(func(_ context.Context, uid int64) (tg.InputPeerClass, error) {
		return &tg.InputPeerUser{UserID: uid, AccessHash: 990101}, nil
	})

	mock := tgmock.NewRequire(t)
	// 1st incoming PM -> warning 1.
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9701, Out: true})
	// 2nd incoming PM -> threshold -> final notice fails -> contacts.block MUST NOT be called.
	mock.ExpectFunc(func(bin.Encoder) {}).ThenRPCErr(tgerr.New(500, "NOTICE_SEND_FAILED"))

	handler, err := NewClassAHandler(ClassAOrchestratorConfig{
		SelfID:     ownerID,
		Prefixes:   []string{"."},
		Registry:   env.reg,
		API:        tg.NewClient(mock),
		PMPermit:   env.pmpermit,
		AFK:        env.afk,
		Provenance: env.store,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler: %v", err)
	}

	peer := runtime.PeerKey{Kind: runtime.PeerUser, ID: peerID}
	entities := runtime.EntityContext{
		Users: []tg.UserClass{
			&tg.User{ID: ownerID, AccessHash: 1},
			&tg.User{ID: peerID, AccessHash: 990101},
		},
	}

	for _, msgID := range []int{1, 2} {
		if err := handler(ctx, runtime.WorkItem{
			Class:    runtime.ClassA,
			Peer:     peer,
			Entities: entities,
			Update: &tg.UpdateNewMessage{
				Message: &tg.Message{ID: msgID, Out: false, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: peerID}, Message: "hi"},
			},
		}); err != nil {
			t.Fatalf("incoming PM %d: %v", msgID, err)
		}
	}
	if blocker.blockCalls != 0 {
		t.Fatalf("expected 0 BlockUser calls when final notice fails, got %d", blocker.blockCalls)
	}
	rec, _, err := env.store.GetPMPeer(ctx, ownerID, peerID, 1001)
	if err != nil || rec.Status != appstore.PMStatusBlocked || rec.BlockNoticeStatus != appstore.BlockNoticeFailed || rec.TelegramBlockStatus != appstore.TGBlockPending {
		t.Fatalf("after notice failure = (%+v, %v), want (blocked, notice_failed, block_pending)", rec, err)
	}

	// .pmpermit retry recovers notice_failed -> sends notice -> notice_sent -> calls BlockUser -> telegram_blocked.
	ownerPeer := runtime.PeerKey{Kind: runtime.PeerUser, ID: ownerID}
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9702, Out: true}) // final notice
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9703, Out: true}) // command reply
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     ownerPeer,
		Entities: entities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 10, Out: true, PeerID: &tg.PeerUser{UserID: ownerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: ".pmpermit retry 9901"},
		},
	}); err != nil {
		t.Fatalf(".pmpermit retry: %v", err)
	}
	if blocker.blockCalls != 1 {
		t.Fatalf("expected 1 BlockUser call after notice retry, got %d", blocker.blockCalls)
	}
	rec, _, err = env.store.GetPMPeer(ctx, ownerID, peerID, 1002)
	if err != nil || rec.BlockNoticeStatus != appstore.BlockNoticeSent || rec.TelegramBlockStatus != appstore.TGBlockBlocked {
		t.Fatalf("after retry = (%+v, %v), want (notice_sent, telegram_blocked)", rec, err)
	}

	// Retry when notice_sent + block_failed MUST NOT resend final notice, only calls BlockUser.
	if err := env.store.SetPMTelegramBlockStatus(ctx, ownerID, peerID, appstore.TGBlockFailed, 1003, "rpc_error"); err != nil {
		t.Fatalf("SetPMTelegramBlockStatus(block_failed): %v", err)
	}
	// Only 1 mock expectation (the command reply), proving final notice is NOT sent again.
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9704, Out: true})
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     ownerPeer,
		Entities: entities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 11, Out: true, PeerID: &tg.PeerUser{UserID: ownerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: ".pmpermit retry 9901"},
		},
	}); err != nil {
		t.Fatalf(".pmpermit retry (notice_sent + block_failed): %v", err)
	}
	if blocker.blockCalls != 2 {
		t.Fatalf("expected 2 BlockUser calls total, got %d", blocker.blockCalls)
	}

	// Replay after crash when notice_sent + block_pending MUST NOT resend final notice, directly runs BlockUser.
	if err := env.store.SetPMTelegramBlockStatus(ctx, ownerID, peerID, appstore.TGBlockPending, 1004, ""); err != nil {
		t.Fatalf("SetPMTelegramBlockStatus(block_pending): %v", err)
	}
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     peer,
		Entities: entities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 2, Out: false, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: peerID}, Message: "hi"},
		},
	}); err != nil {
		t.Fatalf("replay (notice_sent + block_pending): %v", err)
	}
	if blocker.blockCalls != 3 {
		t.Fatalf("expected 3 BlockUser calls after replay, got %d", blocker.blockCalls)
	}

	// ResetPMPeer resets block_notice_status to not_required.
	if _, err := env.store.ResetPMPeer(ctx, ownerID, peerID, 1005, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("ResetPMPeer: %v", err)
	}
	rec, _, err = env.store.GetPMPeer(ctx, ownerID, peerID, 1006)
	if err != nil || rec.Status != appstore.PMStatusPending || rec.BlockNoticeStatus != appstore.BlockNoticeNotRequired {
		t.Fatalf("after ResetPMPeer = (%+v, %v), want (pending, not_required)", rec, err)
	}

	// Concurrent ClaimPMBlockNotice: only 1 caller wins.
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, peerID, 20, 1, 1010, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning 1: %v", err)
	}
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, peerID, 21, 1, 1011, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning 2: %v", err)
	}
	n1, err := env.store.ClaimPMBlockNotice(ctx, ownerID, peerID, 1012, "ntok-1")
	if err != nil || !n1 {
		t.Fatalf("first ClaimPMBlockNotice = (%v, %v), want (true, nil)", n1, err)
	}
	n2, err := env.store.ClaimPMBlockNotice(ctx, ownerID, peerID, 1013, "ntok-2")
	if err != nil || n2 {
		t.Fatalf("concurrent ClaimPMBlockNotice = (%v, %v), want (false, nil)", n2, err)
	}
}

func TestPMPermitLifecycleSafetyValidationAndUX(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	const peerID int64 = 9950

	if err := env.store.SetPMConfig(ctx, ownerID, true, 1, "wait", 1000); err != nil {
		t.Fatalf("SetPMConfig: %v", err)
	}

	blocker := &fakePMBlocker{}
	env.pmpermit.SetTelegramBlocker(blocker)
	env.pmpermit.SetUserPeerResolver(func(_ context.Context, uid int64) (tg.InputPeerClass, error) {
		return &tg.InputPeerUser{UserID: uid, AccessHash: 995001}, nil
	})
	env.pmpermit.SetBlockedUserPeerResolver(func(_ context.Context, uid int64) (tg.InputPeerClass, error) {
		return &tg.InputPeerUser{UserID: uid, AccessHash: 995001}, nil
	})

	// Seed a telegram_blocked peer.
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, peerID, 1, 1, 1000, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning 1: %v", err)
	}
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, peerID, 2, 1, 1001, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning 2: %v", err)
	}
	if err := env.store.SetPMTelegramBlockStatus(ctx, ownerID, peerID, appstore.TGBlockBlocked, 1002, ""); err != nil {
		t.Fatalf("SetPMTelegramBlockStatus: %v", err)
	}

	// AT-02: disapprove / DeletePMPeer must be rejected while telegram_blocked.
	if err := env.store.DeletePMPeer(ctx, ownerID, peerID); !errors.Is(err, appstore.ErrPMDeleteBlockedByTelegramState) {
		t.Fatalf("DeletePMPeer(telegram_blocked) = %v, want ErrPMDeleteBlockedByTelegramState", err)
	}

	// AT-01: reset -> unblock still succeeds.
	if okReset, err := env.store.ResetPMPeer(ctx, ownerID, peerID, 1003, appstore.DefaultPMPeerTTL); err != nil || !okReset {
		t.Fatalf("ResetPMPeer = (%v, %v), want (true, nil)", okReset, err)
	}
	if _, err := env.store.BeginPMUnblock(ctx, ownerID, peerID, 1004, "u-tok-1"); err != nil {
		t.Fatalf("BeginPMUnblock after reset: %v", err)
	}
	// AT-05: DeletePMPeer while unblock_pending must be rejected.
	if err := env.store.DeletePMPeer(ctx, ownerID, peerID); !errors.Is(err, appstore.ErrPMDeleteBlockedByTelegramState) {
		t.Fatalf("DeletePMPeer(unblock_pending) = %v, want ErrPMDeleteBlockedByTelegramState", err)
	}
	// AT-03/AT-04: ResetPMPeer while inflight unblock_pending must be rejected.
	if _, err := env.store.ResetPMPeer(ctx, ownerID, peerID, 1005, appstore.DefaultPMPeerTTL); !errors.Is(err, appstore.ErrPMOperationInFlight) {
		t.Fatalf("ResetPMPeer(inflight unblock) = %v, want ErrPMOperationInFlight", err)
	}
	now := time.Now().Unix()
	if completed, err := env.store.CompletePMUnblock(ctx, ownerID, peerID, "u-tok-1", now); err != nil || !completed {
		t.Fatalf("CompletePMUnblock = (%v, %v), want (true, nil)", completed, err)
	}

	// AT-13: .pmpermit status <user> shows Local, Final notice, Telegram, Last error.
	ownerPeer := runtime.PeerKey{Kind: runtime.PeerUser, ID: ownerID}
	out, err := execAutoCmd(t, env.reg, ownerID, ownerID, ownerPeer, "pmpermit status 9950")
	if err != nil || !strings.Contains(out, "Local:") || !strings.Contains(out, "Final notice:") || !strings.Contains(out, "Telegram:") {
		t.Fatalf(".pmpermit status 9950 = (%q, %v)", out, err)
	}

	// AT-14: Locale id and en.
	if !strings.Contains(finalBlockNoticeForLocale("id"), "Pemberitahuan Pemblokiran") {
		t.Fatalf("expected Indonesian notice for locale id")
	}
	if !strings.Contains(finalBlockNoticeForLocale("en"), "Block Notice") {
		t.Fatalf("expected English notice for locale en")
	}
}

type deadlineCheckingBlocker struct {
	blockHasDeadline   bool
	unblockHasDeadline bool
	unblockCalls       int
	unblockErr         error
}

func (d *deadlineCheckingBlocker) BlockUser(ctx context.Context, _ tg.InputPeerClass) error {
	_, d.blockHasDeadline = ctx.Deadline()
	return nil
}

func (d *deadlineCheckingBlocker) UnblockUser(ctx context.Context, _ tg.InputPeerClass) error {
	_, d.unblockHasDeadline = ctx.Deadline()
	d.unblockCalls++
	return d.unblockErr
}

func TestPMPermitFNC5ToFNC9Acceptance(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	const peerID int64 = 9960

	if err := env.store.SetPMConfig(ctx, ownerID, true, 1, "wait", 1000); err != nil {
		t.Fatalf("SetPMConfig: %v", err)
	}

	blocker := &deadlineCheckingBlocker{}
	env.pmpermit.SetTelegramBlocker(blocker)
	env.pmpermit.SetUserPeerResolver(func(_ context.Context, uid int64) (tg.InputPeerClass, error) {
		return &tg.InputPeerUser{UserID: uid, AccessHash: 996001}, nil
	})
	env.pmpermit.SetBlockedUserPeerResolver(func(_ context.Context, uid int64) (tg.InputPeerClass, error) {
		return &tg.InputPeerUser{UserID: uid, AccessHash: 996001}, nil
	})

	// Seed telegram_blocked peer.
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, peerID, 1, 1, 1000, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning 1: %v", err)
	}
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, peerID, 2, 1, 1001, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning 2: %v", err)
	}
	if err := env.store.SetPMTelegramBlockStatus(ctx, ownerID, peerID, appstore.TGBlockBlocked, 1002, ""); err != nil {
		t.Fatalf("SetPMTelegramBlockStatus: %v", err)
	}

	// AT-15 & AT-16: reset -> auto-approve and manual approve must both be rejected while telegram_blocked.
	now := time.Now().Unix()
	if okReset, err := env.store.ResetPMPeer(ctx, ownerID, peerID, now, appstore.DefaultPMPeerTTL); err != nil || !okReset {
		t.Fatalf("ResetPMPeer = (%v, %v), want (true, nil)", okReset, err)
	}
	if err := env.pmpermit.OnOutgoingPM(ctx, ownerID, runtime.PeerKey{Kind: runtime.PeerUser, ID: peerID}); err != nil {
		t.Fatalf("OnOutgoingPM: %v", err)
	}
	rec, ok, err := env.store.GetPMPeer(ctx, ownerID, peerID, now)
	if err != nil || !ok || rec.Status != appstore.PMStatusPending {
		t.Fatalf("AT-15 auto-approve after reset = (%+v, %v, %v), want still pending", rec, ok, err)
	}
	approved, err := env.store.ApprovePMPeerIfNotBlocked(ctx, ownerID, peerID, now, appstore.DefaultPMPeerTTL)
	if err != nil || approved {
		t.Fatalf("AT-16 manual approve after reset = (%v, %v), want (false, nil)", approved, err)
	}

	// AT-21 & AT-22: UnblockUser receives deadline and persists timeout failure via c.Ctx.
	blocker.unblockErr = context.DeadlineExceeded
	mock := tgmock.NewRequire(t)
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9801, Out: true})
	handler, err := NewClassAHandler(ClassAOrchestratorConfig{
		SelfID:     ownerID,
		Prefixes:   []string{"."},
		Registry:   env.reg,
		API:        tg.NewClient(mock),
		PMPermit:   env.pmpermit,
		AFK:        env.afk,
		Provenance: env.store,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler: %v", err)
	}
	ownerPeer := runtime.PeerKey{Kind: runtime.PeerUser, ID: ownerID}
	entities := runtime.EntityContext{Users: []tg.UserClass{&tg.User{ID: ownerID, AccessHash: 1}, &tg.User{ID: peerID, AccessHash: 996001}}}
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     ownerPeer,
		Entities: entities,
		Update:   &tg.UpdateNewMessage{Message: &tg.Message{ID: 10, Out: true, PeerID: &tg.PeerUser{UserID: ownerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: ".pmpermit unblock 9960"}},
	}); err != nil {
		t.Fatalf("unblock timeout: %v", err)
	}
	if !blocker.unblockHasDeadline {
		t.Fatalf("expected UnblockUser to receive context deadline")
	}
	rec, _, err = env.store.GetPMPeer(ctx, ownerID, peerID, now+1)
	if err != nil || rec.TelegramBlockStatus != appstore.TGUnblockFailed || rec.TelegramBlockError != "timeout" {
		t.Fatalf("AT-22 after unblock timeout = (%+v, %v), want (unblock_failed, timeout)", rec, err)
	}

	// AT-17: Unblock succeeds -> manual approve is now allowed.
	blocker.unblockErr = nil
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9802, Out: true})
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     ownerPeer,
		Entities: entities,
		Update:   &tg.UpdateNewMessage{Message: &tg.Message{ID: 11, Out: true, PeerID: &tg.PeerUser{UserID: ownerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: ".pmpermit unblock 9960"}},
	}); err != nil {
		t.Fatalf("unblock success: %v", err)
	}
	approved, err = env.store.ApprovePMPeerIfNotBlocked(ctx, ownerID, peerID, now+2, appstore.DefaultPMPeerTTL)
	if err != nil || !approved {
		t.Fatalf("AT-17 approve after unblock = (%v, %v), want (true, nil)", approved, err)
	}

	// AT-18, AT-19, AT-20: Reset rejected while claim active, allowed after 30s stale lease.
	const stalePeerID int64 = 9961
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, stalePeerID, 20, 1, 5000, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning stale 1: %v", err)
	}
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, stalePeerID, 21, 1, 5001, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning stale 2: %v", err)
	}
	if claimed, err := env.store.ClaimPMBlockNotice(ctx, ownerID, stalePeerID, 5010, "n-active"); err != nil || !claimed {
		t.Fatalf("ClaimPMBlockNotice = (%v, %v)", claimed, err)
	}
	if _, err := env.store.ResetPMPeer(ctx, ownerID, stalePeerID, 5020, appstore.DefaultPMPeerTTL); !errors.Is(err, appstore.ErrPMOperationInFlight) {
		t.Fatalf("AT-18 reset during active notice claim = %v, want ErrPMOperationInFlight", err)
	}
	if okReset, err := env.store.ResetPMPeer(ctx, ownerID, stalePeerID, 5045, appstore.DefaultPMPeerTTL); err != nil || !okReset {
		t.Fatalf("AT-19 reset after stale notice claim = (%v, %v), want (true, nil)", okReset, err)
	}

	// AT-23 & AT-24: Locale id and en actually delivered through responder.
	for _, tc := range []struct {
		locale string
		pid    int64
		want   string
	}{
		{"id", 9962, "Pemberitahuan Pemblokiran"},
		{"en", 9963, "Block Notice"},
	} {
		env.pmpermit.SetLocale(tc.locale)
		var captured string
		mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9810, Out: true})
		mock.ExpectFunc(func(b bin.Encoder) {
			if req, ok := b.(*tg.MessagesSendMessageRequest); ok {
				captured = req.Message
			}
		}).ThenResult(&tg.UpdateShortSentMessage{ID: 9811, Out: true})

		pKey := runtime.PeerKey{Kind: runtime.PeerUser, ID: tc.pid}
		ent := runtime.EntityContext{Users: []tg.UserClass{&tg.User{ID: tc.pid, AccessHash: 996201}}}
		for _, mid := range []int{1, 2} {
			if err := handler(ctx, runtime.WorkItem{
				Class:    runtime.ClassA,
				Peer:     pKey,
				Entities: ent,
				Update:   &tg.UpdateNewMessage{Message: &tg.Message{ID: mid, Out: false, PeerID: &tg.PeerUser{UserID: tc.pid}, FromID: &tg.PeerUser{UserID: tc.pid}, Message: "hi"}},
			}); err != nil {
				t.Fatalf("locale %s PM %d: %v", tc.locale, mid, err)
			}
		}
		if !strings.Contains(captured, tc.want) {
			t.Fatalf("locale %s delivered %q, want substring %q", tc.locale, captured, tc.want)
		}
		if !blocker.blockHasDeadline {
			t.Fatalf("expected BlockUser to receive context deadline")
		}
	}

	// Stale block_pending -> ResetPMPeer -> BeginPMUnblock -> stale FinishPMTelegramBlock rejected -> CompletePMUnblock.
	const staleBlockPeerID int64 = 9964
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, staleBlockPeerID, 30, 1, 6000, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning staleBlock 1: %v", err)
	}
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, staleBlockPeerID, 31, 1, 6001, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning staleBlock 2: %v", err)
	}
	if claimed, err := env.store.ClaimPMTelegramBlock(ctx, ownerID, staleBlockPeerID, 6010, "b-stale"); err != nil || !claimed {
		t.Fatalf("ClaimPMTelegramBlock = (%v, %v)", claimed, err)
	}
	// AT-25: an active block_pending claim must not be superseded by unblock.
	if _, err := env.store.BeginPMUnblock(ctx, ownerID, staleBlockPeerID, 6011, "u-too-early"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("BeginPMUnblock(active block_pending) = %v, want sql.ErrNoRows", err)
	}
	// Reset after the 30s lease is stale. The prior RPC outcome is uncertain;
	// the explicit unblock below is a compensating reconciliation request.
	if okReset, err := env.store.ResetPMPeer(ctx, ownerID, staleBlockPeerID, 6045, appstore.DefaultPMPeerTTL); err != nil || !okReset {
		t.Fatalf("ResetPMPeer(stale block_pending) = (%v, %v), want (true, nil)", okReset, err)
	}
	// Explicit unblock is still allowed on pending + block_pending.
	if _, err := env.store.BeginPMUnblock(ctx, ownerID, staleBlockPeerID, 6046, "u-after-reset"); err != nil {
		t.Fatalf("BeginPMUnblock(pending + block_pending): %v", err)
	}
	// Late FinishPMTelegramBlock from stale token b-stale must NOT overwrite unblock_pending.
	if staleDone, err := env.store.FinishPMTelegramBlock(ctx, ownerID, staleBlockPeerID, "b-stale", appstore.TGBlockBlocked, 6047, ""); err != nil || staleDone {
		t.Fatalf("stale FinishPMTelegramBlock = (%v, %v), want (false, nil)", staleDone, err)
	}
	if completed, err := env.store.CompletePMUnblock(ctx, ownerID, staleBlockPeerID, "u-after-reset", 6048); err != nil || !completed {
		t.Fatalf("CompletePMUnblock = (%v, %v), want (true, nil)", completed, err)
	}

	// AT-27/AT-28: stale block_pending can be explicitly reconciled without a
	// preceding reset, and its late completion is fenced by the new unblock token.
	const staleNoResetPeerID int64 = 9965
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, staleNoResetPeerID, 40, 1, 6100, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning staleNoReset 1: %v", err)
	}
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, staleNoResetPeerID, 41, 1, 6101, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning staleNoReset 2: %v", err)
	}
	if claimed, err := env.store.ClaimPMTelegramBlock(ctx, ownerID, staleNoResetPeerID, 6110, "b-stale-no-reset"); err != nil || !claimed {
		t.Fatalf("ClaimPMTelegramBlock(staleNoReset) = (%v, %v)", claimed, err)
	}
	if _, err := env.store.BeginPMUnblock(ctx, ownerID, staleNoResetPeerID, 6141, "u-stale-no-reset"); err != nil {
		t.Fatalf("BeginPMUnblock(stale without reset): %v", err)
	}
	if staleDone, err := env.store.FinishPMTelegramBlock(ctx, ownerID, staleNoResetPeerID, "b-stale-no-reset", appstore.TGBlockBlocked, 6142, ""); err != nil || staleDone {
		t.Fatalf("late FinishPMTelegramBlock = (%v, %v), want (false, nil)", staleDone, err)
	}
	// AT-29: exercise the external compensation path. The old contacts.block
	// outcome is unknowable after lease expiry, so explicit unblock must issue a
	// fresh contacts.unblock rather than assuming the stale request never landed.
	const ambiguousPeerID int64 = 9966
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, ambiguousPeerID, 42, 1, 6200, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning ambiguous 1: %v", err)
	}
	if _, _, err := env.store.RecordPMWarning(ctx, ownerID, ambiguousPeerID, 43, 1, 6201, appstore.DefaultPMPeerTTL); err != nil {
		t.Fatalf("RecordPMWarning ambiguous 2: %v", err)
	}
	if claimed, err := env.store.ClaimPMTelegramBlock(ctx, ownerID, ambiguousPeerID, 6210, "b-ambiguous"); err != nil || !claimed {
		t.Fatalf("ClaimPMTelegramBlock(ambiguous) = (%v, %v)", claimed, err)
	}
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9820, Out: true})
	blocker.unblockErr = nil
	beforeUnblockCalls := blocker.unblockCalls
	staleEntities := runtime.EntityContext{Users: []tg.UserClass{&tg.User{ID: ownerID, AccessHash: 1}, &tg.User{ID: ambiguousPeerID, AccessHash: 996601}}}
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     ownerPeer,
		Entities: staleEntities,
		Update:   &tg.UpdateNewMessage{Message: &tg.Message{ID: 12, Out: true, PeerID: &tg.PeerUser{UserID: ownerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: ".pmpermit unblock 9966"}},
	}); err != nil {
		t.Fatalf("AT-29 unblock ambiguous stale block: %v", err)
	}
	if blocker.unblockCalls != beforeUnblockCalls+1 {
		t.Fatalf("AT-29 UnblockUser calls = %d, want %d", blocker.unblockCalls, beforeUnblockCalls+1)
	}
}

type failingProvenanceStore struct {
	recordErr error
	lookupErr error
}

func (f *failingProvenanceStore) RecordBotSentMessage(_ context.Context, _ int64, _ int, _ int64, _ int, _ int64) error {
	return f.recordErr
}

func (f *failingProvenanceStore) IsBotSentMessage(_ context.Context, _ int64, _ int, _ int64, _ int) (bool, error) {
	return false, f.lookupErr
}

func TestBotSentProvenanceWriteAndLookupFailures(t *testing.T) {
	ctx := context.Background()
	env := setupAutomationTest(t)
	const ownerID int64 = 100
	const peerID int64 = 6666

	if err := env.store.SetPMConfig(ctx, ownerID, true, 3, "wait", 1000); err != nil {
		t.Fatalf("SetPMConfig: %v", err)
	}

	// 1. Write failure: in-memory tracker still protects Out=true echo from auto-approving.
	prov := &failingProvenanceStore{recordErr: errors.New("disk full")}
	mock := tgmock.NewRequire(t)
	mock.ExpectFunc(func(bin.Encoder) {}).ThenResult(&tg.UpdateShortSentMessage{ID: 9501, Out: true})

	handler, err := NewClassAHandler(ClassAOrchestratorConfig{
		SelfID:     ownerID,
		Prefixes:   []string{"."},
		Registry:   env.reg,
		API:        tg.NewClient(mock),
		PMPermit:   env.pmpermit,
		AFK:        env.afk,
		Provenance: prov,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler: %v", err)
	}

	peer := runtime.PeerKey{Kind: runtime.PeerUser, ID: peerID}
	entities := runtime.EntityContext{
		Users: []tg.UserClass{&tg.User{ID: peerID, AccessHash: 1}},
	}
	if err := handler(ctx, runtime.WorkItem{
		Class:    runtime.ClassA,
		Peer:     peer,
		Entities: entities,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 1, Out: false, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: peerID}, Message: "hi"},
		},
	}); err != nil {
		t.Fatalf("incoming PM: %v", err)
	}
	if err := handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  peer,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 9501, Out: true, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "wait"},
		},
	}); err != nil {
		t.Fatalf("Out=true after write failure: %v", err)
	}
	rec, ok, err := env.store.GetPMPeer(ctx, ownerID, peerID, 1001)
	if err != nil || !ok || rec.Status != appstore.PMStatusPending {
		t.Fatalf("peer after write failure = (%+v, %v, %v), want pending", rec, ok, err)
	}

	// 2. Lookup failure on cache miss: fail-closed (returns error, does not auto-approve).
	prov.lookupErr = errors.New("sqlite read failed")
	err = handler(ctx, runtime.WorkItem{
		Class: runtime.ClassA,
		Peer:  peer,
		Update: &tg.UpdateNewMessage{
			Message: &tg.Message{ID: 9999, Out: true, PeerID: &tg.PeerUser{UserID: peerID}, FromID: &tg.PeerUser{UserID: ownerID}, Message: "unknown"},
		},
	})
	if !errors.Is(err, prov.lookupErr) {
		t.Fatalf("expected lookup error %v, got %v", prov.lookupErr, err)
	}
	rec, _, err = env.store.GetPMPeer(ctx, ownerID, peerID, 1002)
	if err != nil || rec.Status != appstore.PMStatusPending {
		t.Fatalf("peer after lookup failure = (%+v, %v), want pending", rec, err)
	}
}
