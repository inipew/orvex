# ORVEX — Phase 3 Data Model & Persistence Contracts
## AFK, PM Permit, and Notes (`migrations.Phase3()`, Version 5)

**Status:** Proposed (P3-A Design Closure)  
**DDL Owner:** `internal/store/migrations/migrations.go` (Zero DDL in `appstore` or plugins)

---

## 1. Schema Design (Additive Migration Version 5)

```sql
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
);
```

- **Non-Destructive Upgrade:** `migrations.Phase3()` appends Version 5 (`create_phase3_automation_tables`) to `migrations.Phase2()` (Versions 1–4 untouched).

---

## 2. Repository Bounds & Validation (`internal/store/appstore`)

All limits are enforced inside `Writer` transactions on write **and** validated on read (fail closed on legacy/corrupt oversized records without silent truncation):

### 2.1 AFK (`afk_state`)
- `owner_user_id > 0` required.
- `MaxAFKReasonBytes = 512`.
- Single row per `owner_user_id`.
- `ClearAFKIfEnabled(ctx, ownerUserID, nowUnix)` atomically sets `enabled = 0, reason = '', updated_at = nowUnix` only if `enabled = 1`.
- In-memory reply cooldown map in `afk` plugin: fixed capacity `256` entries, TTL `5 * time.Minute` (evicts expired/oldest on insert; never persisted per-message).

### 2.2 PM Permit (`pmpermit_config` & `pmpermit_peers`)
- `owner_user_id > 0`, `peer_id > 0` required.
- `DefaultPMMaxWarns = 3` (clamped `1..10`), `MaxPMMessageBytes = 1024`.
- `MaxPMPeerEntriesPerOwner = 1000` (bounded tracking table).
- `DefaultPMPeerTTL = 30 * 24 * time.Hour` (30 days for `pending` / `approved` expiry; `expires_at = 0` or future timestamp).
- Expired `pending` rows are pruned opportunistically inside bounded `Writer` transactions (`DELETE FROM pmpermit_peers WHERE owner_user_id = ? AND status = 'pending' AND expires_at > 0 AND expires_at <= ? LIMIT 64`) and rejected on read if expired.
- `RecordPMWarning(ctx, ownerID, peerID, maxWarns, nowUnix, ttl)`: atomic `Writer` transaction that checks `approved`/`blocked`, increments `warn_count`, transitions to `blocked` if `warn_count >= maxWarns`, and enforces `MaxPMPeerEntriesPerOwner`.

### 2.3 Notes (`notes`)
- `owner_user_id > 0` required.
- Key normalization: `strings.ToLower(strings.TrimSpace(name))`, must match `[a-z0-9_-]+`, `1 <= len(name) <= 64` (`MaxNoteNameBytes = 64`).
- `1 <= len(content) <= 4096` (`MaxNoteContentBytes = 4096`).
- `MaxNotesPerOwner = 100`.
- `MaxNotesTotalBytesPerOwner = 128 * 1024` (128 KiB across `name + content` per owner; updates to existing keys check against `name != ?`).
- `ListNotes(ctx, ownerID, limit, offset)`: bounded pagination (`limit <= 50`), returns metadata/names only (never loads all note bodies into memory).
