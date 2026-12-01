# ORVEX Phase 2 — Runtime Design Specification (`P2-DESIGN-REV-3`)

> **REV-4 clarification:** Bootstrap serialization, Class B's enforceable MVP boundary, the P2-D/P2-E `TaskTracker` dependency, and Runner readiness ownership are clarified below. No R0–R6 or Phase 1 architecture decision is superseded.


- **Status:** PROPOSED FOR INDEPENDENT REVIEW (Design Gate)
- **Phase:** 2 — Runtime Core, Update Dispatcher, Bootstrap, Command & Plugin Substrate
- **Repository:** `https://github.com/inipew/orvex`
- **Branch:** `main`
- **Phase 1 Baseline Commit:** `e91718899fdd13155283268687f41979036c7a54`
- **`gotd/td` Baseline Commit:** `0cf3869d40b1c085750c12d470c14c80eb664cb3`
- **Architecture Baseline:** Approved R0–R6 (`D01`–`D15`), Master Specification `research.md`

---

## 1. Scope and Non-Goals

### 1.1 Scope
This document specifies the Phase 2 runtime design for ORVEX prior to production implementation:
1. `tgadapter.Runner` lifecycle ownership and `updates.Manager` replacement/publication.
2. Separation of `ManagerInitialized` vs `DispatcherAccepting` readiness states.
3. Fail-closed bootstrap inspection, atomic baseline commit, and `gotd` `loadState` bypass prevention.
4. Sharded `Dispatcher` architecture, typed peer routing, and `tg.UpdatesClass` batch/envelope classification.
5. Atomic Class A / Class B admission, bounded per-shard queues, and shed-only backpressure.
6. Explicit Class A acknowledgment timeline, delivery guarantees, and pre-execution expiration guards.
7. Cooperative, bounded worker-pool shutdown semantics.
8. Minimal runtime contracts for `CommandContext`, `Responder`, `Middleware`, `AdminCache`, `TaskTracker`, and `plugins.Registry` + `appstore`.
9. Deterministic verification matrix and Phase 2 acceptance gates.

### 1.2 Non-Goals
- Reopening or altering R0–R6 decisions (`D01`–`D15`) or `research.md`.
- Modifying Phase 1 storage/session invariants except where explicitly extended via additive migrations (`migrations.Phase2()`).
- Implementing Class B coalescing/deduplication in MVP (shed-only in Phase 2).
- Implementing user-facing plugins (Phase 3), multi-account orchestration, or distributed state.
- Claiming unconditional goroutine termination for non-cooperative user handlers that ignore `context.Context`.

---

## 2. Baseline & Architectural Invariants

Phase 2 builds directly on the verified Phase 1 baseline (`e91718899fdd13155283268687f41979036c7a54`) and `gotd/td` (`0cf3869d40b1c085750c12d470c14c80eb664cb3`):

1. **Approved R6 Decisions (`D01`–`D15`) Remain Authoritative:**
   - Single-binary Go `>=1.26.0` modular monolith.
   - `gotd/td` remains the MTProto transport, session, peer, and update-sequencing substrate (`updates.Manager` with `BeforeRunDrop` and `StopOnApplyError: true`).
   - SQLite WAL dual-pool (`sqlite.Pools` with `Writer` and `Reader`) is the sole durable local persistence store.
   - Central ordered migrations (`internal/store/migrations`) own all schema evolution; runtime constructors never execute DDL.
   - Structured logging with fail-closed secret redaction (`internal/observability`).
2. **Verified `gotd/td` `updates.Manager.Run` Sequence (`telegram/updates/manager.go`):**
   1. `loadState(ctx, api, userID, opt.Forget)` — if `Forget == false` and local `StateStorage.GetState` returns `found == false`, `gotd` silently calls remote `UpdatesGetState` to initialize state.
   2. `m.state = newState(...)` — internal state machine is constructed and installed.
   3. `opt.OnStart(ctx)` — invoked **before** `m.started = true` and **before** `state.Run(ctx)`.
   4. `m.started = true`.
   5. `state.Run(ctx)` — runs startup `getDifference` (`getDifferenceLogger(ctx, "startup")`) **before** entering the main `select` loop; startup `getDifference` invokes the configured `UpdateHandler` synchronously while `Run` is active.
3. **Phase 1 Components Reused Without Redefinition:**
   - `sessionstore.FileStore` (AES-256-GCM, symlink checks, `0700`/`0600`).
   - `peerstore.SQLiteStorage` + bounded `peerstore.Cache` (`peers.Manager`).
   - `updatestore.SQLiteStorage` (`update_state`, `update_channel_pts`).
   - `tgadapter.FloodWaitMW` and `tgadapter.Runner`.

---

## 3. `Runner` & `updates.Manager` Lifecycle Ownership (Revision A)

### 3.1 Problem Solved
In Phase 1 (`internal/tgadapter/runner.go`), `NewRunner` binds a local `updMgr` pointer inside `opts.UpdateHandler` and `RestartUpdates` / `RestartUpdatesRun` runs a newly constructed `updates.Manager` without replacing `r.updates` or guarding concurrent lifecycle transitions. That creates split ownership between the client's `UpdateHandler` target, `r.updates`, and `RestartUpdatesRun`.

### 3.2 Authoritative Ownership & State Machine
`tgadapter.Runner` is the **single owner** of `updates.Manager` creation, active pointer publication, replacement, and lifecycle transitions.

- **Runner Lifecycle States (Observable ORVEX States Only):**
  - `stopped` — no active `Manager.Run()` execution; safe to start or replace manager.
  - `starting` — `Manager.Run()` has been entered and is executing pre-`OnStart` setup (`loadState`, `newState`).
  - `initialized` — `opt.OnStart(ctx)` has been invoked (`ManagerInitialized = true`) and `Manager.Run()` has not exited. Note: `OnStart` fires *before* `gotd` sets `m.started = true` and starts `state.Run(ctx)`, so `initialized` does **not** claim that the internal `state.Run` goroutine has already entered its `select` loop; ORVEX does not invent or claim unobservable `gotd` internal states.
  - `stopping` — shutdown/cancellation has been requested for the active generation; waiting for `Manager.Run()` to return before transitioning back to `stopped`.

- **Generation & Instance Ownership:**
  - `Runner` maintains an atomic or mutex-protected `activeGen uint64` and `activeMgr *updates.Manager` alongside lifecycle `state`.
  - `telegram.Options.UpdateHandler` delegates via a race-safe `Runner.dispatchIncoming(ctx, u)` method that loads the current active `*updates.Manager` snapshot and checks the combined readiness gate (`runnerState == initialized && dispatcherAccepting`). Updates arriving during `stopped`, `starting`, or `stopping` are **never** dispatched to `updates.Manager` or `Dispatcher` (dropped via the explicit lifecycle-inactive path, preserving `BeforeRunDrop` semantics).

- **Locking Rule (No Lock Held Across `Manager.Run`):**
  - The lifecycle mutex (`mu sync.Mutex`) protects **only** state transitions, generation increments, and pointer swaps.
  - `mu` is **never** held while executing `mgr.Run(ctx, api, userID, auth)` or while awaiting `activeDone` channel completion.
  - Concurrent `Start`/`RunUpdates` or `RestartUpdates` calls serialize through `mu` + `activeDone` wait: if an active generation is running, `RestartUpdates` cancels/awaits the previous generation's `Run` completion **outside** `mu` (or rejects with `ErrRunnerBusy` / `ErrInvalidTransition` if caller policy forbids overlapping restart), verifies the previous `Manager.Run()` has fully returned, constructs a **brand-new** `updates.Manager` with incremented `activeGen`, publishes it as `r.updates`, and starts it.

- **Stopped Manager Non-Reuse:**
  - Once a `updates.Manager` instance exits `Run()` (whether cleanly, on `ctx.Done()`, or on error), it is **never** started again. Every start or restart constructs a fresh `updates.Manager` via `updates.New(NewUpdatesConfig(...))`.

- **Race-Safe Snapshot Accessor:**
  - `Runner.UpdatesManager() *updates.Manager` acquires a read-safe snapshot of `r.updates` (via `atomic.Pointer[updates.Manager]` or `mu.RLock()`) so callers never race with replacement.

---

## 4. `ManagerInitialized` vs `DispatcherAccepting` Semantics (Revision B)

### 4.1 Explicit Distinction
Because `gotd`'s `updates.Manager.Run` invokes `opt.OnStart(ctx)` **after** `loadState` and `m.state = newState(...)` but **before** `state.Run(ctx)` (which immediately runs startup `getDifference` and calls `UpdateHandler`), `OnStart` does **not** mean the main `select` loop is already running, nor can `DispatcherAccepting` wait until after `Run` returns.

ORVEX defines two distinct readiness signals and a single combined admission gate:

| Signal | Meaning | When Set True | When Set False |
|---|---|---|---|
| `ManagerInitialized` | `gotd` `updates.Manager` has loaded/verified state, constructed `m.state`, and invoked `OnStart(ctx)` (`runnerState == initialized`). | Inside `opt.OnStart(ctx)` callback. | When `Manager.Run` exits (via `defer` on `Run` exit) or fails before `OnStart`. |
| `DispatcherAccepting` | ORVEX `Dispatcher` workers and dependencies are initialized and ready to enqueue incoming `tg.UpdatesClass` payloads (including startup `getDifference` updates). | **Before** `Manager.Run()` is invoked (after `Dispatcher.Start()` succeeds). | On `Dispatcher.Close()` / shutdown, or immediately if pre-`OnStart` setup fails. |

**Combined Update Acceptance Table (`runnerState == initialized && dispatcherAccepting`):**

| `runnerState` | Meaning | Dispatcher Accepts Update? |
|---|---|---|
| `stopped` | No active `Manager.Run()` | **No** |
| `starting` | `Manager.Run()` executing pre-`OnStart` setup | **No** |
| `initialized` | `OnStart(ctx)` has been invoked (`ManagerInitialized = true`) | **Yes, iff `dispatcherAccepting == true`** |
| `stopping` | Shutdown/cancellation in progress; waiting for `Run()` to return | **No** |

### 4.2 Failure Handling Before `OnStart`
- If bootstrap inspection, `Dispatcher.Start()`, or `Manager.Run()` fails **before** `opt.OnStart(ctx)` is reached:
  1. `ManagerInitialized` remains `false`.
  2. The caller's `defer`/cleanup path immediately calls `Dispatcher.Close(shutdownCtx)`, resetting `DispatcherAccepting = false` so readiness never remains stuck `true`.
  3. Startup `getDifference` cannot deadlock because `DispatcherAccepting` is already `true` before `Manager.Run()` enters `state.Run(ctx)`.

---

## 5. Bootstrap & Recovery State Machine (Revisions F, G, H)

### 5.1 Bootstrap Metadata Schema
Phase 2 adds a dedicated bootstrap marker table via `migrations.Phase2()` (owned by `internal/store/migrations`):

```sql
CREATE TABLE IF NOT EXISTS update_bootstrap_state (
    user_id        INTEGER PRIMARY KEY,
    init_completed INTEGER NOT NULL CHECK (init_completed IN (0, 1)),
    initialized_at INTEGER NOT NULL
);
```

### 5.2 Complete 6-Row Bootstrap Truth Table (Revision F)

| # | `update_bootstrap_state` Row | `update_state` / `update_channel_pts` Checkpoint | Classification | Runtime Action |
|---|---|---|---|---|
| 1 | No row | No checkpoint (`update_state` missing for `user_id` AND no `update_channel_pts` rows for `user_id`) | `BootstrapFresh` | Authorized to fetch initial baseline from Telegram `UpdatesGetState` and atomically commit `update_state` + `init_completed = 1`. |
| 2 | No row | Checkpoint exists (`update_state` row OR `update_channel_pts` rows exist) | **Fail Closed** (`ErrCorruptBootstrapState`) | Refuse startup. Orphaned checkpoint without bootstrap marker indicates partial/legacy/corrupt state. |
| 3 | Row exists with `init_completed = 0` | Any (absent, partial, or present) | **Fail Closed** (`ErrIncompleteBootstrap`) | Refuse startup. Incomplete/aborted bootstrap must not silently resume or overwrite. |
| 4 | Row exists with `init_completed = 1` | `update_state` missing | **Fail Closed** (`ErrMissingCheckpoint`) | Refuse startup. Marker claims completion but durable checkpoint is absent. |
| 5 | Row exists with `init_completed = 1` | `update_state` invalid OR any `update_channel_pts` row invalid | **Fail Closed** (`ErrInvalidCheckpoint`) | Refuse startup. Checkpoint fails integrity invariants. |
| 6 | Row exists with `init_completed = 1` | `update_state` valid AND all `update_channel_pts` valid | `BootstrapExisting` | Start `updates.Manager` with `Forget: false` and `BeforeRunDrop`; `gotd` reconciles via startup `getDifference`. |

### 5.3 Checkpoint Validation Rules (Revision F)
A checkpoint for `user_id` is valid **if and only if** all of the following hold:
- `update_state.pts >= 0`
- `update_state.qts >= 0`
- `update_state.seq >= 0`
- `update_state.date > 0`
- **Every** row in `update_channel_pts` for `user_id` has `pts >= 0`.

### 5.4 Atomic Bootstrap Read & Commit Protocol (Revision G, clarified in REV-4)
1. **`InspectBootstrapState(ctx, userID) (BootstrapAssessment, error)`:**
   - Opens a single consistent **read transaction** on `pools.Reader` (`BeginTx(ctx, &sql.TxOptions{ReadOnly: true})`).
   - Queries `update_bootstrap_state`, `update_state`, and `update_channel_pts` for `user_id` within that single snapshot.
   - Evaluates the 6-row truth table and checkpoint validation rules, returning `BootstrapFresh`, `BootstrapExisting`, or a typed fail-closed error.
2. **`CommitInitialBaseline(ctx, userID, st updates.State, nowUnix int64) error`:**
   - Validates `st` (`Pts >= 0`, `Qts >= 0`, `Seq >= 0`, `Date > 0`) **before** opening a transaction.
   - Acquires the store's dedicated `bootstrapMu` before beginning the transaction. There is exactly one `updatestore.Store` instance per process/database composition; every bootstrap baseline write passes through this instance. The mutex is held through transaction completion, so concurrent callers in this process cannot both inspect an empty checkpoint.
   - Opens one `pools.Writer` transaction (`BeginTx`) and re-inspects `update_bootstrap_state`, `update_state`, and `update_channel_pts` inside that transaction.
   - If any marker or checkpoint row exists, rolls back and returns `ErrBootstrapConflict`.
   - Executes:
     1. `INSERT INTO update_state (user_id, pts, qts, date, seq) VALUES (?, ?, ?, ?, ?)`
     2. `INSERT INTO update_bootstrap_state (user_id, init_completed, initialized_at) VALUES (?, 1, ?)`
   - Commits before releasing `bootstrapMu`. A unique/primary-key conflict at insert is mapped to `ErrBootstrapConflict` only after confirming that a marker/checkpoint now exists. Other database errors, including `SQLITE_BUSY` or I/O errors without an existing checkpoint, remain database errors and are **not** mislabeled as bootstrap conflicts.
   - The guarantee is process-local to the single composed store instance. Phase 2 assumes one active ORVEX process owns a database/session at a time; cross-process concurrent bootstrap is not claimed. Database uniqueness constraints remain the final integrity guard.
   - A failure at either insert or commit rolls back both writes atomically; `init_completed = 1` is never durable without a valid `update_state` row.


### 5.5 Preventing Silent `gotd` Bootstrap (Revision H)
Because `gotd`'s `updates.Manager.loadState` calls remote `UpdatesGetState` whenever `Forget == false` and local `GetState` returns `found == false`:
1. ORVEX **must** run `InspectBootstrapState(ctx, self.ID)` **after** Telegram authentication and `Self()` succeed, and **before** `Runner` calls `updates.Manager.Run()`.
2. If `InspectBootstrapState` returns any fail-closed error (`ErrCorruptBootstrapState`, `ErrIncompleteBootstrap`, `ErrMissingCheckpoint`, `ErrInvalidCheckpoint`), ORVEX aborts startup immediately and **never** invokes `updates.Manager.Run()`.
3. If `InspectBootstrapState` returns `BootstrapFresh`:
   - ORVEX explicitly calls `api.UpdatesGetState(ctx)` (bounded by `BootstrapTimeout`),
   - Calls `CommitInitialBaseline(ctx, self.ID, initialState, nowUnix)`,
   - Only after `CommitInitialBaseline` succeeds does ORVEX invoke `updates.Manager.Run()` (with `Forget: false` and `BeforeRunDrop`).
4. Consequently, `updates.Manager.Run()` is **never** entered with an unverified or missing local checkpoint; `gotd` never silently self-bootstraps.

---

## 6. Dispatcher Architecture, Sharding, & Batch Classification (Revision D)

### 6.1 Typed Peer Sharding Key
Sharding **must not** use bare `int64` `chat_id` (which collides across Telegram users, basic chats, and channels/supergroups). Every sharded update is routed by a typed composite key:

```go
type PeerKind uint8

const (
    PeerUnknown PeerKind = iota
    PeerUser
    PeerChat
    PeerChannel
    PeerGlobal // updates with no peer scope (e.g. account/auth/config)
)

type PeerKey struct {
    Kind PeerKind
    ID   int64
}
```

- Shard index: `fnv1a64(Kind, ID) % NumShards` (deterministic, zero-allocation).
- Preserves per-peer strict FIFO ordering for Class A items routed to the same `PeerKey`.
- `PeerGlobal` routes to a dedicated deterministic shard key `(PeerGlobal, 0)`.

### 6.2 Envelope Preservation & Entity Context
`Dispatcher.Handle(ctx context.Context, u tg.UpdatesClass) error` receives the outer `tg.UpdatesClass` delivered by `gotd`:
- `tg.UpdatesCombined` / `tg.Updates`: contains `Updates []tg.UpdateClass`, plus `Users []tg.UserClass` and `Chats []tg.ChatClass`, `Date`, `Seq`, `SeqStart`.
- `tg.UpdateShort` / `tg.UpdateShortMessage` / `tg.UpdateShortChatMessage` / `tg.UpdateShortSentMessage`: single update envelope.
- `tg.UpdatesTooLong`: **Control / Recovery Signal (Never Class B).** In pinned `gotd/td` (`telegram/updates/state.go`), `internalState.handleUpdates` intercepts `*tg.UpdatesTooLong` and invokes `s.getDifference(ctx, "updates-too-long")` internally without forwarding it to `Config.Handler`. Defensively, if `*tg.UpdatesTooLong` ever reaches `Dispatcher.Handle` (e.g., direct test or unexpected upstream call), `Dispatcher` **must not** classify it as Class B or route it to a sheddable lane; it routes to an explicit control/diagnostic path (logs a warning, increments `metric_unexpected_updates_too_long_total`, and returns without silent Class B shedding).

When unpacking `tg.Updates` or `tg.UpdatesCombined`, the `Dispatcher` **preserves** an immutable `EntityContext` (`Users`, `Chats`, outer `Date`/`Seq`) attached to each extracted work item so downstream handlers and `CommandContext` retain sender/chat resolution without extra RPCs.

### 6.2.1 Ordering Across Concurrent `Handle()` Calls (`P2-D6`)
- **`gotd` Upstream Ordering Guarantees:** In `gotd/td` (`0cf3869d`), `internalState.Run` processes `externalQueue` and `internalQueue` in a single goroutine (so common `pts`/`qts`/`seq` updates arrive sequentially), while each `channelState` runs in its own goroutine concurrently with `internalState` and with other channels (sequential within a single channel's `pts`, concurrent across channels).
- **ORVEX Sharding Guarantee & Boundary:** ORVEX does **not** build a second global sequencing engine. Within each shard, `classALane` preserves FIFO ordering **in the order items are admitted** under the shard mutex. When two concurrent `Dispatcher.Handle()` calls (e.g., two different channel workers or a channel worker and `internalState`) target the same `PeerKey`, their relative order is determined by producer scheduling / shard lock acquisition; handlers must not assume global cross-channel total ordering.

### 6.3 Classification Rules (Class A vs Class B)
Each individual update item is classified into:
- **Class A (Command / High-Value Interactive):** e.g., incoming/outgoing message updates eligible for command/plugin dispatch, callback queries, or explicitly registered Class A update types.
- **Class B (Background / Telemetry / Ephemeral):** e.g., typing indicators (`tg.UpdateUserTyping`, `tg.UpdateChatUserTyping`, `tg.UpdateChannelUserTyping`), read-history/read-contents receipts, user status updates, and non-command background updates.

### 6.4 Mixed-Batch & Envelope Handling Rules
When a single `tg.Updates` or `tg.UpdatesCombined` envelope contains `N` inner updates:
1. **Individual Classification:** Every inner `tg.UpdateClass` is classified independently as Class A or Class B.
2. **Mixed Batch Rule:** If **any** item in the batch is Class A:
   - All Class A items in the batch are enqueued to their respective shards and **all** Class A items in that batch must complete (or fail/expire) before `Dispatcher.Handle()` returns.
   - Relative ordering of Class A items targeting the **same** `PeerKey` is preserved (enqueued in batch order to the same shard).
   - Class B items in the same mixed batch are admitted via non-blocking Class B admission; if shed, they are dropped and counted **without** blocking or failing Class A ack.
3. **Pure Class B Batch:** If **all** items in the batch are Class B, each item is submitted via non-blocking Class B admission; `Dispatcher.Handle()` returns `nil` immediately regardless of whether Class B items were admitted or shed.
4. **Single Shared Deadline:** One total `ClassAAckDeadline` context (`context.WithTimeout(ctx, cfg.ClassAAckDeadline)`) governs the **entire** `Dispatcher.Handle()` call. The deadline is **never** reset or extended per item in a multi-item batch.

---

## 7. Class A / Class B Admission, Backpressure, & Shedding (Revision C)

### 7.1 Bounded Dual-Lane Per-Shard Queue & Atomic Reservation (`P2-D2` — Option B)
Each shard `s` has **one** worker goroutine, **one** lifecycle, and **one** total queue capacity `Q = cfg.ShardQueueCapacity`, with a **hard minimum invariant `Q >= 4`**.
To prevent head-of-line blocking of Class A behind queued Class B items while preserving a single worker and single resource budget, each shard maintains **two bounded FIFO lanes**:
- `classALane` — bounded by `totalQueued <= Q` (admits Class A items).
- `classBLane` — bounded by `classBMax = floor(0.75 * Q)` (with `Q >= 4`, `classBMax >= 3` and Class A guaranteed headroom `Q - classBMax >= 1`).

Per-shard atomic reservation state (protected by shard mutex/cond):
- `totalQueued = classAQueued + classBQueued`, invariant `0 <= totalQueued <= Q`.
- `classBQueued`, invariant `0 <= classBQueued <= classBMax`.

**Strict Priority Dequeue:** The shard worker **always** dequeues from `classALane` first whenever `classALane` is non-empty, preserving per-`PeerKey` FIFO order within `classALane`, and only dequeues from `classBLane` when `classALane` is empty. Class A items therefore never wait behind queued Class B items.

**Class B Synchronous Execution Contract (`P2-DESIGN-REV-4`):**
Because each shard has a single worker goroutine (no second Dispatcher worker pool is created), an in-flight Class B handler that blocks would still delay the next Class A dequeue on that shard. Therefore, every Class B handler **must** obey the following strict contract:
- **No Telegram RPCs.**
- **No network or disk I/O waits.**
- **No blocking database operations.**
- **No waiting on channels, semaphores, or potentially long-held locks.**
- **No heavy CPU or unpredictable-duration work.**
- **Only brief, bounded local in-memory processing.**
Any work requiring RPCs, database access, or extended execution **must not** run as a synchronous Class B handler; it must be routed through the appropriate Class A / phase-designated mechanism rather than spawning a second worker pool in `Dispatcher`.

**Enforceable MVP boundary (REV-4):**
- Phase 2 exposes no general-purpose Class B plugin/handler registration API and passes no `tg.Client`, database handle, `TaskTracker`, service container, or general `context.Context` into Class B processing.
- Class B processing is dispatcher-owned and allowlisted. MVP work is limited to classification, bounded counters/diagnostics, and explicitly bounded in-memory bookkeeping with fixed-size inputs/outputs. Unknown or unsupported Class B updates are shed/dropped and counted.
- No Class B callback invokes user/plugin command code. No arbitrary closure supplied by another package is accepted as a Class B processor.
- This is an architectural dependency boundary, not a claim that Go can prove a function will never block. Code review and package-boundary checks verify that the implementation does not import or acquire forbidden services. Test #34 verifies the narrow API/data contract and default shed behavior; it must not claim to prove absence of every possible blocking operation.
- Later product features requiring richer processing need a separately reviewed design and must use the designated bounded background-work mechanism; they do not widen the Phase 2 Class B contract implicitly.

### 7.2 Admission Rules
- **Class B (Non-Blocking, Shed-Only):**
  - Atomically check `classBQueued < classBMax && totalQueued < Q`.
  - If true: increment `classBQueued` and `totalQueued`, enqueue item, return admitted.
  - If false: do **not** block; increment `metric_class_b_shed_total{reason="quota_or_full"}` and return immediately.
  - **No coalescing in MVP:** Class B is strictly shed-only when over quota or queue full.
  - Class A items **never** increment or consume `classBQueued`.
- **Class A (Bounded Blocking with Admission Deadline):**
  - Wait until `totalQueued < Q` (or `ackCtx.Done()` / `shard.closing`).
  - Because `classBQueued <= classBMax < Q`, at least `Q - classBMax >= 1` slots are always structurally unreachable by Class B, preventing Class B starvation of Class A.
  - If `ackCtx.Done()` fires before admission: increment `metric_class_a_admission_timeout_total` and return `ackCtx.Err()`.
  - If `shard.closing`: return `ErrDispatcherClosed`.

### 7.3 Reservation Release Invariants
`totalQueued` (and `classBQueued` for Class B) **must** be decremented in all exit paths:
1. Normal worker dequeue.
2. Enqueue failure / post-reservation abort.
3. Shutdown / drain discard of queued items.

---

## 8. Class A Acknowledgment, Delivery Guarantees, & Lifecycle Timeline (Revision I)

### 8.1 Six Distinct Lifecycle Events
ORVEX explicitly distinguishes the following 6 events and never conflates them:

1. **Received by `gotd`:** MTProto update arrives at `updates.Manager.Handle` / `state.Run`.
2. **Accepted by `Dispatcher`:** `Dispatcher.Handle` passes readiness check (`DispatcherAccepting`) and admits Class A item(s) into shard queue(s).
3. **Handler Started:** Shard worker dequeues the item, confirms `ackCtx.Err() == nil`, and invokes the downstream handler/middleware chain.
4. **Handler Completed:** Downstream handler returns `nil` or `err`.
5. **Dispatcher Ack Returned:** `Dispatcher.Handle` returns `nil` (or `err` if any Class A item failed/timed out/expired) to `gotd`'s `updates.Manager`.
6. **`gotd` Checkpoint Persisted:** `gotd`'s `updates.Manager` persists `pts`/`qts`/`seq`/`date` to `updatestore.SQLiteStorage` **after** `UpdateHandler` returns `nil` (with `StopOnApplyError: true`, an error return prevents checkpoint advancement for that update).

### 8.2 Per-Apply-Path Delivery & Checkpoint Guarantees (`P2-D3`)
ORVEX does **not** claim universal at-least-once delivery across all `gotd` paths. Based on pinned `gotd/td` (`0cf3869d`, `telegram/updates/config.go` and `state_channel.go`), `StopOnApplyError: true` provides **apply-path-scoped** checkpoint protection, **not** a global distributed transaction:

1. **Common `pts` / `qts` / `seq` & Startup `getDifference`:** When `Dispatcher.Handle` returns an error on a common-sequence apply path (or startup `getDifference`), `StopOnApplyError: true` prevents advancing the common checkpoint (`SetPts`, `SetQts`, `SetSeq`, `SetState`) for that apply path.
2. **Channel `pts` (Channel-Own Updates & `channelState.applyDifference`):** When `Dispatcher.Handle` returns an error on a channel's own updates or channel difference dispatch (`s.dispatch`), `StopOnApplyError: true` returns `&applyError{err}` before `SetChannelPts`, so that channel's `pts` is not advanced.
3. **Channel-Difference Forwarding (`foreign` updates):** In `channelState.applyDifference`, updates belonging to other sequences (`foreign`) are forwarded asynchronously via `s.sendOut` to `internalState.internalQueue`, and `channelState` then persists `SetChannelPts` for the source channel. If `Dispatcher.Handle` subsequently fails when `internalState` processes those forwarded updates from `internalQueue`, the source channel's `pts` has **already** been persisted and is **not** rolled back.
4. **Concurrent Channels:** Failure on one channel or common apply path does **not** roll back concurrent progress already persisted by other channel workers.
5. **Mandatory Handler Idempotency:** Because replays can occur before checkpoint persistence and partial progress can occur across concurrent paths or channel-difference forwarding, **all Class A handlers must be idempotent**.

- **Pre-Execution Expiration Guard:** When a shard worker dequeues a Class A item, it **must** check `ackCtx.Err() != nil` **before** starting the handler.
  - If `ackCtx` is already expired or cancelled while waiting in the queue:
    - The worker **must not** invoke the handler.
    - The worker resolves the item's completion promise with `ackCtx.Err()`, increments `metric_class_a_queue_expired_total`, and continues to the next item.
- **Explicit Failure Metrics Distinction:**
  - `metric_class_a_admission_timeout_total`: timed out waiting for shard queue space.
  - `metric_class_a_queue_expired_total`: admitted to queue, but `ackCtx` expired before worker started handler.
  - `metric_class_a_handler_timeout_total`: handler started, `ackCtx` expired during execution.
  - `metric_class_a_handler_error_total`: handler returned a non-context application error.
  - `metric_unexpected_updates_too_long_total`: defensive direct delivery of `tg.UpdatesTooLong` to Dispatcher.
  - `metric_class_b_shed_total`: Class B item dropped because its bounded lane is full or its per-shard quota is reached.

---

## 9. Worker Pool & Bounded Shutdown Semantics (Revision E)

### 9.1 Worker Lifecycle
- `Dispatcher.Start()` spawns `NumShards` worker goroutines (one per shard, draining `classALane` with strict priority over `classBLane` and preserving per-`PeerKey` FIFO within `classALane`).
- Each worker selects/loops over its shard's dual-lane queue with a per-worker `workerCtx` derived from the dispatcher's lifecycle context.

### 9.2 `Dispatcher.Close(ctx context.Context) error` Sequence
1. Transition `DispatcherAccepting = false` and mark every shard `closing = true` atomically; reject all new `Handle()` calls with `ErrDispatcherClosed`.
2. Cancel `workerCtx` for all shards (propagated to in-flight handlers).
3. **Queue Drain Policy:**
   - **Class B:** All queued (not-yet-started) Class B items are immediately discarded and their `classBQueued` / `totalQueued` reservations released.
   - **Class A:** Any queued (not-yet-started) Class A items are immediately failed with `ErrDispatcherClosed` (unblocking any waiting `Handle()` callers) and their `totalQueued` reservations released.
4. **Bounded Join:** Wait for all shard worker goroutines to exit (`wg.Done()`), bounded by `ctx` (`<-ctx.Done()`).
5. **Conditional Zero-Leak Guarantee:**
   - If all workers exit before `ctx.Done()`, `Close` returns `nil` with zero leaked goroutines.
   - If `ctx.Done()` expires while one or more workers are still blocked inside non-cooperative handlers, `Close` returns an explicit error (`ErrShutdownTimeout`) reporting the count (and shard IDs) of unfinished workers. Zero-leak shutdown is explicitly **conditional on cooperative handlers** honoring `ctx.Done()`.

---

## 10. Command Runtime (`CommandContext`, `Responder`, `Middleware`)

### 10.1 `CommandContext`
- Immutable request-scoped struct constructed per dispatched command:
  - `Ctx context.Context` (scoped to `ackCtx` / command timeout)
  - `SelfID int64`
  - `Peer PeerKey`
  - `SenderID int64`
  - `MessageID int`
  - `IsOutgoing bool` (whether message was sent by `SelfID`)
  - `Command string`, `Prefix string`, `Args []string`, `Flags map[string]FlagValue`, `RawText string`
  - `Entities EntityContext` (`Users`, `Chats` from envelope)
  - `Responder Responder`
  - `Logger *observability.Logger` (with redacted structured fields)
- **Command Prefix Matching:** Configurable non-empty `CommandPrefixes []string` (e.g., `.` default). Matches at index 0 of trimmed message text using longest-prefix match; command name is normalized lowercase. Non-matching messages are not dispatched as commands.
- **Quoted Argument & Flag Parsing (Pure Go):**
  - Shell-like tokenizer supporting single quotes `'...'`, double quotes `"..."` with `\"` / `\\` escapes, and explicit error (`ErrUnterminatedQuote`) on unclosed quotes.
  - CLI-style flags (`--flag`, `--flag=value`, `-f`) validated against the command's declared `FlagSpec`:
    - **Unknown flags:** Rejected with `ErrUnknownFlag` before handler invocation.
    - **Duplicate flags:** Rejected with `ErrDuplicateFlag` unless explicitly marked repeatable in `FlagSpec`.

### 10.2 `Responder`
- Narrow interface decoupling command/plugin handlers from raw `*tg.Client` construction:
  - `Reply(ctx context.Context, text string, opts ...ReplyOption) (int, error)`
  - `Edit(ctx context.Context, msgID int, text string, opts ...ReplyOption) (int, error)`
  - `EditOrReply(ctx context.Context, text string, opts ...ReplyOption) (int, error)` — if the triggering message is outgoing (`IsOutgoing == true`), attempts `Edit` on `MessageID`; if incoming (`IsOutgoing == false`) or if `Edit` fails with non-editable/missing-target errors (e.g., `MESSAGE_ID_INVALID`, `MESSAGE_AUTHOR_REQUIRED`), falls back to `Reply` (bounded by RPC timeout).
  - `AutoDelete(ctx context.Context, msgID int, delay time.Duration) error` — contract reserved in P2-D; implementation is deferred to P2-E after `TaskTracker` exists. P2-D must not create a temporary goroutine/timer implementation or a second task mechanism. In P2-E it schedules bounded cooperative deletion through `TaskTracker`, cancelled cleanly on runtime shutdown; never spawns untracked goroutines.
  - `React(ctx context.Context, msgID int, emoji string) error`
- Enforces `FloodWaitMW` / bounded RPC timeouts via `Runner`'s `tg.Client` API.

### 10.3 `Middleware`
- Deterministic onion-wrapping chain (`type Middleware func(next HandlerFunc) HandlerFunc`), composed once at startup (no per-update allocation of the chain).
- **Fixed Authorization & Gating Order:**
  1. `RecoveryMW` — recovers panics, logs safely via redacted logger, returns error to Class A completion path.
  2. `LoggingMW` — redacted structured command lifecycle logging.
  3. `ChatOptOutMW` — checks `#noub` (case-insensitive substring in chat title) and disabled-chat store (`appstore`); if opted out/disabled, drops non-owner commands before scope/auth evaluation.
  4. `ScopeMW` — enforces command's declared `AllowedScopes` (`private`, `group`, `channel`, `bot`).
  5. `AuthMW` — enforces `owner` vs `sudo` (`addsudo` + `addscmd`):
     - `SenderID == SelfID` (Owner) is unconditionally authorized.
     - Sudo user (`SenderID` in `sudo_users`) is authorized **only if** the command is **not** owner-only **and** the command name is in `sudo_commands` (`addscmd` allowlist).
     - All other users are rejected (unless command is explicitly marked public).
  6. `AdminMW` — when command declares `OnlyAdmins` or specific required admin rights, verifies permissions via `AdminCache` + `singleflight`.

---

## 11. `AdminCache` Contract

- **Purpose:** Cache admin/permission lookup results per `(PeerKey, UserID)` to avoid repeated Telegram RPCs during bursts.
- **Bounds & TTL:**
  - Fixed TTL: `10s` (`cfg.AdminCacheTTL`, default `10 * time.Second`).
  - Bounded capacity: `cfg.AdminCacheMaxEntries` (mandatory `> 0`; LRU or FIFO eviction when full).
- **Concurrency & `singleflight` Cancellation Semantics:**
  - Concurrent lookups for the same `(PeerKey, UserID)` are deduplicated via `singleflight`.
  - The underlying Telegram RPC executes with a **detached bounded RPC context** (`context.WithTimeout(cacheRootCtx, rpcTimeout)`), **not** the first caller's request `ctx`. Thus, if caller 1 cancels early, caller 2 waiting on the same in-flight RPC is not aborted by caller 1's cancellation.
  - Each waiting caller selects on `<-callerCtx.Done()` vs `<-sfResultChan`: a cancelled caller returns `callerCtx.Err()` immediately without waiting for the RPC.
  - Thread-safe; negative results (non-admin) may be cached with the same bounded TTL, while transient RPC errors and context cancellations are **not** cached.
- **Invalidation:** Explicit `Invalidate(peer PeerKey, userID int64)` and `InvalidatePeer(peer PeerKey)` methods.

---

## 12. `TaskTracker` Contract

- **Purpose:** Track long-running background tasks spawned asynchronously by commands/plugins (distinct from synchronous Class A ack) so they are bounded, observable, and cooperatively cancelled on shutdown.
- **Bounds:**
  - `MaxConcurrentTasks > 0` (rejects new tasks with `ErrTooManyTasks` when at capacity).
  - Mandatory per-task `Name string`, `Peer PeerKey`, and `context.Context` derived from `TaskTracker` root context.
- **Race-Free `Go()` vs `Close()` Serialization:**
  - A single `mu sync.Mutex` guards `closing bool`, `active map[TaskID]*taskEntry`, capacity checks, **and** `wg.Add(1)`:
    - `Go(...)` acquires `mu`; if `closing == true`, returns `ErrTaskTrackerClosed` immediately without touching `wg`; if `len(active) >= MaxConcurrentTasks`, returns `ErrTooManyTasks`; otherwise inserts the task entry, calls `wg.Add(1)` **while still holding `mu`**, releases `mu`, and spawns the goroutine.
    - `Close(ctx)` acquires `mu`, sets `closing = true`, cancels all active task contexts, releases `mu`, and then waits on `wg.Wait()` bounded by `ctx.Done()`. Because `wg.Add(1)` only occurs under `mu` when `!closing`, `Go()` can never race past `Close()` or violate `sync.WaitGroup` reuse rules.
  - `Cancel(id TaskID) bool` and `Snapshot() []TaskInfo` provide runtime cancellation and diagnostics.
  - If `ctx.Done()` expires before all tasks exit, `Close(ctx)` returns `ErrShutdownTimeout` reporting the active task count.

---

## 13. `plugins.Registry` + `appstore` Contract

- **Compile-Time Registration & Duplicate Rejection:**
  - Builtin plugins register via explicit Go constructors during startup wiring (no `init()` side-effect registration, no runtime dynamic code loading).
  - `Registry.Register(plugin)` validates all declared primary command names and aliases, rejecting any duplicate command/alias with `ErrDuplicateCommand` at startup.
- **Single Source of Truth & Serialized Persist-Plus-Publish:**
  - `appstore` (backed by SQLite `pools.Writer` / `pools.Reader` via `migrations.Phase2()` schema) is the **durable source of truth** for plugin enable/disable state, sudo users/commands, disabled chats, and plugin configuration.
  - `plugins.Registry` is the **in-memory runtime index** of registered plugins, command bindings, and active enabled/disabled state.
  - **Concurrent Enable/Disable Serialization:** All state-mutating operations (`EnablePlugin`, `DisablePlugin`, `SetPluginConfig`) are serialized by a single `Registry.mutationMu sync.Mutex` (paired with a monotonic `revision uint64`) spanning **both** the `appstore` SQLite transaction and the in-memory `Registry` update:
    1. Acquire `mutationMu`.
    2. Validate plugin existence and transition invariants.
    3. Commit the change to `appstore` inside a `pools.Writer` transaction.
    4. Only if SQLite commit succeeds, update `plugins.Registry` in-memory state and increment `revision`.
    5. Release `mutationMu`.
    - Because `mutationMu` spans persist + publish, concurrent `Enable`/`Disable` calls cannot interleave commit and publish out of order to produce DB/Registry divergence. If `appstore` commit fails, `Registry` remains unchanged.
- **Startup Hydration:**
  - On startup (after migrations and before `DispatcherAccepting = true`), `plugins.Registry` hydrates enabled/disabled flags from `appstore` in one read pass.

---

## 14. Verification & Test Matrix

All Phase 2 tests must pass under `go test -race ./...` using deterministic synchronization (channels, barriers, fake clocks/contexts — **no fixed `time.Sleep`**).

### 14.1 `Runner` & Readiness Tests (Revisions A & B)
1. Concurrent `Start`/`RestartUpdates` serialization: previous `Manager.Run` returns before replacement starts; `UpdatesManager()` is race-free under `-race`.
2. Stopped `updates.Manager` is never restarted; restart constructs a fresh instance and increments generation.
3. Setup failure before `OnStart` resets `DispatcherAccepting = false` and never leaves readiness stuck `true`.
4. Startup `getDifference` payload emitted during `OnStart -> state.Run` is accepted without deadlock because `DispatcherAccepting` is already `true`.

### 14.2 Bootstrap & Recovery Tests (Revisions F, G, H)
5. All 6 rows of the bootstrap truth table (`BootstrapFresh`, `BootstrapExisting`, and all 4 fail-closed states).
6. Invalid `update_channel_pts` (`pts < 0`) with valid `update_state` fails closed.
7. Failure injection in `CommitInitialBaseline`: simulated DB error after `update_state` insert leaves neither `update_state` nor `update_bootstrap_state` committed.
8. Concurrent `CommitInitialBaseline` race: two goroutines racing on fresh DB -> exactly one succeeds, the second returns `ErrBootstrapConflict`.
9. Fail-closed gate before `Manager.Run`: corrupt/missing checkpoint aborts startup **before** `gotd` can call `UpdatesGetState`.

### 14.3 Batch, Envelope, Sharding, & Admission Tests (Revisions C, D, I)
10. Pure Class A batch (`tg.Updates` with multiple Class A items): all items acked, relative per-peer order preserved.
11. Pure Class B batch: returns `nil` immediately; shed items do not fail or block `Handle`.
12. Mixed Class A + Class B batch: Class A acked synchronously; Class B shed if over quota without blocking Class A.
13. Multiple Class A items targeting the **same** `PeerKey` in one batch preserve relative FIFO order.
14. Multiple Class A items targeting **different** `PeerKey`s in one batch execute concurrently across distinct shards while respecting one shared `ClassAAckDeadline`.
15. Peer type collision test: `PeerUser(42)`, `PeerChat(42)`, `PeerChannel(42)` produce distinct `PeerKey`s and do not falsely serialize on `42`.
16. Outer `Users`/`Chats` entity context is preserved and accessible on unpacked inner items.
17. Single shared `ClassAAckDeadline` across a multi-item batch (deadline is not reset per item).
18. Per-shard Class B quota (`floor(0.75 * Q)`, `Q >= 4`): Class B bursts shed at `classBMax` while Class A still admits into reserved headroom.
19. Pre-execution expiration guard: queued Class A item whose `ackCtx` expires before worker dequeue **never** executes its handler, releases its queue slot, and increments `metric_class_a_queue_expired_total`.

### 14.4 Shutdown & Runtime Component Tests (Revision E & Section 12)
20. Cooperative shutdown: `Close(ctx)` rejects new enqueues, discards queued Class B, fails queued Class A, joins all workers, and returns `nil`.
21. Uncooperative handler shutdown: blocked handler ignoring `ctx` causes `Close(ctx)` to return `ErrShutdownTimeout` with unfinished worker count at `ctx` deadline.
22. `AdminCache`: TTL expiration (`10s`), bounded eviction, `singleflight` deduplication under concurrent callers, detached RPC context (caller 1 cancel does not abort caller 2), and no caching of transient RPC errors.
23. `TaskTracker`: `MaxConcurrentTasks` enforcement, cooperative cancellation, bounded `Close(ctx)` timeout reporting, and concurrent `Go()` vs `Close()` race (no task added after closing).
24. `plugins.Registry` + `appstore`: persist-first ordering (simulated `appstore` failure leaves `Registry` unmodified), duplicate command rejection at registration, concurrent `EnablePlugin`/`DisablePlugin` serialization (DB and Registry never diverge), and startup hydration.

### 14.5 Additional Required Design-Gate Verification Tests (`P2-D1`–`P2-D6`)
25. `Runner` observable lifecycle states: `Runner` does not claim `initialized` before `OnStart`, and transitions cleanly `stopped -> starting -> initialized -> stopping -> stopped`. P2-B tests this through the Runner readiness seam/fake consumer; actual Dispatcher wiring is P2-C.
26. Class A priority over Class B (anti-head-of-line blocking): shard filled up to `classBMax` with queued Class B items still dequeues and acks newly admitted Class A ahead of queued Class B within `ClassAAckDeadline`.
27. Per-apply-path `StopOnApplyError` boundary: error on common sequence halts common checkpoint, while error on `foreign` updates forwarded from `channelState.applyDifference` does **not** roll back source `channel_pts` (verifies documented `gotd` boundary).
28. `tg.UpdatesTooLong` defensive handling: direct delivery to `Dispatcher.Handle` never enters Class B shedding lane and triggers explicit control/diagnostic path.
29. Concurrent `Dispatcher.Handle()` calls targeting the same `PeerKey`: deterministic shard mutex FIFO in admission order under `-race` with documented cross-channel concurrency boundary.
30. `CommandContext` parser: multi-prefix longest match, quoted args, `--flag=value`, unknown flag rejection (`ErrUnknownFlag`), and duplicate flag rejection (`ErrDuplicateFlag`).
31. `Responder`: P2-D verifies `EditOrReply` outgoing-edit vs incoming-reply/fallback behavior and `React`; P2-E verifies `AutoDelete` scheduling through `TaskTracker` and bounded cooperative cancellation on shutdown.
32. `Middleware` authorization pipeline: `#noub` chat opt-out, scope gating (`private`/`group`/`channel`/`bot`), `owner` vs `sudo` (`addsudo` + `addscmd` allowlist), and `OnlyAdmins` ordering.
33. `Runner` `starting` gate: P2-B verifies readiness state transitions and rejection before `OnStart` through a deterministic readiness seam; P2-C verifies actual Dispatcher integration, including startup `getDifference` updates emitted after `OnStart` (`runnerState == initialized && dispatcherAccepting`) succeeds.
34. Class B architectural boundary: verify there is no arbitrary Class B callback/plugin API or injected Telegram/database/TaskTracker/service dependency, that the dispatcher-owned allowlisted path accepts only bounded local data/operations, and that unknown Class B updates are shed/dropped and counted. The test does not claim to prove arbitrary Go code can never block.

---

## 15. Phase 2 Acceptance Criteria & Exit Gates

Phase 2 is eligible for acceptance only when all of the following are verified on `main`:
1. All Phase 2 packages compile cleanly (`go build ./...`) and pass `go vet ./...`, `gofmt`, and `go test -race ./...` with zero skipped assertions on core invariants.
2. `migrations.Phase2()` cleanly migrates from `migrations.Phase1()` without altering Phase 1 tables destructively.
3. All 34 test scenarios in Section 14 are implemented and passing deterministically without fixed sleeps.
4. No secret material leaks in logs or errors (`internal/observability` redaction preserved).
5. `research.md` and approved R0–R6 (`D01`–`D15`) invariants remain intact.
