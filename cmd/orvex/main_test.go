package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/inipew/orvex/internal/config"
)

func TestRunSuccess(t *testing.T) {
	t.Setenv(config.EnvLogLevel, "error")
	t.Setenv(config.EnvLogFormat, "json")
	t.Setenv(config.EnvDBPath, filepath.Join(t.TempDir(), "phase0.db"))

	if err := run(context.Background()); err != nil {
		t.Fatalf("run() unexpected error: %v", err)
	}
}

func TestRunInvalidConfig(t *testing.T) {
	t.Setenv(config.EnvLogLevel, "not-a-valid-level")
	if err := run(context.Background()); err == nil {
		t.Fatal("expected error for invalid config, got nil")
	}
}
