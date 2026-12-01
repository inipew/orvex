// Command orvex is the Phase 0 application skeleton entrypoint.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"go.uber.org/zap"

	"github.com/inipew/orvex/internal/config"
	"github.com/inipew/orvex/internal/observability"
	"github.com/inipew/orvex/internal/store/sqlite"
)

func run(ctx context.Context) error {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	logger, _, err := observability.NewLogger(observability.Options{
		Level:  cfg.LogLevel,
		Format: cfg.LogFormat,
	})
	if err != nil {
		return fmt.Errorf("init logger: %w", err)
	}
	defer func() {
		_ = logger.Sync()
	}()

	db, err := sqlite.Open(ctx, cfg.DBPath)
	if err != nil {
		logger.Error("failed to open sqlite database", zap.Error(err))
		return err
	}
	defer func() {
		_ = db.Close()
	}()

	if _, err := sqlite.Migrate(ctx, db, nil); err != nil {
		logger.Error("failed to initialize sqlite schema metadata", zap.Error(err))
		return err
	}

	logger.Info("orvex phase 0 foundation ready",
		zap.String("log_level", cfg.LogLevel),
		zap.String("log_format", cfg.LogFormat),
		zap.String("db_path", cfg.DBPath),
	)
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "orvex: %s\n", observability.SanitizeText(err.Error()))
		os.Exit(1)
	}
}
