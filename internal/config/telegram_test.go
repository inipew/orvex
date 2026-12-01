package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func validTelegramEnv() map[string]string {
	return map[string]string{
		EnvTGAPIID:        "123456",
		EnvTGAPIHash:      "0123456789abcdef0123456789abcdef",
		EnvSessionKeyFile: "/var/lib/orvex/session.key",
	}
}

func TestLoadTelegramFromLookupValidAndDefaults(t *testing.T) {
	cfg, err := LoadTelegramFromLookup(mapLookup(validTelegramEnv()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.APIID != 123456 {
		t.Fatalf("APIID = %d, want 123456", cfg.APIID)
	}
	if cfg.SessionDir != DefaultSessionDir {
		t.Fatalf("SessionDir = %q, want %q", cfg.SessionDir, DefaultSessionDir)
	}
	if cfg.SessionFilePath() != filepath.Join(DefaultSessionDir, DefaultSessionFileName) {
		t.Fatalf("SessionFilePath() = %q", cfg.SessionFilePath())
	}
	if len(cfg.CommandPrefixes) != 1 || cfg.CommandPrefixes[0] != "." {
		t.Fatalf("CommandPrefixes = %v, want [.]", cfg.CommandPrefixes)
	}
	if cfg.BootstrapTimeout != DefaultBootstrapTimeout {
		t.Fatalf("BootstrapTimeout = %v, want %v", cfg.BootstrapTimeout, DefaultBootstrapTimeout)
	}
	if cfg.ShutdownTimeout != DefaultShutdownTimeout {
		t.Fatalf("ShutdownTimeout = %v, want %v", cfg.ShutdownTimeout, DefaultShutdownTimeout)
	}
	if cfg.AuthNonInteractive {
		t.Fatal("AuthNonInteractive = true, want false")
	}

	// Custom optional overrides
	env := validTelegramEnv()
	env[EnvSessionDir] = " /tmp/orvex-sess "
	env[EnvSessionPrevKeyFile] = " /var/lib/orvex/prev.key "
	env[EnvCommandPrefixes] = " ., ! , / "
	env[EnvBootstrapTimeout] = "25s"
	env[EnvShutdownTimeout] = "8s"
	env[EnvAuthNonInteractive] = "true"

	cfg, err = LoadTelegramFromLookup(mapLookup(env))
	if err != nil {
		t.Fatalf("unexpected error with overrides: %v", err)
	}
	if cfg.SessionDir != "/tmp/orvex-sess" || cfg.SessionPrevKeyFile != "/var/lib/orvex/prev.key" {
		t.Fatalf("unexpected session paths: %+v", cfg)
	}
	if len(cfg.CommandPrefixes) != 3 || cfg.CommandPrefixes[0] != "." || cfg.CommandPrefixes[1] != "!" || cfg.CommandPrefixes[2] != "/" {
		t.Fatalf("CommandPrefixes = %v, want [. ! /]", cfg.CommandPrefixes)
	}
	if cfg.BootstrapTimeout != 25*time.Second || cfg.ShutdownTimeout != 8*time.Second || !cfg.AuthNonInteractive {
		t.Fatalf("unexpected overrides: %+v", cfg)
	}
}

func TestLoadTelegramFromLookupValidationAndNoSecretEcho(t *testing.T) {
	tests := []struct {
		name        string
		mutate      func(map[string]string)
		wantErrPart string
		secretValue string
	}{
		{
			name: "missing API ID",
			mutate: func(m map[string]string) {
				delete(m, EnvTGAPIID)
			},
			wantErrPart: EnvTGAPIID,
		},
		{
			name: "non-numeric API ID does not echo value",
			mutate: func(m map[string]string) {
				m[EnvTGAPIID] = "secret-api-id-xyz"
			},
			wantErrPart: EnvTGAPIID,
			secretValue: "secret-api-id-xyz",
		},
		{
			name: "zero API ID",
			mutate: func(m map[string]string) {
				m[EnvTGAPIID] = "0"
			},
			wantErrPart: EnvTGAPIID,
		},
		{
			name: "missing API hash",
			mutate: func(m map[string]string) {
				delete(m, EnvTGAPIHash)
			},
			wantErrPart: EnvTGAPIHash,
		},
		{
			name: "API hash with whitespace does not echo secret",
			mutate: func(m map[string]string) {
				m[EnvTGAPIHash] = "secret-hash with-space"
			},
			wantErrPart: EnvTGAPIHash,
			secretValue: "secret-hash",
		},
		{
			name: "API hash with control char does not echo secret",
			mutate: func(m map[string]string) {
				m[EnvTGAPIHash] = "secret-hash\nline2"
			},
			wantErrPart: EnvTGAPIHash,
			secretValue: "secret-hash",
		},
		{
			name: "missing session key file",
			mutate: func(m map[string]string) {
				delete(m, EnvSessionKeyFile)
			},
			wantErrPart: EnvSessionKeyFile,
		},
		{
			name: "empty session dir",
			mutate: func(m map[string]string) {
				m[EnvSessionDir] = "   "
			},
			wantErrPart: EnvSessionDir,
		},
		{
			name: "control char in session key file",
			mutate: func(m map[string]string) {
				m[EnvSessionKeyFile] = "/secret/path\x00bad"
			},
			wantErrPart: EnvSessionKeyFile,
			secretValue: "/secret/path",
		},
		{
			name: "empty command prefixes",
			mutate: func(m map[string]string) {
				m[EnvCommandPrefixes] = "   "
			},
			wantErrPart: EnvCommandPrefixes,
		},
		{
			name: "empty element in command prefixes",
			mutate: func(m map[string]string) {
				m[EnvCommandPrefixes] = "., ,!"
			},
			wantErrPart: EnvCommandPrefixes,
		},
		{
			name: "duplicate command prefixes",
			mutate: func(m map[string]string) {
				m[EnvCommandPrefixes] = ".,!,."
			},
			wantErrPart: EnvCommandPrefixes,
		},
		{
			name: "whitespace inside command prefix",
			mutate: func(m map[string]string) {
				m[EnvCommandPrefixes] = ". !"
			},
			wantErrPart: EnvCommandPrefixes,
		},
		{
			name: "invalid bootstrap timeout",
			mutate: func(m map[string]string) {
				m[EnvBootstrapTimeout] = "not-a-duration"
			},
			wantErrPart: EnvBootstrapTimeout,
			secretValue: "not-a-duration",
		},
		{
			name: "non-positive bootstrap timeout",
			mutate: func(m map[string]string) {
				m[EnvBootstrapTimeout] = "0s"
			},
			wantErrPart: EnvBootstrapTimeout,
		},
		{
			name: "non-positive shutdown timeout",
			mutate: func(m map[string]string) {
				m[EnvShutdownTimeout] = "-5s"
			},
			wantErrPart: EnvShutdownTimeout,
		},
		{
			name: "invalid non-interactive bool",
			mutate: func(m map[string]string) {
				m[EnvAuthNonInteractive] = "maybe"
			},
			wantErrPart: EnvAuthNonInteractive,
			secretValue: "maybe",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := validTelegramEnv()
			tc.mutate(env)
			_, err := LoadTelegramFromLookup(mapLookup(env))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErrPart)
			}
			if !strings.Contains(err.Error(), tc.wantErrPart) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErrPart)
			}
			if tc.secretValue != "" && strings.Contains(err.Error(), tc.secretValue) {
				t.Fatalf("error %q leaked raw value %q", err.Error(), tc.secretValue)
			}
		})
	}
}

func TestLoadTelegramFromLookupNilLookup(t *testing.T) {
	if _, err := LoadTelegramFromLookup(nil); err == nil {
		t.Fatal("expected error for nil lookup")
	}
}
