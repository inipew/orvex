package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	// EnvTGAPIID configures the Telegram application API ID (> 0).
	EnvTGAPIID = "ORVEX_TG_API_ID"
	// EnvTGAPIHash configures the Telegram application API hash (secret).
	EnvTGAPIHash = "ORVEX_TG_API_HASH"
	// EnvSessionDir configures the directory holding the encrypted session file.
	EnvSessionDir = "ORVEX_SESSION_DIR"
	// EnvSessionKeyFile configures the path to the primary 32-byte session key file.
	EnvSessionKeyFile = "ORVEX_SESSION_KEY_FILE"
	// EnvSessionPrevKeyFile configures the optional previous session key file for rotation.
	EnvSessionPrevKeyFile = "ORVEX_SESSION_PREV_KEY_FILE"
	// EnvCommandPrefixes configures comma-separated command prefixes.
	EnvCommandPrefixes = "ORVEX_COMMAND_PREFIXES"
	// EnvBootstrapTimeout configures the timeout for initial update state bootstrap.
	EnvBootstrapTimeout = "ORVEX_BOOTSTRAP_TIMEOUT"
	// EnvShutdownTimeout configures the single shared graceful shutdown deadline.
	EnvShutdownTimeout = "ORVEX_SHUTDOWN_TIMEOUT"
	// EnvAuthNonInteractive disables interactive terminal prompts when true.
	EnvAuthNonInteractive = "ORVEX_AUTH_NON_INTERACTIVE"

	// DefaultSessionDir is the default directory for encrypted Telegram sessions.
	DefaultSessionDir = "./data/session"
	// DefaultSessionFileName is the fixed application-owned session filename.
	DefaultSessionFileName = "session.enc"
	// DefaultBootstrapTimeout is the default initial bootstrap RPC timeout.
	DefaultBootstrapTimeout = 15 * time.Second
	// DefaultShutdownTimeout is the default shared graceful shutdown deadline.
	DefaultShutdownTimeout = 10 * time.Second
)

// TelegramConfig holds the typed live Telegram runtime configuration.
type TelegramConfig struct {
	APIID              int
	APIHash            string
	SessionDir         string
	SessionKeyFile     string
	SessionPrevKeyFile string
	CommandPrefixes    []string
	BootstrapTimeout   time.Duration
	ShutdownTimeout    time.Duration
	AuthNonInteractive bool
}

// DefaultTelegram returns default optional values for TelegramConfig.
// Required fields (APIID, APIHash, SessionKeyFile) remain zero-valued and must
// be supplied before Validate succeeds.
func DefaultTelegram() TelegramConfig {
	return TelegramConfig{
		SessionDir:       DefaultSessionDir,
		CommandPrefixes:  []string{"."},
		BootstrapTimeout: DefaultBootstrapTimeout,
		ShutdownTimeout:  DefaultShutdownTimeout,
	}
}

// SessionFilePath returns the fixed application-owned session file path under SessionDir.
func (c TelegramConfig) SessionFilePath() string {
	return filepath.Join(c.SessionDir, DefaultSessionFileName)
}

// LoadTelegramFromEnv loads live Telegram runtime configuration from process
// environment variables and validates the result.
func LoadTelegramFromEnv() (TelegramConfig, error) {
	return LoadTelegramFromLookup(os.LookupEnv)
}

// LoadTelegramFromLookup loads live Telegram runtime configuration using lookup
// and validates the result without echoing raw secret values on error.
func LoadTelegramFromLookup(lookup func(string) (string, bool)) (TelegramConfig, error) {
	if lookup == nil {
		return TelegramConfig{}, fmt.Errorf("config: lookup function must not be nil")
	}

	cfg := DefaultTelegram()

	if v, ok := lookup(EnvTGAPIID); ok {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return TelegramConfig{}, fmt.Errorf("config: %s must not be empty", EnvTGAPIID)
		}
		id, err := strconv.Atoi(trimmed)
		if err != nil {
			return TelegramConfig{}, fmt.Errorf("config: %s must be a valid positive integer", EnvTGAPIID)
		}
		cfg.APIID = id
	}
	if v, ok := lookup(EnvTGAPIHash); ok {
		cfg.APIHash = v
	}
	if v, ok := lookup(EnvSessionDir); ok {
		cfg.SessionDir = strings.TrimSpace(v)
	}
	if v, ok := lookup(EnvSessionKeyFile); ok {
		cfg.SessionKeyFile = strings.TrimSpace(v)
	}
	if v, ok := lookup(EnvSessionPrevKeyFile); ok {
		cfg.SessionPrevKeyFile = strings.TrimSpace(v)
	}
	if v, ok := lookup(EnvCommandPrefixes); ok {
		prefixes, err := parseCommandPrefixes(v)
		if err != nil {
			return TelegramConfig{}, err
		}
		cfg.CommandPrefixes = prefixes
	}
	if v, ok := lookup(EnvBootstrapTimeout); ok {
		d, err := time.ParseDuration(strings.TrimSpace(v))
		if err != nil {
			return TelegramConfig{}, fmt.Errorf("config: %s must be a valid positive duration", EnvBootstrapTimeout)
		}
		cfg.BootstrapTimeout = d
	}
	if v, ok := lookup(EnvShutdownTimeout); ok {
		d, err := time.ParseDuration(strings.TrimSpace(v))
		if err != nil {
			return TelegramConfig{}, fmt.Errorf("config: %s must be a valid positive duration", EnvShutdownTimeout)
		}
		cfg.ShutdownTimeout = d
	}
	if v, ok := lookup(EnvAuthNonInteractive); ok {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return TelegramConfig{}, fmt.Errorf("config: %s must not be empty", EnvAuthNonInteractive)
		}
		b, err := strconv.ParseBool(trimmed)
		if err != nil {
			return TelegramConfig{}, fmt.Errorf("config: %s must be a valid boolean", EnvAuthNonInteractive)
		}
		cfg.AuthNonInteractive = b
	}

	if err := cfg.Validate(); err != nil {
		return TelegramConfig{}, err
	}
	return cfg, nil
}

// Validate verifies all live Telegram configuration fields without echoing raw
// values that could contain secret material.
func (c TelegramConfig) Validate() error {
	if c.APIID <= 0 {
		return fmt.Errorf("config: %s must be > 0", EnvTGAPIID)
	}
	if c.APIHash == "" {
		return fmt.Errorf("config: %s must not be empty", EnvTGAPIHash)
	}
	if hasWhitespaceOrControl(c.APIHash) {
		return fmt.Errorf("config: %s must not contain whitespace or control characters", EnvTGAPIHash)
	}
	if err := validateSafePath(c.SessionDir, EnvSessionDir, true); err != nil {
		return err
	}
	if err := validateSafePath(c.SessionKeyFile, EnvSessionKeyFile, true); err != nil {
		return err
	}
	if err := validateSafePath(c.SessionPrevKeyFile, EnvSessionPrevKeyFile, false); err != nil {
		return err
	}
	if err := validateCommandPrefixes(c.CommandPrefixes); err != nil {
		return err
	}
	if c.BootstrapTimeout <= 0 {
		return fmt.Errorf("config: %s must be > 0", EnvBootstrapTimeout)
	}
	if c.ShutdownTimeout <= 0 {
		return fmt.Errorf("config: %s must be > 0", EnvShutdownTimeout)
	}
	return nil
}

func parseCommandPrefixes(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("config: %s must not be empty", EnvCommandPrefixes)
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		out = append(out, strings.TrimSpace(part))
	}
	if err := validateCommandPrefixes(out); err != nil {
		return nil, err
	}
	return out, nil
}

func validateCommandPrefixes(prefixes []string) error {
	if len(prefixes) == 0 {
		return fmt.Errorf("config: %s must contain at least one prefix", EnvCommandPrefixes)
	}
	seen := make(map[string]struct{}, len(prefixes))
	for _, p := range prefixes {
		if p == "" {
			return fmt.Errorf("config: %s must not contain empty prefix elements", EnvCommandPrefixes)
		}
		if hasWhitespaceOrControl(p) {
			return fmt.Errorf("config: %s must not contain whitespace or control characters", EnvCommandPrefixes)
		}
		if _, exists := seen[p]; exists {
			return fmt.Errorf("config: %s must not contain duplicate prefixes", EnvCommandPrefixes)
		}
		seen[p] = struct{}{}
	}
	return nil
}

func validateSafePath(path, envName string, required bool) error {
	if path == "" {
		if required {
			return fmt.Errorf("config: %s must not be empty", envName)
		}
		return nil
	}
	if strings.ContainsAny(path, "\x00\r\n") {
		return fmt.Errorf("config: %s contains invalid control characters", envName)
	}
	return nil
}

func hasWhitespaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}
