package config

import (
	"strings"
	"testing"
)

func mapLookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestDefault(t *testing.T) {
	cfg := Default()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Default().Validate() unexpected error: %v", err)
	}
	if cfg.LogLevel != "info" || cfg.LogFormat != "json" || cfg.DBPath != "orvex.db" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestLoadFromLookup(t *testing.T) {
	tests := []struct {
		name        string
		env         map[string]string
		want        Config
		wantErrPart string
		secretValue string
	}{
		{
			name: "unset uses defaults",
			env:  map[string]string{},
			want: Default(),
		},
		{
			name: "valid normalized values",
			env: map[string]string{
				EnvLogLevel:  "  WARN ",
				EnvLogFormat: " Console ",
				EnvDBPath:    " /var/lib/orvex/state.db ",
			},
			want: Config{
				LogLevel:  "warn",
				LogFormat: "console",
				DBPath:    "/var/lib/orvex/state.db",
			},
		},
		{
			name: "empty log level rejected",
			env: map[string]string{
				EnvLogLevel: "   ",
			},
			wantErrPart: EnvLogLevel,
		},
		{
			name: "invalid log level does not echo raw value",
			env: map[string]string{
				EnvLogLevel: "super-secret-value-123",
			},
			wantErrPart: EnvLogLevel,
			secretValue: "super-secret-value-123",
		},
		{
			name: "invalid log format does not echo raw value",
			env: map[string]string{
				EnvLogFormat: "yaml-secret-456",
			},
			wantErrPart: EnvLogFormat,
			secretValue: "yaml-secret-456",
		},
		{
			name: "empty db path rejected",
			env: map[string]string{
				EnvDBPath: "",
			},
			wantErrPart: EnvDBPath,
		},
		{
			name: "malformed db path with control chars rejected safely",
			env: map[string]string{
				EnvDBPath: "bad\x00secret-path",
			},
			wantErrPart: EnvDBPath,
			secretValue: "secret-path",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := LoadFromLookup(mapLookup(tc.env))
			if tc.wantErrPart != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.wantErrPart)
				}
				if !strings.Contains(err.Error(), tc.wantErrPart) {
					t.Fatalf("expected error %q to contain %q", err.Error(), tc.wantErrPart)
				}
				if tc.secretValue != "" && strings.Contains(err.Error(), tc.secretValue) {
					t.Fatalf("error leaked raw value %q: %q", tc.secretValue, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestLoadFromLookupNil(t *testing.T) {
	if _, err := LoadFromLookup(nil); err == nil {
		t.Fatal("expected error for nil lookup, got nil")
	}
}
