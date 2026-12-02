// Command orvex is the ORVEX modular monolith entrypoint.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.uber.org/zap"

	"github.com/inipew/orvex/internal/config"
	"github.com/inipew/orvex/internal/observability"
	"github.com/inipew/orvex/internal/plugins"
	"github.com/inipew/orvex/internal/plugins/builtin"
	"github.com/inipew/orvex/internal/runtime"
	"github.com/inipew/orvex/internal/store/appstore"
	"github.com/inipew/orvex/internal/store/migrations"
	"github.com/inipew/orvex/internal/store/sqlite"
)

type phase3Plugins struct {
	AFK        *builtin.AFKController
	PMPermit   *builtin.PMPermitController
	Provenance builtin.ProvenanceStore
}

func registerPhase3BuiltinPlugins(
	reg *plugins.Registry,
	appStore *appstore.SQLiteStore,
	atomicLvl zap.AtomicLevel,
	ring *observability.RingBuffer,
	tracker *runtime.TaskTracker,
	logger *zap.Logger,
) (phase3Plugins, error) {
	coreDef, err := builtin.NewCorePlugin(reg, appStore)
	if err != nil {
		return phase3Plugins{}, err
	}
	adminDef, err := builtin.NewAdminPlugin(reg, appStore)
	if err != nil {
		return phase3Plugins{}, err
	}
	diagDef, err := builtin.NewDiagnosticsPlugin(builtin.DiagnosticsConfig{
		AtomicLevel: atomicLvl,
		RingBuffer:  ring,
		TaskTracker: tracker,
	})
	if err != nil {
		return phase3Plugins{}, err
	}
	afkDef, afkCtrl, err := builtin.NewAFKPlugin(reg, appStore, logger)
	if err != nil {
		return phase3Plugins{}, err
	}
	pmDef, pmCtrl, err := builtin.NewPMPermitPlugin(reg, appStore, appStore, logger)
	if err != nil {
		return phase3Plugins{}, err
	}
	notesDef, err := builtin.NewNotesPlugin(appStore, logger)
	if err != nil {
		return phase3Plugins{}, err
	}

	for _, def := range []plugins.PluginDef{coreDef, adminDef, diagDef, afkDef, pmDef, notesDef} {
		if err := reg.Register(def); err != nil {
			return phase3Plugins{}, err
		}
	}
	return phase3Plugins{AFK: afkCtrl, PMPermit: pmCtrl, Provenance: appStore}, nil
}

func runPhase3Foundation(ctx context.Context) error {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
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
	defer func() {
		_ = logger.Sync()
	}()

	pools, err := sqlite.OpenPools(ctx, cfg.DBPath)
	if err != nil {
		logger.Error("failed to open sqlite pools", zap.Error(err))
		return err
	}
	defer func() {
		_ = pools.Close()
	}()

	if _, err := sqlite.Migrate(ctx, pools.Writer, migrations.Phase3()); err != nil {
		logger.Error("failed to run phase 3 migrations", zap.Error(err))
		return err
	}

	appStore, err := appstore.NewSQLiteStore(pools)
	if err != nil {
		return fmt.Errorf("init appstore: %w", err)
	}

	tracker, err := runtime.NewTaskTracker(runtime.TaskTrackerConfig{
		MaxConcurrentTasks: 16,
		RootCtx:            ctx,
		Logger:             logger,
	})
	if err != nil {
		return fmt.Errorf("init task tracker: %w", err)
	}
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tracker.Close(shutCtx)
	}()

	registry, err := plugins.NewRegistry(plugins.RegistryConfig{
		Store:       appStore,
		PolicyStore: appStore,
		Logger:      logger,
	})
	if err != nil {
		return fmt.Errorf("init plugin registry: %w", err)
	}
	if _, err := registerPhase3BuiltinPlugins(registry, appStore, atomicLvl, ring, tracker, logger); err != nil {
		return fmt.Errorf("register phase 3 plugins: %w", err)
	}
	if err := registry.Hydrate(ctx); err != nil {
		return fmt.Errorf("hydrate plugin registry: %w", err)
	}

	// Dispatcher and Telegram update lifecycle are intentionally not started here.
	// The live command pipeline is exercised by the tgmock acceptance test.

	logger.Info("orvex phase 3 foundation initialized",
		zap.String("log_level", cfg.LogLevel),
		zap.String("log_format", cfg.LogFormat),
		zap.String("db_path", cfg.DBPath),
		zap.Bool("registry_hydrated", registry.IsHydrated()),
		zap.Uint64("registry_revision", registry.Revision()),
		zap.Int("plugins_registered", len(registry.Snapshot())),
	)
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := runProduction(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "orvex: %s\n", observability.SanitizeText(err.Error()))
		os.Exit(1)
	}
}
