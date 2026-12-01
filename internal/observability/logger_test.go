package observability

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"go.uber.org/zap"
)

func TestIsSensitiveFieldName(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"token", true},
		{"BOT_TOKEN", true},
		{"User_Password", true},
		{"MY_API_HASH", true},
		{"authKey", true},
		{"session_data", true},
		{"phoneNumber", true},
		{"message_content", true},
		{"text", true},
		{"key", true},
		{"chat_id", false},
		{"component", false},
		{"migration_version", false},
		{"", false},
	}

	for _, tc := range cases {
		if got := IsSensitiveFieldName(tc.name); got != tc.want {
			t.Errorf("IsSensitiveFieldName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLoggerRedaction(t *testing.T) {
	var buf bytes.Buffer
	logger, _, err := NewLogger(Options{
		Level:  "debug",
		Format: "json",
		Output: &buf,
	})
	if err != nil {
		t.Fatalf("NewLogger failed: %v", err)
	}

	type nestedCreds struct {
		Password string `json:"password"`
		PublicID int    `json:"public_id"`
	}

	secrets := []string{
		"s3cr3t-tok-value",
		"hunter2-pass",
		"deadbeef-api-hash",
		"authkey-bytes-xyz",
		"bearer-secret-999",
		"+628123456789",
	}

	logger.Info("startup check token=s3cr3t-tok-value",
		zap.String("BOT_TOKEN", "s3cr3t-tok-value"),
		zap.String("User_Password", "hunter2-pass"),
		zap.ByteString("auth_key", []byte("authkey-bytes-xyz")),
		zap.Binary("raw_blob", []byte("authkey-bytes-xyz")),
		zap.Error(errors.New("dial failed: api_hash=deadbeef-api-hash Authorization: Bearer bearer-secret-999")),
		zap.Any("nested_map", map[string]any{
			"phone_number": "+628123456789",
			"safe_flag":    true,
		}),
		zap.Any("nested_struct", nestedCreds{
			Password: "hunter2-pass",
			PublicID: 42,
		}),
		zap.String("empty_field", ""),
		zap.String("unknown_safe", "ok-value"),
		zap.String("unknown_MySecretKey", "hunter2-pass"),
		zap.Error(nil),
	)

	logged := buf.String()
	for _, s := range secrets {
		if strings.Contains(logged, s) {
			t.Fatalf("log output leaked secret %q:\n%s", s, logged)
		}
	}

	var parsed map[string]any
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatalf("logged line is not valid JSON: %v\nline: %s", err, logged)
	}
	if parsed["unknown_safe"] != "ok-value" {
		t.Fatalf("expected non-sensitive unknown field to remain, got %v", parsed["unknown_safe"])
	}
	if parsed["BOT_TOKEN"] != redactedValue {
		t.Fatalf("expected BOT_TOKEN redacted, got %v", parsed["BOT_TOKEN"])
	}
}

func TestNewLoggerInvalidOptions(t *testing.T) {
	if _, _, err := NewLogger(Options{Level: "invalid"}); err == nil {
		t.Fatal("expected error for invalid log level")
	}
	if _, _, err := NewLogger(Options{Level: "info", Format: "xml"}); err == nil {
		t.Fatal("expected error for invalid log format")
	}
}
