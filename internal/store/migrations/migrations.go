// Package migrations defines the authoritative, ordered SQLite schema
// migrations for ORVEX.
package migrations

import (
	"github.com/inipew/orvex/internal/store/peerstore"
	"github.com/inipew/orvex/internal/store/sqlite"
	"github.com/inipew/orvex/internal/store/updatestore"
)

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

func appstoreMigration(version int) sqlite.Migration {
	return sqlite.Migration{
		Version: version,
		Name:    "create_appstore_tables",
		SQL:     appstoreSchemaSQL,
	}
}

// Phase1 returns the fixed, strictly ordered SQLite migrations required by
// Phase 1 storage adapters.
func Phase1() []sqlite.Migration {
	return []sqlite.Migration{
		peerstore.Migration(1),
		updatestore.Migration(2),
	}
}

// Phase2 returns the fixed, strictly ordered SQLite migrations required
// through Phase 2, extending Phase1 non-destructively.
func Phase2() []sqlite.Migration {
	migs := Phase1()
	migs = append(migs,
		updatestore.BootstrapMigration(3),
		appstoreMigration(4),
	)
	return migs
}
