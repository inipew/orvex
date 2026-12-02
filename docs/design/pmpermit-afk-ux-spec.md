# ORVEX — Functional Behavior Specification: PMPermit & AFK UX Improvements

**Type:** Functional Behavior Specification (Design Only — No Code Changes Authorized)  
**Baseline:** `ca95af0c9c06a899d7c54f0d7a0d7c3875437e07`  
**Scope:** Improvements A (PMPermit auto-approve), B (PMPermit local suppression semantics & private-only scope), and C (AFK silent auto-clear & optional return notification). Improvement D (Telegram-level `.blockuser`/`.unblockuser`) is explicitly **out of scope**. This document is design-only; it does not authorize implementation or close PRB-E.

---

## 1. Recommended Defaults & Policy Matrix

| Feature | Behavior | Default |
| --- | --- | --- |
| PMPermit auto-approve | Outgoing private message from owner to a valid non-self `PeerUser` auto-approves that peer | **On** |
| PMPermit group/channel scope | Not applicable; private `PeerUser` chats only | Not configurable |
| AFK auto-clear | Normal outgoing owner message clears AFK silently | **On** |
| AFK return notification | Optional single notification when AFK transitions active → inactive | **Off** |
| PMPermit suppression | Local suppression (`suppressed`) stops warnings & commands/AFK locally; does not call Telegram block | Always local |
| Telegram block | Separate explicit feature with confirmation (out of scope) | Not automatic |

---

## 2. PMPermit Specification

### 2.1 Auto-Approve on Outgoing Owner Message (Improvement A)

Auto-approve triggers **only** when ALL of the following hold:
1. The update is an **outgoing** message authored by the owner account (`msg.Out == true`, `senderID == selfID`).
2. Destination peer is `PeerUser` with a valid positive `ID`.
3. Destination is **not** Saved Messages / self-chat (`peer.ID != selfID`).
4. PMPermit is enabled (`enabled == true`) and `autoapprove` is enabled (`true`, default).
5. The update is a new normal message (not a service message, message edit, incoming message, or internal ORVEX event).

Auto-approve MUST NOT trigger on:
- Owner messages in `PeerChat` or `PeerChannel`.
- Incoming messages or message edits (`UpdateEditMessage`, `UpdateEditChannelMessage`).
- Failed send RPCs (must be driven by Telegram outgoing message updates, not pre-send RPC attempts).

**Effects:**
- Persist peer status as `approved`, reset `warn_count = 0`, clear local suppression, and do not send an extra notification to the peer.
- Persist-first and idempotent across update replays. If the approval write fails, propagate the storage error through the Class A update path; do not acknowledge/advance the update as if approval succeeded, so the same update can be replayed safely.
- Configurable via `.pmpermit autoapprove on|off` (default `on`); manual `.pmpermit approve` / `.a` remains supported.
- Auto-approval is an application-level approval only. It does not create Telegram contacts, change Telegram privacy settings, or send a notification.
- Replayed outgoing updates must be idempotent: an already-approved peer remains approved, counters stay reset, and no additional RPC is sent.
- Apply the existing `MaxPMPeerEntriesPerOwner = 1000` bound and the existing approved-row TTL. Never evict another peer or a locally suppressed peer to make room. If the cap prevents persistence, do not claim approval; return/log a sanitized operational error and let the normal incoming PMPermit policy remain authoritative.

**Persistence compatibility:** The approved Phase 3 schema currently has `pmpermit_peers.status` values `pending`, `approved`, and `blocked`; `blocked` is the existing persisted representation of local suppression. Keep that stored value for compatibility and map it to the user-facing term `suppressed`. Do not rename the stored enum or rewrite existing rows in this UX change. The current `pmpermit_config` schema has no `autoapprove` field, so a durable `.pmpermit autoapprove on|off` setting requires an additive migration owned exclusively by `internal/store/migrations` (prefer an `autoapprove INTEGER NOT NULL DEFAULT 1 CHECK (autoapprove IN (0,1))` column on `pmpermit_config`). The implementation plan must identify the migration version and test existing-row/default behavior before code is authorized.

### 2.2 Private-Only Scope (Improvement B)

- PMPermit checks peer type (`w.Peer.Kind == runtime.PeerUser && w.Peer.ID != selfID`) in one explicit gate before reading/mutating PMPermit peer state.
- `PeerChat`, `PeerChannel`, and Saved Messages (`peer.ID == selfID`) are never gated or warned by PMPermit.

### 2.3 Local Suppression vs. Telegram Block (Improvement B)

Lifecycle states:
- `UNAPPROVED` → incoming PM → `WARNING` (up to `max_warns`) → exceeding `max_warns` → `LOCALLY SUPPRESSED` (`suppressed`).
- `suppressed` stops further warning replies, command execution, and AFK replies from that peer locally and persists across restarts.
- `suppressed` **never** calls Telegram `contacts.block`; the peer can still send Telegram messages to the account. In persistence this remains the legacy `blocked` status; all user-facing status/help/output must call it `suppressed` or `local suppression`.
- `.pmpermit block` may remain only as a compatibility alias if it already exists; it must clearly report local suppression and must never imply a Telegram block. Do not add a new Telegram block operation under this command.
- `.pmpermit reset <user>` sets an existing peer deterministically back to `pending`, resets `warn_count`, `last_warn_msg_id`, and `last_warn_sent`, and refreshes the pending TTL; it never silently approves or deletes unrelated state. Resetting an unknown peer is a harmless no-op with an explicit result.
- `.pmpermit list` is bounded/paginated (maximum 50 rows per response), displays canonical numeric peer IDs and local status only, and does not dump access hashes or unbounded peer data. Resolve a command's `<user>` argument to a canonical `PeerUser` ID before persistence; reject self-chat, non-user peers, unresolved/ambiguous identities, and invalid IDs. Usernames may be resolver input only, never a persistence key.

---

## 3. AFK Specification (Improvement C)

- **Activation:** `.afk [reason]`.
- **Silent auto-clear (default):** Normal outgoing owner messages in `PeerUser`, `PeerChat`, or `PeerChannel` clear AFK silently without sending `"I'm back"` spam.
- **Not cleared by:** Incoming messages, other users' messages, message edits, or internal ORVEX events.
- **Explicit disable:** `.afk --off` clears AFK and sends confirmation (`"AFK disabled."`) to the owner.
- **Optional return notification (`.afk notify on|off`, default `off`):**
  - On the single outgoing owner message that atomically changes AFK from active to inactive, make at most one best-effort notification attempt in that same destination chat (`PeerUser` or `PeerChat`). Do not send a notification for `PeerChannel` posts; those still clear AFK silently. Do not send a notification to every chat or to peers from prior conversations.
  - At most one attempt per active → inactive transition. Persist the AFK clear before attempting the notification. A failed send is logged safely, does not restore AFK, and is not retried; a crash after clearing but before sending may result in no notification. This is deliberately at-most-once attempt semantics, not exactly-once delivery.
  - Never fires on every outgoing message, never spawns background tasks/queues, and never fires when AFK was already inactive.
  - Keep notification delivery decoupled from `AFKController.OnOwnerActivity` state mutation; the controller must expose whether this call actually performed the active → inactive transition so duplicate/replayed updates cannot emit another attempt.

**Persistence compatibility:** The current `afk_state` schema has no return-notification preference. A durable `.afk notify on|off` setting requires an additive migration owned by `internal/store/migrations` (prefer `notify_on_return INTEGER NOT NULL DEFAULT 0 CHECK (notify_on_return IN (0,1))` on `afk_state`, with an inactive row permitted to hold preferences). The implementation must preserve the preference when AFK is cleared and verify the default for existing rows.

---

## 4. Processing Priority Order

### 4.1 Outgoing Owner Message
```
Telegram update
  -> Is outgoing owner new message?
     +-- No  -> Continue incoming pipeline
     +-- Yes -> Extract destination peer
                -> Is PeerUser and peer.ID != selfID?
                   +-- Yes & PMPermit enabled & auto-approve enabled
                         -> Persist peer approval + clear suppression/warnings
                -> Process owner activity / AFK clear
                   -> If this call changed AFK active → inactive and notify is on:
                      make one best-effort notification attempt in same PeerUser/PeerChat
                      (never for PeerChannel; no retry)
```

### 4.2 Incoming Message
```
Incoming Telegram update
  -> Normalize sender and peer
  -> Is private PeerUser (and not self-chat)?
     +-- No  -> Skip PMPermit -> Continue command / AFK pipeline
     +-- Yes -> Is owner / sudo / approved?
                +-- Yes -> Continue normal pipeline
                +-- No  -> Is PMPermit enabled?
                           +-- No  -> Continue normal pipeline
                           +-- Yes -> Is locally suppressed (persisted status `blocked`)?
                                      +-- Yes -> Suppress locally (no warning, no commands/AFK)
                                      +-- No  -> Has this distinct message exhausted the warning budget?
                                                 +-- No  -> Record warning attempt & send warning
                                                 |         (LastWarnSent replay guard)
                                                 +-- Yes -> Persist local suppression

Warning-count/replay contract: preserve the existing Phase 3 rule exactly — at most `max_warns` warning slots are reserved for distinct unapproved incoming messages; the next distinct message transitions the peer to local suppression. `LastWarnSent` records whether the warning RPC completed successfully; a reserved slot is not proof of delivery. If the warning RPC or `MarkPMWarningSent` persistence fails, propagate the error through the Class A update path so the failing update is not acknowledged/advanced and no later update passes it. On restart/replay, the same message ID must reuse its reserved slot; if `LastWarnSent` is false, retry that warning RPC, and if true, suppress the duplicate RPC. Preserve the documented at-least-once RPC bias: if Telegram accepted the warning but persisting `LastWarnSent` failed, replay can duplicate the warning. Do not claim universal exactly-once delivery.
```

---

## 5. Persistence, Reliability & Architectural Constraints

- **Persistence & replay:** Persist-first for auto-approve; preserve `LastWarnSent` replay-idempotency boundary (not claiming universal exactly-once across crash/DB failure after RPC); fail closed on storage errors for PMPermit access decisions; use canonical numeric peer IDs (never usernames/display names).
- **No new subsystems:** Reuse existing `appstore`, `AFKController`, `PMPermitController`, `ClassAHandler`, `Registry`, and `TGResponder`. No second runtime, registry, scheduler, retry engine, background notification goroutine, or unbounded in-memory peer map.
- **Storage schema:** Reuse the existing typed `appstore` repositories and peer records. The two durable preferences introduced here (`pmpermit_config.autoapprove`, `afk_state.notify_on_return`) are not present in the current approved schema and therefore require additive migrations in `internal/store/migrations`; no plugin or runtime may issue DDL. These schema changes must be listed in the implementation plan and approved before implementation. Preserve the existing `pmpermit_peers.status='blocked'` storage value while presenting it as local `suppressed` in UX.
- **Phased implementation order (pending approval):**
  1. **Phase 1 (PMPermit):** Improvements A + B (`autoapprove`, `suppressed` UX/semantics, `.pmpermit list` / `.pmpermit reset <user>`, private-only & replay tests).
  2. **Phase 2 (AFK):** Improvement C (silent auto-clear invariants + optional `.afk notify on|off`).
  3. **Out of scope:** Improvement D (`.blockuser`/`.unblockuser` Telegram RPCs).

---

## 6. Acceptance Criteria (Pre-Implementation Gate)

1. Outgoing owner `PeerUser` message (non-self, non-edit, non-service) with PMPermit & `autoapprove` enabled persists approval, resets `warn_count` and suppression, and allows subsequent incoming PMs from that peer without warnings.
2. Outgoing owner messages in `PeerChat`, `PeerChannel`, Saved Messages, or when `autoapprove off` / PMPermit disabled do **not** auto-approve peers; the 1000-peer cap is enforced without eviction or false success.
3. `.pmpermit status`, bounded `.pmpermit list`, `.pmpermit reset <user>`, and suppression outputs clearly distinguish local suppression (`suppressed`) from Telegram account blocking; legacy stored `blocked` rows remain compatible and are never sent to Telegram block RPC.
4. `PeerChat` and `PeerChannel` messages never enter PMPermit state or warning logic.
5. AFK auto-clear remains silent by default on normal outgoing owner messages (and does not trigger on edits or incoming messages); if `.afk notify on` is enabled, there is at most one best-effort attempt in the triggering `PeerUser`/`PeerChat` (none for `PeerChannel`) per active → inactive transition, with no retry or background goroutine. Send failure never restores AFK.
6. All existing `LastWarnSent` replay-idempotency, fail-closed storage, and race tests continue passing, including RPC failure/replay, marker-persistence failure, and duplicate suppression after a persisted sent marker.
