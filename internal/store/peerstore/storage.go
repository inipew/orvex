// Package peerstore implements persistent SQLite peers.Storage and a
// separate bounded LRU/TTL peers.Cache for gotd/td.
package peerstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/gotd/td/telegram/peers"

	"github.com/inipew/orvex/internal/store/sqlite"
)

var _ peers.Storage = (*SQLiteStorage)(nil)

// SchemaMigrations returns the SQLite migrations required by peerstore.
// Versions are shared across the Phase 1 SQLite database when applied via
// sqlite.Migrate; callers may also initialize via EnsureSchema.
const peerSchemaSQL = `
CREATE TABLE IF NOT EXISTS peer_records (
	prefix      TEXT NOT NULL,
	peer_id     INTEGER NOT NULL,
	access_hash INTEGER NOT NULL,
	PRIMARY KEY (prefix, peer_id)
);
CREATE TABLE IF NOT EXISTS peer_phones (
	phone   TEXT PRIMARY KEY,
	prefix  TEXT NOT NULL,
	peer_id INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS peer_contacts_hash (
	id   INTEGER PRIMARY KEY CHECK (id = 1),
	hash INTEGER NOT NULL
);`

// SQLiteStorage persists peer identities and access hashes in SQLite without
// arbitrary LRU eviction.
type SQLiteStorage struct {
	pools *sqlite.Pools
}

// NewSQLiteStorage constructs a persistent peers.Storage backed by pools and
// ensures its tables exist.
func NewSQLiteStorage(ctx context.Context, pools *sqlite.Pools) (*SQLiteStorage, error) {
	if pools == nil || pools.Writer == nil || pools.Reader == nil {
		return nil, errors.New("peerstore: pools must not be nil")
	}
	if _, err := pools.Writer.ExecContext(ctx, peerSchemaSQL); err != nil {
		return nil, fmt.Errorf("peerstore: init schema: %w", err)
	}
	return &SQLiteStorage{pools: pools}, nil
}

// Migration returns the Phase 1 peerstore schema migration for unified
// migration runners.
func Migration(version int) sqlite.Migration {
	return sqlite.Migration{
		Version: version,
		Name:    "create_peerstore_tables",
		SQL:     peerSchemaSQL,
	}
}

// Save persists or updates a peer access hash.
func (s *SQLiteStorage) Save(ctx context.Context, key peers.Key, value peers.Value) error {
	_, err := s.pools.Writer.ExecContext(ctx,
		`INSERT INTO peer_records (prefix, peer_id, access_hash) VALUES (?, ?, ?)
		 ON CONFLICT(prefix, peer_id) DO UPDATE SET access_hash = excluded.access_hash`,
		key.Prefix, key.ID, value.AccessHash,
	)
	if err != nil {
		return fmt.Errorf("peerstore: save peer: %w", err)
	}
	return nil
}

// Find looks up a persisted peer access hash.
func (s *SQLiteStorage) Find(ctx context.Context, key peers.Key) (peers.Value, bool, error) {
	var accessHash int64
	err := s.pools.Reader.QueryRowContext(ctx,
		`SELECT access_hash FROM peer_records WHERE prefix = ? AND peer_id = ?`,
		key.Prefix, key.ID,
	).Scan(&accessHash)
	if errors.Is(err, sql.ErrNoRows) {
		return peers.Value{}, false, nil
	}
	if err != nil {
		return peers.Value{}, false, fmt.Errorf("peerstore: find peer: %w", err)
	}
	return peers.Value{AccessHash: accessHash}, true, nil
}

// SavePhone persists a phone-to-peer mapping.
func (s *SQLiteStorage) SavePhone(ctx context.Context, phone string, key peers.Key) error {
	_, err := s.pools.Writer.ExecContext(ctx,
		`INSERT INTO peer_phones (phone, prefix, peer_id) VALUES (?, ?, ?)
		 ON CONFLICT(phone) DO UPDATE SET prefix = excluded.prefix, peer_id = excluded.peer_id`,
		phone, key.Prefix, key.ID,
	)
	if err != nil {
		return fmt.Errorf("peerstore: save phone: %w", err)
	}
	return nil
}

// FindPhone resolves a persisted phone number to its peer Key and Value.
func (s *SQLiteStorage) FindPhone(ctx context.Context, phone string) (peers.Key, peers.Value, bool, error) {
	var key peers.Key
	var accessHash int64
	err := s.pools.Reader.QueryRowContext(ctx,
		`SELECT p.prefix, p.peer_id, r.access_hash
		 FROM peer_phones p
		 JOIN peer_records r ON r.prefix = p.prefix AND r.peer_id = p.peer_id
		 WHERE p.phone = ?`,
		phone,
	).Scan(&key.Prefix, &key.ID, &accessHash)
	if errors.Is(err, sql.ErrNoRows) {
		return peers.Key{}, peers.Value{}, false, nil
	}
	if err != nil {
		return peers.Key{}, peers.Value{}, false, fmt.Errorf("peerstore: find phone: %w", err)
	}
	return key, peers.Value{AccessHash: accessHash}, true, nil
}

// GetContactsHash returns the persisted contacts hash, or 0 if unset.
func (s *SQLiteStorage) GetContactsHash(ctx context.Context) (int64, error) {
	var hash int64
	err := s.pools.Reader.QueryRowContext(ctx,
		`SELECT hash FROM peer_contacts_hash WHERE id = 1`,
	).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("peerstore: get contacts hash: %w", err)
	}
	return hash, nil
}

// SaveContactsHash persists the contacts hash.
func (s *SQLiteStorage) SaveContactsHash(ctx context.Context, hash int64) error {
	_, err := s.pools.Writer.ExecContext(ctx,
		`INSERT INTO peer_contacts_hash (id, hash) VALUES (1, ?)
		 ON CONFLICT(id) DO UPDATE SET hash = excluded.hash`,
		hash,
	)
	if err != nil {
		return fmt.Errorf("peerstore: save contacts hash: %w", err)
	}
	return nil
}
