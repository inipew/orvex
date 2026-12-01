package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/inipew/orvex/internal/config"
)

func TestRunPhase3FoundationSuccess(t *testing.T) {
	t.Setenv(config.EnvLogLevel, "error")
	t.Setenv(config.EnvLogFormat, "json")
	t.Setenv(config.EnvDBPath, filepath.Join(t.TempDir(), "phase0.db"))

	if err := runPhase3Foundation(context.Background()); err != nil {
		t.Fatalf("runPhase3Foundation() unexpected error: %v", err)
	}
}

func TestRunPhase3FoundationInvalidConfig(t *testing.T) {
	t.Setenv(config.EnvLogLevel, "not-a-valid-level")
	if err := runPhase3Foundation(context.Background()); err == nil {
		t.Fatal("expected error for invalid config, got nil")
	}
}
