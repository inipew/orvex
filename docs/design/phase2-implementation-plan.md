# ORVEX Phase 2 — Implementation Plan (`P2-IMPLEMENTATION-PLAN`)

- **Status:** PROPOSED FOR INDEPENDENT REVIEW (Pre-Implementation Gate)
- **Phase:** 2 — Runtime Core, Update Dispatcher, Bootstrap, Command & Plugin Substrate
- **Repository:** `https://github.com/inipew/orvex`
- **Branch:** `main`
- **Authoritative Design Spec:** [phase2-runtime-design.md](./phase2-runtime-design.md) (`P2-DESIGN-REV-4`)
- **Phase 1 Baseline Commit:** `e91718899fdd13155283268687f41979036c7a54`
- **`gotd/td` Baseline Commit:** `0cf3869d40b1c085750c12d470c14c80eb664cb3`
- **Architecture Baseline:** Approved R0–R6 (`D01`–`D15`), Master Specification `research.md`

---

## 1. Execution Principles & Non-Duplication Rules

1. **Correctness before throughput:** No micro-optimization or benchmarking before correctness and `-race` tests pass.
2. **Boundedness by design:** Every queue, cache, task pool, worker count, and shutdown wait has explicit upper bounds and defined behavior at saturation/timeout.
3. **Single component, single responsibility:**
   - `gotd/td` owns MTProto transport, RPC, and update sequencing (`updates.Manager`).
   - `tgadapter.Runner` owns `updates.Manager` lifecycle, generation replacement, and the bootstrap gate.
   - `internal/runtime` owns `Dispatcher`, `CommandContext`, `Responder`, `Middleware`, `AdminCache`, and `TaskTracker`.
   - `internal/plugins` + `internal/store/appstore` own plugin registration and durable plugin/auth state (via `internal/store/migrations`).
4. **No parallel systems:** Do **not** build a second update sequencing engine, retry engine, `FloodWait` manager, dynamic plugin loader, task engine, or generic persistence layer.
5. **Central migrations only:** Runtime constructors never execute DDL; all Phase 2 tables live in `migrations.Phase2()`.

---

## 2. Subphase Roadmap (`P2-A` through `P2-F`)

| Subphase | Focus | Primary Dependencies |
|---|---|---|
| `P2-A` | Final Design Closure (`P2-DESIGN-REV-4` + `P2-IMPLEMENTATION-PLAN`) | Phase 1 closed (`e917188`) |
| `P2-B` (`P2-B1`–`P2-B5`) | Runtime Lifecycle & Fail-Closed Bootstrap | `P2-A` approved |
| `P2-C` | Dispatcher Core (Sharding, Dual Lanes, Ack, Shedding, Shutdown) | `P2-B` closed |
| `P2-D` | Command Runtime (`CommandContext`, Parser, `Responder`, `Middleware`, `AdminCache`) | `P2-C` closed |
| `P2-E` | Background Work & Plugin Substrate (`TaskTracker`, `appstore`, `plugins.Registry`) | `P2-D` closed |
| `P2-F` | End-to-End Integration, Race/Failure Suite, Resource & Shutdown Acceptance | `P2-E` closed |

---

## 3. Detailed Subphase Specifications

### 3.1 `P2-B` — Runtime Lifecycle & Bootstrap (`P2-B1`–`P2-B5`)

#### Subphase Breakdown
- **`P2-B1` — `Runner` Lifecycle State & Ownership:** Observable states (`stopped`, `starting`, `initialized`, `stopping`), mutex-free `Manager.Run()`, and a race-safe readiness seam requiring (`runnerState == initialized && dispatcherAccepting`). P2-B owns the state machine and seam; it uses a fake readiness consumer in tests because the production Dispatcher is not implemented until P2-C.
- **`P2-B2` — Manager Generation, Replacement, & Snapshot:** `activeGen uint64`, fresh `updates.Manager` per start/restart (never reusing stopped instances), serialized replacement awaiting prior `Run()` exit, race-safe `UpdatesManager()`.
- **`P2-B3` — Bootstrap Marker & 6-Row Truth Table:** `migrations.Phase2()` adding `update_bootstrap_state`, plus `InspectBootstrapState(ctx, userID)` using a single `pools.Reader` read-only transaction validating `update_state` and all `update_channel_pts` rows.
- **`P2-B4` — Atomic Baseline Transaction:** `CommitInitialBaseline(ctx, userID, st, nowUnix)` validates the baseline, serializes calls through the single composed `updatestore.Store`'s `bootstrapMu`, re-checks inside one `pools.Writer` transaction, inserts `update_state` + `update_bootstrap_state (init_completed=1)` atomically, and returns `ErrBootstrapConflict` for a confirmed existing-checkpoint/uniqueness race. Non-conflict SQLite busy/I/O failures remain database errors. This is process-local; Phase 2 assumes one active ORVEX process owns the DB/session.
- **`P2-B5` — Runner–Bootstrap Integration:** Post-auth/`Self()`, pre-`Manager.Run()` `InspectBootstrapState` gate; explicit `UpdatesGetState` + `CommitInitialBaseline` on `BootstrapFresh`; fail-closed abort before `Manager.Run()` on invalid/corrupt states.

#### Boundaries & Gate
- **Scope Files:** `internal/store/migrations/`, `internal/store/updatestore/`, `internal/tgadapter/`.
- **Non-Goals:** No `Dispatcher` queues, no command parser, no `Middleware`, no `appstore`.
- **Required Tests:** Design Matrix Tests #1–#9, #25, and the Runner-state portion of #33, plus concurrent restart-vs-shutdown, double restart, and `Manager.Run` failure before/after `OnStart`. The real Dispatcher acceptance path in #33 belongs to P2-C.
- **Failure Scenarios:** Corrupt checkpoint without marker; `init_completed = 0`; negative `channel_pts`; DB error mid-baseline commit; concurrent bootstrap race; update arriving during `starting`.
- **Exit Gate:** `go vet ./...`, `go test -race -count=1 ./...` pass; `updates.Manager.Run()` is provably unreachable with an unverified/corrupt local checkpoint; readiness seam transitions and rejects pre-`OnStart` updates without requiring the not-yet-built Dispatcher.

---

### 3.2 `P2-C` — Dispatcher Core

#### Internal Execution Order
1. Define `EntityContext` (`Users`, `Chats`, outer `Date`/`Seq`) and `PeerKey{Kind, ID}` (`PeerUser`, `PeerChat`, `PeerChannel`, `PeerGlobal`).
2. Implement update unpacking, `tg.UpdatesTooLong` control-signal handling (never Class B), and Class A/B classification.
3. Implement bounded dual-lane per-shard queues (`Q >= 4`, `classBMax = floor(0.75 * Q)`), atomic reservation accounting, and strict priority dequeue (`classALane` before `classBLane`).
   - Do not expose arbitrary Class B plugin/handler callbacks or inject Telegram, database, TaskTracker, or general service dependencies into this path.
   - MVP Class B work is dispatcher-owned and allowlisted: classification, bounded counters/diagnostics, and explicitly bounded in-memory bookkeeping only. Unknown Class B updates are shed/dropped and counted.
   - Test #34 validates the narrow API/data boundary and default shedding; it does not claim to prove arbitrary Go code can never block.
4. Implement Class A admission deadline, pre-execution `ackCtx.Err() != nil` guard, single batch `ClassAAckDeadline`, and per-apply-path documentation/tests.
5. Implement bounded cooperative `Dispatcher.Close(ctx)` (reject new, cancel workers, discard queued Class B, fail queued Class A, join up to `ctx.Done()`).
6. Wire `Dispatcher` to `Runner` readiness (`runnerState == initialized && dispatcherAccepting`).

#### Boundaries & Gate
- **Scope Files:** `internal/runtime/dispatcher.go`, `internal/runtime/shard.go`, `internal/runtime/classify.go`, `internal/runtime/peer.go`, `internal/tgadapter/` (readiness hook).
- **Non-Goals:** No Class B coalescing; no second Dispatcher worker pool; no command parsing or middleware.
- **Required Tests:** Design Matrix Tests #10–#21, #26–#29, and #34. Test #33's actual Dispatcher integration is completed here; its Runner state-machine assertions were completed in P2-B.
- **Failure Scenarios:** Mixed-batch Class A failure; Class B burst saturation while Class A admits; queued Class A expiration before dequeue; uncooperative handler causing `ErrShutdownTimeout`; `foreign` channel-difference forwarding error boundary.
- **Exit Gate:** All Dispatcher `-race` and deterministic tests pass without fixed `time.Sleep`.

---

### 3.3 `P2-D` — Command Runtime

#### Internal Execution Order
1. `CommandContext` struct and immutable per-invocation construction.
2. Longest-prefix `CommandPrefixes` matcher and case normalization.
3. Pure-Go quoted-argument tokenizer (`ErrUnterminatedQuote`) and CLI flag parser (`ErrUnknownFlag`, `ErrDuplicateFlag`).
4. `Responder` (`Reply`, `Edit`, `EditOrReply`, `React`) with `FloodWaitMW`/RPC timeout adherence; `AutoDelete` contract only in P2-D, implementation deferred to P2-E.
5. `Middleware` pipeline in fixed order (`RecoveryMW` -> `LoggingMW` -> `ChatOptOutMW` -> `ScopeMW` -> `AuthMW` -> `AdminMW`).
6. `AdminCache` (`10s` TTL, bounded capacity, `singleflight` with detached `cacheRootCtx` + caller cancellation select, no transient error caching).

#### Boundaries & Gate
- **Scope Files:** `internal/runtime/context.go`, `internal/runtime/parser.go`, `internal/runtime/responder.go`, `internal/runtime/middleware.go`, `internal/runtime/admincache.go`.
- **Non-Goals:** No shell execution; no user-facing Phase 3 plugins (`help`, `ping`, `afk`, etc.).
- **Required Tests:** Design Matrix Tests #22, #30–#32, plus panic recovery, `AdminCache` invalidation vs in-flight RPC, and transient RPC error non-caching. For test #31, P2-D implements and tests `EditOrReply` and `React`; `AutoDelete` implementation is explicitly deferred to P2-E.
- **Failure Scenarios:** Unterminated quotes; unknown/duplicate flags; `#noub` opt-out bypass attempt; sudo user invoking owner-only or non-`addscmd` command; caller 1 cancelling `singleflight` while caller 2 awaits result.
- **Exit Gate:** `go vet ./...` and `go test -race -count=1 ./...` pass across all command runtime tests.

---

### 3.4 `P2-E` — Background Work & Plugin Substrate

#### Internal Execution Order
1. `TaskTracker` (`MaxConcurrentTasks`, single `mu` guarding `closing`, `active`, capacity, and `wg.Add(1)`, cooperative `Close(ctx)`).
2. Complete the previously declared `Responder.AutoDelete` implementation using `TaskTracker`; do not introduce an alternate timer/goroutine manager.
3. `appstore` schema in `migrations.Phase2()` (`plugins`, `sudo_users`, `sudo_commands`, `disabled_chats`, `plugin_config`).
4. `appstore` typed SQLite repository (`pools.Writer` / `pools.Reader`).
5. `plugins.Registry` compile-time registration with `ErrDuplicateCommand` rejection.
6. Startup hydration from `appstore` before `DispatcherAccepting = true`.
7. Serialized persist-plus-publish mutations (`Registry.mutationMu` + `revision`) for `EnablePlugin`, `DisablePlugin`, and `SetPluginConfig`.

#### Boundaries & Gate
- **Scope Files:** `internal/runtime/tasktracker.go`, `internal/runtime/responder.go` (AutoDelete integration only), `internal/store/migrations/`, `internal/store/appstore/`, `internal/plugins/registry.go`.
- **Non-Goals:** No runtime/dynamic plugin loading; no Phase 3 builtin plugins.
- **Required Tests:** Design Matrix Tests #23, #24, and the `AutoDelete` portion of #31, plus `TaskTracker` entry cleanup on completion and `appstore` migration upgrade from `migrations.Phase1()`.
- **Failure Scenarios:** `TaskTracker.Go()` racing `Close()`; task capacity exhaustion; `AutoDelete` scheduling rejected during shutdown or at task capacity; duplicate plugin command registration; simulated SQLite failure during `EnablePlugin` leaving `Registry` unchanged; concurrent `EnablePlugin`/`DisablePlugin` calls.
- **Exit Gate:** `go vet ./...` and `go test -race -count=1 ./...` pass; `Responder.AutoDelete` uses only `TaskTracker`; zero DDL outside `internal/store/migrations`.

---

### 3.5 `P2-F` — Integration & Final Acceptance

#### Scope & Verification Flow
Exercise the complete pipeline with controlled local/fake Telegram dependencies:
`Telegram update -> Runner readiness -> Dispatcher.Handle -> Classification + PeerKey -> Class A/B admission -> CommandContext -> Middleware -> Handler/Responder -> Acknowledgment -> gotd checkpoint handling`.

- **Required End-to-End Failure & Concurrency Scenarios:** Startup failure, corrupt checkpoint, queue saturation, ack timeout, `FloodWait`, handler error, shutdown during active updates, restart while background task runs, and concurrent plugin mutations.
- **Required Verification Commands:**
  ```bash
  gofmt -l <scoped-go-files>
  go vet ./...
  go test -count=1 ./...
  go test -race -count=1 ./...
  go build -o /tmp/orvex-phase2-check ./cmd/orvex
  git diff --check
  git status --short
  ```
- **Exit Gate:** All 34 Design Matrix tests pass under `-race`, observability/resource bounds verified, and final Phase 2 Acceptance Report published for independent audit.

---

## 4. Resource Bounds & Observability Budget

### 4.1 Cardinality & Resource Bounds
- **Dispatcher workers:** Fixed `NumShards` (1 worker per shard).
- **Per-shard queue:** Fixed `Q >= 4`; Class B capped at `floor(0.75 * Q)` per shard.
- **AdminCache:** Fixed `AdminCacheMaxEntries > 0`, TTL `10s`.
- **TaskTracker:** Fixed `MaxConcurrentTasks > 0`.
- **Registry:** Fixed compile-time plugin set.
- **SQLite:** Single writer pool, bounded reader pool (`Phase 1` invariants preserved).

### 4.2 Required Metrics (Low-Cardinality Labels Only)
Never attach `user_id`, `chat_id`, `message_id`, or raw update payloads to metric labels or logs:
- `dispatcher_class_a_admitted_total`
- `dispatcher_class_a_failed_total`
- `dispatcher_class_a_admission_timeout_total`
- `dispatcher_class_a_queue_expired_total`
- `dispatcher_class_a_handler_timeout_total`
- `dispatcher_class_b_admitted_total`
- `metric_class_b_shed_total`
- `metric_unexpected_updates_too_long_total`
- `dispatcher_queue_depth` (by shard/lane)
- `dispatcher_handler_duration`
- `metric_class_a_handler_error_total`
- `runner_generation`
- `runner_lifecycle_state`
- `tasktracker_active`
- `admin_cache_entries`
- `shutdown_duration`

Metric names are canonicalized to one emitted series per metric family. All labels remain low-cardinality; never use user, peer, message, plugin-name, or raw-payload labels.

---

## 5. Out-of-Scope Deferrals (Phase 3+)

Explicitly deferred out of Phase 2:
- **Phase 3 Builtin & Automation Plugins:** `help`, `status`/`enable`/`disable`, `sudo`/`addsudo`/`addscmd`, `ping`, `id`/`info`, `logs`/`setlvl`, `cancel`, `afk`, `pmpermit`, `notes`, moderation/fun plugins.
- **Later Phases / Non-MVP:** Downloader, inline companion bot, dynamic/runtime plugin loading, distributed task execution, multi-account orchestration.

---

## 6. AI Coding Agent Governance (Per Subphase)

1. **Mandatory Preflight:** Verify `git status`, `main` branch, `git pull --ff-only`, record exact `HEAD`, read `research.md`, `D09`–`D15`, approved `phase2-runtime-design.md`, and verify pinned `gotd/td` APIs (`0cf3869d`).
2. **Subphase Discipline:** Implement -> Test (`-race`) -> Self-review -> Commit -> Push -> Independent Review -> Corrective pass (only for blockers/acceptance issues) -> Close subphase.
3. **Mandatory Final Report Fields:** Starting HEAD, Final HEAD, Commit SHA, changed files, implemented features, added/modified APIs, executed tests and exact results, unexecuted tests, known limitations, acceptance matrix, and explicit confirmation that the next subphase has not started without authorization.
