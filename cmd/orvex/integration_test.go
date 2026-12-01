package main

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgmock"
	"go.uber.org/zap"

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

type phase2TestStack struct {
	pools     *sqlite.Pools
	sessStore *sessionstore.FileStore
	peerStore *peerstore.SQLiteStorage
	peerCache *peerstore.BoundedCache
	updStore  *updatestore.SQLiteStorage
	appStore  *appstore.SQLiteStore
	registry  *plugins.Registry
	tracker   *runtime.TaskTracker
	admin     *runtime.AdminCache
	logger    *zap.Logger
	logBuf    *bytes.Buffer
}

func newPhase2TestStack(t *testing.T) *phase2TestStack {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()

	pools, err := sqlite.OpenPools(ctx, filepath.Join(dir, "orvex.db"))
	if err != nil {
		t.Fatalf("OpenPools: %v", err)
	}
	t.Cleanup(func() { _ = pools.Close() })

	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase2()); err != nil {
		t.Fatalf("Migrate Phase2: %v", err)
	}

	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	sess, err := sessionstore.NewFileStore(sessionstore.Options{
		SessionPath: filepath.Join(dir, "orvex.session"),
		PrimaryKey:  key,
	})
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	ps, err := peerstore.NewSQLiteStorage(pools)
	if err != nil {
		t.Fatalf("peerstore: %v", err)
	}
	pc := peerstore.NewBoundedCache(64, time.Minute)
	us, err := updatestore.NewSQLiteStorage(pools)
	if err != nil {
		t.Fatalf("updatestore: %v", err)
	}
	as, err := appstore.NewSQLiteStore(pools)
	if err != nil {
		t.Fatalf("appstore: %v", err)
	}
	ac, err := runtime.NewAdminCache(runtime.AdminCacheConfig{
		TTL:         10 * time.Second,
		MaxEntries:  16,
		MaxInflight: 8,
		Check: func(_ context.Context, _ runtime.PeerKey, userID int64) (bool, error) {
			return userID == 42, nil
		},
	})
	if err != nil {
		t.Fatalf("NewAdminCache: %v", err)
	}

	var logBuf bytes.Buffer
	logger, _, err := observability.NewLogger(observability.Options{
		Level:  "info",
		Format: "json",
		Output: &logBuf,
	})
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}

	reg, err := plugins.NewRegistry(plugins.RegistryConfig{
		Store:       as,
		PolicyStore: as,
		AdminCache:  ac,
		Logger:      logger,
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	tt, err := runtime.NewTaskTracker(runtime.TaskTrackerConfig{
		MaxConcurrentTasks: 8,
		RootCtx:            ctx,
		Logger:             logger,
	})
	if err != nil {
		t.Fatalf("NewTaskTracker: %v", err)
	}
	t.Cleanup(func() { _ = tt.Close(context.Background()) })

	return &phase2TestStack{
		pools:     pools,
		sessStore: sess,
		peerStore: ps,
		peerCache: pc,
		updStore:  us,
		appStore:  as,
		registry:  reg,
		tracker:   tt,
		admin:     ac,
		logger:    logger,
		logBuf:    &logBuf,
	}
}

type notifyCheckpointStore struct {
	*updatestore.SQLiteStorage
	onPts11 chan struct{}
	once    sync.Once
}

func (n *notifyCheckpointStore) SetState(ctx context.Context, userID int64, st updates.State) error {
	err := n.SQLiteStorage.SetState(ctx, userID, st)
	if err == nil && st.Pts == 11 {
		n.once.Do(func() { close(n.onPts11) })
	}
	return err
}

func TestPhase2EndToEndPipelineAndAutoDelete(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stack := newPhase2TestStack(t)
	const selfID int64 = 1000
	const senderID int64 = 42

	if err := stack.updStore.CommitInitialBaseline(ctx, selfID, updates.State{
		Pts:  10,
		Qts:  0,
		Date: 1700000000,
		Seq:  1,
	}, 1700000001); err != nil {
		t.Fatalf("CommitInitialBaseline: %v", err)
	}
	if err := stack.appStore.AddSudoUser(ctx, senderID, 1700000001); err != nil {
		t.Fatalf("AddSudoUser: %v", err)
	}
	if err := stack.appStore.AddSudoCommand(ctx, "echo", 1700000001); err != nil {
		t.Fatalf("AddSudoCommand: %v", err)
	}
	if err := stack.peerStore.Save(ctx, peers.Key{Prefix: "users_", ID: senderID}, peers.Value{AccessHash: 111}); err != nil {
		t.Fatalf("peerStore.Save: %v", err)
	}

	mock := tgmock.NewRequire(t)
	// 1. Startup getDifference returns empty.
	mock.ExpectFunc(func(b bin.Encoder) {
		if _, ok := b.(*tg.UpdatesGetDifferenceRequest); !ok {
			t.Fatalf("expected UpdatesGetDifferenceRequest, got %T", b)
		}
	}).ThenResult(&tg.UpdatesDifferenceEmpty{Date: 1700000000, Seq: 1})
	// 2. Live update with unknown user access hash triggers getDifference in gotd,
	// which delivers the command message and user entities through Dispatcher.
	mock.ExpectFunc(func(b bin.Encoder) {
		if _, ok := b.(*tg.UpdatesGetDifferenceRequest); !ok {
			t.Fatalf("expected UpdatesGetDifferenceRequest, got %T", b)
		}
	}).ThenResult(&tg.UpdatesDifference{
		NewMessages: []tg.MessageClass{
			&tg.Message{
				ID:      90,
				PeerID:  &tg.PeerUser{UserID: senderID},
				FromID:  &tg.PeerUser{UserID: senderID},
				Message: `.echo --upper "hello world"`,
				Date:    1700000002,
			},
		},
		OtherUpdates: []tg.UpdateClass{
			&tg.UpdateUserTyping{UserID: senderID, Action: &tg.SendMessageTypingAction{}},
		},
		Users: []tg.UserClass{&tg.User{ID: senderID, AccessHash: 111, FirstName: "SudoUser"}},
		State: tg.UpdatesState{Pts: 11, Qts: 0, Date: 1700000002, Seq: 1},
	})
	// 3. Responder.EditOrReply -> MessagesSendMessage (incoming message).
	mock.ExpectFunc(func(b bin.Encoder) {
		req, ok := b.(*tg.MessagesSendMessageRequest)
		if !ok {
			t.Fatalf("expected MessagesSendMessageRequest, got %T", b)
		}
		if req.Message != "HELLO WORLD" {
			t.Fatalf("reply text = %q, want HELLO WORLD", req.Message)
		}
	}).ThenResult(&tg.UpdateShortSentMessage{ID: 555, Pts: 12, PtsCount: 1, Date: 1700000005})
	// 3. Responder.AutoDelete -> MessagesDeleteMessages via TaskTracker.
	deletedDone := make(chan struct{})
	mock.ExpectFunc(func(b bin.Encoder) {
		req, ok := b.(*tg.MessagesDeleteMessagesRequest)
		if !ok {
			t.Fatalf("expected MessagesDeleteMessagesRequest, got %T", b)
		}
		if len(req.ID) != 1 || req.ID[0] != 555 {
			t.Fatalf("delete IDs = %v, want [555]", req.ID)
		}
		close(deletedDone)
	}).ThenResult(&tg.MessagesAffectedMessages{Pts: 13, PtsCount: 1})

	api := tg.NewClient(mock)

	var cmdExecuted atomic.Int32
	if err := stack.registry.Register(plugins.PluginDef{
		Name:           "test-substrate",
		DefaultEnabled: true,
		Commands: []plugins.CommandDef{{
			Name:  "echo",
			Flags: []runtime.FlagSpec{{Name: "upper", Short: "u", Kind: runtime.FlagBool}},
			Policy: runtime.CommandPolicy{
				Name:          "echo",
				AllowedScopes: runtime.ScopePrivate,
				OnlyAdmins:    true,
			},
			Handler: func(c *runtime.CommandContext) error {
				cmdExecuted.Add(1)
				out := strings.Join(c.Args, " ")
				if c.Flags["upper"].Bool {
					out = strings.ToUpper(out)
				}
				msgID, err := c.Responder.EditOrReply(c.Ctx, out)
				if err != nil {
					return err
				}
				return c.Responder.AutoDelete(c.Ctx, msgID, 0)
			},
		}},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := stack.registry.Hydrate(ctx); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}

	classAHandler, err := builtin.NewClassAHandler(builtin.ClassAOrchestratorConfig{
		SelfID:      selfID,
		Prefixes:    []string{"."},
		Registry:    stack.registry,
		API:         api,
		TaskTracker: stack.tracker,
		Logger:      stack.logger,
		ResolvePeer: func(rCtx context.Context, w runtime.WorkItem) (tg.InputPeerClass, error) {
			if w.Peer.Kind == runtime.PeerUser {
				v, found, fErr := stack.peerStore.Find(rCtx, peers.Key{Prefix: "users_", ID: w.Peer.ID})
				if fErr == nil && found {
					return &tg.InputPeerUser{UserID: w.Peer.ID, AccessHash: v.AccessHash}, nil
				}
			}
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("NewClassAHandler: %v", err)
	}

	var runner *tgadapter.Runner
	disp, err := runtime.NewDispatcher(runtime.DispatcherConfig{
		NumShards:          4,
		ShardQueueCapacity: 8,
		ClassAAckDeadline:  2 * time.Second,
		Logger:             stack.logger,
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

	checkpointAdvanced := make(chan struct{})
	notifStore := &notifyCheckpointStore{
		SQLiteStorage: stack.updStore,
		onPts11:       checkpointAdvanced,
	}

	runner, err = tgadapter.NewRunner(tgadapter.RunnerConfig{
		AppID:          12345,
		AppHash:        "0123456789abcdef",
		SessionStorage: stack.sessStore,
		PeerStorage:    stack.peerStore,
		PeerCache:      stack.peerCache,
		UpdateStorage:  notifStore,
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
		runErr <- runner.StartUpdates(ctx, api, selfID, false, func(_ context.Context) {
			close(onStart)
		})
	}()
	select {
	case <-onStart:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Runner OnStart")
	}

	// Inject mixed batch (Class A command + Class B typing).
	mgr := runner.UpdatesManager()
	if err := mgr.Handle(ctx, &tg.Updates{
		Users: []tg.UserClass{&tg.User{ID: senderID, AccessHash: 111, FirstName: "SudoUser"}},
		Date:  1700000002,
		Seq:   1,
		Updates: []tg.UpdateClass{
			&tg.UpdateUserTyping{UserID: senderID, Action: &tg.SendMessageTypingAction{}},
			&tg.UpdateNewMessage{
				Message: &tg.Message{
					ID:      90,
					PeerID:  &tg.PeerUser{UserID: senderID},
					FromID:  &tg.PeerUser{UserID: senderID},
					Message: `.echo --upper "hello world"`,
					Date:    1700000002,
				},
				Pts:      11,
				PtsCount: 1,
			},
		},
	}); err != nil {
		t.Fatalf("mgr.Handle: %v", err)
	}

	select {
	case <-deletedDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for AutoDelete RPC via TaskTracker")
	}
	select {
	case <-checkpointAdvanced:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for gotd checkpoint advancement to Pts=11")
	}
	if cmdExecuted.Load() != 1 {
		t.Fatalf("cmdExecuted = %d, want 1", cmdExecuted.Load())
	}
	if disp.Metrics().ClassBProcessed.Load() != 1 {
		t.Fatalf("ClassBProcessed = %d, want 1", disp.Metrics().ClassBProcessed.Load())
	}

	// Verify gotd advanced durable checkpoint to Pts=11 after Dispatcher ack.
	st, found, err := stack.updStore.GetState(ctx, selfID)
	if err != nil || !found || st.Pts != 11 {
		t.Fatalf("expected checkpoint Pts=11, got (%+v, %v, %v)", st, found, err)
	}

	// Ordered shutdown: Dispatcher -> TaskTracker -> Runner.
	shutCtx, shutCancel := context.WithTimeout(ctx, 2*time.Second)
	defer shutCancel()
	if err := disp.Close(shutCtx); err != nil {
		t.Fatalf("disp.Close: %v", err)
	}
	if err := stack.tracker.Close(shutCtx); err != nil {
		t.Fatalf("tracker.Close: %v", err)
	}
	if err := runner.StopUpdates(shutCtx); err != nil {
		t.Fatalf("runner.StopUpdates: %v", err)
	}
	<-runErr

	if runner.IsReady() || disp.IsAccepting() {
		t.Fatal("expected Runner and Dispatcher non-ready after shutdown")
	}
	if got := stack.tracker.Metrics().TasksSucceeded.Load(); got != 1 {
		t.Fatalf("TaskTracker TasksSucceeded = %d, want 1", got)
	}
	_ = stack.logger.Sync()
	if !strings.Contains(stack.logBuf.String(), `"outcome":"executed"`) {
		t.Fatalf("expected command executed outcome in structured logs, got: %s", stack.logBuf.String())
	}
}

func TestPhase2FailureMatrixAndObservabilityRedaction(t *testing.T) {
	ctx := context.Background()
	stack := newPhase2TestStack(t)

	// 1. StopOnApplyError + ack timeout halts Manager.Run without advancing checkpoint.
	const uid int64 = 2000
	if err := stack.updStore.CommitInitialBaseline(ctx, uid, updates.State{Pts: 50, Date: 1700000000, Seq: 1}, 1700000001); err != nil {
		t.Fatalf("CommitInitialBaseline: %v", err)
	}
	if err := stack.peerStore.Save(ctx, peers.Key{Prefix: "users_", ID: 9}, peers.Value{AccessHash: 999}); err != nil {
		t.Fatalf("peerStore.Save: %v", err)
	}

	mock := tgmock.NewRequire(t)
	mock.ExpectFunc(func(b bin.Encoder) {
		if _, ok := b.(*tg.UpdatesGetDifferenceRequest); !ok {
			t.Fatalf("expected UpdatesGetDifferenceRequest, got %T", b)
		}
	}).ThenResult(&tg.UpdatesDifferenceEmpty{Date: 1700000000, Seq: 1})
	mock.ExpectFunc(func(b bin.Encoder) {
		if _, ok := b.(*tg.UpdatesGetDifferenceRequest); !ok {
			t.Fatalf("expected UpdatesGetDifferenceRequest, got %T", b)
		}
	}).ThenResult(&tg.UpdatesDifference{
		NewMessages: []tg.MessageClass{
			&tg.Message{
				ID:      1,
				PeerID:  &tg.PeerUser{UserID: 9},
				FromID:  &tg.PeerUser{UserID: 9},
				Message: "slow",
				Date:    1700000002,
			},
		},
		State: tg.UpdatesState{Pts: 51, Qts: 0, Date: 1700000002, Seq: 1},
	})
	api := tg.NewClient(mock)

	disp, _ := runtime.NewDispatcher(runtime.DispatcherConfig{
		NumShards:          2,
		ShardQueueCapacity: 4,
		ClassAAckDeadline:  25 * time.Millisecond,
		ClassAHandler: func(hCtx context.Context, _ runtime.WorkItem) error {
			<-hCtx.Done()
			return hCtx.Err()
		},
	})
	_ = disp.Start()
	defer func() { _ = disp.Close(ctx) }()

	runner, err := tgadapter.NewRunner(tgadapter.RunnerConfig{
		AppID:          12345,
		AppHash:        "0123456789abcdef",
		SessionStorage: stack.sessStore,
		PeerStorage:    stack.peerStore,
		PeerCache:      stack.peerCache,
		UpdateStorage:  stack.updStore,
		UpdateHandler: telegram.UpdateHandlerFunc(func(hCtx context.Context, u tg.UpdatesClass) error {
			return disp.Handle(hCtx, u)
		}),
	})
	if err != nil {
		t.Fatalf("NewRunner: %v", err)
	}

	onStart := make(chan struct{})
	runErr := make(chan error, 1)
	go func() {
		runErr <- runner.StartUpdates(ctx, api, uid, false, func(_ context.Context) { close(onStart) })
	}()
	<-onStart

	_ = runner.UpdatesManager().Handle(ctx, &tg.UpdateShortMessage{ID: 1, UserID: 9, Message: "slow", Pts: 51, PtsCount: 1, Date: 1700000002})
	select {
	case err := <-runErr:
		if err == nil {
			t.Fatal("expected Manager.Run to stop on Class A ack timeout error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StopOnApplyError exit")
	}

	st, _, _ := stack.updStore.GetState(ctx, uid)
	if st.Pts != 50 {
		t.Fatalf("checkpoint Pts = %d, want 50 (must not advance on handler timeout)", st.Pts)
	}

	// 2. Concurrent plugin mutations while Registry lookups run.
	_ = stack.registry.Register(plugins.PluginDef{
		Name:           "p1",
		DefaultEnabled: true,
		Commands:       []plugins.CommandDef{{Name: "cmd1", Handler: func(*runtime.CommandContext) error { return nil }}},
	})
	_ = stack.registry.Hydrate(ctx)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				_ = stack.registry.DisablePlugin(ctx, "p1")
			} else {
				_ = stack.registry.EnablePlugin(ctx, "p1")
			}
			_, _ = stack.registry.LookupCommand("cmd1")
		}(i)
	}
	wg.Wait()

	dbEnabled, _, _ := stack.appStore.GetPluginState(ctx, "p1")
	res, _ := stack.registry.LookupCommand("cmd1")
	if res.Enabled != dbEnabled {
		t.Fatalf("DB/Registry mismatch: db=%v reg=%v", dbEnabled, res.Enabled)
	}

	// 3. Observability secret redaction check on command runtime logs.
	stack.logger.Info("phase2 audit log",
		zap.String("token", "super-secret-bot-token"),
		zap.String("command", "echo"),
	)
	_ = stack.logger.Sync()
	if strings.Contains(stack.logBuf.String(), "super-secret-bot-token") {
		t.Fatalf("secret leaked in Phase 2 logger output: %s", stack.logBuf.String())
	}

	// 4. Unhandled inner update is counted and ignored safely through Dispatcher.
	disp2, err := runtime.NewDispatcher(runtime.DispatcherConfig{
		NumShards:          2,
		ShardQueueCapacity: 4,
		ClassAAckDeadline:  time.Second,
		ClassAHandler:      func(context.Context, runtime.WorkItem) error { return nil },
	})
	if err != nil {
		t.Fatalf("NewDispatcher(disp2): %v", err)
	}
	if err := disp2.Start(); err != nil {
		t.Fatalf("disp2.Start: %v", err)
	}
	defer func() { _ = disp2.Close(ctx) }()
	if err := disp2.Handle(ctx, &tg.Updates{Updates: []tg.UpdateClass{&tg.UpdateConfig{}}}); err != nil {
		t.Fatalf("unhandled inner update err = %v, want nil", err)
	}
	if got := disp2.Metrics().UnknownInnerUpdates.Load(); got != 1 {
		t.Fatalf("UnknownInnerUpdates = %d, want 1", got)
	}

	// 5. TaskTracker structured logger records background task failures via stack.logger.
	failDone := make(chan struct{})
	ttFail, err := runtime.NewTaskTracker(runtime.TaskTrackerConfig{
		MaxConcurrentTasks: 2,
		RootCtx:            ctx,
		Logger:             stack.logger,
		OnTaskDone: func(_ runtime.TaskInfo, _ time.Duration, _ error) {
			close(failDone)
		},
	})
	if err != nil {
		t.Fatalf("NewTaskTracker(ttFail): %v", err)
	}
	if _, err := ttFail.Go("failing-bg-task", runtime.PeerKey{Kind: runtime.PeerUser, ID: 1}, func(context.Context) error {
		return errors.New("bg failure")
	}); err != nil {
		t.Fatalf("ttFail.Go: %v", err)
	}
	<-failDone
	if err := ttFail.Close(ctx); err != nil {
		t.Fatalf("ttFail.Close: %v", err)
	}
	if ttFail.Metrics().TasksFailed.Load() != 1 {
		t.Fatalf("TasksFailed = %d, want 1", ttFail.Metrics().TasksFailed.Load())
	}
	_ = stack.logger.Sync()
	if !strings.Contains(stack.logBuf.String(), "background task failed") {
		t.Fatalf("expected TaskTracker failure log in stack.logBuf, got: %s", stack.logBuf.String())
	}
}

func TestPhase3PingDispatchTimestampIntegration(t *testing.T) {
	ctx := context.Background()
	stack := newPhase2TestStack(t)
	const selfID int64 = 1000

	diagDef, err := builtin.NewDiagnosticsPlugin(builtin.DiagnosticsConfig{
		TaskTracker: stack.tracker,
	})
	if err != nil {
		t.Fatalf("NewDiagnosticsPlugin: %v", err)
	}
	if err := stack.registry.Register(diagDef); err != nil {
		t.Fatalf("Register diagnostics: %v", err)
	}
	if err := stack.registry.Hydrate(ctx); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}

	mock := tgmock.NewRequire(t)
	var pingReply string
	mock.ExpectFunc(func(b bin.Encoder) {
		req, ok := b.(*tg.MessagesEditMessageRequest)
		if !ok {
			t.Fatalf("expected MessagesEditMessageRequest, got %T", b)
		}
		pingReply = req.Message
	}).ThenResult(&tg.Updates{})
	api := tg.NewClient(mock)

	classAHandler, err := builtin.NewClassAHandler(builtin.ClassAOrchestratorConfig{
		SelfID:      selfID,
		Prefixes:    []string{"."},
		Registry:    stack.registry,
		API:         api,
		TaskTracker: stack.tracker,
		Logger:      stack.logger,
		ResolvePeer: func(rCtx context.Context, w runtime.WorkItem) (tg.InputPeerClass, error) {
			if w.Peer.Kind == runtime.PeerUser {
				v, found, fErr := stack.peerStore.Find(rCtx, peers.Key{Prefix: "users_", ID: w.Peer.ID})
				if fErr == nil && found {
					return &tg.InputPeerUser{UserID: w.Peer.ID, AccessHash: v.AccessHash}, nil
				}
			}
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("NewClassAHandler: %v", err)
	}

	disp, err := runtime.NewDispatcher(runtime.DispatcherConfig{
		NumShards:          2,
		ShardQueueCapacity: 4,
		ClassAAckDeadline:  2 * time.Second,
		Logger:             stack.logger,
		ClassAHandler:      classAHandler,
	})
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	if err := disp.Start(); err != nil {
		t.Fatalf("disp.Start: %v", err)
	}
	defer func() { _ = disp.Close(ctx) }()

	// Dispatch .ping through Dispatcher -> ClassAHandler -> Registry -> diagnostics.handlePing -> TGResponder.
	if err := disp.Handle(ctx, &tg.Updates{
		Users: []tg.UserClass{&tg.User{ID: selfID, AccessHash: 123, FirstName: "Owner"}},
		Updates: []tg.UpdateClass{
			&tg.UpdateNewMessage{
				Message: &tg.Message{
					ID:      10,
					Out:     true,
					PeerID:  &tg.PeerUser{UserID: selfID},
					FromID:  &tg.PeerUser{UserID: selfID},
					Message: ".ping",
					Date:    1700000009,
				},
			},
		},
	}); err != nil {
		t.Fatalf("disp.Handle(.ping): %v", err)
	}

	if !strings.Contains(pingReply, "Local dispatch processing time:") || strings.Contains(pingReply, "unavailable") {
		t.Fatalf("expected real DispatchedAt measurement via dispatch pipeline, got: %q", pingReply)
	}
}
