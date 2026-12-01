# D08 — Cross-Reference Architecture Analysis

**Project:** ORVEX  
**Workstream:** R5 — Cross-Reference Architecture Analysis  
**Deliverable ID:** D08 (incorporating *Cross-Reference Analysis*, *Architecture Decision Candidates*, and *Adopt / Adapt / Reject Report* per `research.md` R5)  
**Master Specification:** [`research.md`](../../research.md)  
**Inputs:** `D01` ([00-research-baseline.md](00-research-baseline.md)), `D02` ([01-mtproto-fundamentals.md](01-mtproto-fundamentals.md)), `D03` ([02-python-client-api-comparison.md](02-python-client-api-comparison.md)), `D04` ([03-ultroid-feature-ux-study.md](03-ultroid-feature-ux-study.md)), `D05` ([04-userge-feature-architecture-study.md](04-userge-feature-architecture-study.md)), `D07` ([05-feature-inventory.md](05-feature-inventory.md)), `D06` ([06-gotd-technical-assessment.md](06-gotd-technical-assessment.md))  
**Date:** `2026-12-01`  
**Status:** Complete (Pending Review)

> **Governance Note:** R5 synthesizes approved R1–R4 findings into **Architecture Decision Candidates** and **Component Responsibility Boundaries** for R6. Candidates from D07 and R2–R4 are evaluated inputs—**not** final R6 architecture decisions. No production code or dependencies are authorized.

---

## 1. Executive Summary

Cross-referencing Telegram MTProto 2.0 requirements (**R1**), Python client APIs (**R2**: Kurigram/Pyrogram), userbot feature/UX patterns (**R3**: Ultroid/Userge), and `gotd/td` (**R4**) yields a clear architectural synthesis for ORVEX:

1. **`gotd/td` Covers the Protocol & Recovery Core:** Unlike Kurigram (which overwrites `update_state` on arrival and relies on a watchdog) or Ultroid (which disconnects the client on `FloodWaitError`), `gotd/td` natively implements MTProto 2.0, PFS, DC migration, `rpc.Engine`, `updates.Manager` (`sequenceBox` + `getDifference`), `peers.Manager`, and chunked media transfer at Layer **234**. ORVEX must **not** duplicate these engines.
2. **ORVEX Owns Three Missing Substrate Adapters + the Userbot Runtime:** None of the references solve ORVEX's exact combination of requirements: (a) atomic, permission-enforced, encrypted-at-rest `session.Storage`; (b) **separated** persistent `peers.Storage` (preserving `InputPeer` access hashes per R1) and bounded/evictable `peers.Cache`; (c) **method-scoped** `FLOOD_WAIT` middleware; and (d) a Go-idiomatic, dependency-injected userbot runtime combining **Userge's** lifecycle/permission governance with **Ultroid's** core UX ergonomics.
3. **Key Conflicts Resolved:** Runtime `pip install` / `git` plugin loading, monkey-patching (`Message.eor`, `_un_wrap`), global singletons, and unbounded in-memory maps are **Rejected** under `research.md` §6–§7 criteria (Simplicity, Predictable Memory, Testability, Security, Explicit Ownership).

---

## 2. Research Scope

- **Included:** Cross-cutting comparison of API patterns, client/session lifecycle, plugin systems, event/update handling, error/FloodWait handling, peer/media handling, conflicts across references, unmet design needs, candidate component boundaries, and evaluation against `research.md` §6 (Criteria) and §7 (Principles).
- **Excluded:** Re-auditing pinned upstream baselines (completed in R0–R4), finalizing R6 concrete structs/ADRs/diagrams/roadmap, or writing Go code.

---

## 3. Baseline and Sources

All findings trace strictly to the approved R0–R4 deliverables:
- **R1 (`D02`):** MTProto 2.0 specification & Layer 234 vs. 225 drift ([01-mtproto-fundamentals.md](01-mtproto-fundamentals.md)).
- **R2 (`D03`):** Kurigram (`d34d1290`, Layer 234) & Pyrogram (`30de1e21`, Layer 158) ([02-python-client-api-comparison.md](02-python-client-api-comparison.md)).
- **R3 (`D04`, `D05`, `D07`):** Ultroid (`e3f8493c`) & Userge (`ffdd4cc5`) ([03-ultroid-feature-ux-study.md](03-ultroid-feature-ux-study.md), [04-userge-feature-architecture-study.md](04-userge-feature-architecture-study.md), [05-feature-inventory.md](05-feature-inventory.md)).
- **R4 (`D06`):** `gotd/td` (`0cf3869d`, Layer 234, Go `1.26.0`) ([06-gotd-technical-assessment.md](06-gotd-technical-assessment.md)).

---

## 4. Technical Findings

### 4.1 Cross-Reference Comparison Matrix

| Dimension | R1 Protocol Constraint | R2 (Kurigram / Pyrogram) | R3 (Ultroid / Userge) | R4 (`gotd/td`) | R5 Synthesis for ORVEX |
| --- | --- | --- | --- | --- | --- |
| **Client & Session** | Single main session unless `tmp_sessions > 1` + PFS; `406 AUTH_KEY_DUPLICATED` fatal | Mixin `Client`; Kurigram `sqlite_storage.py` | Global singletons (`ultroid_bot`, `userge`) | `telegram.Client` entry point (`mtproto.Conn` internal); `session.FileStorage` plaintext non-atomic JSON | **Adopt** `telegram.Client`; **Adapt** `session.Storage` (atomic + encrypted) |
| **Update Ordering & Recovery** | Two-phase: nested `pts`/`qts` per box first, then top-level `seq`; `getDifference` | Kurigram overwrites `update_state` + watchdog | Relies on Telethon/Pyrogram loops; Ultroid dynamic `afk` handlers | `updates.Manager` (`sequenceBox`, `gapBuffer`, `chDiffSem`, `HandleAffected`); negative seq caveat | **Adopt** `updates.Manager`; ignore negative `Pts`/`Qts`/`Seq` metadata for ordering/state advancement (do **not** drop update payloads); evaluate bounded dispatch above it in R6 |
| **RPC & `FLOOD_WAIT`** | `420 FLOOD_WAIT_X` per method; `303 *_MIGRATE` | Kurigram iterative `invoke()` + `FloodPremiumWait`; Pyrogram recursive | Ultroid disconnects `ultroid_bot` + `sleep`; Userge logs to `_channel.log` | `rpc.Engine` + `invokeDirect` (`*_MIGRATE`); `AsFloodWait` only (no auto-sleep on general RPC) | **Delegate** RPC/migration to `gotd`; add **method-scoped** `FLOOD_WAIT` middleware |
| **Peer & Entity Resolution** | `access_hash` required; `min` constructors need `*FromMessage` | Kurigram `_resolve_peer_from_message_cache()` + SQLite `peers` | Ad-hoc DB/cache helpers | `peers.Manager` + `access_hash_feeder` + `min_backfill`; default `InmemoryStorage`/`Cache` unbounded | **Adopt** `peers.Manager`; **Separate** persistent `Storage` from bounded `Cache` |
| **Plugin & Command Model** | N/A (app layer) | `Dispatcher` copy-on-write groups; `StopPropagation` | Ultroid `glob` + `pip install`; Userge `Plugin`/`Manager` + `OnCmd` + `about` + `Message.flags` | Raw `UpdateHandler` only (no userbot command/plugin layer) | **Adapt** Userge `Plugin`/`Manager` + `about` + flags in pure Go (compile-time reg) |
| **UX & Ergonomics** | Edit/reply/delete RPCs | Active-record `Message` (`99` methods via `_client`) | Ultroid `eor`/`eod`, fuzzy `help`, 24 YAML locales; Userge `sdelto`, `cancel` | `tg.Client` raw methods; `telegram/message` helper | **Adapt** `EditOrReply` / `AutoDelete` on ORVEX `*Context`; `context.WithCancel` for `cancel` |

### 4.2 Conflicts & Contradictions Across References

1. **Error & `FLOOD_WAIT` Handling:** Ultroid's `ultroid_bot.disconnect()` + `sleep()` freezes the entire session, contradicting R1's non-blocking per-method `FLOOD_WAIT` model and R4's `AsFloodWait` guidance (method-scoped cooldown).
2. **Update State Fidelity:** Kurigram's `Client.handle_updates()` overwrites `update_state` out-of-order, contradicting R1's two-phase `pts`/`qts`/`seq` algorithm—whereas `gotd/td`'s `updates.Manager` implements R1 faithfully.
3. **Plugin Dynamism vs. Go Binary Integrity:** Ultroid's import-time `pip install` and Userge's runtime `loader` (`addrepo`/`update`) conflict with Go's compiled binary model, security boundaries, and R5/R6 testability criteria.
4. **Monkey-Patching & Singletons vs. Explicit Ownership:** Pyrogram/Kurigram `_client` active-record `Message`, Ultroid `setattr(Message, "eor", ...)`, and Userge `_un_wrap` + `userge = Userge()` violate `research.md` §7.2 (Explicit Ownership) and §6 (Testability).

### 4.3 Unmet Design Needs (Not Solved by Any Single Reference)

1. **Atomic, Permission-Enforcing, Encrypted `session.Storage`** (`gotd` `FileStorage` is plaintext + non-atomic `os.WriteFile`).
2. **Persistent `peers.Storage` + Bounded/Evictable `peers.Cache`** (`gotd` defaults are unbounded maps).
3. **Method-Scoped `FLOOD_WAIT` `telegram.Middleware`** (`gotd` leaves general RPC throttling to the caller).
4. **Bounded Update Dispatch & Per-Chat Ordering** above `updates.Manager`.
5. **Go Userbot Runtime, Permission Middleware, & Context-Based Cancellation** (synthesizing Userge's `OnCmd`/`addscmd`/`cancel` + Ultroid's `eor`/`eod`/fuzzy `help` without Python singletons or monkey-patching).

---

## 5. Source Code Evidence

All evidence is anchored in the approved R1–R4 reports:
- **R1 (`D02`):** Two-phase `pts`/`qts`/`seq` ordering, `tmp_sessions` PFS rule, `min` `*FromMessage`, `file_reference` refresh, Layer 234 vs. 225 drift.
- **R2 (`D03`):** Kurigram `Client.handle_updates()` (`client.py:918-1043`), `Dispatcher` copy-on-write, `sqlite_storage.py`, `Message` (`10,097` lines / `99` methods).
- **R3 (`D04`, `D05`, `D07`):** Ultroid `FloodWaitError` disconnect (`_decorators.py:128-143`), `eor`/`eod` (`_wrappers.py:17-65`), runtime `pip install` (`startup/_database.py:19-47`), fuzzy `help` (`_help.py:86-92`), unbounded `pmpermit.py` dicts; Userge `Plugin`/`Manager` (`plugin.py`, `manager.py`), `OnCmd`/`RawDecorator` + 7 `check_*_perm` + 10s TTL caches, `Message.flags`/`process_is_canceled`, `sudo` (`addsudo` + `addscmd`), `47` builtin `@userge.on_cmd` declarations.
- **R4 (`D06`):** `gotd/td` (`0cf3869d`, Layer 234, `go 1.26.0`, MIT): `telegram.Client` (`client.go`, `connect.go`), `rpc.Engine` (`rpc/engine.go`), `invokeDirect` (`invoke.go`), `AsFloodWait` (`flood_wait.go`), `updates.Manager` (`updates/manager.go`), `peers.InmemoryStorage`/`InmemoryCache` (`peers/memory_storage.go`), `session.FileStorage` (`session/storage_file.go`), `Uploader`/`Downloader` (`uploader.go`, `downloader.go`).

---

## 6. Architecture Analysis

### 6.1 Candidate Component Responsibility Boundaries & Data Flow

Evaluating against `research.md` §7.1–§7.4 (Transport Independence, Explicit Ownership, Bounded Resources, Single Execution Responsibility):

```
Telegram MTProto (DCs)
   │
   ▼
[1. gotd/td Substrate]  ──► telegram.Client (mtproto.Conn, rpc.Engine, invokeDirect)
   │                        telegram/updates.Manager (pts/qts/seq gap recovery)
   │                        telegram/peers.Manager (resolution + access_hash_feeder)
   │                        telegram/uploader & downloader (chunked transfer, bin.Pool)
   │
   ├──► [2. ORVEX gotd Adapters (Thin)]
   │       • Encrypted Atomic session.Storage
   │       • Persistent peers.Storage (InputPeer hashes) + Bounded peers.Cache
   │       • Method-Scoped FLOOD_WAIT telegram.Middleware
   │       • Transport/Client Adapter Interface (insulates plugins from gotd types)
   │
   ▼
[3. ORVEX Runtime & Dispatch Layer]
   │  • Update Classifier & Candidate Bounded Dispatcher (above updates.Manager; R6 to define per-chat bounds & backpressure)
   │  • Command Router (prefix, flags parser, structured CommandMeta + fuzzy help)
   │  • Middleware Pipeline (scope, disabled chats, sudo user + command allowlist, bounded admin perm TTL cache)
   │  • Task / Cancellation Coordinator (context.WithCancel per long-running command, bounded workers)
   │
   ▼
[4. ORVEX Plugins & Persistence]
      • Single-source-of-truth Plugin Registration (static compile-time availability + Registry metadata + runtime enable/disable state)
      • Scoped Persistence Contracts (session, peer, update state, and plugin/app state evaluated by ownership)
      • Responder helper (EditOrReply / AutoDelete — no struct monkey-patching)
```

- **No Overlapping Ownership:** `gotd/td` owns connection, PFS, RPC correlation/retry, DC migration, gap recovery, and chunked file transfer. ORVEX owns policy (`FLOOD_WAIT` thresholds, permissions, command routing, bounded task admission, durable app state).

### 6.2 Evaluation Against `research.md` §6 Criteria

| Criterion | Evaluation of Combined Candidate Direction |
| --- | --- |
| **Simplicity** | High — reuses `gotd/td` engines instead of building custom MTProto/RPC/downloader layers. |
| **Performance & Memory** | Predictable — `gotd` `bin.Pool` + bounded `peers.Cache` + bounded dispatch queues eliminate Python's unbounded dicts. |
| **Concurrency** | Controlled — `gotd` `CancellableGroup`/`chDiffSem` + ORVEX `context.WithCancel` and bounded worker limits. |
| **Reliability** | High — `gotd` `updates.Manager` adheres to R1 two-phase recovery; atomic replacement in `session.Storage` reduces partial-read exposure, while durability (`fsync`), write-failure handling, and key safety must be designed in R6. |
| **Testability** | High — pure-Go command/flag parser, middleware, and `Store`/adapter interfaces allow unit testing without live Telegram. |
| **Security** | Improved — encrypted atomic session storage, `addsudo`+`addscmd` least-privilege, zero runtime `pip`/`git` execution. |

---

## 7. Performance and Resource Considerations

- **Boundedness Rules for R6:**
  1. **Peer Storage vs. Cache Split:** Never apply LRU/TTL eviction to `peers.Storage` (which holds `InputPeer` `access_hash` values required by R1); apply strict cardinality/TTL bounds only to `peers.Cache` (full entity payloads).
  2. **Admin Permission Cache:** Adapt Userge's 10s TTL admin permission cache (`_U_AD_CHT`) as a **bounded** TTL cache + per-chat `singleflight`/mutex so memory cannot grow without limit.
  3. **Method-Scoped `FLOOD_WAIT` (Candidate Policy Layer):** Track cooldowns per RPC method (with bounded cooldown state) as a thin policy layer over `gotd` error/extension points—not a second retry engine—never stalling unrelated RPCs or disconnecting the primary session. R6 must define method identification, concurrent same-method behavior, max wait, and fail-fast policy.
  4. **Update Backpressure & Per-Chat Ordering (R6 Design Focus):** Bound any dispatch queues and per-chat state above `updates.Manager`; avoid spawning unbounded permanent goroutines per chat, and define queue-full and backpressure policies in R6 so recovery/delivery is not stalled and cross-chat concurrency is preserved.

---

## 8. Security Considerations

- **Session at Rest:** Replace `gotd`'s `session.FileStorage` (plaintext JSON, non-atomic `os.WriteFile` where `0600` only applies on creation) with a `session.Storage` adapter. R6 must explicitly address atomicity (temp file + rename), durability (`fsync` on file/dir if needed), permission enforcement (new and existing files), encryption/key management, and write/replacement failure handling—atomic rename alone does not guarantee durability on power loss.
- **Least-Privilege Sudo:** Adopt Userge's separation of sudo users (`addsudo`) and sudo-allowed commands (`addscmd`), preventing sudo users from accessing owner-only or dangerous operations.
- **No Dynamic Code Execution:** Reject Ultroid's runtime `pip install`, Userge's `addrepo`/`update` arbitrary code loader, and default-enabled `eval`/`exec`/`term`/`bash`.
- **Log Redaction:** Never log raw `AuthKey`, session bytes, phone numbers, or sensitive message payloads.

---

## 9. Adopt / Adapt / Reject Decisions (Architecture Decision Candidates for R6)

*(Note: These are R5 candidates for R6 ADR formalization, not final R6 specifications.)*

| Candidate | Source | Decision | R6 Evaluation Focus |
| --- | --- | --- | --- |
| `telegram.Client` (delegating `mtproto.Conn` & `rpc.Engine`) | R4 | **Adopt** | Client lifecycle wiring & graceful shutdown |
| `telegram/updates.Manager` | R4 | **Adopt** | Persistent state storage, handling negative `Pts`/`Qts`/`Seq` metadata without dropping payloads, & R6 dispatch wrapper |
| `telegram/uploader` & `downloader` | R4 | **Adopt** | Concurrency (`WithThreads`, `Scheduler`) & retained-file cleanup |
| `peers.Manager` (`Storage` vs `Cache` split) | R4 + R1 | **Adapt** | Persistent `Storage` schema + bounded `Cache` eviction |
| `session.Storage` interface | R4 | **Adapt** | Atomicity, durability (`fsync`), permissions, encryption, & key management (R6) |
| Method-scoped `FLOOD_WAIT` `Middleware` (candidate policy layer) | R4 + R1 | **Adapt** | Method ID, cooldown state bounds, concurrent requests, max-wait & fail-fast policy (no second retry engine) |
| Single-source-of-truth `Plugin` registration + `CommandMeta` + `Message.flags` | R3 (Userge) | **Adapt** | Separate static registration, registry metadata, and enable/disable state without duplication |
| `EditOrReply` / `AutoDelete` + fuzzy `help` + `cancel` | R3 (Ultroid/Userge) | **Adapt** | `Responder` helper & `context.WithCancel` task tracking |
| `addsudo` + `addscmd` + scope/admin permission middleware | R3 (Userge) | **Adapt** | Bounded admin TTL cache & policy config |
| `afk`, `pmpermit`, `notes`, `ping`, `id`, `logs` (MVP candidates) | R3 (D07) | **Defer to R6** | Confirm MVP scope & typed `Store` schemas |
| `telegram/calls` (`pion/webrtc/v4`), i18n, full moderation/media | R3/R4 | **Defer (Post-MVP)** | Exclude from MVP binary imports |
| Runtime `pip`/`git` loaders, monkey-patching, singletons, unbounded maps, `FLOOD_WAIT` disconnect, Kurigram `update_state` shortcut | R2/R3 | **Reject** | Explicitly prohibited in R6 |

---

## 10. Known Limitations

1. All findings are derived from approved static/source-level research (`D01`–`D07`); no Go prototype or live Telegram integration test has been executed.
2. Userge end-user plugins (`UsergeTeam/Userge-Plugins`) remain `Not verified` and therefore contribute no UX evidence to R5 beyond Userge's core/builtin surface.

---

## 11. Unresolved Questions (for R6)

1. **Transport Abstraction Granularity:** How thin should the ORVEX adapter interface over `gotd` be so plugins stay decoupled (`research.md` §7.1) without over-abstracting `tg.*` types?
2. **Bounded Per-Chat Dispatcher vs. Concurrency:** How should R6 bound per-chat queues/state, avoid permanent per-chat goroutines, handle queue-full/backpressure without blocking `updates.Manager` recovery, and preserve cross-chat concurrency?
3. **Method-Scoped `FLOOD_WAIT` Policy:** As a thin candidate policy layer (not a second retry engine), how should R6 identify RPC methods, bound cooldown state, coordinate concurrent same-method requests, and set max-wait vs. fail-fast thresholds?
4. **Persistence Backend & Interface Granularity:** Should `session`, `peer`, `update state`, and `plugin/application` persistence share a backend while keeping separate, ownership-scoped interfaces rather than one universal `Store`?
5. **Session Storage Guarantees:** What concrete atomicity (temp+rename), durability (`fsync`), permission enforcement (new/existing files), and encryption/key-management mechanisms should R6 require for `session.Storage`?
6. **Dual-Mode / Companion Bot:** Should an optional companion bot client (`asst` / `UsergeBot` pattern) be deferred to Post-MVP or supported as an optional module interface in R6?

---

## 12. Recommendations (Inputs for R6 Areas A–F)

- **Area A (Telegram Transport):** Integrate `telegram.Client` as the sole MTProto runtime; build thin adapters for encrypted atomic `session.Storage`, split `peers.Storage`/`peers.Cache`, and method-scoped `FLOOD_WAIT` middleware.
- **Area B (Runtime):** Design a single-ownership update classifier, bounded per-chat dispatcher, middleware pipeline (scope, sudo/allowlist, bounded admin TTL cache), and `context.WithCancel` task tracking—without duplicating `gotd`'s `rpc.Engine` or `updates.Manager`.
- **Area C (Plugin System):** Use a single-source-of-truth registration model separating static compile-time registration, registry metadata (`CommandMeta`), and runtime enable/disable state—avoiding duplicate registries or a heavy dynamic plugin framework.
- **Area D (User Experience):** Provide `EditOrReply`/`AutoDelete` helpers, CLI-style flag parsing, and structured `help` with fuzzy command matching.
- **Area E (Persistence):** Evaluate `session`, `peer`, `update state`, and `plugin/application` persistence contracts separately by ownership; a shared backend does not require one universal `Store` interface (backend choice and interface granularity belong to R6).
- **Area F (Operations):** Enforce structured logging with secret/PII redaction, bounded resource accounting, and graceful `context.Context` shutdown.

---

## 13. Conclusion

Cross-referencing **R1–R4** confirms that **ORVEX** can achieve strong MTProto reliability and clean Go ergonomics by **delegating low-level protocol, RPC, migration, gap-recovery, and chunked-transfer mechanics to `gotd/td`**, **bridging `gotd`'s three operational gaps via thin bounded adapters** (encrypted atomic `session.Storage`, split `peers.Storage`/`Cache`, method-scoped `FLOOD_WAIT` middleware), and **adapting Userge's governance + Ultroid's core UX into a dependency-injected, bounded Go userbot runtime** in **R6**.
