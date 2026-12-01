// Package appstore provides the durable SQLite repository for Phase 2
// plugin state, sudo authorization lists, disabled chats, and plugin config.
package appstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/inipew/orvex/internal/runtime"
	"github.com/inipew/orvex/internal/store/sqlite"
)

const (
	// MaxConfigKeyBytes bounds plugin_config keys to prevent unbounded storage growth.
	MaxConfigKeyBytes = 128
	// MaxConfigValueBytes bounds plugin_config values (16 KiB).
	MaxConfigValueBytes = 16 * 1024
	// MaxConfigEntriesPerPlugin bounds the number of config keys per plugin.
	MaxConfigEntriesPerPlugin = 64
	// MaxConfigTotalBytesPerPlugin bounds the total key+value bytes per plugin (64 KiB).
	MaxConfigTotalBytesPerPlugin = 64 * 1024
	// MaxSudoUsers bounds the maximum number of persisted sudo users.
	MaxSudoUsers = 64
	// MaxListSudoUsersLimit bounds ListSudoUsers query materialization.
	MaxListSudoUsersLimit = 64
)

var (
	// ErrPluginNotFound is returned when setting config for an unregistered/missing plugin row.
	ErrPluginNotFound = errors.New("appstore: plugin not found")
	// ErrConfigTooLarge is returned when a plugin config key or value exceeds size bounds.
	ErrConfigTooLarge = errors.New("appstore: plugin config key or value exceeds size limit")
	// ErrConfigLimitExceeded is returned when a plugin's config count or total byte budget is exceeded.
	ErrConfigLimitExceeded = errors.New("appstore: plugin config entry or total byte limit exceeded")
	// ErrSudoUserLimitExceeded is returned when sudo_users reaches MaxSudoUsers.
	ErrSudoUserLimitExceeded = errors.New("appstore: sudo user limit exceeded")
)

var _ runtime.PolicyStore = (*SQLiteStore)(nil)

// SQLiteStore persists durable plugin and authorization state in SQLite.
type SQLiteStore struct {
	pools *sqlite.Pools
}

// NewSQLiteStore constructs a SQLiteStore backed by pools.
// Callers must run sqlite.Migrate with migrations.Phase2() before using it;
// this constructor never executes DDL.
func NewSQLiteStore(pools *sqlite.Pools) (*SQLiteStore, error) {
	if pools == nil || pools.Writer == nil || pools.Reader == nil {
		return nil, errors.New("appstore: pools must not be nil")
	}
	return &SQLiteStore{pools: pools}, nil
}

// SetPluginEnabled upserts a plugin's enabled state inside a Writer transaction.
func (s *SQLiteStore) SetPluginEnabled(ctx context.Context, name string, enabled bool, nowUnix int64) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	if name == "" {
		return errors.New("appstore: plugin name must not be empty")
	}
	val := 0
	if enabled {
		val = 1
	}

	tx, err := s.pools.Writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("appstore: begin set plugin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO plugins (name, enabled, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET
			enabled = excluded.enabled,
			updated_at = excluded.updated_at`,
		name, val, nowUnix,
	); err != nil {
		return fmt.Errorf("appstore: upsert plugin %q: %w", name, err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("appstore: commit set plugin tx: %w", err)
	}
	return nil
}

// EnsurePluginDefaults inserts default enabled rows only for plugins not yet
// present in the plugins table, preserving any previously persisted states.
func (s *SQLiteStore) EnsurePluginDefaults(ctx context.Context, defaults map[string]bool, nowUnix int64) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	if len(defaults) == 0 {
		return nil
	}

	tx, err := s.pools.Writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("appstore: begin ensure plugin defaults tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for name, enabled := range defaults {
		if name == "" {
			return errors.New("appstore: plugin name must not be empty")
		}
		val := 0
		if enabled {
			val = 1
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO plugins (name, enabled, updated_at) VALUES (?, ?, ?)`,
			name, val, nowUnix,
		); err != nil {
			return fmt.Errorf("appstore: seed plugin default %q: %w", name, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("appstore: commit ensure plugin defaults tx: %w", err)
	}
	return nil
}

// GetPluginState returns the persisted enabled flag for name.
func (s *SQLiteStore) GetPluginState(ctx context.Context, name string) (enabled bool, found bool, err error) {
	if ctx == nil {
		return false, false, errors.New("appstore: ctx must not be nil")
	}
	if name == "" {
		return false, false, errors.New("appstore: plugin name must not be empty")
	}

	var v int
	err = s.pools.Reader.QueryRowContext(ctx,
		`SELECT enabled FROM plugins WHERE name = ?`,
		name,
	).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("appstore: get plugin %q: %w", name, err)
	}
	return v == 1, true, nil
}

// ListPluginStates returns all persisted plugin enabled flags keyed by plugin name.
func (s *SQLiteStore) ListPluginStates(ctx context.Context) (map[string]bool, error) {
	if ctx == nil {
		return nil, errors.New("appstore: ctx must not be nil")
	}
	rows, err := s.pools.Reader.QueryContext(ctx, `SELECT name, enabled FROM plugins ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("appstore: list plugins: %w", err)
	}
	defer rows.Close()

	out := make(map[string]bool)
	for rows.Next() {
		var name string
		var enabled int
		if err := rows.Scan(&name, &enabled); err != nil {
			return nil, fmt.Errorf("appstore: scan plugin: %w", err)
		}
		out[name] = enabled == 1
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("appstore: iterate plugins: %w", err)
	}
	return out, nil
}

// AddSudoUser grants sudo status to userID atomically while enforcing MaxSudoUsers.
func (s *SQLiteStore) AddSudoUser(ctx context.Context, userID int64, nowUnix int64) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	if userID <= 0 {
		return errors.New("appstore: userID must be > 0")
	}

	tx, err := s.pools.Writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("appstore: begin add sudo user tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM sudo_users WHERE user_id = ?`, userID).Scan(&exists)
	if err == nil {
		return nil // Already present; idempotent.
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("appstore: check existing sudo user: %w", err)
	}

	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sudo_users`).Scan(&count); err != nil {
		return fmt.Errorf("appstore: count sudo users: %w", err)
	}
	if count >= MaxSudoUsers {
		return ErrSudoUserLimitExceeded
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO sudo_users (user_id, added_at) VALUES (?, ?)`,
		userID, nowUnix,
	); err != nil {
		return fmt.Errorf("appstore: add sudo user: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("appstore: commit add sudo user tx: %w", err)
	}
	return nil
}

// RemoveSudoUser revokes sudo status from userID.
func (s *SQLiteStore) RemoveSudoUser(ctx context.Context, userID int64) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	if userID <= 0 {
		return errors.New("appstore: userID must be > 0")
	}
	if _, err := s.pools.Writer.ExecContext(ctx, `DELETE FROM sudo_users WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("appstore: remove sudo user: %w", err)
	}
	return nil
}

// IsSudoUser reports whether userID is in sudo_users.
func (s *SQLiteStore) IsSudoUser(ctx context.Context, userID int64) (bool, error) {
	if ctx == nil {
		return false, errors.New("appstore: ctx must not be nil")
	}
	if userID <= 0 {
		return false, nil
	}
	var one int
	err := s.pools.Reader.QueryRowContext(ctx, `SELECT 1 FROM sudo_users WHERE user_id = ?`, userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("appstore: check sudo user: %w", err)
	}
	return true, nil
}

// ListSudoUsers returns bounded sudo user IDs sorted ascending (at most MaxListSudoUsersLimit).
func (s *SQLiteStore) ListSudoUsers(ctx context.Context) ([]int64, error) {
	if ctx == nil {
		return nil, errors.New("appstore: ctx must not be nil")
	}
	rows, err := s.pools.Reader.QueryContext(ctx,
		`SELECT user_id FROM sudo_users ORDER BY user_id LIMIT ?`,
		MaxListSudoUsersLimit,
	)
	if err != nil {
		return nil, fmt.Errorf("appstore: list sudo users: %w", err)
	}
	defer rows.Close()

	var out []int64
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			return nil, fmt.Errorf("appstore: scan sudo user: %w", err)
		}
		out = append(out, uid)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("appstore: iterate sudo users: %w", err)
	}
	return out, nil
}

// AddSudoCommand adds command (normalized lowercase) to the sudo allowlist.
func (s *SQLiteStore) AddSudoCommand(ctx context.Context, command string, nowUnix int64) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	cmd := strings.ToLower(strings.TrimSpace(command))
	if cmd == "" {
		return errors.New("appstore: sudo command must not be empty")
	}
	_, err := s.pools.Writer.ExecContext(ctx,
		`INSERT INTO sudo_commands (command, added_at) VALUES (?, ?)
		 ON CONFLICT(command) DO NOTHING`,
		cmd, nowUnix,
	)
	if err != nil {
		return fmt.Errorf("appstore: add sudo command: %w", err)
	}
	return nil
}

// RemoveSudoCommand removes command from the sudo allowlist.
func (s *SQLiteStore) RemoveSudoCommand(ctx context.Context, command string) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	cmd := strings.ToLower(strings.TrimSpace(command))
	if cmd == "" {
		return errors.New("appstore: sudo command must not be empty")
	}
	if _, err := s.pools.Writer.ExecContext(ctx, `DELETE FROM sudo_commands WHERE command = ?`, cmd); err != nil {
		return fmt.Errorf("appstore: remove sudo command: %w", err)
	}
	return nil
}

// IsSudoCommandAllowed reports whether command is in sudo_commands.
func (s *SQLiteStore) IsSudoCommandAllowed(ctx context.Context, command string) (bool, error) {
	if ctx == nil {
		return false, errors.New("appstore: ctx must not be nil")
	}
	cmd := strings.ToLower(strings.TrimSpace(command))
	if cmd == "" {
		return false, nil
	}
	var one int
	err := s.pools.Reader.QueryRowContext(ctx, `SELECT 1 FROM sudo_commands WHERE command = ?`, cmd).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("appstore: check sudo command: %w", err)
	}
	return true, nil
}

// ListSudoCommands returns all allowlisted sudo commands sorted ascending.
func (s *SQLiteStore) ListSudoCommands(ctx context.Context) ([]string, error) {
	if ctx == nil {
		return nil, errors.New("appstore: ctx must not be nil")
	}
	rows, err := s.pools.Reader.QueryContext(ctx, `SELECT command FROM sudo_commands ORDER BY command`)
	if err != nil {
		return nil, fmt.Errorf("appstore: list sudo commands: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var cmd string
		if err := rows.Scan(&cmd); err != nil {
			return nil, fmt.Errorf("appstore: scan sudo command: %w", err)
		}
		out = append(out, cmd)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("appstore: iterate sudo commands: %w", err)
	}
	return out, nil
}

func isValidChatPeer(peer runtime.PeerKey) bool {
	return (peer.Kind == runtime.PeerUser || peer.Kind == runtime.PeerChat || peer.Kind == runtime.PeerChannel) && peer.ID > 0
}

// DisableChat marks peer as disabled for non-owner commands.
func (s *SQLiteStore) DisableChat(ctx context.Context, peer runtime.PeerKey, nowUnix int64) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	if !isValidChatPeer(peer) {
		return errors.New("appstore: invalid chat peer")
	}
	_, err := s.pools.Writer.ExecContext(ctx,
		`INSERT INTO disabled_chats (peer_kind, peer_id, disabled_at) VALUES (?, ?, ?)
		 ON CONFLICT(peer_kind, peer_id) DO NOTHING`,
		uint8(peer.Kind), peer.ID, nowUnix,
	)
	if err != nil {
		return fmt.Errorf("appstore: disable chat: %w", err)
	}
	return nil
}

// EnableChat removes peer from disabled_chats.
func (s *SQLiteStore) EnableChat(ctx context.Context, peer runtime.PeerKey) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	if !isValidChatPeer(peer) {
		return errors.New("appstore: invalid chat peer")
	}
	if _, err := s.pools.Writer.ExecContext(ctx,
		`DELETE FROM disabled_chats WHERE peer_kind = ? AND peer_id = ?`,
		uint8(peer.Kind), peer.ID,
	); err != nil {
		return fmt.Errorf("appstore: enable chat: %w", err)
	}
	return nil
}

// IsChatDisabled reports whether peer is in disabled_chats.
func (s *SQLiteStore) IsChatDisabled(ctx context.Context, peer runtime.PeerKey) (bool, error) {
	if ctx == nil {
		return false, errors.New("appstore: ctx must not be nil")
	}
	if peer.Kind == runtime.PeerUnknown {
		return false, nil
	}
	var one int
	err := s.pools.Reader.QueryRowContext(ctx,
		`SELECT 1 FROM disabled_chats WHERE peer_kind = ? AND peer_id = ?`,
		uint8(peer.Kind), peer.ID,
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("appstore: check disabled chat: %w", err)
	}
	return true, nil
}

// ListDisabledChats returns all disabled peers sorted by (peer_kind, peer_id).
func (s *SQLiteStore) ListDisabledChats(ctx context.Context) ([]runtime.PeerKey, error) {
	if ctx == nil {
		return nil, errors.New("appstore: ctx must not be nil")
	}
	rows, err := s.pools.Reader.QueryContext(ctx,
		`SELECT peer_kind, peer_id FROM disabled_chats ORDER BY peer_kind, peer_id`,
	)
	if err != nil {
		return nil, fmt.Errorf("appstore: list disabled chats: %w", err)
	}
	defer rows.Close()

	var out []runtime.PeerKey
	for rows.Next() {
		var kind uint8
		var id int64
		if err := rows.Scan(&kind, &id); err != nil {
			return nil, fmt.Errorf("appstore: scan disabled chat: %w", err)
		}
		out = append(out, runtime.PeerKey{Kind: runtime.PeerKind(kind), ID: id})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("appstore: iterate disabled chats: %w", err)
	}
	return out, nil
}

// SetPluginConfig upserts a configuration key/value for an existing plugin row
// inside a single Writer transaction.
func (s *SQLiteStore) SetPluginConfig(ctx context.Context, pluginName, key, value string, nowUnix int64) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	if pluginName == "" {
		return errors.New("appstore: plugin name must not be empty")
	}
	if key == "" {
		return errors.New("appstore: config key must not be empty")
	}
	if len(key) > MaxConfigKeyBytes || len(value) > MaxConfigValueBytes {
		return ErrConfigTooLarge
	}

	tx, err := s.pools.Writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("appstore: begin set config tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM plugins WHERE name = ?`, pluginName).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPluginNotFound
	}
	if err != nil {
		return fmt.Errorf("appstore: verify plugin %q: %w", pluginName, err)
	}

	var count int
	var totalBytes int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(LENGTH(CAST(key AS BLOB)) + LENGTH(CAST(value AS BLOB))), 0)
		 FROM plugin_config
		 WHERE plugin_name = ? AND key != ?`,
		pluginName, key,
	).Scan(&count, &totalBytes); err != nil {
		return fmt.Errorf("appstore: check config bounds %q: %w", pluginName, err)
	}
	if count+1 > MaxConfigEntriesPerPlugin || totalBytes+len(key)+len(value) > MaxConfigTotalBytesPerPlugin {
		return ErrConfigLimitExceeded
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO plugin_config (plugin_name, key, value, updated_at) VALUES (?, ?, ?, ?)
		 ON CONFLICT(plugin_name, key) DO UPDATE SET
			value = excluded.value,
			updated_at = excluded.updated_at`,
		pluginName, key, value, nowUnix,
	); err != nil {
		return fmt.Errorf("appstore: upsert plugin config: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("appstore: commit set config tx: %w", err)
	}
	return nil
}

// GetPluginConfig returns a single configuration value for pluginName.
func (s *SQLiteStore) GetPluginConfig(ctx context.Context, pluginName, key string) (value string, found bool, err error) {
	if ctx == nil {
		return "", false, errors.New("appstore: ctx must not be nil")
	}
	if pluginName == "" || key == "" {
		return "", false, errors.New("appstore: pluginName and key must not be empty")
	}

	err = s.pools.Reader.QueryRowContext(ctx,
		`SELECT value FROM plugin_config WHERE plugin_name = ? AND key = ?`,
		pluginName, key,
	).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("appstore: get plugin config: %w", err)
	}
	return value, true, nil
}

// ListPluginConfig returns a copy of all configuration key/value pairs for pluginName.
func (s *SQLiteStore) ListPluginConfig(ctx context.Context, pluginName string) (map[string]string, error) {
	if ctx == nil {
		return nil, errors.New("appstore: ctx must not be nil")
	}
	if pluginName == "" {
		return nil, errors.New("appstore: plugin name must not be empty")
	}
	rows, err := s.pools.Reader.QueryContext(ctx,
		`SELECT key, value FROM plugin_config WHERE plugin_name = ? ORDER BY key`,
		pluginName,
	)
	if err != nil {
		return nil, fmt.Errorf("appstore: list plugin config: %w", err)
	}
	defer rows.Close()

	out := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, fmt.Errorf("appstore: scan plugin config: %w", err)
		}
		out[k] = v
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("appstore: iterate plugin config: %w", err)
	}
	return out, nil
}

// ListAllPluginConfigs returns all configuration maps keyed by plugin_name.
func (s *SQLiteStore) ListAllPluginConfigs(ctx context.Context) (map[string]map[string]string, error) {
	if ctx == nil {
		return nil, errors.New("appstore: ctx must not be nil")
	}
	rows, err := s.pools.Reader.QueryContext(ctx,
		`SELECT plugin_name, key, value FROM plugin_config ORDER BY plugin_name, key`,
	)
	if err != nil {
		return nil, fmt.Errorf("appstore: list all plugin configs: %w", err)
	}
	defer rows.Close()

	out := make(map[string]map[string]string)
	totalBytesByPlugin := make(map[string]int)
	for rows.Next() {
		var p, k, v string
		if err := rows.Scan(&p, &k, &v); err != nil {
			return nil, fmt.Errorf("appstore: scan plugin config: %w", err)
		}
		if len(k) > MaxConfigKeyBytes || len(v) > MaxConfigValueBytes {
			return nil, fmt.Errorf("%w: plugin %q key %q", ErrConfigTooLarge, p, k)
		}
		m, ok := out[p]
		if !ok {
			m = make(map[string]string)
			out[p] = m
		}
		totalBytesByPlugin[p] += len(k) + len(v)
		if len(m)+1 > MaxConfigEntriesPerPlugin || totalBytesByPlugin[p] > MaxConfigTotalBytesPerPlugin {
			return nil, fmt.Errorf("%w: plugin %q", ErrConfigLimitExceeded, p)
		}
		m[k] = v
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("appstore: iterate all plugin configs: %w", err)
	}
	return out, nil
}

// DeletePluginConfig removes a single configuration key for pluginName.
func (s *SQLiteStore) DeletePluginConfig(ctx context.Context, pluginName, key string) error {
	if ctx == nil {
		return errors.New("appstore: ctx must not be nil")
	}
	if pluginName == "" || key == "" {
		return errors.New("appstore: pluginName and key must not be empty")
	}
	if _, err := s.pools.Writer.ExecContext(ctx,
		`DELETE FROM plugin_config WHERE plugin_name = ? AND key = ?`,
		pluginName, key,
	); err != nil {
		return fmt.Errorf("appstore: delete plugin config: %w", err)
	}
	return nil
}
