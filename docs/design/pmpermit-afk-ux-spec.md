# ORVEX — Functional Behavior Specification: PMPermit & AFK UX Improvements

**Type:** Functional Behavior Specification (Design Only — No Code Changes Authorized)  
**Baseline:** `ca95af0c9c06a899d7c54f0d7a0d7c3875437e07`  
**Scope:** Improvements A (PMPermit auto-approve), B (PMPermit local suppression semantics & private-only scope), and C (AFK silent auto-clear & optional return notification). Improvement D (Telegram-level `.blockuser`/`.unblockuser`) is explicitly **out of scope**.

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
- Persist-first and idempotent across update replays.
- Configurable via `.pmpermit autoapprove on|off` (default `on`); manual `.pmpermit approve` / `.a` remains supported.

### 2.2 Private-Only Scope (Improvement B)

- PMPermit checks peer type (`w.Peer.Kind == runtime.PeerUser && w.Peer.ID != selfID`) in one explicit gate before reading/mutating PMPermit peer state.
- `PeerChat`, `PeerChannel`, and Saved Messages (`peer.ID == selfID`) are never gated or warned by PMPermit.

### 2.3 Local Suppression vs. Telegram Block (Improvement B)

Lifecycle states:
- `UNAPPROVED` → incoming PM → `WARNING` (up to `max_warns`) → exceeding `max_warns` → `LOCALLY SUPPRESSED` (`suppressed`).
- `suppressed` stops further warning replies, command execution, and AFK replies from that peer locally and persists across restarts.
- `suppressed` **never** calls Telegram `contacts.block`; the peer can still send Telegram messages to the account.
- Status/help text must explicitly state **local suppression** (`suppressed`), while `.pmpermit block` may remain as a compatibility alias with clear local-suppression output.
- `.pmpermit reset <user>` deletes/resets the peer's local state back to `UNAPPROVED` (never silently approving).

---

## 3. AFK Specification (Improvement C)

- **Activation:** `.afk [reason]`.
- **Silent auto-clear (default):** Normal outgoing owner messages in `PeerUser`, `PeerChat`, or `PeerChannel` clear AFK silently without sending `"I'm back"` spam.
- **Not cleared by:** Incoming messages, other users' messages, message edits, or internal ORVEX events.
- **Explicit disable:** `.afk --off` clears AFK and sends confirmation (`"AFK disabled."`) to the owner.
- **Optional return notification (`.afk notify on|off`, default `off`):**
  - At most **one** notification per active → inactive AFK transition.
  - Never broadcasts to all chats, never fires on every outgoing message, never spawns background tasks/queues, and never fires when AFK was already inactive.
  - Kept decoupled from `AFKController.OnOwnerActivity` state mutation.

---

## 4. Processing Priority Order

### 4.1 Outgoing Owner Message
```
Incoming Telegram update
  -> Is outgoing owner new message?
     +-- No  -> Continue incoming pipeline
     +-- Yes -> Extract destination peer
                -> Is PeerUser and peer.ID != selfID?
                   +-- Yes & PMPermit enabled & auto-approve enabled
                         -> Persist peer approval + clear suppression/warnings
                -> Process owner activity / AFK clear (and optional single return notify)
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
                           +-- Yes -> Is locally suppressed?
                                      +-- Yes -> Suppress locally (no warning, no commands/AFK)
                                      +-- No  -> Warning budget available?
                                                 +-- Yes -> Persist & send warning (LastWarnSent replay guard)
                                                 +-- No  -> Persist local suppression
```

---

## 5. Persistence, Reliability & Architectural Constraints

- **Persistence & replay:** Persist-first for auto-approve; preserve `LastWarnSent` replay-idempotency boundary (not claiming universal exactly-once across crash/DB failure after RPC); fail closed on storage errors for PMPermit access decisions; use canonical numeric peer IDs (never usernames/display names).
- **No new subsystems:** Reuse existing `appstore`, `AFKController`, `PMPermitController`, `ClassAHandler`, `Registry`, and `TGResponder`. No second runtime, registry, scheduler, retry engine, background notification goroutine, or unbounded in-memory peer map.
- **Storage schema:** Reuse `appstore` models where possible (e.g., `plugin_config` or additive migration only if strictly required and separately approved).
- **Phased implementation order (pending approval):**
  1. **Phase 1 (PMPermit):** Improvements A + B (`autoapprove`, `suppressed` UX/semantics, `.pmpermit list` / `.pmpermit reset <user>`, private-only & replay tests).
  2. **Phase 2 (AFK):** Improvement C (silent auto-clear invariants + optional `.afk notify on|off`).
  3. **Out of scope:** Improvement D (`.blockuser`/`.unblockuser` Telegram RPCs).

---

## 6. Acceptance Criteria (Pre-Implementation Gate)

1. Outgoing owner `PeerUser` message (non-self, non-edit, non-service) with PMPermit & `autoapprove` enabled persists approval, resets `warn_count` and suppression, and allows subsequent incoming PMs from that peer without warnings.
2. Outgoing owner messages in `PeerChat`, `PeerChannel`, Saved Messages, or when `autoapprove off` / PMPermit disabled do **not** auto-approve peers.
3. `.pmpermit status`, `.pmpermit list`, `.pmpermit reset <user>`, and suppression outputs clearly distinguish local suppression (`suppressed`) from Telegram account blocking.
4. `PeerChat` and `PeerChannel` messages never enter PMPermit state or warning logic.
5. AFK auto-clear remains silent by default on normal outgoing owner messages (and does not trigger on edits or incoming messages); if `.afk notify on` is enabled, at most one notification is emitted per active → inactive transition with zero background goroutines.
6. All existing `LastWarnSent` replay-idempotency, fail-closed storage, and race tests continue passing.
