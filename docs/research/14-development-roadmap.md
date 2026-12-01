# D15 — Development Roadmap

**Project:** ORVEX  
**Workstream:** R6 — Go Userbot Architecture Proposal  
**Deliverable ID:** D15  
**Master Specification:** [`research.md`](../../research.md)  
**Date:** `2026-12-01`  
**Status:** Complete (Pending Review)

> **Governance Gate:** **Production development is NOT AUTHORIZED.** Execution of Phase 0–4 below may begin **only** after explicit project owner approval of **R6 (`D09`–`D15`)**.

---

## Phase 0 — Repository & Toolchain Foundation

- **Scope:** Initialize `go.mod` (`go >= 1.26.0`), `cmd/orvex/`, `internal/config/`, `internal/observability/` (structured logger + secret redaction), SQLite migration runner, and CI lint/test/`govulncheck` workflow.
- **Exit Gate:** `go test ./...` passes on config & redaction unit tests; zero business logic yet.

## Phase 1 — `gotd/td` Substrate & Thin Adapters

- **Scope:** Implement `sessionstore` (versioned AES-256-GCM + key rotation + `O_EXCL` temp/fsync/`0700` dir/`0600` file/symlink check/atomic rename), `peerstore` (SQLite `peers.Storage` + bounded LRU/TTL `peers.Cache`), `updatestore` (`updates.StateStorage`), split SQLite writer/reader WAL pools with per-connection PRAGMA initialization, `tgadapter.FloodWaitMW` (method-scoped `TypeID()` cooldown with atomic `overflowUntil` fail-closed capacity), and `tgadapter.Runner` (auth flow + `Client.Run` + `updates.Manager` with `BeforeRun: updates.BeforeRunDrop` + `StopOnApplyError: true` + `Forget: false` restart + `peers.Manager`).
- **Exit Gate:** Unit tests (with `-race`) verify encrypted session envelope round-trips, key rotation (`ORVEX_SESSION_PREV_KEY_FILE`), `0700` dir vs. `0600` file enforcement & symlink rejection, `peers.Cache` eviction without `peers.Storage` loss, `FloodWaitMW` concurrent same-method cooldown + `ctx.Done()` cancellation + `MaxFloodWaitSleep` fail-fast + multi-method concurrent race near/at `maxMethods` verifying `overflowUntil` activation without active-cooldown eviction and clean recovery on expiry, split WAL concurrent reads + write rejection on every `readDB` connection, and `updates.Manager` negative-sequence payload handling via `tgmock`/`tgtest`.

## Phase 2 — Userbot Runtime, Middleware & Plugin Registry

- **Scope:** Implement `runtime.Dispatcher` (bounded sharded worker pool + Class A bounded synchronous ack under `ClassAAckDeadline` with **handler cancellation** & **late completion** rejection / Class B async shedding, guarded by `Manager`-active invariant and atomic **initialization marker** + **initial baseline** in `updatestore`), `CommandContext` flag parser, `Responder` (`EditOrReply`/`AutoDelete`), `Middleware` pipeline (scope, `#noub`/disabled chats, `addsudo`+`addscmd`, bounded 10s admin TTL cache + `singleflight`), `TaskTracker` (`context.WithCancel`), and `plugins.Registry` synchronized with `appstore` (durable source of truth).
- **Exit Gate:** Table-driven and integration tests with `-race` verify:
  - **Bootstrap & Checkpoint (`C1-Final4`):** (1) fresh installation successfully bootstraps **initial baseline** + **initialization marker** atomically; (2) bootstrap failure does not mark initialization complete; (3) previously initialized installation with missing checkpoint fails closed; (4) previously initialized installation with invalid/corrupt checkpoint fails closed; (5) valid **existing checkpoint** follows `BeforeRunDrop` + startup `getDifference`; (6) no test assumes first-bootstrap pre-`Run` updates are guaranteed to be replayed.
  - **Class A Bounded Ack (`C1-Final5`):** (1) handler completes before `ClassAAckDeadline`; (2) handler exceeds `ClassAAckDeadline`; (3) handler observes **handler cancellation** (`<-ctx.Done()`); (4) handler ignores cancellation and completes late (**late completion**); (5) **late completion** cannot produce a successful acknowledgment after timeout; (6) failed or timed-out apply does not advance checkpoint on `gotd`-guaranteed apply paths; (7) restart remains compatible with `Forget: false`, `BeforeRunDrop`, and idempotent handlers.
  - **Runtime & Middleware:** flag parsing, permission/sudo isolation, panic `recover()`, and `cancel` propagation.

## Phase 3 — MVP Core & Userbot Plugins

- **Scope:** Implement builtin MVP plugins (`help` with `CommandMeta` + fuzzy match, `status`/`enable`/`disable`, `sudo`/`addsudo`/`addscmd`, `ping`, `id`/`info`, `logs`/`setlvl`, `cancel`) and MVP automation (`afk`, `pmpermit`, `notes`) backed by `appstore`.
- **Exit Gate:** End-to-end handler tests using mock `tgadapter` verify all MVP commands, bounded state, and graceful shutdown drain.

## Phase 4 — Hardening & Post-MVP Evaluation

- **Scope:** Run `pprof` heap/goroutine profiling under simulated update bursts, finalize SBOM/license verification, and evaluate deferred Post-MVP candidates (companion bot inline menus, i18n, group moderation, external media/FFmpeg wrappers).
- **Exit Gate:** Predictable memory/goroutine bounds verified under load before adding Post-MVP modules.
