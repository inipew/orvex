# ORVEX Phase 2 — Runtime Design Specification (`P2-DESIGN-REV-1`)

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

- **Runner Lifecycle States:**
  - `stopped` — no active `updates.Manager.Run` execution; safe to start or replace manager.
  - `starting` — transitioning from `stopped` to `running`; `Manager.Run` has been entered and is executing pre-loop setup (`loadState`, `OnStart`).
  - `running` — `OnStart` has succeeded and `state.Run` is active.
  - `stopping` — shutdown/cancellation has been requested for the active generation; waiting for `Manager.Run` to return before returning to `stopped`.

- **Generation & Instance Ownership:**
  - `Runner` maintains an atomic or mutex-protected `activeGen uint64` and `activeMgr *updates.Manager` alongside lifecycle `state`.
  - `telegram.Options.UpdateHandler` delegates via a race-safe `Runner.dispatchIncoming(ctx, u)` method that loads the current active `*updates.Manager` snapshot (or drops with an explicit lifecycle-inactive path when `state != running && state != starting`, preserving `BeforeRunDrop` semantics).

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

ORVEX defines two distinct readiness signals:

| Signal | Meaning | When Set True | When Set False |
|---|---|---|---|
| `ManagerInitialized` | `gotd` `updates.Manager` has loaded/verified state, constructed `m.state`, and invoked `OnStart(ctx)`. | Inside `opt.OnStart(ctx)` callback. | When `Manager.Run` exits (via `defer` on `Run` exit) or fails before `OnStart`. |
| `DispatcherAccepting` | ORVEX `Dispatcher` workers and dependencies are initialized and ready to enqueue incoming `tg.UpdatesClass` payloads (including startup `getDifference` updates). | **Before** `Manager.Run()` is invoked (after `Dispatcher.Start()` succeeds). | On `Dispatcher.Close()` / shutdown, or immediately if pre-`OnStart` setup fails. |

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

### 5.4 Atomic Bootstrap Read & Commit Protocol (Revision G)
1. **`InspectBootstrapState(ctx, userID) (BootstrapAssessment, error)`:**
   - Opens a single consistent **read transaction** on `pools.Reader` (`BeginTx(ctx, &sql.TxOptions{ReadOnly: true})`).
   - Queries `update_bootstrap_state`, `update_state`, and `update_channel_pts` for `user_id` within that single snapshot.
   - Evaluates the 6-row truth table and checkpoint validation rules, returning `BootstrapFresh`, `BootstrapExisting`, or a typed fail-closed error.
2. **`CommitInitialBaseline(ctx, userID, st updates.State, nowUnix int64) error`:**
   - Validates `st` (`Pts >= 0`, `Qts >= 0`, `Seq >= 0`, `Date > 0`) **before** opening a transaction.
   - Opens a single `pools.Writer` transaction (`BeginTx`).
   - Re-inspects `update_bootstrap_state`, `update_state`, and `update_channel_pts` **inside** the write transaction:
     - If any marker or checkpoint row already exists, rolls back and returns `ErrBootstrapConflict` (preventing concurrent bootstrap races).
   - Executes:
     1. `INSERT INTO update_state (user_id, pts, qts, date, seq) VALUES (?, ?, ?, ?, ?)`
     2. `INSERT INTO update_bootstrap_state (user_id, init_completed, initialized_at) VALUES (?, 1, ?)`
   - Commits the transaction. Any SQL/constraint failure rolls back both writes atomically; `init_completed = 1` is never durable without a valid `update_state` row.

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
- `tg.UpdatesTooLong`: treated per `gotd` / Class B or lifecycle signal.

When unpacking `tg.Updates` or `tg.UpdatesCombined`, the `Dispatcher` **preserves** an immutable `EntityContext` (`Users`, `Chats`, outer `Date`/`Seq`) attached to each extracted work item so downstream handlers and `CommandContext` retain sender/chat resolution without extra RPCs.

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

### 7.1 Bounded Per-Shard Queue & Atomic Reservation
Each shard `s` has total capacity `Q = cfg.ShardQueueCapacity`, with a **hard minimum invariant `Q >= 4`**.
- `classBMax = floor(0.75 * Q)` (with `Q >= 4`, `classBMax >= 3` and Class A guaranteed headroom `Q - classBMax >= 1`).
- Per-shard atomic reservation state (protected by shard mutex/cond or atomic counters paired with the ring/slice queue):
  - `totalQueued`: current total items (`Class A + Class B`) in shard `s`, invariant `0 <= totalQueued <= Q`.
  - `classBQueued`: current Class B items in shard `s`, invariant `0 <= classBQueued <= classBMax`.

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

### 8.2 Delivery Guarantee
- **At-least-once before checkpoint:** If the process crashes or `Dispatcher.Handle` returns an error before event (6), `gotd` does not advance the checkpoint and will replay from the last durable checkpoint on restart (via startup `getDifference`).
- **Pre-Execution Expiration Guard:** When a shard worker dequeues a Class A item, it **must** check `ackCtx.Err() != nil` **before** starting the handler.
  - If `ackCtx` is already expired or cancelled while waiting in the queue:
    - The worker **must not** invoke the handler.
    - The worker resolves the item's completion promise with `ackCtx.Err()`, increments `metric_class_a_queue_expired_total`, and continues to the next item.
- **Explicit Failure Metrics Distinction:**
  - `metric_class_a_admission_timeout_total`: timed out waiting for shard queue space.
  - `metric_class_a_queue_expired_total`: admitted to queue, but `ackCtx` expired before worker started handler.
  - `metric_class_a_handler_timeout_total`: handler started, `ackCtx` expired during execution.
  - `metric_class_a_handler_error_total`: handler returned a non-context application error.

---

## 9. Worker Pool & Bounded Shutdown Semantics (Revision E)

### 9.1 Worker Lifecycle
- `Dispatcher.Start()` spawns `NumShards` worker goroutines (one per shard, preserving per-shard FIFO).
- Each worker selects/loops over its shard queue with a per-worker `workerCtx` derived from the dispatcher's lifecycle context.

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
- Immutable request-scoped struct/interface constructed per dispatched command:
  - `Ctx context.Context` (scoped to `ackCtx` / command timeout)
  - `SelfID int64`
  - `Peer PeerKey`
  - `SenderID int64`
  - `MessageID int`
  - `Command string`, `Args []string`, `RawText string`
  - `Entities EntityContext` (`Users`, `Chats` from envelope)
  - `Responder Responder`
  - `Logger *observability.Logger` (with redacted structured fields)

### 10.2 `Responder`
- Narrow interface decoupling command/plugin handlers from raw `*tg.Client` construction:
  - `Reply(ctx context.Context, text string, opts ...ReplyOption) error`
  - `Edit(ctx context.Context, msgID int, text string, opts ...ReplyOption) error`
  - `React(ctx context.Context, msgID int, emoji string) error`
- Enforces `FloodWaitMW` / bounded RPC timeouts via `Runner`'s `tg.Client` API.

### 10.3 `Middleware`
- Deterministic onion-wrapping chain (`type Middleware func(next HandlerFunc) HandlerFunc`), composed once at startup (no per-update allocation of the chain).
- Standard ordering: `RecoveryMW` -> `LoggingMW` -> `AdminCheckMW` (when command requires admin) -> `CommandHandler`.
- Panics inside handlers are recovered in `RecoveryMW`, logged safely without leaking secrets, and converted to an error returned to the Class A completion path.

---

## 11. `AdminCache` Contract

- **Purpose:** Cache admin/permission lookup results per `(PeerKey, UserID)` to avoid repeated Telegram RPCs during bursts.
- **Bounds & TTL:**
  - Fixed TTL: `10s` (`cfg.AdminCacheTTL`, default `10 * time.Second`).
  - Bounded capacity: `cfg.AdminCacheMaxEntries` (mandatory `> 0`; LRU or FIFO eviction when full).
- **Concurrency:**
  - Concurrent lookups for the same `(PeerKey, UserID)` are deduplicated via `singleflight` so at most one Telegram RPC is in flight per key.
  - Thread-safe (`sync.Mutex` / sharded map); negative results (non-admin) may be cached with the same bounded TTL, while transient RPC errors are **not** cached.
- **Invalidation:** Explicit `Invalidate(peer PeerKey, userID int64)` and `InvalidatePeer(peer PeerKey)` methods.

---

## 12. `TaskTracker` Contract

- **Purpose:** Track long-running background tasks spawned asynchronously by commands/plugins (distinct from synchronous Class A ack) so they are bounded, observable, and cooperatively cancelled on shutdown.
- **Bounds:**
  - `MaxConcurrentTasks > 0` (rejects new tasks with `ErrTooManyTasks` when at capacity).
  - Mandatory per-task `Name string`, `Peer PeerKey`, and `context.Context` derived from `TaskTracker` root context.
- **Lifecycle:**
  - `Go(name string, peer PeerKey, fn func(ctx context.Context) error) (TaskID, error)`
  - `Cancel(id TaskID) bool`
  - `Snapshot() []TaskInfo` (for diagnostics/status commands)
  - `Close(ctx context.Context) error` cancels all active tasks and waits up to `ctx.Done()`, returning `ErrShutdownTimeout` with active task count if uncooperative tasks remain.

---

## 13. `plugins.Registry` + `appstore` Contract

- **Single Source of Truth:**
  - `appstore` (backed by SQLite `pools.Writer` / `pools.Reader` via `migrations.Phase2()` schema) is the **durable source of truth** for plugin enable/disable state and plugin configuration/state.
  - `plugins.Registry` is the **in-memory runtime index** of registered plugins, their command bindings, and their active enabled/disabled state.
- **Atomic Mutation Ordering (Persist-First):**
  - Any state transition (e.g., `EnablePlugin`, `DisablePlugin`, `SetPluginConfig`) **must**:
    1. Validate plugin existence and transition invariants.
    2. Persist the change to `appstore` inside a `pools.Writer` transaction **first**.
    3. Only if SQLite commit succeeds, atomically update `plugins.Registry`'s in-memory state under `Registry` lock.
    4. If `appstore` write fails, `plugins.Registry` remains unchanged (no split-brain or dual source of truth).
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
22. `AdminCache`: TTL expiration (`10s`), bounded eviction, `singleflight` deduplication under concurrent callers, and no caching of transient RPC errors.
23. `TaskTracker`: `MaxConcurrentTasks` enforcement, cooperative cancellation, and bounded `Close(ctx)` timeout reporting.
24. `plugins.Registry` + `appstore`: persist-first ordering (simulated `appstore` failure leaves `Registry` unmodified) and startup hydration.

---

## 15. Phase 2 Acceptance Criteria & Exit Gates

Phase 2 is eligible for acceptance only when all of the following are verified on `main`:
1. All Phase 2 packages compile cleanly (`go build ./...`) and pass `go vet ./...`, `gofmt`, and `go test -race ./...` with zero skipped assertions on core invariants.
2. `migrations.Phase2()` cleanly migrates from `migrations.Phase1()` without altering Phase 1 tables destructively.
3. All 24 test scenarios in Section 14 are implemented and passing deterministically without fixed sleeps.
4. No secret material leaks in logs or errors (`internal/observability` redaction preserved).
5. `research.md` and approved R0–R6 (`D01`–`D15`) invariants remain intact.
