// Package config loads and validates Phase 0 runtime configuration.
package config

import (
	"fmt"
	"os"
	"strings"
)

const (
	// EnvLogLevel configures the minimum structured log level.
	EnvLogLevel = "ORVEX_LOG_LEVEL"
	// EnvLogFormat configures the structured log encoding ("json" or "console").
	EnvLogFormat = "ORVEX_LOG_FORMAT"
	// EnvDBPath configures the SQLite database file path.
	EnvDBPath = "ORVEX_DB_PATH"
)

// Config holds the typed Phase 0 foundation configuration.
type Config struct {
	LogLevel  string
	LogFormat string
	DBPath    string
}

// Default returns deterministic default Phase 0 configuration values.
func Default() Config {
	return Config{
		LogLevel:  "info",
		LogFormat: "json",
		DBPath:    "orvex.db",
	}
}

// LoadFromEnv loads configuration from environment variables (falling back to
// Default when unset) and validates the result.
func LoadFromEnv() (Config, error) {
	return LoadFromLookup(os.LookupEnv)
}

// LoadFromLookup loads configuration using the provided lookup function and
// validates the result.
func LoadFromLookup(lookup func(string) (string, bool)) (Config, error) {
	if lookup == nil {
		return Config{}, fmt.Errorf("config: lookup function must not be nil")
	}

	cfg := Default()

	if v, ok := lookup(EnvLogLevel); ok {
		cfg.LogLevel = strings.ToLower(strings.TrimSpace(v))
	}
	if v, ok := lookup(EnvLogFormat); ok {
		cfg.LogFormat = strings.ToLower(strings.TrimSpace(v))
	}
	if v, ok := lookup(EnvDBPath); ok {
		cfg.DBPath = strings.TrimSpace(v)
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate verifies all configuration fields without echoing raw values that
// could contain accidental secret material.
func (c Config) Validate() error {
	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	case "":
		return fmt.Errorf("config: %s must not be empty", EnvLogLevel)
	default:
		return fmt.Errorf("config: %s must be one of debug, info, warn, error", EnvLogLevel)
	}

	switch c.LogFormat {
	case "json", "console":
	case "":
		return fmt.Errorf("config: %s must not be empty", EnvLogFormat)
	default:
		return fmt.Errorf("config: %s must be one of json, console", EnvLogFormat)
	}

	if c.DBPath == "" {
		return fmt.Errorf("config: %s must not be empty", EnvDBPath)
	}
	if strings.ContainsAny(c.DBPath, "\x00\r\n") {
		return fmt.Errorf("config: %s contains invalid control characters", EnvDBPath)
	}

	return nil
}
