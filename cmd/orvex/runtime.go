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
	wrapTracker        func(managedTracker) managedTracker
	closePools         func(*sqlite.Pools) error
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
	peerStore       *peerstore.SQLiteStorage
	tgCfg           config.TelegramConfig
	logger          *zap.Logger
	registry        *plugins.Registry
	p3              phase3Plugins
	tracker         *runtime.TaskTracker
	runner          managedRunner
	mu              sync.Mutex
	shutdownStarted bool
	inFlightHooks   int
	hooksDone       chan struct{}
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

func (lc *liveComposition) closeShutdownGate() {
	lc.mu.Lock()
	lc.shutdownStarted = true
	lc.mu.Unlock()
}

func (lc *liveComposition) enterHook(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	lc.mu.Lock()
	defer lc.mu.Unlock()
	if lc.shutdownStarted {
		return context.Canceled
	}
	if lc.disp != nil {
		return errors.New("orvex: duplicate OnAuthenticated invocation with live dispatcher")
	}
	lc.inFlightHooks++
	return nil
}

func (lc *liveComposition) leaveHook() {
	lc.mu.Lock()
	if lc.inFlightHooks > 0 {
		lc.inFlightHooks--
	}
	if lc.inFlightHooks == 0 && lc.hooksDone != nil {
		close(lc.hooksDone)
		lc.hooksDone = nil
	}
	lc.mu.Unlock()
}

func (lc *liveComposition) waitInFlightHooks(ctx context.Context) error {
	lc.mu.Lock()
	if lc.inFlightHooks == 0 {
		lc.mu.Unlock()
		return nil
	}
	if lc.hooksDone == nil {
		lc.hooksDone = make(chan struct{})
	}
	ch := lc.hooksDone
	lc.mu.Unlock()

	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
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
	if err := lc.enterHook(ctx); err != nil {
		return err
	}
	defer lc.leaveHook()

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

	if lc.p3.PMPermit != nil {
		lc.p3.PMPermit.SetLocale(os.Getenv("ORVEX_LOCALE"))
		if tgClient, ok := api.(*tg.Client); ok {
			lc.p3.PMPermit.SetTelegramBlocker(builtin.TGClientBlocker{API: tgClient})
		}
		resolveNormalUser := func(ctx context.Context, userID int64) (tg.InputPeerClass, error) {
			var resolveErr error
			if resolvePeer != nil {
				ip, err := resolvePeer(ctx, runtime.WorkItem{
					Peer: runtime.PeerKey{Kind: runtime.PeerUser, ID: userID},
				})
				if err == nil {
					if up, ok := ip.(*tg.InputPeerUser); ok && up != nil && up.UserID == userID && up.AccessHash != 0 {
						return up, nil
					}
				} else {
					resolveErr = err
				}
			}
			if lc.peerStore != nil {
				if val, ok, err := lc.peerStore.Find(ctx, peers.Key{Prefix: "users_", ID: userID}); err == nil && ok && val.AccessHash != 0 {
					return &tg.InputPeerUser{UserID: userID, AccessHash: val.AccessHash}, nil
				}
			}
			if resolveErr != nil {
				return nil, resolveErr
			}
			return nil, fmt.Errorf("peer %d not found with valid access_hash in PeersManager or peerstore", userID)
		}
		if resolvePeer != nil || lc.peerStore != nil {
			lc.p3.PMPermit.SetUserPeerResolver(resolveNormalUser)
		}
		if tgClient, ok := api.(*tg.Client); ok {
			lc.p3.PMPermit.SetBlockedUserPeerResolver(func(ctx context.Context, userID int64) (tg.InputPeerClass, error) {
				if ip, err := resolveNormalUser(ctx, userID); err == nil {
					return ip, nil
				}
				const pageLimit = 100
				for offset := 0; offset < 1000; offset += pageLimit {
					blocked, bErr := tgClient.ContactsGetBlocked(ctx, &tg.ContactsGetBlockedRequest{
						Offset: offset,
						Limit:  pageLimit,
					})
					if bErr != nil {
						return nil, bErr
					}
					var users []tg.UserClass
					var pageLen int
					switch v := blocked.(type) {
					case *tg.ContactsBlocked:
						users = v.Users
						pageLen = len(v.Blocked)
					case *tg.ContactsBlockedSlice:
						users = v.Users
						pageLen = len(v.Blocked)
					}
					for _, uc := range users {
						if u, ok := uc.(*tg.User); ok && u.ID == userID && u.AccessHash != 0 {
							if lc.peerStore != nil {
								_ = lc.peerStore.Save(ctx, peers.Key{Prefix: "users_", ID: u.ID}, peers.Value{AccessHash: u.AccessHash})
							}
							return &tg.InputPeerUser{UserID: u.ID, AccessHash: u.AccessHash}, nil
						}
					}
					if pageLen < pageLimit {
						break
					}
				}
				return nil, fmt.Errorf("blocked peer %d not found with valid access_hash", userID)
			})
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
		Provenance:  lc.p3.Provenance,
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
	syncLoggerOnEarlyExit := true
	defer func() {
		if cleanupPools {
			if deps.closePools != nil {
				_ = deps.closePools(pools)
			} else {
				_ = pools.Close()
			}
		}
		if syncLoggerOnEarlyExit {
			_ = logger.Sync()
		}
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
	if deps.wrapTracker != nil {
		mTracker = deps.wrapTracker(tracker)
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
		peerStore:     peerStore,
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

	// Ownership of tracker, pools, and logger sync passes to orderedShutdown below.
	closeTrackerOnEarlyExit = false
	cleanupPools = false
	syncLoggerOnEarlyExit = false

	shutCtx, cancelShut := context.WithTimeout(context.Background(), tgCfg.ShutdownTimeout)
	defer cancelShut()

	var waitRunDone <-chan error
	if signaled {
		waitRunDone = runDone
	}

	var shutCoord shutdownCoordinator
	shutErr := shutCoord.run(func() error {
		return orderedShutdown(
			shutCtx,
			comp.closeShutdownGate,
			runner,
			cancelRun,
			waitRunDone,
			comp.waitInFlightHooks,
			comp.takeDispatcherForShutdown,
			mTracker,
			pools,
			deps.closePools,
			logger,
			signaled,
		)
	})
	if runErr != nil && !(signaled && errors.Is(runErr, context.Canceled)) {
		if shutErr != nil {
			return errors.Join(runErr, shutErr)
		}
		return runErr
	}
	return shutErr
}

type shutdownCoordinator struct {
	once sync.Once
	err  error
}

func (sc *shutdownCoordinator) run(fn func() error) error {
	sc.once.Do(func() {
		sc.err = fn()
	})
	return sc.err
}

// orderedShutdown executes the authoritative 8-step PRB-C shutdown sequence
// using one shared deadline:
//
//  1. Close shutdown gate
//  2. Runner.StopUpdates
//  3. Cancel runCtx & join Runner.Run
//  4. Join in-flight OnAuthenticated hooks
//  5. Dispatcher.Close
//  6. TaskTracker.Close (only if hooks joined)
//  7. SQLite pools.Close (only if runner, hooks, dispatcher, and tracker joined)
//  8. logger.Sync
func orderedShutdown(
	shutCtx context.Context,
	closeGate func(),
	runner managedRunner,
	cancelRun context.CancelFunc,
	runDone <-chan error,
	waitHooks func(context.Context) error,
	getDispatcher func() managedDispatcher,
	tracker managedTracker,
	pools *sqlite.Pools,
	closePools func(*sqlite.Pools) error,
	logger *zap.Logger,
	signaled bool,
) error {
	var errs []error
	runnerJoined := true
	hooksJoined := true
	dispJoined := true
	trackerJoined := true

	// 1. Close shutdown gate so no new OnAuthenticated callbacks or publications start.
	if closeGate != nil {
		closeGate()
	}

	// 2. Stop accepting new updates.
	if runner != nil {
		if err := runner.StopUpdates(shutCtx); err != nil {
			errs = append(errs, fmt.Errorf("stop updates: %w", err))
		}
	}

	// 3. Cancel runCtx and join Runner.Run.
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

	// 4. Join any in-flight OnAuthenticated hooks bounded by shutCtx.
	if waitHooks != nil {
		if err := waitHooks(shutCtx); err != nil {
			hooksJoined = false
			errs = append(errs, fmt.Errorf("join in-flight hooks: %w", err))
		}
	}

	// 5. Take and close Dispatcher.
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

	// 6. Close TaskTracker only if in-flight hooks and Dispatcher have both stopped.
	if tracker != nil {
		if hooksJoined && dispJoined {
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
		} else {
			trackerJoined = false
			if logger != nil {
				logger.Warn("skipping task tracker close while dependent components are still active",
					zap.Bool("hooks_joined", hooksJoined),
					zap.Bool("dispatcher_joined", dispJoined),
				)
			}
		}
	}

	// 7. Close SQLite pools only when all users have joined.
	if pools != nil {
		if runnerJoined && hooksJoined && dispJoined && trackerJoined {
			closeFn := closePools
			if closeFn == nil {
				closeFn = func(p *sqlite.Pools) error { return p.Close() }
			}
			if err := closeFn(pools); err != nil {
				errs = append(errs, fmt.Errorf("close sqlite pools: %w", err))
			}
		} else if logger != nil {
			logger.Error("skipping sqlite pools close because active runtime components failed to join before shutdown deadline",
				zap.Bool("runner_joined", runnerJoined),
				zap.Bool("hooks_joined", hooksJoined),
				zap.Bool("dispatcher_joined", dispJoined),
				zap.Bool("tracker_joined", trackerJoined),
			)
		}
	}

	// 8. Sync logger last. zap.Logger and observability.RingBuffer are
	// concurrency-safe, so Sync remains safe even if a timed-out component logs
	// before process exit.
	if logger != nil {
		_ = logger.Sync()
	}

	return errors.Join(errs...)
}
