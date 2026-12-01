# D14 — Architecture Decision Records (ADRs)

**Project:** ORVEX  
**Workstream:** R6 — Go Userbot Architecture Proposal  
**Deliverable ID:** D14  
**Master Specification:** [`research.md`](../../research.md)  
**Date:** `2026-12-01`  
**Status:** Complete (Pending Review)

---

## ADR-001 — Adopt `gotd/td` via `telegram.Client` as Sole MTProto Substrate

- **Status:** Proposed (Pending R6 Approval)
- **Context:** ORVEX needs MTProto 2.0, PFS, DC migration, `pts`/`qts`/`seq` gap recovery, and chunked media transfer without building custom protocol engines.
- **Decision:** Adopt `gotd/td` (`0cf3869d`, Layer 234, MIT) via `telegram.Client` as the high-level entry point, delegating `mtproto.Conn`, `rpc.Engine`, `updates.Manager`, `peers.Manager`, `uploader`, and `downloader` to `gotd`.
- **Alternatives:** Custom Go MTProto implementation (prohibitive cost/risk); CGO bridge to TDLib (heavy C++ build/runtime overhead).
- **Evidence:** `D02` (R1), `D06` (R4), `D08` (R5).
- **Trade-offs & Consequences:** Requires Go `1.26.0` and carries `pion/webrtc/v4` in `go.mod` (excluded from binary when `telegram/calls` is not imported). Eliminates duplicate runtime/RPC/downloader engines.

---

## ADR-002 — Atomic, Durable, Permission-Enforced, Encrypted `session.Storage`

- **Status:** Proposed (Pending R6 Approval)
- **Context:** `gotd`'s `session.FileStorage` writes plaintext JSON via non-atomic `os.WriteFile(f.Path, data, 0600)` (where `0600` only applies on creation).
- **Decision:** Implement `sessionstore` satisfying `session.Storage` with versioned AES-256-GCM (`Version || KeyID || 12B Nonce || Ciphertext+Tag`), `O_EXCL` same-dir temp file + `f.Sync()`, symlink (`os.Lstat`) check, `0700` directory vs. `0600` file permissions, atomic `os.Rename`, and parent-dir `Sync()`.
- **Alternatives:** Use `session.FileStorage` directly (unsafe plaintext + partial-write risk).
- **Evidence:** `D06` §8 & §16, `D08` §6.2 & §8, `D13` §1.
- **Trade-offs & Consequences:** Requires `0600` keyfile/key provisioning and key-rotation support (`ORVEX_SESSION_PREV_KEY_FILE`); prevents partial-read corruption, symlink writes, and plaintext key exposure at rest.

---

## ADR-003 — Separate Persistent `peers.Storage` from Bounded `peers.Cache`

- **Status:** Proposed (Pending R6 Approval)
- **Context:** `gotd`'s default `InmemoryStorage` and `InmemoryCache` are unbounded maps. Evicting `InputPeer` `access_hash` values breaks R1 `InputPeer` construction.
- **Decision:** Keep `peers.Storage` persistent in SQLite (never arbitrarily LRU-evicted) and `peers.Cache` as a bounded LRU/TTL in-memory cache.
- **Alternatives:** Single LRU cache for both (risks losing required `access_hash` values).
- **Evidence:** `D02` (R1), `D06` §12, `D08` §7.
- **Trade-offs & Consequences:** Predictable RAM usage while preserving `InputPeer` resolvability across restarts.

---

## ADR-004 — Method-Scoped `FLOOD_WAIT` Policy Middleware (No Second Retry Engine)

- **Status:** Proposed (Pending R6 Approval)
- **Context:** `gotd` does not auto-sleep on `FLOOD_WAIT` for general RPCs (`AsFloodWait` documents per-method wait); Ultroid's client-disconnect approach freezes the entire bot.
- **Decision:** Implement a thin `telegram.Middleware` (`FloodWaitMW`) keyed by TL `TypeID()`. Pre-flight checks `overflowUntil` and `cooldowns[id]` under lock (sleeping up to `MaxFloodWaitSleep` or `ctx.Done()`, failing fast above it). On `FLOOD_WAIT(d)`, purges expired entries first; if `id` exists or `len < maxMethods`, updates `cooldowns[id] = max(existing, now+d)`. If `cooldowns` is full of active entries (including concurrent race completions), **never evicts active cooldowns**—instead atomically activates `overflowUntil = max(overflowUntil, now+d)`, holding/failing-fast new requests until `now >= overflowUntil` and auto-recovering on expiry.
- **Alternatives:** Global cooldown across all RPCs (unnecessarily stalls unrelated methods); earliest-expiry eviction of active cooldowns (violates cooldown compliance); dropping unrecorded `FLOOD_WAIT` registration on race (allows unprotected retries); second retry engine (duplicates `rpc.Engine`).
- **Evidence:** `D02`, `D04`, `D06` §10, `D08` §7, `D12` §2.
- **Trade-offs & Consequences:** Concurrent calls (including multi-method races at capacity) cannot bypass `FLOOD_WAIT`; capacity exhaustion auto-recovers once `overflowUntil` expires; already in-flight wire requests cannot be recalled.

---

## ADR-005 — Bounded Sharded Update Dispatcher Above `updates.Manager`

- **Status:** Proposed (Pending R6 Approval)
- **Context:** `updates.Manager` handles gap recovery (`pts`/`qts`/`seq`) and warns that diff results may emit negative sequence values. Unbounded per-chat goroutines risk memory/goroutine exhaustion.
- **Decision:** Place a fixed-size sharded worker pool (`N` workers, sharded by `hash(chat_id) % N`, bounded queue `Q` per shard) above `updates.Manager` configured with **`BeforeRun: updates.BeforeRunDrop`** and **`StopOnApplyError: true`**.
  - **Initial Bootstrap Distinction (`C1-Final4`):** `updatestore` commits the **initial baseline** and **initialization marker** (`init_completed`) in one atomic SQLite transaction (`writeDB`). On a **fresh installation** (no **initialization marker**, no **existing checkpoint**), `UpdatesGetState` sets the **initial baseline** (pre-baseline updates are not guaranteed to be replayed; bootstrap failure leaves the marker unset and fails startup). On a **previously initialized installation** (**initialization marker** present) with a missing/corrupt/invalid checkpoint, ORVEX **fails closed** (never silently re-bootstrapping as fresh). With a valid **existing checkpoint**, `BeforeRunDrop` + startup `getDifference` (`Forget: false`) reconciles missed updates. Class A checkpoint protection begins **only** after the **initial baseline** is persisted and `Manager.Run` enters its active loop (`BeforeRunDrop` stays active across `Forget: false` restarts).
  - **Bounded Synchronous Class A Acknowledgment (`C1-Final5`):** Class B (coalescible ephemeral) is async and sheds above `75%` `Q` (never blocking). Class A (must-not-drop) uses synchronous acknowledgment under a bounded total **`ClassAAckDeadline`** covering queue admission/wait + worker scheduling + handler execution + completion acknowledgment. Deadline expiry triggers **handler cancellation** (`context.Context`) and returns an apply error to `updates.Manager` (`StopOnApplyError: true`), stopping `Manager.Run` without advancing the checkpoint on `gotd`-guaranteed apply paths; **late completion** cannot reverse a reported timeout into success. Cancellation requested, handler stopped, external side effect completed, and acknowledgment delivered are distinct states; because `context.Context` cancellation cannot forcibly stop arbitrary Go code or undo committed side effects, handlers **must be idempotent** and prevent duplicate side effects at the domain level (no second TaskEngine, retry engine, or durable inbox; restart with `Forget: false`; noting `gotd`'s channel-difference caveat). Ignore negative `Pts`/`Qts`/`Seq` metadata for ordering while always processing update payloads.
- **Alternatives:** Unbounded goroutine-per-update (no per-chat order, unbounded goroutines); single global worker (blocks all chats on one slow handler); `BeforeRunPass` default (executes handlers without checkpoint/sequencing protection); `BeforeRunBuffer` (drops batches over `BeforeRunBufferSize=100` and falls back to `BeforeRunPass` when state is fetched from server); async enqueue-only ack without durable inbox (loses queued Class A updates on crash after checkpoint advances); `StopOnApplyError: false` (skips failed applies).
- **Evidence:** `D06` §11 (`telegram/updates/config.go:28-49`, `telegram/updates/before_run.go:6-28`), `D08` §4.1 & §7, `D12` §2.
- **Trade-offs & Consequences:** Preserves per-chat ordering and cross-chat concurrency across `N` shards with bounded memory, zero durable-inbox complexity, and end-to-end Class A checkpoint protection across startup and restarts.

---

## ADR-006 — Single-Source-of-Truth Compile-Time Plugin Registration & Registry

- **Status:** Proposed (Pending R6 Approval)
- **Context:** Runtime `pip install` (Ultroid) and runtime `git` cloning (Userge) violate Go binary safety and testability.
- **Decision:** Register plugins statically at compile time into `plugins.Registry` (runtime representation holding `CommandMeta` and cached activation state), while **`appstore` (SQLite) is the durable source of truth** for `Enabled` state (`R6-C7`).
- **Alternatives:** Go `plugin` `.so` dynamic loading (fragile ABI/OS coupling); dual static + dynamic registries (duplication).
- **Evidence:** `D04`, `D05`, `D08` §6.1 & §9.
- **Trade-offs & Consequences:** Adding new plugins requires recompiling the Go binary, yielding deterministic builds, zero supply-chain surprises, and full unit testability.

---

## ADR-007 — Ownership-Scoped Persistence Contracts on Embedded SQLite (`modernc.org/sqlite`)

- **Status:** Proposed (Pending R6 Approval)
- **Context:** A shared persistence backend should not force one universal `Store` god-interface across session, peer, update, and app domains.
- **Decision:** Use embedded SQLite (`modernc.org/sqlite`, `CGO_ENABLED=0`) with **split writer (`SetMaxOpenConns(1)`) and read-only (`SetMaxOpenConns(4)`) WAL pools**, configuring per-connection PRAGMAs via DSN `_pragma=` / connector initialization hook (`journal_mode=WAL`, `busy_timeout=5000`, `synchronous=NORMAL`, plus `query_only=ON` on every `readDB` connection—never a single `readDB.Exec`) and `wal_checkpoint` policy (`D12`), while keeping separate ownership-scoped interfaces (`session.Storage`, `peers.Storage`, `updates.StateStorage`, `appstore`).
- **Alternatives:** One universal `Store` interface (high coupling); MongoDB/Redis required for MVP (unnecessary external infra).
- **Evidence:** `D04`, `D05`, `D08` §6.1 & §11.
- **Trade-offs & Consequences:** Zero external database setup for MVP; individual domain contracts can migrate to Postgres/other backends later if needed.

---

## ADR-008 — MVP UX Scope & Deferral of Companion Bot / WebRTC / Media Suites

- **Status:** Proposed (Pending R6 Approval)
- **Context:** R3 (`D07`) identified high-value core UX (`EditOrReply`/`AutoDelete`, CLI-style flags, structured `help` + fuzzy match, `addsudo`+`addscmd`, `cancel`, `afk`, `pmpermit`, `notes`) alongside heavy Post-MVP features.
- **Decision:** Include core governance, `EditOrReply`/`AutoDelete` on `*runtime.Context` (no monkey-patching), `CommandContext.Flags`, `help`, `status`, `sudo`, `ping`, `id`, `logs`, `cancel`, `afk`, `pmpermit`, and `notes` in MVP; defer companion bot inline menus, i18n, FFmpeg/media tools, moderation suites, and `telegram/calls` to Post-MVP.
- **Alternatives:** Port all 84 Ultroid plugins in MVP (bloats scope and delays core stability).
- **Evidence:** `D07`, `D08` §9.
- **Trade-offs & Consequences:** Delivers a clean, testable, daily-usable Go userbot first without premature complexity.
