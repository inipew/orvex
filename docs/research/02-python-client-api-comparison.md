# R2 Research Report — Python Client API Research (Kurigram & Pyrogram)

**Project:** ORVEX  
**Deliverable ID:** D03 (incorporating R2 Deliverables: *Python Client API Comparison*, *Go API Design Candidates*, *Adopt / Adapt / Reject Matrix*)  
**Workstream:** R2 — Python Client API Research  
**Master Specification:** [`research.md`](../../research.md)  
**Baseline Reference:** [`00-research-baseline.md`](00-research-baseline.md) & [`01-mtproto-fundamentals.md`](01-mtproto-fundamentals.md)  
**Inspection Date:** `2026-12-01`  
**Status:** Complete (Pending Project Owner Review)

---

## 1. Executive Summary

Workstream R2 compares **Kurigram** (`kurigram-org/kurigram` @ `d34d1290`, `v2.2.28`, Layer 234) and **Pyrogram** (`pyrogram/pyrogram` @ `30de1e21`, `v2.0.106`, Layer 158) across client lifecycle, session/reconnect handling, update dispatching, filter composition, entity/message abstractions, RPC error handling, and media transfer—translating verified Python patterns into **Go API Design Candidates** for ORVEX.

### Key Verified Findings (Facts)

1. **Kurigram vs. Pyrogram Evolution:** While preserving Pyrogram's user-facing `Client` + decorator/filter ergonomics, Kurigram substantially hardened internals:
   - **`Session` (`session.py`):** Added `SessionState` enum, tracked tasks (`_create_tracked_task` / `_wait_pending_tasks`), `MsgFactory` clock reset on `BadMsgNotification.CLOCK_CODES`, `future_salts` scheduling (`_current_salt`), iterative `invoke()` retry (replacing Pyrogram's recursive `invoke()`), `BadMsgNotification.RESENDABLE_CODES` resend, and `FloodPremiumWait` handling.
   - **`Dispatcher` (`dispatcher.py`):** Replaced Pyrogram's per-worker `asyncio.Lock` acquisition on `add_handler`/`remove_handler` with copy-on-write (`_copy_groups()` + `threading.Lock`), added `ErrorHandler`, added `_accepting_updates` gating, and enabled `handler.check()` on `RawUpdateHandler`.
   - **Storage & Peers (`sqlite_storage.py`, `resolve_peer.py`):** Consolidated `FileStorage`/`MemoryStorage` into `sqlite_storage.py` (with `sessions`, `peers`, `usernames`, `update_state` tables) and added `_resolve_peer_from_message_cache()` to build `InputPeerUserFromMessage` / `InputPeerChannelFromMessage` for `min` peers.
2. **Protocol Fidelity Gap in Python Clients:** Even in Kurigram, `Client.handle_updates()` (`client.py:918-1043`) overwrites `update_state` as packets arrive rather than buffering out-of-order `pts`/`qts`/`seq` updates per R1's official two-phase algorithm, relying instead on `updates_watchdog()` and `recover_gaps()` (`recover_gaps.py`). ORVEX must **not** copy this shortcut.
3. **Go Ergonomics Translation:** Pyrogram/Kurigram's ergonomics rely heavily on Python-specific idioms—deep mixin inheritance (`class Client(Methods)`), active-record `Message` objects (`10,097` lines / `99` methods in Kurigram via `self._client`), operator overloading (`~`, `&`, `|`), and exception-based flow control (`StopPropagation`, `ContinuePropagation`). In Go, these should be **adapted** into composition, `context.Context`-aware handler signatures (`func(ctx *Context) error`), explicit predicate combinators (`And`, `Or`, `Not`), and explicit dispatch return signals rather than ported literally.

---

## 2. Research Scope

### Included in R2

Per [`research.md`](../../research.md) Section 3.1, 3.2, and Section 5 (`R2 — Python Client API Research`):

- Client lifecycle (`Client`, `start`, `stop`, `run`, `authorize`, `authorize_qr`, `load_session`).
- Session, transport reconnect, `BadMsgNotification`, `BadServerSalt`, and `FloodWait` handling.
- Update dispatching (`Dispatcher`, `groups`, `Handler`, `ErrorHandler`, `StopPropagation`, `ContinuePropagation`).
- Filter composition (`Filter`, `AndFilter`, `OrFilter`, `InvertFilter`, sync vs. async filters).
- Message, User, and Chat abstractions (`types.Message` methods and `_client` coupling).
- Peer and `min` entity resolution (`fetch_peers`, `resolve_peer`, `sqlite_storage`).
- Media upload and download (`save_file`, `download_media`, `get_file`, media DC sessions).
- Derivation of **Go API Design Candidates** and an **Adopt / Adapt / Reject Matrix**.

### Excluded from R2

- Userbot plugin ecosystems, commands, and UX (`Ultroid`, `Userge`, deferred to **R3**).
- `gotd/td` internal Go implementation (`telegram.Client`, `updates`, `peers`, deferred to **R4**).
- Final ORVEX architecture decisions or code/prototypes (deferred to **R5**/**R6**).

---

## 3. Baseline and Sources

| Project | Repository | Baseline Commit | Version / Tag | Layer | Key Inspected Files |
|---|---|---|---|---|---|
| **Kurigram** | `kurigram-org/kurigram` | `d34d12903438b560d48327ae7ae59f324f102d88` | `v2.2.28` | 234 | `pyrogram/client.py`, `pyrogram/session/session.py`, `pyrogram/dispatcher.py`, `pyrogram/filters.py`, `pyrogram/handlers/handler.py`, `pyrogram/storage/sqlite_storage.py`, `pyrogram/methods/advanced/{resolve_peer,recover_gaps,save_file}.py`, `pyrogram/methods/messages/download_media.py`, `pyrogram/types/messages_and_media/message.py` |
| **Pyrogram** | `pyrogram/pyrogram` | `30de1e21e3e8b5949971ba0bba56bb818ba43b71` | `v2.0.106` | 158 | `pyrogram/__init__.py`, `pyrogram/client.py`, `pyrogram/session/session.py`, `pyrogram/dispatcher.py`, `pyrogram/types/messages_and_media/message.py` |

---

## 4. Technical Findings (Deliverable: Python Client API Comparison)

### 4.1 Client Lifecycle, Session State, and Reconnect Ownership

| Lifecycle Phase / Aspect | Pyrogram (`30de1e21`) | Kurigram (`d34d1290`) |
|---|---|---|
| **Client Class & Entry** | `class Client(Methods)` (`1,048` lines); `start()`, `stop()`, `run()`, `idle()`, `compose()` | `class Client(Methods)` (`1,802` lines); adds `_rebuild_loop_bound_state()` and simplified `idle()` |
| **Startup Sequence** | `start()` → `load_plugins()` → `connect()` (`load_session()`, `Session.start()`) → `authorize()` if needed → `initialize()` (`dispatcher.start()`, `updates_watchdog`) | Same sequence (`methods/utilities/start.py`, `methods/auth/connect.py`, `methods/auth/initialize.py`), plus `authorize_qr()` and initial `updates.GetState()` persistence when local state is empty |
| **Session Startup (`Session.start`)** | Loops `while True:` connecting TCP, spawning `recv_worker`, sending `Ping` + `InvokeWithLayer(InitConnection(GetConfig))`, spawning `ping_worker`; sets `is_started` | Explicit `SessionState`: `STOPPED` → `STARTING`, connects TCP, spawns `recv_worker`, sends `Ping` + `InvokeWithLayer(InitConnection(GetConfig))` (unless `is_cdn`), spawns `ping_worker`, transitions to `STARTED`, sets `is_started`, invokes `connect_handler` |
| **Shutdown Sequence (`Client.stop`)** | `terminate()` (`storage.save()`, `dispatcher.stop()`, stop media/extra sessions, cancel `updates_watchdog`) → `disconnect()` (`session.stop()`, `storage.close()`) | Same sequence (`methods/utilities/stop.py`, `methods/auth/terminate.py`, `methods/auth/disconnect.py`), plus `block=False` option and `FinishTakeoutSession` |
| **Session Shutdown & Task Failure** | `Session.stop()` clears `is_started`, awaits `ping_task` and `recv_task` directly (`await self.ping_task`—a failed worker exception can abort `stop()`), and leaves `handle_packet` tasks untracked | `Session.stop()` sets `_must_stay_stopped = True` before `_stop()`. `_stop()` transitions to `STOPPING`, clears `is_started`/`stored_msg_ids` (keeping `pending_acks`), fails all pending `results` waiters with `TimeoutError`, awaits `ping_task`/`recv_task` via `_wait_worker()` (`asyncio.wait`, logging worker exceptions without aborting shutdown), drains `pending_tasks` in `_wait_pending_tasks()` (`STOP_TIMEOUT` per round, cancelling stragglers and logging exceptions), transitions to `STOPPED`, and invokes `disconnect_handler` |
| **Reconnect Ownership & Trigger** | `Session.restart()` calls `stop()` then `start()` without a lock; triggered by `recv_worker` on EOF/4-byte transport error | `Session.restart()` is serialized by `restart_lock` and checks `_must_stay_stopped` between `_stop()` and `start()`. Triggered at the **Session boundary** by `recv_worker` (EOF/transport error), `handle_packet` (unpack `ValueError` or `MAX_CONSECUTIVE_IGNORED` security mismatches), or `Session.start()` (transient `OSError`/`RPCError`/resendable `BadMsgNotification`) |
| **Crypto Executor** | Global `pyrogram.crypto_executor = ThreadPoolExecutor(1)` in `pyrogram/__init__.py` | Per-protocol/connection `self.connection.protocol.crypto_executor` |

**Observation:** Mixing 100+ methods onto a single `Client` via multiple inheritance works in Python but creates a monolithic God-object surface and couples every helper directly to `Client` state. Conversely, Kurigram's explicit `SessionState` transitions, `_wait_worker` exception isolation, `_wait_pending_tasks` draining, and `restart_lock` + `_must_stay_stopped` ordering provide a clear ownership model for session lifecycle and reconnect.

### 4.2 Separation of RPC Error Mapping, Retry Policy, and Dispatcher `ErrorHandler`

Kurigram and Pyrogram separate error handling across three distinct boundaries (which must not be conflated in ORVEX):

| Mechanism / Layer | Pyrogram (`30de1e21`) | Kurigram (`d34d1290`) | Responsibility & Boundary |
|---|---|---|---|
| **1. Telegram RPC Error Mapping** (`errors/rpc_error.py`) | `RPCError.raise_it()` maps `[code message]` to generated `RPCError` subclasses | Same core design; adds `STRING_PARAMETER_PREFIXES`, `raw` error preservation, `is_unknown`, and `UnknownError` logging to `unknown_errors.txt` | **Translation only:** turns wire `rpc_error` into typed errors (`BadRequest`, `Unauthorized`, `Forbidden`, `FloodWait`, etc.). |
| **2. RPC Retry & `FloodWait` Policy** (`session.py: Session.invoke`) | Recursive `invoke()` retries `(OSError, InternalServerError, ServiceUnavailable)` up to `retries`; sleeps on `FloodWait <= sleep_threshold`; `BadMsgNotification` only logs in `send()` | Iterative `invoke()` loop retries `(OSError, InternalServerError, ServiceUnavailable)` (`retry_delay` backoff), `BadMsgNotification.RESENDABLE_CODES` (with clock reset on `CLOCK_CODES`), and sleeps on `(FloodWait, FloodPremiumWait)` if `amount <= sleep_threshold` | **Single RPC admission/retry boundary:** non-retryable errors (`400 BadRequest`, `401 Unauthorized`, `403 Forbidden`, `404 NotFound`, `406 AuthKeyDuplicated`, `FloodWait > sleep_threshold`) are raised directly to the caller. |
| **3. Dispatcher `ErrorHandler`** (`dispatcher.py`) | None (exceptions in callbacks are logged in `handler_worker`) | `ErrorHandler` (`handle_update_handler_exception`) catches exceptions escaping `handler.callback` | **Update-callback boundary only:** handles plugin/handler exceptions; **not** an RPC error mapper or retry engine. |

### 4.3 Update Delivery & Dispatcher (`dispatcher.py`)

Both libraries route updates through: `Session.handle_packet()` → `Client.handle_updates()` → `Dispatcher.enqueue()` → `asyncio.Queue` → `workers` pool (`handler_worker`) → `update_parsers[type(update)]` → ordered `groups`.

- **Group Execution Semantics:**
  - `groups` is sorted by integer key (`..., -1, 0, 1, ...`).
  - Within each group, handlers are tested sequentially (`handler.check(client, parsed_update)`).
  - The **first** matching handler in a group runs its callback and then `break`s out of that group's loop (advancing to the next group).
  - Raising `ContinuePropagation` continues testing remaining handlers in the **same** group; raising `StopPropagation` aborts all remaining groups.
- **Kurigram Improvements over Pyrogram:**
  - **Concurrency:** Pyrogram acquired every worker's `asyncio.Lock` asynchronously on `add_handler`/`remove_handler`; Kurigram uses copy-on-write (`_copy_groups()` protected by `_groups_lock`) so workers iterate an immutable snapshot without locking.
  - **Error Handling:** Kurigram adds `ErrorHandler` (`handle_update_handler_exception`) to intercept exceptions raised by update handlers.
  - **Raw Filters:** Kurigram runs `handler.check()` on `RawUpdateHandler`; Pyrogram bypassed `check()` for `RawUpdateHandler`.
- **Protocol Gap:** `Client.handle_updates()` in both clients does not implement R1's full `pts`/`qts`/`seq` reordering buffer; it updates `storage` immediately and relies on `updates_watchdog()` + `recover_gaps()` (`kurigram/pyrogram/methods/advanced/recover_gaps.py`) for offline/idle catch-up.

### 4.4 Filter Composition (`filters.py`)

- **Design:** `Filter` base class implements `__call__(client, update) -> bool` and overloads `~` (`InvertFilter`), `&` (`AndFilter`), and `|` (`OrFilter`).
- **Evaluation:** `AndFilter` and `OrFilter` short-circuit asynchronously; `_resolve_filter()` inspects `inspect.iscoroutinefunction(flt.__call__)` and offloads synchronous custom filters to `client.executor` (thread pool).
- **Strength:** Declarative, composable predicates (`filters.private & filters.command("ping") & ~filters.bot`) keep handler registration concise and readable.

### 4.5 Message, Entity, and Peer Abstractions

- **Active-Record `Message` (`message.py`):**
  - Pyrogram: `3,590` lines, `41` methods (measured via line count and `^    (async )?def ` on `pyrogram/types/messages_and_media/message.py`).
  - Kurigram: `10,097` lines, `99` methods (measured via the same rule). *(These counts illustrate scale and coupling rather than serving as sole proof of design quality.)*
  - Every `Message` holds `self._client` so handlers can call `await message.reply_text(...)`, `await message.edit_text(...)`, `await message.delete()`, `await message.download()`.
  - **Tradeoff:** High ergonomics for simple scripts, **but** couples passive data structs to live client/network state, inflates `Message` size/complexity, and complicates unit testing without mocking `Client`.
- **Peer & `min` Resolution (`resolve_peer.py`, `fetch_peers`, `sqlite_storage.py`):**
  - `fetch_peers()` skips `min` constructors (`if getattr(peer, "min", False): is_min = True; continue`) so full `access_hash` values in SQLite `peers` are never overwritten.
  - Kurigram's `resolve_peer()` falls back to `_resolve_peer_from_message_cache()` to synthesize `InputPeerUserFromMessage` / `InputPeerChannelFromMessage` from `self.message_cache._cache` when a `min` user/channel is not in `peers`.

### 4.6 Media Upload & Download (`save_file.py`, `download_media.py`)

- **Upload (`save_file.py`):** Uses `512 KB` parts; chooses `SaveFilePart` (`<= 10 MiB`, `1` worker + MD5) vs. `SaveBigFilePart` (`> 10 MiB`, `4` workers over bounded `asyncio.Queue(1)`). Allocates a dedicated media session via `get_session(dc_id, is_media=True)` and supports `progress` callbacks + `StopTransmission` cancellation.
- **Download (`download_media.py` / `get_file()`):** Streams `1 MiB` chunks from the target file DC (`is_media=True`), supporting disk (`PathType`), in-memory (`BytesIO`), and async generator streaming (`stream_media`).

---

## 5. Source Code Evidence

- `kurigram/pyrogram/session/session.py` (`d34d1290`): `SessionState` (`L60`), `_create_tracked_task` (`L191–L200`), `_wait_pending_tasks` (`L202–L217`), `start` (`L219–L311`), `stop`/`_stop`/`_wait_worker`/`restart` (`L313–L400`), `handle_packet` (`L402–L541`, clock reset `L427–L439`, `BadServerSalt` `L509–L517`), `send` (`L655–L714`), `invoke` (`L715–L780`).
- `kurigram/pyrogram/methods/utilities/{start,stop}.py` & `kurigram/pyrogram/methods/auth/{connect,disconnect,initialize,terminate}.py` (`d34d1290`): Client startup/shutdown orchestration.
- `kurigram/pyrogram/errors/rpc_error.py` (`d34d1290`): `_split_error_message` (`L57–L89`), `RPCError.raise_it` (`L180–L223`).
- `pyrogram/pyrogram/session/session.py` (`30de1e21`): `handle_packet` (`L186–L270`), `recv_worker` (`L293–L315`), `send` (`L317–L366`), `invoke` (`L368–L412`).
- `kurigram/pyrogram/dispatcher.py` (`d34d1290`): `enqueue` (`L443–L456`), `_copy_groups` (`L478–L480`), `handler_worker` (`L482–L550`), `handle_update_handler_exception` (`L552–L580`).
- `pyrogram/pyrogram/dispatcher.py` (`30de1e21`): `add_handler` (`L169–L184`), `handler_worker` (`L202–L259`).
- `kurigram/pyrogram/filters.py` (`d34d1290`): `Filter` (`L66–L77`), `_resolve_filter` (`L80–L92`), `InvertFilter` / `AndFilter` / `OrFilter` (`L95–L130`).
- `kurigram/pyrogram/client.py` (`d34d1290`): `fetch_peers` (`L851–L916`), `handle_updates` (`L918–L1043`).
- `kurigram/pyrogram/methods/advanced/resolve_peer.py` (`d34d1290`): `_resolve_peer_from_message_cache` (`L31–L100`), `resolve_peer` (`L102–L245`).
- `kurigram/pyrogram/methods/advanced/save_file.py` (`d34d1290`): `save_file` (`L81–L276`, `512 KB` parts, `asyncio.Queue(1)`, `4` workers for `is_big`).
- `kurigram/pyrogram/storage/sqlite_storage.py` (`d34d1290`): `SCHEMA` (`L43–L80`).

---

## 6. Architecture Analysis: Go API Design Candidates (Deliverable: Go API Design Candidates)

Translating Kurigram's strengths to idiomatic Go (while avoiding Python-specific anti-patterns):

1. **Candidate 1 — Explicit `Context`-Bound Handler API (Replacing Active-Record `Message._client`):**
   - Instead of embedding a `Client` pointer inside a 100-method `Message` struct, keep decoded `Message` / `Chat` / `User` structs **pure data** (immutable/testable), and pass an execution-scoped `*orvex.Context` (wrapping `context.Context`, decoded update/message, peer/reply helpers, and bounded client facade) to handlers:
     ```go
     type HandlerFunc func(ctx *Context) error
     ```
   - Helpers like `ctx.Reply(text)` or `ctx.Edit(text)` preserve Pyrogram-like ergonomics without polluting data models with network dependencies.
2. **Candidate 2 — Composable Predicate Functions (Replacing Operator-Overloaded `Filter` Classes):**
   - Because Kurigram supports both synchronous and asynchronous filters (`_resolve_filter()`), two Go design candidates should be evaluated (final choice deferred to R5/R6):
     - **Option A — Pure Synchronous Predicate:** `type Filter func(ctx *Context) bool` — simplest and zero-overhead for local message/peer/command checks (`And`, `Or`, `Not`), but cannot propagate evaluation errors or `context.Context` cancellation for external lookups.
     - **Option B — Context-Aware Fallible Predicate:** `type Filter func(ctx context.Context, upd *Context) (bool, error)` — supports cancellation and external/DB-backed checks (e.g., permission/state lookups) with explicit error propagation, at the cost of slightly heavier call sites.
   - Both preserve short-circuit boolean composition (`And`, `Or`, `Not`) without reflection or operator overloading.
3. **Candidate 3 — Ordered Handler Groups with Explicit Return Signals (Replacing `StopPropagation` Exceptions):**
   - Keep Pyrogram/Kurigram's **priority-group** model (`group int`, first match per group) with explicit return signals (`ActionNextGroup`, `ActionContinueGroup`, `ActionStop`) instead of exception-based flow control.
   - For registry synchronization, Kurigram's copy-on-write snapshot (`_copy_groups()`) is a strong candidate when reads dominate and mutations are rare (provided snapshots remain strictly immutable after publication); a `sync.RWMutex`-guarded registry remains an explicit alternative if dynamic registration is frequent. Validation is deferred to design/benchmarking.
4. **Candidate 4 — Modular Service Facades (Replacing `class Client(Methods)` Mixin Monolith):**
   - Group operations into focused, small interfaces/services (`Messages`, `Peers`, `Media`, `Auth`) rather than a 100+ method God-struct.
5. **Candidate 5 — Context-Aware Error & `FloodWait` Boundary:**
   - Surface typed Go errors (`errors.As` for `FloodWait`, `RPCError`) and make `sleep_threshold`-style auto-wait configurable per policy/context, always respecting `ctx.Done()` cancellation rather than blind `time.Sleep`.

---

## 7. Performance and Resource Considerations

- **Bounded Queues, Workers & Media Transfer Separation:** Kurigram's `save_file` (`asyncio.Queue(1)`, `4` workers for `>10 MiB`) and `Dispatcher` (`workers` pool) demonstrate bounded concurrency. In ORVEX, dedicated media sessions should isolate bulk transfers from update delivery, with bounded chunk/RPC concurrency, unified cancellation/cleanup, and **no** duplicated retry/admission engine inside media workers (all RPC retries/FloodWait belong to the single RPC boundary). The exact worker count (such as Kurigram's `4`) is an undetermined tunable parameter, not a fixed ORVEX constant.
- **Go Concurrency vs. Python GIL (Facts vs. Recommendations):**
  - *Runtime Fact:* Unlike CPython, Go has no Global Interpreter Lock (GIL), so goroutines can execute concurrently and in parallel across CPU cores without a single-thread `crypto_executor` workaround.
  - *Recommendation:* Cryptographic operations (such as AES-IGE) and handler execution still consume CPU and memory; concurrency must still be explicitly bounded by resource budgets and verified with measurements/benchmarks rather than assuming parallel execution is free.
- **Copy-on-Write vs. Lock-Based Handler Registry:** Kurigram's `_copy_groups()` makes reads lock-free at the cost of snapshot allocation on mutation and requires strict post-publication immutability. It is a strong candidate (e.g., via `atomic.Pointer` in Go) when handler mutations are rare, alongside a `sync.RWMutex` registry alternative; final selection requires design/benchmark validation.

---

## 8. Security Considerations

- **License Boundary:** Both Kurigram and Pyrogram are **LGPL-3.0-or-later**. ORVEX will study and adapt API *concepts* only, writing 100% original Go code.
- **Peer `access_hash` Hygiene:** Kurigram's `fetch_peers()` correctly refuses to overwrite full cached `access_hash` values with `min` constructors; ORVEX must enforce the same priority rule (`Full > Min > From-message > Zero`).

---

## 9. Adopt / Adapt / Reject Decisions (Deliverable: Adopt / Adapt / Reject Matrix)

| Pattern / Mechanism | Source | Decision | Rationale & Go Adaptation |
|---|---|---|---|
| **Priority-grouped handler dispatch** (first match per group) | Pyrogram & Kurigram (`dispatcher.py`) | **Adapt** | Cleanly models middleware/command priority; replace `StopPropagation`/`ContinuePropagation` exceptions with explicit Go return values. |
| **Copy-on-write handler groups + `ErrorHandler`** | Kurigram (`dispatcher.py`) | **Adapt** | Strong candidate for read-heavy dispatch if snapshots remain immutable and mutations are rare; evaluate against `sync.RWMutex` in R5/R6. Keep `ErrorHandler` strictly for callback exceptions. |
| **Composable boolean filters** (`And`, `Or`, `Not`) | Pyrogram & Kurigram (`filters.py`) | **Adapt** | Evaluate pure sync `func(*Context) bool` vs. context-aware `func(context.Context, *Context) (bool, error)` in R5/R6. |
| **Tracked session tasks & `SessionState` lifecycle** | Kurigram (`session.py`) | **Adopt** | Essential for graceful shutdown (`_wait_worker`, `_wait_pending_tasks`) and leak-free goroutine/task ownership. |
| **Dedicated media DC sessions + bounded transfer** | Pyrogram & Kurigram (`save_file.py`) | **Adopt** | Separate media path from update delivery with bounded chunk/RPC concurrency and cancellation; keep worker count tunable and reuse the single RPC retry/FloodWait boundary. |
| **`min` peer protection + `*FromMessage` fallback** | Kurigram (`client.py`, `resolve_peer.py`) | **Adapt** | Keep peer identity, full/`min` `access_hash`, and `*FromMessage` context strictly separated; back `*FromMessage` with a **bounded, lifecycle-aware message-reference cache** (consider persistence only if a concrete recovery need is verified). |
| **Active-record `Message` with `_client` back-reference** | Pyrogram & Kurigram (`message.py`) | **Reject** | Couples data structs to network/client state (`10,097` lines). Use pure data structs + `*orvex.Context` helpers instead. |
| **`class Client(Methods)` giant mixin inheritance** | Pyrogram & Kurigram (`client.py`) | **Reject** | Creates a monolithic God-object; use modular Go services/facades. |
| **Exception-based flow control** (`StopPropagation`, etc.) | Pyrogram & Kurigram (`__init__.py`) | **Reject** | Non-idiomatic and costly in Go; use explicit return signals. |
| **Overwrite-on-arrival `handle_updates` without `pts`/`qts`/`seq` gap buffer** | Pyrogram & Kurigram (`client.py`) | **Reject** | Violates R1's two-phase ordering and gap-recovery specification. |

---

## 10. Known Limitations

1. **Static Source Inspection:** Findings in R2 are derived from reading the pinned source trees (`d34d1290` and `30de1e21`), not live runtime profiling of Python processes.
2. **`gotd/td` Comparison Deferred:** Whether `gotd/td` already provides some of these primitives (e.g., `updates` manager, `peers` manager, `uploader`/`downloader`, `tgerr`) is intentionally deferred to **R4**.

---

## 11. Unresolved Questions

1. How does Kurigram's `recover_gaps()` (`recover_gaps.py`) handle `differenceTooLong` and channel `pts` pagination compared to R1's specification, and is any edge case worth noting for R4/R5? *(Can be cross-checked if needed in R5).*
2. Which userbot-level decorators, command prefix conventions, and plugin registries are layered on top of Pyrogram/Telethon by `Userge` and `Ultroid`? *(To be investigated in **R3**).*

---

## 12. Recommendations

1. **Adopt the `*orvex.Context` + Pure Data Model** for ORVEX's Go plugin/handler API rather than porting Pyrogram's active-record `Message` class.
2. **Evaluate Copy-on-Write vs. Lock-Based Handler Groups + `ErrorHandler`** (strictly separating callback exceptions from RPC retry/mapping) in R5/R6.
3. **Proceed to Workstream R3 (`Userbot Feature and UX Research` — Ultroid & Userge) Upon Approval:** Stop after R2 and await explicit project owner review.

---

## 13. Conclusion

Workstream **R2 — Python Client API Research** is **Complete** (pending project owner review). All nine R2 research questions and all three R2 deliverables (*Python Client API Comparison*, *Go API Design Candidates*, and *Adopt / Adapt / Reject Matrix*) have been completed with traceable source-code evidence from `kurigram` (`d34d1290`) and `pyrogram` (`30de1e21`).
