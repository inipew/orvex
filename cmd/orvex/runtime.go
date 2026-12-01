package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/peers"
	"github.com/gotd/td/tg"
	"go.uber.org/zap"

	"github.com/inipew/orvex/internal/config"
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

// managedRunner is the narrow lifecycle interface owned by cmd/orvex so
// production composition and shutdown tests share the exact same orchestration
// without duplicating Runner or Dispatcher logic.
type managedRunner interface {
	Run(ctx context.Context) error
	StopUpdates(ctx context.Context) error
	SetDispatcherAcceptingRev(rev uint64, accepting bool)
	Client() *telegram.Client
	PeersManager() *peers.Manager
}

type managedDispatcher interface {
	Start() error
	Close(ctx context.Context) error
	Handle(ctx context.Context, u tg.UpdatesClass) error
}

type managedTracker interface {
	Close(ctx context.Context) error
	Snapshot() []runtime.TaskInfo
}

type productionDeps struct {
	loadConfig         func() (config.Config, error)
	loadTelegramConfig func() (config.TelegramConfig, error)
	newSessionStore    func(sessionPath string) (*sessionstore.FileStore, error)
	newAuthenticator   func() (auth.UserAuthenticator, error)
	newRunner          func(cfg tgadapter.RunnerConfig) (managedRunner, error)
	newDispatcher      func(cfg runtime.DispatcherConfig) (managedDispatcher, error)
	newTracker         func(cfg runtime.TaskTrackerConfig) (managedTracker, error)
	onClassAHandler    func(userID int64) runtime.TGResponderAPI
}

func defaultProductionDeps() productionDeps {
	return productionDeps{
		loadConfig:         config.LoadFromEnv,
		loadTelegramConfig: config.LoadTelegramFromEnv,
		newSessionStore: func(sessionPath string) (*sessionstore.FileStore, error) {
			return sessionstore.NewFileStoreFromEnv(sessionPath, os.LookupEnv)
		},
		newAuthenticator: func() (auth.UserAuthenticator, error) {
			ti, err := tgadapter.NewTerminalInput(int(os.Stdin.Fd()), os.Stdout)
			if err != nil {
				return nil, err
			}
			return tgadapter.NewInteractiveAuthenticator(ti, os.Stdout)
		},
		newRunner: func(cfg tgadapter.RunnerConfig) (managedRunner, error) {
			return tgadapter.NewRunner(cfg)
		},
		newDispatcher: func(cfg runtime.DispatcherConfig) (managedDispatcher, error) {
			return runtime.NewDispatcher(cfg)
		},
	}
}

type liveComposition struct {
	tgCfg           config.TelegramConfig
	logger          *zap.Logger
	registry        *plugins.Registry
	p3              phase3Plugins
	tracker         *runtime.TaskTracker
	runner          managedRunner
	mu              sync.Mutex
	shutdownStarted bool
	disp            managedDispatcher
	dispatcher      atomic.Pointer[managedDispatcher]
	newDispatcher   func(cfg runtime.DispatcherConfig) (managedDispatcher, error)
	apiOverride     func(userID int64) runtime.TGResponderAPI
}

func (lc *liveComposition) handleUpdate(ctx context.Context, u tg.UpdatesClass) error {
	dp := lc.dispatcher.Load()
	if dp == nil || *dp == nil {
		return runtime.ErrDispatcherClosed
	}
	return (*dp).Handle(ctx, u)
}

func (lc *liveComposition) takeDispatcherForShutdown() managedDispatcher {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	lc.shutdownStarted = true
	d := lc.disp
	lc.disp = nil
	return d
}

func (lc *liveComposition) onAuthenticated(ctx context.Context, userID int64, _ bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	lc.mu.Lock()
	if lc.shutdownStarted {
		lc.mu.Unlock()
		return context.Canceled
	}
	if lc.disp != nil {
		lc.mu.Unlock()
		return errors.New("orvex: duplicate OnAuthenticated invocation with live dispatcher")
	}
	lc.mu.Unlock()

	var api runtime.TGResponderAPI
	if lc.apiOverride != nil {
		api = lc.apiOverride(userID)
	} else if lc.runner != nil && lc.runner.Client() != nil {
		api = lc.runner.Client().API()
	}

	var resolvePeer func(ctx context.Context, w runtime.WorkItem) (tg.InputPeerClass, error)
	if lc.runner != nil && lc.runner.PeersManager() != nil {
		pm := lc.runner.PeersManager()
		resolvePeer = func(ctx context.Context, w runtime.WorkItem) (tg.InputPeerClass, error) {
			var p tg.PeerClass
			switch w.Peer.Kind {
			case runtime.PeerUser:
				p = &tg.PeerUser{UserID: w.Peer.ID}
			case runtime.PeerChat:
				p = &tg.PeerChat{ChatID: w.Peer.ID}
			case runtime.PeerChannel:
				p = &tg.PeerChannel{ChannelID: w.Peer.ID}
			default:
				return nil, nil
			}
			resolved, err := pm.ResolvePeer(ctx, p)
			if err != nil {
				return nil, err
			}
			return resolved.InputPeer(), nil
		}
	}

	classAHandler, err := builtin.NewClassAHandler(builtin.ClassAOrchestratorConfig{
		SelfID:      userID,
		Prefixes:    lc.tgCfg.CommandPrefixes,
		Registry:    lc.registry,
		API:         api,
		TaskTracker: lc.tracker,
		Logger:      lc.logger,
		AFK:         lc.p3.AFK,
		PMPermit:    lc.p3.PMPermit,
		ResolvePeer: resolvePeer,
	})
	if err != nil {
		return fmt.Errorf("init class A handler: %w", err)
	}

	disp, err := lc.newDispatcher(runtime.DispatcherConfig{
		ClassAHandler: classAHandler,
		Logger:        lc.logger,
		OnReadyChange: lc.runner.SetDispatcherAcceptingRev,
	})
	if err != nil {
		return fmt.Errorf("init dispatcher: %w", err)
	}
	if err := disp.Start(); err != nil {
		_ = disp.Close(context.Background())
		return fmt.Errorf("start dispatcher: %w", err)
	}
	lc.mu.Lock()
	if lc.shutdownStarted || ctx.Err() != nil {
		lc.mu.Unlock()
		_ = disp.Close(context.Background())
		if err := ctx.Err(); err != nil {
			return err
		}
		return context.Canceled
	}
	lc.disp = disp
	lc.dispatcher.Store(&disp)
	lc.mu.Unlock()
	return nil
}

func runProduction(ctx context.Context) error {
	return runProductionWithDeps(ctx, defaultProductionDeps())
}

func runProductionWithDeps(ctx context.Context, deps productionDeps) error {
	cfg, err := deps.loadConfig()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	tgCfg, err := deps.loadTelegramConfig()
	if err != nil {
		return fmt.Errorf("load telegram config: %w", err)
	}

	ring := observability.NewRingBuffer(observability.DefaultRingBufferEntries)
	logger, atomicLvl, err := observability.NewLogger(observability.Options{
		Level:      cfg.LogLevel,
		Format:     cfg.LogFormat,
		RingBuffer: ring,
	})
	if err != nil {
		return fmt.Errorf("init logger: %w", err)
	}

	pools, err := sqlite.OpenPools(ctx, cfg.DBPath)
	if err != nil {
		logger.Error("failed to open sqlite pools", zap.Error(err))
		_ = logger.Sync()
		return err
	}

	// Ensure partial startup failures close already-initialized resources safely.
	cleanupPools := true
	defer func() {
		if cleanupPools {
			_ = pools.Close()
		}
		_ = logger.Sync()
	}()

	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase3()); err != nil {
		logger.Error("failed to run phase 3 migrations", zap.Error(err))
		return err
	}

	appStore, err := appstore.NewSQLiteStore(pools)
	if err != nil {
		return fmt.Errorf("init appstore: %w", err)
	}
	peerStore, err := peerstore.NewSQLiteStorage(pools)
	if err != nil {
		return fmt.Errorf("init peerstore: %w", err)
	}
	peerCache := peerstore.NewBoundedCache(0, 0)
	updateStore, err := updatestore.NewSQLiteStorage(pools)
	if err != nil {
		return fmt.Errorf("init updatestore: %w", err)
	}
	sessStore, err := deps.newSessionStore(tgCfg.SessionFilePath())
	if err != nil {
		return fmt.Errorf("init sessionstore: %w", err)
	}

	// Use a process-lifetime context for TaskTracker so TaskTracker.Close owns
	// task cancellation during ordered shutdown rather than the signal context.
	tracker, err := runtime.NewTaskTracker(runtime.TaskTrackerConfig{
		MaxConcurrentTasks: 16,
		RootCtx:            context.Background(),
		Logger:             logger,
	})
	if err != nil {
		return fmt.Errorf("init task tracker: %w", err)
	}
	var mTracker managedTracker = tracker
	if deps.newTracker != nil {
		mTracker, err = deps.newTracker(runtime.TaskTrackerConfig{
			MaxConcurrentTasks: 16,
			RootCtx:            context.Background(),
			Logger:             logger,
		})
		if err != nil {
			return fmt.Errorf("init managed task tracker: %w", err)
		}
	}
	closeTrackerOnEarlyExit := true
	defer func() {
		if closeTrackerOnEarlyExit {
			shutCtx, cancel := context.WithTimeout(context.Background(), tgCfg.ShutdownTimeout)
			defer cancel()
			_ = mTracker.Close(shutCtx)
		}
	}()

	registry, err := plugins.NewRegistry(plugins.RegistryConfig{
		Store:       appStore,
		PolicyStore: appStore,
		Logger:      logger,
	})
	if err != nil {
		return fmt.Errorf("init plugin registry: %w", err)
	}
	p3, err := registerPhase3BuiltinPlugins(registry, appStore, atomicLvl, ring, tracker, logger)
	if err != nil {
		return fmt.Errorf("register phase 3 plugins: %w", err)
	}
	if err := registry.Hydrate(ctx); err != nil {
		return fmt.Errorf("hydrate plugin registry: %w", err)
	}

	var authenticator auth.UserAuthenticator
	if !tgCfg.AuthNonInteractive {
		authenticator, err = deps.newAuthenticator()
		if err != nil {
			return fmt.Errorf("init authenticator: %w", err)
		}
	}

	floodWait := tgadapter.NewFloodWaitMW(tgadapter.FloodWaitOptions{})
	comp := &liveComposition{
		tgCfg:         tgCfg,
		logger:        logger,
		registry:      registry,
		p3:            p3,
		tracker:       tracker,
		newDispatcher: deps.newDispatcher,
		apiOverride:   deps.onClassAHandler,
	}

	runner, err := deps.newRunner(tgadapter.RunnerConfig{
		AppID:            tgCfg.APIID,
		AppHash:          tgCfg.APIHash,
		SessionStorage:   sessStore,
		PeerStorage:      peerStore,
		PeerCache:        peerCache,
		UpdateStorage:    updateStore,
		BootstrapTimeout: tgCfg.BootstrapTimeout,
		UpdateHandler:    telegram.UpdateHandlerFunc(comp.handleUpdate),
		FloodWait:        floodWait,
		Authenticator:    authenticator,
		OnAuthenticated:  comp.onAuthenticated,
	})
	if err != nil {
		return fmt.Errorf("init runner: %w", err)
	}
	comp.runner = runner

	runCtx, cancelRun := context.WithCancel(context.Background())
	defer cancelRun()

	runDone := make(chan error, 1)
	go func() {
		runDone <- runner.Run(runCtx)
	}()

	var runErr error
	signaled := false
	select {
	case runErr = <-runDone:
	case <-ctx.Done():
		signaled = true
	}

	// Ownership of tracker and pools shutdown passes to orderedShutdown below.
	closeTrackerOnEarlyExit = false
	cleanupPools = false

	shutCtx, cancelShut := context.WithTimeout(context.Background(), tgCfg.ShutdownTimeout)
	defer cancelShut()

	var waitRunDone <-chan error
	if signaled {
		waitRunDone = runDone
	}

	shutErr := orderedShutdown(shutCtx, runner, cancelRun, waitRunDone, comp.takeDispatcherForShutdown, mTracker, pools, logger, signaled)
	if runErr != nil && !(signaled && errors.Is(runErr, context.Canceled)) {
		if shutErr != nil {
			return errors.Join(runErr, shutErr)
		}
		return runErr
	}
	return shutErr
}

// orderedShutdown executes the authoritative Phase 3 / PRB-A shutdown sequence
// using one shared deadline:
//
//	Runner.StopUpdates -> cancel runCtx & join Runner.Run -> Dispatcher.Close ->
//	TaskTracker.Close -> pools.Close (only if all joined) -> logger.Sync.
func orderedShutdown(
	shutCtx context.Context,
	runner managedRunner,
	cancelRun context.CancelFunc,
	runDone <-chan error,
	getDispatcher func() managedDispatcher,
	tracker managedTracker,
	pools *sqlite.Pools,
	logger *zap.Logger,
	signaled bool,
) error {
	var errs []error
	runnerJoined := true
	dispJoined := true
	trackerJoined := true

	if runner != nil {
		if err := runner.StopUpdates(shutCtx); err != nil {
			errs = append(errs, fmt.Errorf("stop updates: %w", err))
		}
	}

	if cancelRun != nil {
		cancelRun()
	}
	if runDone != nil {
		select {
		case rErr := <-runDone:
			if rErr != nil && !(signaled && errors.Is(rErr, context.Canceled)) {
				errs = append(errs, fmt.Errorf("runner run: %w", rErr))
			}
		case <-shutCtx.Done():
			runnerJoined = false
			errs = append(errs, fmt.Errorf("join runner: %w", shutCtx.Err()))
		}
	}

	// Snapshot Dispatcher ONLY after Runner.Run has joined (or join timed out) so
	// a concurrent OnAuthenticated hook cannot publish a Dispatcher after snapshot.
	var disp managedDispatcher
	if getDispatcher != nil {
		disp = getDispatcher()
	}
	if disp != nil {
		if err := disp.Close(shutCtx); err != nil {
			dispJoined = false
			errs = append(errs, fmt.Errorf("close dispatcher: %w", err))
		}
	}

	if tracker != nil {
		if err := tracker.Close(shutCtx); err != nil {
			trackerJoined = false
			unfinished := tracker.Snapshot()
			if logger != nil {
				logger.Warn("task tracker shutdown incomplete",
					zap.Error(err),
					zap.Int("unfinished_tasks", len(unfinished)),
				)
			}
			errs = append(errs, fmt.Errorf("close task tracker (%d unfinished): %w", len(unfinished), err))
		}
	}

	if pools != nil {
		if runnerJoined && dispJoined && trackerJoined {
			if err := pools.Close(); err != nil {
				errs = append(errs, fmt.Errorf("close sqlite pools: %w", err))
			}
		} else if logger != nil {
			logger.Error("skipping sqlite pools close because active runtime components failed to join before shutdown deadline",
				zap.Bool("runner_joined", runnerJoined),
				zap.Bool("dispatcher_joined", dispJoined),
				zap.Bool("tracker_joined", trackerJoined),
			)
		}
	}

	if logger != nil {
		_ = logger.Sync()
	}

	return errors.Join(errs...)
}
