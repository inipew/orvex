package builtin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"go.uber.org/zap"

	"github.com/inipew/orvex/internal/observability"
	"github.com/inipew/orvex/internal/plugins"
	"github.com/inipew/orvex/internal/runtime"
	"github.com/inipew/orvex/internal/store/appstore"
	"github.com/inipew/orvex/internal/store/migrations"
	"github.com/inipew/orvex/internal/store/sqlite"
)

func setupDiagnosticsTest(t *testing.T) (*plugins.Registry, *appstore.SQLiteStore, *observability.RingBuffer, *zap.Logger, zap.AtomicLevel, *runtime.TaskTracker) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "diag.db")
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

	rb := observability.NewRingBuffer(observability.DefaultRingBufferEntries)
	var logOut bytes.Buffer
	logger, atomicLvl, err := observability.NewLogger(observability.Options{
		Level:      "info",
		Format:     "json",
		Output:     &logOut,
		RingBuffer: rb,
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
	t.Cleanup(func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = tracker.Close(shutCtx)
	})

	reg, err := plugins.NewRegistry(plugins.RegistryConfig{Store: store, Logger: logger})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	diagDef, err := NewDiagnosticsPlugin(DiagnosticsConfig{
		AtomicLevel: atomicLvl,
		RingBuffer:  rb,
		TaskTracker: tracker,
	})
	if err != nil {
		t.Fatalf("NewDiagnosticsPlugin: %v", err)
	}
	if err := reg.Register(diagDef); err != nil {
		t.Fatalf("Register diagnostics: %v", err)
	}
	if err := reg.Hydrate(ctx); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}
	return reg, store, rb, logger, atomicLvl, tracker
}

func execDiag(t *testing.T, reg *plugins.Registry, senderID, selfID int64, entities runtime.EntityContext, raw string) (string, error) {
	t.Helper()
	fields := strings.Fields(raw)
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
		Ctx:          context.Background(),
		SelfID:       selfID,
		SenderID:     senderID,
		Peer:         runtime.PeerKey{Kind: runtime.PeerUser, ID: senderID},
		MessageID:    42,
		Command:      parsed.Command,
		Prefix:       parsed.Prefix,
		Args:         parsed.Args,
		Flags:        parsed.Flags,
		RawText:      "." + raw,
		Entities:     entities,
		DispatchedAt: time.Now().Add(-15 * time.Millisecond),
		Responder:    resp,
	})
	return resp.last(), err
}

func TestDiagnosticsAuthPingIDInfoLogsAndSetLevel(t *testing.T) {
	ctx := context.Background()
	reg, store, rb, logger, atomicLvl, _ := setupDiagnosticsTest(t)
	const ownerID int64 = 100
	const sudoID int64 = 200
	const plainID int64 = 300

	entities := runtime.EntityContext{
		Users: []tg.UserClass{
			&tg.User{
				ID:         sudoID,
				FirstName:  "Alice",
				LastName:   "Dev",
				Username:   "alicedev",
				AccessHash: 999888777666,
				Phone:      "+15559876543",
			},
		},
	}

	// 1. Authorization: plain user rejected on all diagnostics commands; sudo granted only ping/id/info.
	for _, cmd := range []string{"ping", "id", "info", "logs", "setlvl debug", "cancel"} {
		if _, err := execDiag(t, reg, plainID, ownerID, entities, cmd); !errors.Is(err, runtime.ErrUnauthorized) {
			t.Fatalf("plain user %q = %v, want ErrUnauthorized", cmd, err)
		}
	}
	_ = store.AddSudoUser(ctx, sudoID, 1)
	_ = store.AddSudoCommand(ctx, "ping", 1)
	_ = store.AddSudoCommand(ctx, "id", 1)
	_ = store.AddSudoCommand(ctx, "info", 1)

	for _, ownerCmd := range []string{"logs", "setlvl debug", "cancel"} {
		if _, err := execDiag(t, reg, sudoID, ownerID, entities, ownerCmd); !errors.Is(err, runtime.ErrUnauthorized) {
			t.Fatalf("sudo user %q = %v, want ErrUnauthorized", ownerCmd, err)
		}
	}

	// 2. ping (alias p) reports local dispatch processing time from DispatchedAt,
	// and reports unavailable when DispatchedAt is zero.
	pingOut, err := execDiag(t, reg, sudoID, ownerID, entities, "p")
	if err != nil || !strings.Contains(pingOut, "Local dispatch processing time:") || strings.Contains(pingOut, "unavailable") {
		t.Fatalf("ping = (%q, %v)", pingOut, err)
	}
	zeroResp := &fakeResponder{}
	if err := reg.ExecuteCommand(&runtime.CommandContext{
		Ctx:       context.Background(),
		SelfID:    ownerID,
		SenderID:  sudoID,
		Peer:      runtime.PeerKey{Kind: runtime.PeerUser, ID: sudoID},
		Command:   "ping",
		Responder: zeroResp,
	}); err != nil {
		t.Fatalf("ping with zero DispatchedAt: %v", err)
	}
	if !strings.Contains(zeroResp.last(), "unavailable") {
		t.Fatalf("expected unavailable message for zero DispatchedAt, got: %s", zeroResp.last())
	}

	// 3. id & info redact AccessHash and Phone.
	idOut, err := execDiag(t, reg, sudoID, ownerID, entities, "id")
	if err != nil || !strings.Contains(idOut, "Peer: user (200)") || !strings.Contains(idOut, "Message ID: 42") {
		t.Fatalf("id = (%q, %v)", idOut, err)
	}
	infoOut, err := execDiag(t, reg, sudoID, ownerID, entities, "info")
	if err != nil || !strings.Contains(infoOut, "User ID: 200") || !strings.Contains(infoOut, "@alicedev") {
		t.Fatalf("info = (%q, %v)", infoOut, err)
	}
	for _, secret := range []string{"999888777666", "+15559876543"} {
		if strings.Contains(infoOut, secret) || strings.Contains(idOut, secret) {
			t.Fatalf("sensitive identity material %q leaked", secret)
		}
	}

	// 4. logs bounds output to <= 50 lines and keeps secrets redacted.
	logger.Info("secret check", zap.String("token", "top-secret-xyz"), zap.String("event", "boot"))
	for i := 0; i < 65; i++ {
		_, _ = fmt.Fprintf(rb, "entry-%02d\n", i)
	}
	_ = logger.Sync()
	logsOut, err := execDiag(t, reg, ownerID, ownerID, entities, "logs -n 100")
	if err != nil || !strings.Contains(logsOut, "Recent logs (50):") {
		t.Fatalf("logs -n 100 = (%q, %v), want capped 50", logsOut, err)
	}
	if strings.Contains(logsOut, "top-secret-xyz") {
		t.Fatalf("logs leaked secret token: %s", logsOut)
	}
	badLogs, err := execDiag(t, reg, ownerID, ownerID, entities, "logs -n 0")
	if err != nil || !strings.Contains(badLogs, "Invalid --lines") {
		t.Fatalf("logs -n 0 = (%q, %v)", badLogs, err)
	}

	// 5. setlvl validates levels and updates AtomicLevel.
	badLvl, err := execDiag(t, reg, ownerID, ownerID, entities, "setlvl panic")
	if err != nil || !strings.Contains(badLvl, "Unsupported log level") {
		t.Fatalf("setlvl panic = (%q, %v)", badLvl, err)
	}
	if atomicLvl.Level().String() != "info" {
		t.Fatalf("level changed on invalid setlvl: %s", atomicLvl.Level())
	}
	okLvl, err := execDiag(t, reg, ownerID, ownerID, entities, "setlvl debug")
	if err != nil || !strings.Contains(okLvl, "Log level set to: debug") || atomicLvl.Level().String() != "debug" {
		t.Fatalf("setlvl debug = (%q, %v, %s)", okLvl, err, atomicLvl.Level())
	}
}

func TestDiagnosticsCancelLifecycleAndUncooperativeShutdown(t *testing.T) {
	reg, _, _, _, _, tracker := setupDiagnosticsTest(t)
	const ownerID int64 = 100

	// 1. Unknown task ID.
	out, err := execDiag(t, reg, ownerID, ownerID, runtime.EntityContext{}, "cancel 999")
	if err != nil || !strings.Contains(out, "not found or already completed") {
		t.Fatalf("cancel unknown = (%q, %v)", out, err)
	}

	// 1b. Invalid argument combination cancel -l <id> rejected with usage hint.
	badCancelOut, err := execDiag(t, reg, ownerID, ownerID, runtime.EntityContext{}, "cancel -l 123")
	if err != nil || !strings.Contains(badCancelOut, "Usage: cancel") {
		t.Fatalf("cancel -l 123 = (%q, %v)", badCancelOut, err)
	}

	// 2. Active task listed via Snapshot() and cancelled cooperatively.
	started := make(chan struct{})
	cancelled := make(chan struct{})
	id, err := tracker.Go("long-job", runtime.PeerKey{Kind: runtime.PeerChat, ID: 55}, func(tctx context.Context) error {
		close(started)
		<-tctx.Done()
		close(cancelled)
		return tctx.Err()
	})
	if err != nil {
		t.Fatalf("tracker.Go: %v", err)
	}
	<-started

	listOut, err := execDiag(t, reg, ownerID, ownerID, runtime.EntityContext{}, "cancel -l")
	if err != nil || !strings.Contains(listOut, fmt.Sprintf("#%d long-job", id)) {
		t.Fatalf("cancel -l = (%q, %v)", listOut, err)
	}

	cancelOut, err := execDiag(t, reg, ownerID, ownerID, runtime.EntityContext{}, fmt.Sprintf("cancel %d", id))
	if err != nil || !strings.Contains(cancelOut, "Cancellation requested") {
		t.Fatalf("cancel %d = (%q, %v)", id, cancelOut, err)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cooperative task cancellation")
	}

	// 3. Concurrent cancel calls under -race (no t.Fatalf inside goroutines).
	errCh := make(chan error, 16)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errCh <- reg.ExecuteCommand(&runtime.CommandContext{
				Ctx:       context.Background(),
				SelfID:    ownerID,
				SenderID:  ownerID,
				Peer:      runtime.PeerKey{Kind: runtime.PeerUser, ID: ownerID},
				Command:   "cancel",
				Args:      []string{fmt.Sprintf("%d", id)},
				Responder: &fakeResponder{},
			})
			errCh <- reg.ExecuteCommand(&runtime.CommandContext{
				Ctx:       context.Background(),
				SelfID:    ownerID,
				SenderID:  ownerID,
				Peer:      runtime.PeerKey{Kind: runtime.PeerUser, ID: ownerID},
				Command:   "cancel",
				Flags:     map[string]runtime.FlagValue{"list": {Bool: true}},
				Responder: &fakeResponder{},
			})
		}()
	}
	wg.Wait()
	close(errCh)
	for gErr := range errCh {
		if gErr != nil {
			t.Fatalf("concurrent cancel ExecuteCommand: %v", gErr)
		}
	}

	// 4. Uncooperative task followed by bounded TaskTracker.Close().
	releaseStubborn := make(chan struct{})
	stubbornStarted := make(chan struct{})
	stubbornID, err := tracker.Go("stubborn", runtime.PeerKey{Kind: runtime.PeerUser, ID: 1}, func(context.Context) error {
		close(stubbornStarted)
		<-releaseStubborn
		return nil
	})
	if err != nil {
		t.Fatalf("tracker.Go stubborn: %v", err)
	}
	<-stubbornStarted
	_, _ = execDiag(t, reg, ownerID, ownerID, runtime.EntityContext{}, fmt.Sprintf("cancel %d", stubbornID))

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer shutCancel()
	if err := tracker.Close(shutCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("bounded Close with uncooperative task = %v, want context.DeadlineExceeded", err)
	}
	close(releaseStubborn)
}
