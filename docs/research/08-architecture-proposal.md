# D09 — Go Userbot Architecture Proposal

**Project:** ORVEX  
**Workstream:** R6 — Go Userbot Architecture Proposal  
**Deliverable ID:** D09  
**Master Specification:** [`research.md`](../../research.md)  
**Approved Inputs:** `D01`–`D08` (R0–R5)  
**Date:** `2026-12-01`  
**Status:** Complete (Pending Review)

> **Governance Note:** This document proposes ORVEX's pre-implementation Go architecture for project owner review. **Production implementation remains NOT AUTHORIZED** until `D09`–`D15` are explicitly approved.

---

## 1. Executive Summary

ORVEX is designed as a **lightweight, dependency-injected, bounded-resource Go userbot** built on `gotd/td` (`0cf3869d`, Layer 234). Rather than duplicating MTProto transport, RPC correlation, DC migration, update gap recovery, or chunked media transfer, ORVEX delegates those responsibilities to `gotd/td` via `telegram.Client` and focuses its own architecture on:

1. **Thin Substrate Adapters (`internal/tgadapter/`):** Atomic/durable/encrypted `session.Storage`, split persistent `peers.Storage` + bounded `peers.Cache`, method-scoped `FLOOD_WAIT` middleware, and a narrow client/responder boundary insulating plugins from raw `gotd` internals.
2. **Bounded Userbot Runtime (`internal/runtime/`):** Single-ownership update classification, a bounded per-chat/sharded worker dispatcher above `updates.Manager`, composable command/permission middleware, and `context.WithCancel` task tracking.
3. **Single-Source-of-Truth Plugin System (`internal/plugins/`):** Compile-time Go plugin registration (`Plugin` interface) backed by one `Registry` holding metadata (`CommandMeta`) and runtime enable/disable activation state.
4. **Scoped Persistence Contracts (`internal/store/`):** Separate ownership-scoped interfaces for session, peer identity, update state, and plugin/app state (sharing a concrete SQLite backend in MVP without forcing one universal `Store` interface).

---

## 2. Proposed Package & Dependency Architecture

```
cmd/orvex/                  # CLI entrypoint, config load, signal wiring (no business logic)
internal/
  config/                   # Typed configuration & validation
  tgadapter/                # Thin gotd/td integration: Client lifecycle, FLOOD_WAIT mw, Responder
  store/                    # Concrete SQLite backend + migrations
    sessionstore/           # Encrypted, atomic, fsynced session.Storage
    peerstore/              # Persistent peers.Storage (InputPeer hashes) + bounded peers.Cache
    updatestore/            # Persistent updates.StateStorage
    appstore/               # Typed plugin/runtime state repositories (sudo, afk, pmpermit, notes)
  runtime/                  # Update classifier, bounded dispatcher, Router, Middleware, TaskTracker
  plugins/                  # Single-source-of-truth Registry + Plugin interface + Responder helpers
    core/                   # Builtin MVP plugins (help, status/manage, sudo, ping, id, logs, cancel)
    userbot/                # MVP automation plugins (afk, pmpermit, notes)
  observability/            # Structured logger with secret/PII redaction & runtime log level
```

### Dependency Graph

```mermaid
flowchart TD
    CMD["cmd/orvex"] --> CFG["internal/config"]
    CMD --> OBS["internal/observability"]
    CMD --> STORE["internal/store"]
    CMD --> TGA["internal/tgadapter"]
    CMD --> RT["internal/runtime"]
    CMD --> PLG["internal/plugins"]

    TGA --> GOTD["gotd/td (telegram.Client, updates.Manager, peers.Manager, uploader/downloader)"]
    TGA --> STORE
    RT --> TGA
    RT --> STORE
    RT --> OBS
    PLG --> RT
    PLG --> STORE
    PLG --> OBS
```

---

## 3. Design Areas A–F

### Area A — Telegram Transport (`internal/tgadapter/`)

- **`gotd` Integration:** `telegram.Client` is the sole MTProto entry point (`mtproto.Conn` and `rpc.Engine` remain internal to `gotd`). `telegram/calls` (`pion/webrtc/v4`) is **not** imported in MVP, allowing Go dead-code elimination to exclude WebRTC code from the binary.
- **Client Lifecycle:** Managed by `tgadapter.Runner` wrapping `Client.Run(ctx, ...)`, `auth.Flow` (user phone/2FA SRP or QR), and graceful `context.Context` shutdown.
- **Session Management:** Custom `sessionstore` implementing `session.Storage` with temp-file (`0600`) + `fsync` + atomic rename inside a `0700` symlink-checked directory + versioned AES-256-GCM encryption at rest (see `D13` / `ADR-002`).
- **Update Delivery:** `gotd`'s `telegram/updates.Manager` owns `pts`/`qts`/`seq`/channel gap recovery (`sequenceBox`, `getDifference`, `HandleAffected`) with **`StopOnApplyError: true`** and **`BeforeRun: updates.BeforeRunDrop`** (overriding `gotd`'s `BeforeRunPass` and `StopOnApplyError: false` defaults). **Lifecycle & Bootstrap Invariant (`C1-Final4`):** `updatestore` atomically persists the **initial baseline** and **initialization marker** (`init_completed`) in a single SQLite transaction:
  - *Fresh installation* (no **initialization marker** and no **existing checkpoint**): `UpdatesGetState` establishes the **initial baseline** and persists it atomically with the **initialization marker** before ready (pre-baseline updates are not guaranteed to be replayed). Bootstrap failure leaves the marker unset and fails startup.
  - *Previously initialized installation* (**initialization marker** exists, but **existing checkpoint** is missing, corrupt, or invalid): **fails closed** (explicit not-ready/error state; never silently re-bootstraps as fresh).
  - *Valid **existing checkpoint***: `BeforeRunDrop` drops pre-`Run` updates and startup `getDifference` reconciles missed updates under `Forget: false`.
  - Class A checkpoint protection applies **only** after the **initial baseline** is durably persisted and `Manager.Run` enters its active loop. Handlers ignore negative `Pts`/`Qts`/`Seq` metadata for ordering/state advancement while **still processing update payloads** (`C1`). On handler apply failure, `Manager.Run` stops without advancing the checkpoint on `gotd`-guaranteed apply paths, and ORVEX restarts a new `Manager` (with `BeforeRunDrop` and `StopOnApplyError: true`) using **`Forget: false`** and idempotent handlers (noting `gotd`'s channel-difference caveat for unsequenced forwards to common state).
- **Peer Resolution:** `peers.Manager` wired to **persistent `peers.Storage`** (retaining `InputPeer` `access_hash` values per R1) and **bounded/evictable `peers.Cache`** (`D12` / `ADR-003`).
- **RPC Boundary & `FLOOD_WAIT`:** `gotd`'s `invokeDirect` handles `*_MIGRATE` and `rpc.Engine` handles correlation/retries. ORVEX adds a **thin, method-scoped `FLOOD_WAIT` `telegram.Middleware`** (not a second retry engine) keyed by TL `TypeID()`, updating cooldowns monotonically (`max(existing, now+wait)`), checking `overflowUntil` + `cooldowns[id]` pre-flight (sleeping up to `MaxFloodWaitSleep` / `ctx.Done()`, failing fast above it), purging expired entries at `maxMethods`, and—if all slots hold active cooldowns when a new `FLOOD_WAIT(d)` arrives—activating an atomic **`overflowUntil = max(overflowUntil, now+d)`** fail-closed state (never evicting active cooldowns and never letting unrecorded `FLOOD_WAIT` methods bypass protection; auto-recovers once `now >= overflowUntil`) (`ADR-004`). Already in-flight wire requests cannot be recalled.
- **Media Operations:** Delegated directly to `gotd`'s `uploader.Uploader` and `downloader.Downloader` with explicit concurrency limits (`WithThreads`, `Scheduler`) and ORVEX-owned temporary/retained-file cleanup.

### Area B — Runtime (`internal/runtime/`)

- **Update Classification & Bounded Dispatch:** Updates emitted by `updates.Manager` enter a non-blocking classifier before a **bounded sharded worker pool** (`N` workers, sharded by `chat_id` hash) with a **bounded per-shard queue** (`Q` items). To prevent silent loss of non-recoverable MTProto updates (`R6-C1`), updates are classified explicitly:
  - **Class A (Must-Not-Drop: commands, PM Permit/AFK triggers, state-changing updates) — Bounded Synchronous Acknowledgment (`C1-Final5`):** Enqueued into the shard queue (`hash(chat_id) % N`) and awaited synchronously under a bounded total **Class A acknowledgment deadline** (`ClassAAckDeadline`, covering queue admission/wait + worker scheduling + handler execution + completion acknowledgment). On deadline expiry, `Dispatcher.Handle` triggers **handler cancellation** via `context.Context` and returns an apply error to `updates.Manager` (`StopOnApplyError: true`). **Late completion** cannot reverse a reported timeout into success, and because `context.Context` cancellation cannot forcibly stop arbitrary Go code or undo committed external side effects, handlers must be idempotent (`ADR-005`).
  - **Class B (Coalescible Ephemeral: typing/upload status, read-receipts, view bursts) — Async Best-Effort:** Enqueued non-blockingly and coalesced/shed above a high-water mark (`75%` of `Q`) to preserve headroom for Class A.
  - **Class C (Ignored):** Filtered at the classifier before queueing (`ADR-005`).
- **Context Construction (`*runtime.Context`):** Per-invocation context carrying `context.Context`, parsed command/args/`Flags` (pure Go, adapted from Userge's `Message.flags`), `Responder` (`EditOrReply` / `AutoDelete` helper, no struct monkey-patching), and `Caller` identity.
- **Middleware Pipeline:** Composable `HandlerFunc` chain enforcing: (1) chat-disabled / `#noub` / scope gating (`private`/`group`/`channel`/`bot`), (2) owner vs. sudo user + `addscmd` command allowlist, and (3) `only_admins` / granular admin permissions backed by a **bounded** 10s TTL cache + `singleflight`.
- **Command Dispatch & Lifecycle:** Pure-Go prefix + command router (`CommandMeta` structured help + fuzzy `"Did you mean ...?"` suggestion).
- **Task Execution & Cancellation:** Long-running commands register a `context.WithCancel` entry in a bounded `TaskTracker` (`MaxActiveTasks`), abortable via `cancel` or graceful shutdown.

### Area C — Plugin System (`internal/plugins/`)

- **Single Source of Truth:** Static compile-time registration registers each `Plugin` once into `plugins.Registry` at startup (`Register(p Plugin)`). **`appstore` (SQLite) is the durable source of truth** for activation state (`Enabled bool`), while **`plugins.Registry` is the in-memory runtime representation** holding `CommandMeta` and synchronized activation state (updated atomically when `enable`/`disable` persists to `appstore`). There is **no** separate dynamic plugin loader, no runtime `pip`/`git` install, and no duplicate registry (`ADR-006`).
- **Plugin Error Isolation:** Each handler invocation runs inside a `recover()` + structured error boundary so a panicking or failing plugin logs/reports safely without crashing the client process.

### Area D — User Experience (`internal/plugins/` & `internal/runtime/`)

- **Command Syntax & Prefixes:** Configurable primary/sudo prefixes + CLI-style `-flag` parsing (`CommandContext.Flags`) adapted from Userge.
- **Help & Discoverability:** Auto-generated `help` from `CommandMeta` (syntax, flags, examples) combined with Ultroid-style fuzzy command suggestions.
- **Response Ergonomics:** `Responder.EditOrReply` and `AutoDelete(d time.Duration)` (replacing Ultroid's monkey-patched `eor`/`eod`).
- **Deferred to Post-MVP:** Companion bot inline menus (`asst` / `UsergeBot`), 24-locale i18n bundles, media/FFmpeg wrappers, full group moderation suites (`ADR-008`).

### Area E — Persistence (`internal/store/`)

- **Ownership-Scoped Interfaces:** Rather than one universal `Store` interface, ORVEX defines separate contracts matching each owner's semantics: `session.Storage` (`sessionstore`), `peers.Storage` (`peerstore`), `updates.StateStorage` (`updatestore`), and typed domain repositories (`appstore` for `sudo`, `afk`, `pmpermit`, `notes`, `plugin_state`).
- **Shared Concrete Backend (MVP):** All four contracts are backed by a single embedded SQLite database (`modernc.org/sqlite`) using **split writer (`SetMaxOpenConns(1)`) and read-only (`SetMaxOpenConns(4)`) WAL pools**, with per-connection PRAGMAs (`journal_mode=WAL`, `busy_timeout=5000`, `synchronous=NORMAL`, and `query_only=ON` on every `readDB` connection via DSN `_pragma=` / connector hook) and explicit migrations (`ADR-007`).

### Area F — Operations (`internal/observability/` & `cmd/orvex/`)

- **Logging & Redaction:** Structured `zap` / `gotd/log` logging with runtime level control (`setlvl`) and mandatory redaction of `AuthKey`, session blobs, phone numbers, and message text in default logs.
- **Diagnostics & Shutdown:** `ping`, `status`, `logs` commands; `SIGTERM`/`SIGINT` triggers top-level `ctx` cancellation -> `TaskTracker` drain -> `tgadapter.Runner` shutdown -> `store` close.
  - **Supersession Note:** The early high-level shutdown summary above is superseded by the authoritative Phase 3 and `PRB-A` shutdown contract (`docs/design/phase3-runtime-design.md` and `docs/design/production-runtime-design.md`): `Runner.StopUpdates` -> cancel `runCtx` & join `Runner.Run` -> `Dispatcher.Close` -> `TaskTracker.Close` -> SQLite `pools.Close` -> `logger.Sync`.

---

## 4. Architecture Diagrams

### 4.1 Runtime Lifecycle Diagram

```mermaid
stateDiagram-v2
    [*] --> Initializing: Load Config & Open Store
    Initializing --> Connecting: Start tgadapter.Runner (Client.Run)
    Connecting --> Authorizing: Session missing/invalid
    Authorizing --> Ready: Auth flow succeeds & session saved
    Connecting --> Ready: Session restored & Self() OK
    Ready --> Ready: updates.Manager -> Sharded Dispatcher -> Plugins
    Ready --> Reconnecting: Network Drop / Transport Error
    Ready --> RenewingPFS: PFS 75% TTL Renewal (ErrPFSReconnectRequired)
    Reconnecting --> Ready: Backoff & Reconnect OK
    RenewingPFS --> Ready: New Temp Key Bound OK
    Ready --> Draining: SIGTERM / SIGINT / shutdown
    Draining --> Stopped: Cancel tasks -> Stop Client -> Close Store
    Stopped --> [*]
```

### 4.2 Update Processing Diagram

```mermaid
flowchart LR
    TG["Telegram MTProto"] --> UM["gotd updates.Manager<br/>(pts/qts/seq/getDifference)"]
    UM -->|"Payload (ignore negative seq for ordering)"| CLF["ORVEX Update Classifier"]
    CLF -->|"hash(chat_id) % N"| SHARD["Bounded Shard Queue (cap Q)"]
    SHARD --> WRK["Shard Worker Goroutine"]
    WRK --> MW["Middleware Chain<br/>(Scope -> Sudo/scmd -> Admin TTL Cache)"]
    MW --> RTR["Command Router / Event Hooks"]
    RTR --> PLG["Plugin Handler + TaskTracker"]
```

### 4.3 Plugin Lifecycle Diagram

```mermaid
stateDiagram-v2
    [*] --> Registered: Compile-time Register(Plugin) in Registry
    Registered --> Enabled: Enabled in appstore (default or enable cmd)
    Registered --> Disabled: Disabled in appstore (disable cmd)
    Enabled --> Disabled: Runtime disable -> cancel plugin tasks
    Disabled --> Enabled: Runtime enable
    Enabled --> Stopping: Process shutdown (ctx.Done)
    Stopping --> [*]
```

### 4.4 Data Ownership Model

```mermaid
flowchart LR
    SS["sessionstore"] -->|owns| SD["AuthKey, DCs, Salt, ServerTimeOffset"]
    PS["peerstore.Storage"] -->|owns| PD["Persistent Peer ID + AccessHash (InputPeer)"]
    PC["peerstore.Cache"] -->|owns| PCE["Bounded LRU/TTL Full Entity Cache"]
    US["updatestore"] -->|owns| UD["pts, qts, seq, channel pts"]
    AS["appstore"] -->|owns| AD["Sudo users/cmds, Plugin states, AFK, PM Permit, Notes"]
```

---

## 5. Known Trade-Offs & Deferred Items

- **No Dynamic Go Plugins:** Compile-time registration trades hot-loading third-party binaries for binary safety, zero runtime `pip`/`git` hazards, and full testability.
- **Post-MVP Scope (`D07` Candidates Deferred):** Companion bot inline menus, multi-language i18n, FFmpeg/yt-dlp media tools, moderation suites, and `telegram/calls` remain outside MVP.
