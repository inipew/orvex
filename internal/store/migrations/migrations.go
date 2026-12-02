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

const phase3AutomationSchemaSQL = `
CREATE TABLE IF NOT EXISTS afk_state (
	owner_user_id INTEGER PRIMARY KEY,
	enabled       INTEGER NOT NULL CHECK (enabled IN (0, 1)),
	reason        TEXT    NOT NULL,
	activated_at  INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS pmpermit_config (
	owner_user_id INTEGER PRIMARY KEY,
	enabled       INTEGER NOT NULL CHECK (enabled IN (0, 1)),
	max_warns     INTEGER NOT NULL CHECK (max_warns BETWEEN 1 AND 10),
	message       TEXT    NOT NULL,
	updated_at    INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS pmpermit_peers (
	owner_user_id INTEGER NOT NULL,
	peer_id       INTEGER NOT NULL,
	status        TEXT    NOT NULL CHECK (status IN ('pending', 'approved', 'blocked')),
	warn_count    INTEGER NOT NULL CHECK (warn_count >= 0),
	last_warn_at  INTEGER NOT NULL,
	expires_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL,
	PRIMARY KEY (owner_user_id, peer_id)
);
CREATE INDEX IF NOT EXISTS idx_pmpermit_peers_expiry
	ON pmpermit_peers (owner_user_id, expires_at);
CREATE TABLE IF NOT EXISTS notes (
	owner_user_id INTEGER NOT NULL,
	name          TEXT    NOT NULL,
	content       TEXT    NOT NULL,
	created_at    INTEGER NOT NULL,
	updated_at    INTEGER NOT NULL,
	PRIMARY KEY (owner_user_id, name)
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

const phase3ReplaySchemaSQL = `
ALTER TABLE pmpermit_peers ADD COLUMN last_warn_msg_id INTEGER NOT NULL DEFAULT 0;`

const phase3ReplaySentSchemaSQL = `
ALTER TABLE pmpermit_peers ADD COLUMN last_warn_sent INTEGER NOT NULL DEFAULT 0 CHECK (last_warn_sent IN (0, 1));`

const phase3PMAutoApproveSchemaSQL = `
ALTER TABLE pmpermit_config ADD COLUMN autoapprove INTEGER NOT NULL DEFAULT 1 CHECK (autoapprove IN (0, 1));`

const phase3AFKNotifySchemaSQL = `
ALTER TABLE afk_state ADD COLUMN notify_on_return INTEGER NOT NULL DEFAULT 0 CHECK (notify_on_return IN (0, 1));`

// Phase3 returns the fixed, strictly ordered SQLite migrations required
// through Phase 3, extending Phase2 non-destructively.
func Phase3() []sqlite.Migration {
	migs := Phase2()
	migs = append(migs,
		sqlite.Migration{
			Version: 5,
			Name:    "create_phase3_automation_tables",
			SQL:     phase3AutomationSchemaSQL,
		},
		sqlite.Migration{
			Version: 6,
			Name:    "add_pmpermit_replay_msg_id",
			SQL:     phase3ReplaySchemaSQL,
		},
		sqlite.Migration{
			Version: 7,
			Name:    "add_pmpermit_warn_delivered",
			SQL:     phase3ReplaySentSchemaSQL,
		},
		sqlite.Migration{
			Version: 8,
			Name:    "add_pmpermit_autoapprove",
			SQL:     phase3PMAutoApproveSchemaSQL,
		},
		sqlite.Migration{
			Version: 9,
			Name:    "add_afk_notify_on_return",
			SQL:     phase3AFKNotifySchemaSQL,
		},
		sqlite.Migration{
			Version: 10,
			Name:    "add_bot_sent_messages",
			SQL: `CREATE TABLE IF NOT EXISTS bot_sent_messages (
	owner_user_id INTEGER NOT NULL,
	peer_kind     INTEGER NOT NULL,
	peer_id       INTEGER NOT NULL,
	msg_id        INTEGER NOT NULL,
	sent_at       INTEGER NOT NULL,
	PRIMARY KEY (owner_user_id, peer_kind, peer_id, msg_id)
);`,
		},
		sqlite.Migration{
			Version: 11,
			Name:    "add_pmpermit_telegram_block_status",
			SQL: `ALTER TABLE pmpermit_peers ADD COLUMN telegram_block_status TEXT NOT NULL DEFAULT 'not_requested' CHECK (telegram_block_status IN ('not_requested', 'block_pending', 'telegram_blocked', 'block_failed', 'unblock_pending', 'unblock_failed'));
ALTER TABLE pmpermit_peers ADD COLUMN telegram_block_updated_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pmpermit_peers ADD COLUMN telegram_block_error TEXT NOT NULL DEFAULT '';`,
		},
		sqlite.Migration{
			Version: 12,
			Name:    "add_pmpermit_block_notice_status",
			SQL: `ALTER TABLE pmpermit_peers ADD COLUMN block_notice_status TEXT NOT NULL DEFAULT 'not_required' CHECK (block_notice_status IN ('not_required', 'notice_pending', 'notice_sent', 'notice_failed'));
ALTER TABLE pmpermit_peers ADD COLUMN block_notice_updated_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pmpermit_peers ADD COLUMN block_notice_error TEXT NOT NULL DEFAULT '';`,
		},
	)
	return migs
}
