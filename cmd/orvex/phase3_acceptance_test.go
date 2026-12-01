package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgmock"

	"github.com/inipew/orvex/internal/observability"
	"github.com/inipew/orvex/internal/plugins"
	"github.com/inipew/orvex/internal/plugins/builtin"
	"github.com/inipew/orvex/internal/runtime"
	"github.com/inipew/orvex/internal/store/appstore"
	"github.com/inipew/orvex/internal/store/migrations"
	"github.com/inipew/orvex/internal/store/peerstore"
	"github.com/inipew/orvex/internal/store/sessionstore"
	"github.com/inipew/orvex/internal/store/sqlite"
	"github.com/inipew/orvex/internal/store/updatestore"
	"github.com/inipew/orvex/internal/tgadapter"
)

func TestPhase3CommandPipelinePersistenceAndShutdown(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "phase3_accept.db")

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

	ring := observability.NewRingBuffer(observability.DefaultRingBufferEntries)
	var logBuf bytes.Buffer
	logger, atomicLvl, err := observability.NewLogger(observability.Options{
		Level:      "info",
		Format:     "json",
		Output:     &logBuf,
		RingBuffer: ring,
	})
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}

	tracker, err := runtime.NewTaskTracker(runtime.TaskTrackerConfig{
		MaxConcurrentTasks: 8,
		RootCtx:            ctx,
		Logger:             logger,
	})
	if err != nil {
		t.Fatalf("NewTaskTracker: %v", err)
	}

	reg, err := plugins.NewRegistry(plugins.RegistryConfig{
		Store:       store,
		PolicyStore: store,
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	p3, err := registerPhase3BuiltinPlugins(reg, store, atomicLvl, ring, tracker, logger)
	if err != nil {
		t.Fatalf("registerPhase3BuiltinPlugins: %v", err)
	}
	if err := reg.Hydrate(ctx); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}

	const ownerID int64 = 100
	const sudoID int64 = 200
	const strangerID int64 = 300
	const groupID int64 = 700
	const channelID int64 = 800

	// Capture every Telegram reply/edit sent through TGResponder -> tgmock.
	var replies []string
	mock := tgmock.NewRequire(t)
	// Expect 14 outgoing TGResponder calls across the acceptance script below.
	// Outgoing owner messages use MessagesEditMessageRequest; incoming messages use MessagesSendMessageRequest.
	expectOutgoingEdit := func() {
		mock.ExpectFunc(func(b bin.Encoder) {
			req, ok := b.(*tg.MessagesEditMessageRequest)
			if !ok {
				t.Errorf("expected MessagesEditMessageRequest, got %T", b)
				return
			}
			replies = append(replies, req.Message)
		}).ThenResult(&tg.Updates{})
	}
	expectIncomingReply := func() {
		mock.ExpectFunc(func(b bin.Encoder) {
			req, ok := b.(*tg.MessagesSendMessageRequest)
			if !ok {
				t.Errorf("expected MessagesSendMessageRequest, got %T", b)
				return
			}
			replies = append(replies, req.Message)
		}).ThenResult(&tg.UpdateShortSentMessage{ID: len(replies) + 100, Pts: 1, PtsCount: 1, Date: 100})
	}

	// Scripted expectations in exact dispatch order:
	expectOutgoingEdit()  // 1. owner .addsudo 200
	expectOutgoingEdit()  // 2. owner .addscmd notes
	expectOutgoingEdit()  // 3. owner .addscmd ping
	expectOutgoingEdit()  // 4. owner .disable core (protected)
	expectOutgoingEdit()  // 5. owner .addnote rules Welcome
	expectOutgoingEdit()  // 6. owner .pmpermit on
	expectOutgoingEdit()  // 7. owner .afk brb (msg ID=10 in group)
	expectIncomingReply() // 8. stranger PM ".help" -> PM Permit Warning 1/3 (blocks .help & AFK)
	expectIncomingReply() // 9. sudo PM ".notes get rules" -> bypasses PM Permit, returns note
	expectIncomingReply() // 10. stranger group reply to owner msg ID=10 -> AFK reply
	expectIncomingReply() // 11. sudo channel ".ping" -> local dispatch latency (ScopeAll, no PM Permit)
	expectOutgoingEdit()  // 12. owner .setlvl debug
	expectOutgoingEdit()  // 13. owner .logs -n 5
	expectOutgoingEdit()  // 14. owner .cancel <id>

	api := tg.NewClient(mock)
	classAHandler, err := builtin.NewClassAHandler(builtin.ClassAOrchestratorConfig{
		SelfID:      ownerID,
		Prefixes:    []string{"."},
		Registry:    reg,
		API:         api,
		TaskTracker: tracker,
		Logger:      logger,
		AFK:         p3.AFK,
		PMPermit:    p3.PMPermit,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler: %v", err)
	}

	disp, err := runtime.NewDispatcher(runtime.DispatcherConfig{
		NumShards:          2,
		ShardQueueCapacity: 8,
		ClassAAckDeadline:  2 * time.Second,
		Logger:             logger,
		ClassAHandler:      classAHandler,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	if err := disp.Start(); err != nil {
		t.Fatalf("disp.Start: %v", err)
	}

	users := []tg.UserClass{
		&tg.User{ID: ownerID, AccessHash: 1, FirstName: "Owner"},
		&tg.User{ID: sudoID, AccessHash: 2, FirstName: "Sudo", Phone: "+15550002222"},
		&tg.User{ID: strangerID, AccessHash: 3, FirstName: "Stranger"},
	}
	chats := []tg.ChatClass{
		&tg.Chat{ID: groupID, Title: "Test Group"},
		&tg.Channel{ID: channelID, AccessHash: 88, Title: "Test Channel"},
	}

	dispatchMessage := func(peer tg.PeerClass, fromID int64, msgID int, out bool, text string, replyTo tg.MessageReplyHeaderClass) error {
		msg := &tg.Message{
			ID:      msgID,
			Out:     out,
			PeerID:  peer,
			FromID:  &tg.PeerUser{UserID: fromID},
			Message: text,
		}
		if replyTo != nil {
			msg.ReplyTo = replyTo
		}
		return disp.Handle(ctx, &tg.Updates{
			Users: users,
			Chats: chats,
			Updates: []tg.UpdateClass{
				&tg.UpdateNewMessage{Message: msg},
			},
		})
	}

	requireDispatchSuccess := func(err error, label string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s failed: %v", label, err)
		}
	}

	// 1-6: Owner setup via Dispatcher -> ClassAHandler -> Registry.
	requireDispatchSuccess(dispatchMessage(&tg.PeerUser{UserID: ownerID}, ownerID, 1, true, fmt.Sprintf(".addsudo %d", sudoID), nil), "addsudo")
	requireDispatchSuccess(dispatchMessage(&tg.PeerUser{UserID: ownerID}, ownerID, 2, true, ".addscmd notes", nil), "addscmd notes")
	requireDispatchSuccess(dispatchMessage(&tg.PeerUser{UserID: ownerID}, ownerID, 3, true, ".addscmd ping", nil), "addscmd ping")
	requireDispatchSuccess(dispatchMessage(&tg.PeerUser{UserID: ownerID}, ownerID, 4, true, ".disable core", nil), "disable core")
	requireDispatchSuccess(dispatchMessage(&tg.PeerUser{UserID: ownerID}, ownerID, 5, true, ".addnote rules Welcome", nil), "addnote")
	requireDispatchSuccess(dispatchMessage(&tg.PeerUser{UserID: ownerID}, ownerID, 6, true, ".pmpermit on", nil), "pmpermit on")

	// 7: Owner activates AFK in group (msg ID=10 recorded for reply-to-owner).
	requireDispatchSuccess(dispatchMessage(&tg.PeerChat{ChatID: groupID}, ownerID, 10, true, ".afk brb", nil), "group .afk")

	// 8: Stranger PM with ".help" -> PM Permit intercepts BEFORE command/AFK.
	requireDispatchSuccess(dispatchMessage(&tg.PeerUser{UserID: strangerID}, strangerID, 11, false, ".help", nil), "stranger pm .help")

	// 9: Sudo PM ".notes get rules" -> bypasses PM Permit, reads note; ".addnote" is
	// rejected cleanly (expected user-level error does not fail update application).
	requireDispatchSuccess(dispatchMessage(&tg.PeerUser{UserID: sudoID}, sudoID, 12, false, ".notes get rules", nil), "sudo notes get")
	requireDispatchSuccess(dispatchMessage(&tg.PeerUser{UserID: sudoID}, sudoID, 13, false, ".addnote hack nope", nil), "sudo addnote expected denial")
	if _, nErr := store.GetNote(ctx, ownerID, "hack"); !errors.Is(nErr, appstore.ErrNoteNotFound) {
		t.Fatalf("expected unauthorized note 'hack' not persisted, got %v", nErr)
	}

	// 10: Stranger group reply to owner msg ID=10 triggers AFK; reply to non-owner ID=99 does not.
	requireDispatchSuccess(dispatchMessage(&tg.PeerChat{ChatID: groupID}, strangerID, 14, false, "hi", &tg.MessageReplyHeader{ReplyToMsgID: 10}), "group reply-to-owner")
	requireDispatchSuccess(dispatchMessage(&tg.PeerChat{ChatID: groupID}, strangerID, 15, false, "hi", &tg.MessageReplyHeader{ReplyToMsgID: 99}), "group reply-to-other")

	// 11: Sudo channel ".ping" reports real DispatchedAt latency (no PM Permit in channel scope).
	requireDispatchSuccess(dispatchMessage(&tg.PeerChannel{ChannelID: channelID}, sudoID, 16, false, ".ping", nil), "channel .ping")

	// 12-13: Owner .setlvl debug & .logs -n 5.
	requireDispatchSuccess(dispatchMessage(&tg.PeerUser{UserID: ownerID}, ownerID, 17, true, ".setlvl debug", nil), "setlvl debug")
	requireDispatchSuccess(dispatchMessage(&tg.PeerUser{UserID: ownerID}, ownerID, 18, true, ".logs -n 5", nil), "logs")

	// 14: Active background task cancelled via .cancel <id>.
	bgStarted := make(chan struct{})
	bgDone := make(chan struct{})
	bgID, err := tracker.Go("accept-bg", runtime.PeerKey{Kind: runtime.PeerUser, ID: ownerID}, func(tctx context.Context) error {
		close(bgStarted)
		<-tctx.Done()
		close(bgDone)
		return tctx.Err()
	})
	if err != nil {
		t.Fatalf("tracker.Go: %v", err)
	}
	<-bgStarted
	requireDispatchSuccess(dispatchMessage(&tg.PeerUser{UserID: ownerID}, ownerID, 19, true, fmt.Sprintf(".cancel %d", bgID), nil), "cancel bg")
	<-bgDone

	// Verify key replies across all expectations.
	if len(replies) != 14 {
		t.Fatalf("expected 14 replies, got %d: %v", len(replies), replies)
	}
	if !strings.Contains(replies[3], "protected") {
		t.Fatalf("expected protected core rejection, got %q", replies[3])
	}
	if !strings.Contains(replies[7], "Warning 1/3") {
		t.Fatalf("expected PM Permit warning for stranger PM, got %q", replies[7])
	}
	if !strings.Contains(replies[8], "Welcome") {
		t.Fatalf("expected sudo notes get Welcome, got %q", replies[8])
	}
	if !strings.Contains(replies[9], "brb") {
		t.Fatalf("expected AFK reply in group for reply-to-owner, got %q", replies[9])
	}
	if !strings.Contains(replies[10], "Local dispatch processing time:") || strings.Contains(replies[10], "unavailable") {
		t.Fatalf("expected valid channel ping latency, got %q", replies[10])
	}
	if !strings.Contains(replies[12], "Recent logs") {
		t.Fatalf("expected Recent logs output, got %q", replies[12])
	}
	if !strings.Contains(replies[13], "Cancellation requested") {
		t.Fatalf("expected cancel confirmation, got %q", replies[13])
	}

	// Owner normal outgoing message auto-clears AFK.
	requireDispatchSuccess(dispatchMessage(&tg.PeerUser{UserID: ownerID}, ownerID, 20, true, "back now", nil), "owner auto-clear afk")
	if afkSt, err := store.GetAFK(ctx, ownerID); err != nil || afkSt.Enabled {
		t.Fatalf("expected AFK auto-cleared on owner outgoing message, got (%+v, %v)", afkSt, err)
	}

	// Ordered shutdown: Dispatcher -> TaskTracker -> DB pools.
	shutCtx, shutCancel := context.WithTimeout(ctx, 2*time.Second)
	defer shutCancel()
	if err := disp.Close(shutCtx); err != nil {
		t.Fatalf("disp.Close: %v", err)
	}
	if err := tracker.Close(shutCtx); err != nil {
		t.Fatalf("tracker.Close: %v", err)
	}
	if tracker.ActiveCount() != 0 {
		t.Fatalf("expected 0 active tasks after shutdown, got %d", tracker.ActiveCount())
	}
	if err := pools.Close(); err != nil {
		t.Fatalf("pools.Close: %v", err)
	}

	// Restart recovery: reopen DB, re-register Phase 3 plugins, Hydrate, and verify persisted state.
	pools2, err := sqlite.OpenPools(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen OpenPools: %v", err)
	}
	defer func() { _ = pools2.Close() }()
	store2, err := appstore.NewSQLiteStore(pools2)
	if err != nil {
		t.Fatalf("reopen NewSQLiteStore: %v", err)
	}
	reg2, err := plugins.NewRegistry(plugins.RegistryConfig{Store: store2, PolicyStore: store2})
	if err != nil {
		t.Fatalf("reopen NewRegistry: %v", err)
	}
	if _, err := registerPhase3BuiltinPlugins(reg2, store2, atomicLvl, ring, tracker, logger); err != nil {
		t.Fatalf("reopen registerPhase3BuiltinPlugins: %v", err)
	}
	if err := reg2.Hydrate(ctx); err != nil {
		t.Fatalf("reopen Hydrate: %v", err)
	}
	if note, err := store2.GetNote(ctx, ownerID, "rules"); err != nil || note.Content != "Welcome" {
		t.Fatalf("note lost across restart: (%+v, %v)", note, err)
	}
	if pmCfg, found, err := store2.GetPMConfig(ctx, ownerID); err != nil || !found || !pmCfg.Enabled {
		t.Fatalf("pmpermit config lost across restart: (%+v, %v, %v)", pmCfg, found, err)
	}
}

func TestPhase3CombinedRunnerAndPluginsAcceptance(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "runner_p3.db")
	pools, err := sqlite.OpenPools(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	defer func() { _ = pools.Close() }()
	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase3()); err != nil {
		t.Fatalf("Migrate Phase3: %v", err)
	}

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	sessStore, err := sessionstore.NewFileStore(sessionstore.Options{
		SessionPath: filepath.Join(dir, "orvex.session"),
		PrimaryKey:  key,
	})
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	pStore, err := peerstore.NewSQLiteStorage(pools)
	if err != nil {
		t.Fatalf("peerstore: %v", err)
	}
	pCache := peerstore.NewBoundedCache(64, time.Minute)
	uStore, err := updatestore.NewSQLiteStorage(pools)
	if err != nil {
		t.Fatalf("updatestore: %v", err)
	}
	aStore, err := appstore.NewSQLiteStore(pools)
	if err != nil {
		t.Fatalf("appstore: %v", err)
	}

	const selfID int64 = 1000
	const strangerID int64 = 2001
	if err := uStore.CommitInitialBaseline(ctx, selfID, updates.State{Pts: 10, Date: 1700000000, Seq: 1}, 1700000001); err != nil {
		t.Fatalf("CommitInitialBaseline: %v", err)
	}
	if err := pStore.Save(ctx, peers.Key{Prefix: "users_", ID: selfID}, peers.Value{AccessHash: 11}); err != nil {
		t.Fatalf("peerStore.Save self: %v", err)
	}
	if err := pStore.Save(ctx, peers.Key{Prefix: "users_", ID: strangerID}, peers.Value{AccessHash: 22}); err != nil {
		t.Fatalf("peerStore.Save stranger: %v", err)
	}

	ring := observability.NewRingBuffer(observability.DefaultRingBufferEntries)
	var logBuf bytes.Buffer
	logger, atomicLvl, err := observability.NewLogger(observability.Options{
		Level:      "info",
		Format:     "json",
		Output:     &logBuf,
		RingBuffer: ring,
	})
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	tracker, err := runtime.NewTaskTracker(runtime.TaskTrackerConfig{
		MaxConcurrentTasks: 8,
		RootCtx:            ctx,
		Logger:             logger,
	})
	if err != nil {
		t.Fatalf("NewTaskTracker: %v", err)
	}
	reg, err := plugins.NewRegistry(plugins.RegistryConfig{
		Store:       aStore,
		PolicyStore: aStore,
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	p3, err := registerPhase3BuiltinPlugins(reg, aStore, atomicLvl, ring, tracker, logger)
	if err != nil {
		t.Fatalf("registerPhase3BuiltinPlugins: %v", err)
	}
	if err := reg.Hydrate(ctx); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}

	mock := tgmock.NewRequire(t)
	// Startup getDifference -> empty.
	mock.ExpectFunc(func(b bin.Encoder) {
		if _, ok := b.(*tg.UpdatesGetDifferenceRequest); !ok {
			t.Fatalf("expected UpdatesGetDifferenceRequest, got %T", b)
		}
	}).ThenResult(&tg.UpdatesDifferenceEmpty{Date: 1700000000, Seq: 1})

	var runnerReplies []string
	// 1) Owner outgoing .pmpermit on (FromID omitted, Out=true -> normalized to selfID!)
	mock.ExpectFunc(func(b bin.Encoder) {
		req, ok := b.(*tg.MessagesEditMessageRequest)
		if !ok {
			t.Fatalf("expected MessagesEditMessageRequest, got %T", b)
		}
		runnerReplies = append(runnerReplies, req.Message)
	}).ThenResult(&tg.Updates{})
	// 2) Stranger PM msg ID=501 triggers gotd getDifference, then PM Permit Warning 1/3
	mock.ExpectFunc(func(b bin.Encoder) {
		if _, ok := b.(*tg.UpdatesGetDifferenceRequest); !ok {
			t.Fatalf("expected UpdatesGetDifferenceRequest for stranger, got %T", b)
		}
	}).ThenResult(&tg.UpdatesDifference{
		NewMessages: []tg.MessageClass{
			&tg.Message{
				ID:      501,
				PeerID:  &tg.PeerUser{UserID: strangerID},
				FromID:  &tg.PeerUser{UserID: strangerID},
				Message: "hello",
				Date:    1700000004,
			},
		},
		Users: []tg.UserClass{&tg.User{ID: strangerID, AccessHash: 22}},
		State: tg.UpdatesState{Pts: 13, Date: 1700000004, Seq: 1},
	})
	mock.ExpectFunc(func(b bin.Encoder) {
		req, ok := b.(*tg.MessagesSendMessageRequest)
		if !ok {
			t.Fatalf("expected MessagesSendMessageRequest, got %T", b)
		}
		runnerReplies = append(runnerReplies, req.Message)
	}).ThenResult(&tg.UpdateShortSentMessage{ID: 601, Pts: 12, PtsCount: 1, Date: 1700000005})
	// 3) Owner outgoing .ping after expected command errors -> proves Runner's Manager did NOT stop!
	pingDone := make(chan struct{})
	mock.ExpectFunc(func(b bin.Encoder) {
		req, ok := b.(*tg.MessagesEditMessageRequest)
		if !ok {
			t.Fatalf("expected MessagesEditMessageRequest for .ping, got %T", b)
		}
		runnerReplies = append(runnerReplies, req.Message)
		close(pingDone)
	}).ThenResult(&tg.Updates{})

	api := tg.NewClient(mock)
	classAHandler, err := builtin.NewClassAHandler(builtin.ClassAOrchestratorConfig{
		SelfID:      selfID,
		Prefixes:    []string{"."},
		Registry:    reg,
		API:         api,
		TaskTracker: tracker,
		Logger:      logger,
		AFK:         p3.AFK,
		PMPermit:    p3.PMPermit,
	})
	if err != nil {
		t.Fatalf("NewClassAHandler: %v", err)
	}

	var runner *tgadapter.Runner
	disp, err := runtime.NewDispatcher(runtime.DispatcherConfig{
		NumShards:          2,
		ShardQueueCapacity: 8,
		ClassAAckDeadline:  2 * time.Second,
		Logger:             logger,
		OnReadyChange: func(rev uint64, accepting bool) {
			if runner != nil {
				runner.SetDispatcherAcceptingRev(rev, accepting)
			}
		},
		ClassAHandler: classAHandler,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	runner, err = tgadapter.NewRunner(tgadapter.RunnerConfig{
		AppID:          12345,
		AppHash:        "0123456789abcdef",
		SessionStorage: sessStore,
		PeerStorage:    pStore,
		PeerCache:      pCache,
		UpdateStorage:  uStore,
		UpdateHandler: telegram.UpdateHandlerFunc(func(hCtx context.Context, u tg.UpdatesClass) error {
			return disp.Handle(hCtx, u)
		}),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}
	if err := disp.Start(); err != nil {
		t.Fatalf("disp.Start: %v", err)
	}

	onStart := make(chan struct{})
	runErr := make(chan error, 1)
	go func() {
		runErr <- runner.StartUpdates(ctx, api, selfID, false, func(context.Context) { close(onStart) })
	}()
	select {
	case <-onStart:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Runner OnStart")
	}

	mgr := runner.UpdatesManager()
	// 1. Outgoing owner .pmpermit on with FromID=nil (C1 identity normalization).
	if err := mgr.Handle(ctx, &tg.Updates{
		Users: []tg.UserClass{&tg.User{ID: selfID, AccessHash: 11}},
		Updates: []tg.UpdateClass{
			&tg.UpdateNewMessage{
				Message: &tg.Message{
					ID:      1,
					Out:     true,
					PeerID:  &tg.PeerUser{UserID: selfID},
					Message: ".pmpermit on",
					Date:    1700000002,
				},
				Pts:      11,
				PtsCount: 1,
			},
		},
	}); err != nil {
		t.Fatalf("mgr.Handle(.pmpermit on): %v", err)
	}

	// 2. Expected user-level error (.ping --unknownflag) must NOT stop Manager.
	if err := mgr.Handle(ctx, &tg.Updates{
		Users: []tg.UserClass{&tg.User{ID: selfID, AccessHash: 11}},
		Updates: []tg.UpdateClass{
			&tg.UpdateNewMessage{
				Message: &tg.Message{
					ID:      2,
					Out:     true,
					PeerID:  &tg.PeerUser{UserID: selfID},
					Message: ".ping --unknownflag",
					Date:    1700000003,
				},
				Pts:      12,
				PtsCount: 1,
			},
		},
	}); err != nil {
		t.Fatalf("expected user-level error must not fail update application: %v", err)
	}

	// 3. Stranger PM msg ID=501 triggers Warning 1/3.
	if err := mgr.Handle(ctx, &tg.Updates{
		Users: []tg.UserClass{&tg.User{ID: strangerID, AccessHash: 22}},
		Updates: []tg.UpdateClass{
			&tg.UpdateNewMessage{
				Message: &tg.Message{
					ID:      501,
					PeerID:  &tg.PeerUser{UserID: strangerID},
					FromID:  &tg.PeerUser{UserID: strangerID},
					Message: "hello",
					Date:    1700000004,
				},
				Pts:      13,
				PtsCount: 1,
			},
		},
	}); err != nil {
		t.Fatalf("stranger PM: %v", err)
	}

	// 4. Subsequent .ping proves Runner's updates.Manager is still alive and responsive.
	if err := mgr.Handle(ctx, &tg.Updates{
		Users: []tg.UserClass{&tg.User{ID: selfID, AccessHash: 11}},
		Updates: []tg.UpdateClass{
			&tg.UpdateNewMessage{
				Message: &tg.Message{
					ID:      3,
					Out:     true,
					PeerID:  &tg.PeerUser{UserID: selfID},
					Message: ".ping",
					Date:    1700000006,
				},
				Pts:      14,
				PtsCount: 1,
			},
		},
	}); err != nil {
		t.Fatalf("subsequent .ping: %v", err)
	}

	select {
	case <-pingDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for subsequent .ping")
	}

	if len(runnerReplies) != 3 || !strings.Contains(runnerReplies[1], "Warning 1/3") || !strings.Contains(runnerReplies[2], "Local dispatch processing time:") {
		t.Fatalf("unexpected combined Runner replies: %v", runnerReplies)
	}

	// Ordered shutdown (C6): Runner.StopUpdates -> Dispatcher.Close -> TaskTracker.Close -> pools.Close -> logger.Sync.
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer shutCancel()
	if err := runner.StopUpdates(shutCtx); err != nil {
		t.Fatalf("runner.StopUpdates: %v", err)
	}
	<-runErr
	if err := disp.Close(shutCtx); err != nil {
		t.Fatalf("disp.Close: %v", err)
	}
	if err := tracker.Close(shutCtx); err != nil {
		t.Fatalf("tracker.Close: %v", err)
	}
	if err := pools.Close(); err != nil {
		t.Fatalf("pools.Close: %v", err)
	}
	_ = logger.Sync()
}
