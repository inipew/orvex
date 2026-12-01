# D12 — Resource and Performance Strategy

**Project:** ORVEX  
**Workstream:** R6 — Go Userbot Architecture Proposal  
**Deliverable ID:** D12  
**Master Specification:** [`research.md`](../../research.md)  
**Companion Documents:** [`08-architecture-proposal.md`](08-architecture-proposal.md) (D09), [`09-component-responsibility-matrix.md`](09-component-responsibility-matrix.md) (D10)  
**Date:** `2026-12-01`  
**Status:** Complete (Pending Review)

---

## 1. Bounded-Resource Principles

To achieve predictable memory and goroutine usage (preventing the unbounded module-level dicts/lists found in Ultroid/Userge and `gotd`'s `peers.InmemoryStorage`/`InmemoryCache`), every stateful ORVEX component must declare explicit bounds, ownership, and eviction/backpressure behavior.

---

## 2. Resource Budgets & Bounds

| Resource | Owner | Bound / Limit Policy | Eviction / Backpressure Behavior |
| --- | --- | --- | --- |
| **Update Dispatch Workers** | `runtime.Dispatcher` | Fixed `N` shard workers (e.g., `runtime.GOMAXPROCS(0)*2` or configurable `N`, **never** 1 goroutine per chat) | Sharded by `hash(chat_id) % N`; preserves per-chat ordering and cross-chat concurrency |
| **Per-Shard Update Queue** | `runtime.Dispatcher` | Bounded capacity `Q` per shard (e.g., `64`–`256` items) & `ClassAAckDeadline` (e.g., `10s`) | **Bounded Class A Ack & Bootstrap Policy (`C1-Final4` / `C1-Final5`):** `updates.Manager` uses `BeforeRun: updates.BeforeRunDrop` (never `BeforeRunPass` or `BeforeRunBuffer`). `updatestore` atomically persists **initial baseline** + **initialization marker**: fresh installs bootstrap via `UpdatesGetState`; previously initialized installs with missing/corrupt checkpoints **fail closed**; valid **existing checkpoints** reconcile via startup `getDifference` (`Forget: false`). Class B (coalescible ephemeral) is async and shed/coalesced above `75%` high-water mark (never blocking). Class A (must-not-drop) is synchronously acknowledged within a total **`ClassAAckDeadline`** covering queue admission/wait + worker scheduling + handler execution + completion acknowledgment; expiry triggers **handler cancellation** (`context.Context`), increments `dropped_critical_updates`, and returns an apply error to `updates.Manager` (`StopOnApplyError: true`). **Late completion** cannot reverse a reported timeout into success; handlers must be idempotent (`Forget: false` restart). |
| **Peer Identity (`peers.Storage`)** | `peerstore` | Persistent SQLite table (bounded by disk/retention policy, **never** arbitrary LRU eviction) | Retains `(peer_id, access_hash)` required by R1 `InputPeer` construction |
| **Peer Entity Cache (`peers.Cache`)** | `peerstore` | Bounded in-memory LRU/TTL cache (e.g., `maxEntries = 4096`, TTL `15m`) | Evicts LRU/expired full entity structs; misses fall back to `peers.Storage` / RPC |
| **Admin Permission Cache** | `runtime.Middleware` | Bounded 10s TTL cache (`maxEntries = 2048`) + `singleflight` | Prevents `GetParticipant` RPC storms while bounding memory |
| **`FLOOD_WAIT` Cooldown Map** | `tgadapter.FloodWaitMW` | Bounded map keyed by TL `TypeID()` (`maxMethods = 256`) + `overflowUntil` | Pre-flight checks `overflowUntil` then `cooldowns[id]` under lock (sleeps up to `MaxFloodWaitSleep` / `ctx.Done()`, fails fast above it). On `FLOOD_WAIT(d)`, purges expired entries first; if `id` exists or `len < maxMethods`, updates `max(existing, now+d)`. If full of active cooldowns (including concurrent race completions), **never evicts active entries**—instead atomically sets `overflowUntil = max(overflowUntil, now+d)` (emitting `floodwait_overflow_active`), blocking/failing-fast new requests until `now >= overflowUntil` so unrecorded `FLOOD_WAIT` methods cannot bypass protection; normal per-method tracking resumes automatically on expiry. In-flight wire RPCs cannot be recalled. |
| **Active Long-Running Tasks** | `runtime.TaskTracker` | Bounded `MaxActiveTasks` (e.g., `32`–`64`) | Rejects new long-running tasks with clear user feedback when full |
| **Media Upload / Download** | `gotd` `Uploader` / `Downloader` | Explicit `WithThreads` (e.g., `2`–`4`) + `downloader.Scheduler` in-flight limit + `bin.Pool` | Reuses 512 KiB buffers; caps concurrent part RPCs |
| **SQLite Connections (`C3-Final`)** | `internal/store` | **Split Writer/Reader WAL Pools:** `writeDB` (`SetMaxOpenConns(1)`, short tx `<50ms`) + `readDB` (`SetMaxOpenConns(4)`) | Per-connection PRAGMAs applied to **every** new connection via driver DSN `_pragma=` / connector hook (`journal_mode=WAL`, `busy_timeout=5000`, `synchronous=NORMAL`, plus `query_only=ON` on every `readDB` connection—never a single one-off `readDB.Exec`); periodic `wal_checkpoint(PASSIVE)` + `TRUNCATE` on clean shutdown |

---

## 3. Performance & Measurement Plan (Pre-Implementation)

- **Zero Premature Micro-Optimization:** Rely on `gotd/td`'s `bin.Pool` and sharded worker pool first; measure with `go test -bench` and `pprof` (heap/goroutine profiles) during Phase 2–4.
- **No Unbounded Goroutines:** Every background goroutine must be owned by a `context.Context`-scoped supervisor (`errgroup` / `WaitGroup`) and drain cleanly on shutdown.
