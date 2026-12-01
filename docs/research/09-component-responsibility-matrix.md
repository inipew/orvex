# D10 — Component Responsibility Matrix

**Project:** ORVEX  
**Workstream:** R6 — Go Userbot Architecture Proposal  
**Deliverable ID:** D10  
**Master Specification:** [`research.md`](../../research.md)  
**Companion Architecture:** [`08-architecture-proposal.md`](08-architecture-proposal.md) (D09)  
**Date:** `2026-12-01`  
**Status:** Complete (Pending Review)

---

## 1. Component Responsibility Matrix

| Component | Layer | Single Responsibility | Owned State / Resources | Upstream / Collaborators | Explicit Non-Overlap Guarantee |
| --- | --- | --- | --- | --- | --- |
| **`gotd/td` (`telegram.Client`)** | Substrate | MTProto 2.0 transport, encryption, PFS renewal, `rpc.Engine` correlation/retry, `*_MIGRATE` routing, `dcPoolCache` | TCP/WS sockets, `mtproto.Conn`, `rpc.Engine`, DC sub-conns | Telegram DCs | ORVEX does **not** instantiate `mtproto.Conn` or `rpc.Engine` or build a second retry/RPC engine |
| **`gotd/td` (`updates.Manager`)** | Substrate | `pts`/`qts`/`seq`/channel gap detection, `getDifference` recovery, `HandleAffected` (`StopOnApplyError: true`, `BeforeRunDrop`) | `sequenceBox`, `gapBuffer`, `chDiffSem` | `telegram.Client`, `updatestore` | ORVEX does **not** re-implement `pts`/`qts`/`seq` state boxes; pre-`Run` updates dropped via `BeforeRunDrop` (reconciled on `Run` when valid **existing checkpoint** exists; **initial baseline** via `UpdatesGetState` only on fresh installation without **initialization marker**) |
| **`gotd/td` (`peers.Manager`)** | Substrate | Entity/username/phone resolution, `access_hash_feeder`, `min_backfill` | Resolution orchestration | `telegram.Client`, `peerstore` | ORVEX does **not** duplicate peer resolution or `*FromMessage` logic |
| **`gotd/td` (`uploader` / `downloader`)** | Substrate | Chunked file upload/download, `bin.Pool`, CDN redirect, hash verify | Transfer buffers (`bin.Pool`), part workers | `telegram.Client` | ORVEX does **not** build a second downloader/uploader runtime |
| **`tgadapter.Runner` & `FloodWaitMW`** | Adapter | Wire `telegram.Client`, auth flow, `updates.Manager` (`BeforeRunDrop`, `StopOnApplyError: true`, `Forget: false` restart), graceful stop, and **method-scoped** `FLOOD_WAIT` policy | Bounded per-method cooldown map + `overflowUntil` | `gotd/td`, `sessionstore`, `peerstore`, `updatestore` | Thin policy layer over `gotd` errors only; no retry loop duplication; never re-opens `BeforeRunPass` on restart |
| **`sessionstore`** | Persistence | Atomic, `fsync`-durable, `0600`-enforced, encrypted `session.Storage` | Encrypted session file / DB record | `internal/store` | Sole owner of persisted `AuthKey` & DC keys |
| **`peerstore` (`Storage` + `Cache`)** | Persistence | Separate persistent `peers.Storage` (`InputPeer` hashes) and bounded `peers.Cache` | SQLite peer table + bounded LRU/TTL entity map | `internal/store` | `Storage` never LRU-evicted; `Cache` strictly bounded |
| **`updatestore`** | Persistence | Persist `pts`, `qts`, `seq`, channel `pts`, and **initialization marker** (`init_completed`) atomically in SQLite | SQLite update-state + initialization-marker rows | `internal/store` | Sole owner of durable update cursors and **initialization marker**; fails closed if marker exists without valid checkpoint |
| **`appstore`** | Persistence | Typed repositories for sudo users/commands, plugin enable/disable, AFK, PM Permit, notes | SQLite app tables | `internal/store` | Separated by domain contract; no universal `Store` god-interface |
| **`runtime.Dispatcher`** | Runtime | Classify updates, shard by `chat_id` into bounded queues/workers, enforce Class A bounded synchronous ack (`ClassAAckDeadline`) & **handler cancellation** | `N` shard workers + bounded queues (cap `Q`) | `updates.Manager`, `runtime.Router` | Class B/C never block `updates.Manager`; Class A awaits worker completion up to `ClassAAckDeadline`, propagates timeout/errors to `StopOnApplyError`, and rejects **late completion** reversal; no unbounded per-chat goroutines |
| **`runtime.Router` & `Middleware`** | Runtime | Prefix/command matching, flag parsing, scope/sudo/`addscmd`/admin TTL cache checks | Bounded 10s admin perm cache + `singleflight` | `appstore`, `tgadapter` | Centralizes auth/scope checks; plugins never re-implement auth |
| **`runtime.TaskTracker`** | Runtime | Track cancellable long-running command `context.WithCancel` handles | Bounded active task map (`MaxActiveTasks`) | `runtime.Router`, `cancel` cmd | Single task-cancellation registry; no separate `TaskEngine` |
| **`plugins.Registry`** | Plugin | Runtime representation of compile-time registered plugins, `CommandMeta`, and cached activation state | Static plugin slice/map + in-memory `Enabled` cache | `appstore` (durable source of truth) | No dynamic `pip`/`git` loading; no duplicate registry |
| **`plugins` (Core & Userbot)** | Application | Implement MVP userbot commands (`help`, `status`, `sudo`, `afk`, `pmpermit`, `notes`, etc.) | Plugin-local config via `appstore` | `runtime`, `tgadapter.Responder` | Zero direct `mtproto`/`rpc` calls; zero struct monkey-patching |
| **`observability`** | Operations | Structured logging, secret/PII redaction, runtime log-level control (`setlvl`) | Logger instance + atomic level | `cmd/orvex` | Sole logging/redaction configuration owner |
