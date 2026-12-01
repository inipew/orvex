// Package migrations defines the authoritative, ordered SQLite schema
// migrations for ORVEX. All SQL DDL definitions are centralized here.
package migrations

import (
	"github.com/inipew/orvex/internal/store/sqlite"
)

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

const updateSchemaSQL = `
CREATE TABLE IF NOT EXISTS update_state (
	user_id INTEGER PRIMARY KEY,
	pts     INTEGER NOT NULL,
	qts     INTEGER NOT NULL,
	date    INTEGER NOT NULL,
	seq     INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS update_channel_pts (
	user_id    INTEGER NOT NULL,
	channel_id INTEGER NOT NULL,
	pts        INTEGER NOT NULL,
	PRIMARY KEY (user_id, channel_id)
);`

const bootstrapSchemaSQL = `
CREATE TABLE IF NOT EXISTS update_bootstrap_state (
	user_id        INTEGER PRIMARY KEY,
	init_completed INTEGER NOT NULL CHECK (init_completed IN (0, 1)),
	initialized_at INTEGER NOT NULL
);`

const appstoreSchemaSQL = `
CREATE TABLE IF NOT EXISTS plugins (
	name       TEXT PRIMARY KEY,
	enabled    INTEGER NOT NULL CHECK (enabled IN (0, 1)),
	updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS sudo_users (
	user_id  INTEGER PRIMARY KEY,
	added_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS sudo_commands (
	command  TEXT PRIMARY KEY,
	added_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS disabled_chats (
	peer_kind   INTEGER NOT NULL,
	peer_id     INTEGER NOT NULL,
	disabled_at INTEGER NOT NULL,
	PRIMARY KEY (peer_kind, peer_id)
);
CREATE TABLE IF NOT EXISTS plugin_config (
	plugin_name TEXT NOT NULL,
	key         TEXT NOT NULL,
	value       TEXT NOT NULL,
	updated_at  INTEGER NOT NULL,
	PRIMARY KEY (plugin_name, key),
	FOREIGN KEY (plugin_name) REFERENCES plugins(name) ON DELETE CASCADE
);`

// Phase1 returns the fixed, strictly ordered SQLite migrations required by
// Phase 1 storage adapters.
func Phase1() []sqlite.Migration {
	return []sqlite.Migration{
		{
			Version: 1,
			Name:    "create_peerstore_tables",
			SQL:     peerSchemaSQL,
		},
		{
			Version: 2,
			Name:    "create_updatestore_tables",
			SQL:     updateSchemaSQL,
		},
	}
}

// Phase2 returns the fixed, strictly ordered SQLite migrations required
// through Phase 2, extending Phase1 non-destructively.
func Phase2() []sqlite.Migration {
	migs := Phase1()
	migs = append(migs,
		sqlite.Migration{
			Version: 3,
			Name:    "create_update_bootstrap_state_table",
			SQL:     bootstrapSchemaSQL,
		},
		sqlite.Migration{
			Version: 4,
			Name:    "create_appstore_tables",
			SQL:     appstoreSchemaSQL,
		},
	)
	return migs
}
