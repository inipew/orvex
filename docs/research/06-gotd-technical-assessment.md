# D06 — `gotd/td` Technical Assessment

**Project:** ORVEX  
**Workstream:** R4 — Go MTProto Foundation Technical Assessment  
**Deliverable ID:** D06  
**Master Specification:** [`research.md`](../../research.md)  
**Baseline Reference:** [`00-research-baseline.md`](00-research-baseline.md)  
**Inspection Timestamp:** `2026-12-01T02:53:17Z` (`2026-12-01T09:53:17+07:00`)  
**Status:** Complete (Pending Review)

> **Epistemic Tagging:** Claims in this report are explicitly separated into **Verified Fact** (directly observed in `gotd/td` source/tests at `0cf3869d`), **Interpretation**, **Recommendation**, and **Unknown**. Static source analysis is never presented as observed runtime execution.

---

## 1. Executive Summary

`gotd/td` (`0cf3869d40b1c085750c12d470c14c80eb664cb3`) is a **technically suitable, MIT-licensed pure-Go MTProto foundation** for ORVEX—provided ORVEX treats it as a **protocol/session/RPC/update-recovery substrate** rather than building a second parallel runtime on top of it.

- **Verified Fact:** `gotd/td` implements MTProto 2.0 encryption, PFS temporary key renewal, Abridged/Intermediate/PaddedIntermediate/Full/Obfuscated/WebSocket transports, RPC correlation and retries (`rpc.Engine`), DC migration (`invokeDirect`/`invokeSub`/`invokeMigrate`), PTS/QTS/Seq gap recovery (`telegram/updates.Manager`), peer/access-hash resolution (`telegram/peers.Manager`), and chunked upload/download (`telegram/uploader`, `telegram/downloader`) with **481 `*_test.go` files** and **38 `func Benchmark` benchmarks** at Layer **234** (`tg/tl_registry_gen.go`).
- **Interpretation:** Key operational gaps ORVEX must wrap or replace via thin adapters are: (1) `telegram.Client` does **not** automatically sleep/throttle on `FLOOD_WAIT` for general RPCs (`flood_wait.go` only exposes `ErrFloodWait`/`AsFloodWait`, documenting a **method-scoped** wait before issuing new requests with the same method), (2) `session.FileStorage` stores plaintext JSON (`AuthKey` in `session.Data`) via non-atomic `os.WriteFile(f.Path, data, 0600)` (where `0600` applies only on file creation and does not tighten pre-existing file permissions), and (3) `peers.InmemoryStorage` / `peers.InmemoryCache` are unbounded maps unsuitable for long-lived userbots without separating persistent `peers.Storage` from bounded/evictable `peers.Cache`.
- **Recommendation:** **Adopt** `gotd/td`'s `telegram.Client` (high-level integration entry point, delegating internal `mtproto.Conn` and `rpc.Engine` to `gotd`), `telegram/updates.Manager`, and `telegram/peers.Manager` interfaces; **Adapt** session storage, peer cache/storage, and method-scoped RPC `FLOOD_WAIT` middleware via thin ORVEX adapters; **Reject** duplicating `gotd`'s connection/RPC/update loops.

---

## 2. Research Scope and Methodology

- **Scope:** Source-level technical assessment of `gotd/td` across `R4-A` through `R4-H` (repository/module structure, MTProto protocol & transport, auth & session lifecycle, client lifecycle, RPC & error semantics, update processing, peer/entity management, media transfer, concurrency/resource ownership, security, dependencies, and ORVEX integration boundaries).
- **Methodology:** Direct inspection of `gotd/td` source, generated schemas, `go.mod`, `LICENSE`, and test files at the pinned commit. No production Go code was written, no dependencies were added to ORVEX, and no live Telegram connections or synthetic benchmarks were executed.

---

## 3. Repository Baseline and Version

| Item | Verified Value |
| --- | --- |
| **Upstream Repository** | `https://github.com/gotd/td` |
| **Branch** | `main` |
| **R0 Historical Baseline SHA** | `0cf3869d40b1c085750c12d470c14c80eb664cb3` |
| **Current R4 Pinned SHA** | `0cf3869d40b1c085750c12d470c14c80eb664cb3` (`2026-12-01T01:29:20+03:00`) |
| **Commits Since R0** | `0` (identical snapshot to R0) |
| **Go Toolchain Requirement** | `go 1.26.0` (`go.mod`) |
| **Telegram Schema Layer** | `const Layer = 234` (`tg/tl_registry_gen.go:35`) |

---

## 4. Repository Structure and Package Responsibilities

**Verified Fact:** `gotd/td` cleanly separates handwritten protocol/client code from generated TL code (`td.go`, `Makefile`):

- **Generated Packages (`*_gen.go` via `cmd/gotdgen`):** `tg/` (Layer 234 client/server types & handlers from `_schema/telegram.tl`), `tg/e2e/` (`_schema/encrypted.tl`), `mt/` (`_schema/mt.tl`), `tgtrace/` (`_schema/trace.tl`). Schema sources are downloaded/merged from `tdesktop` (`api.tl`) + `_schema/legacy.tl` (`Makefile:14-18`).
- **Low-Level Protocol & Transport:** `bin/`, `crypto/`, `exchange/`, `proto/`, `transport/`, `mtproto/`, `rpc/`, `pool/`, `session/`, `clock/`, `tdsync/`.
- **High-Level Telegram Client & Subsystems:** `telegram/` (`Client`, `invoke.go`, `connect.go`, `sub_conns.go`), `telegram/auth/` (phone, password SRP, bot, QR), `telegram/dcs/`, `telegram/updates/` (gap/diff recovery), `telegram/peers/` (entity/access-hash manager), `telegram/uploader/`, `telegram/downloader/`, `telegram/message/`, `telegram/calls/` (WebRTC).
- **Testing & Tooling:** `tgmock/`, `tgtest/`, `testutil/`, `examples/`, `cmd/`.

---

## 5. Dependency and License Assessment

- **Verified Fact — License:** Root `LICENSE` is **MIT License** (`Copyright (c) 2020 Aleksandr Razumov`). Compatible with ORVEX without copyleft contagion.
- **Verified Fact — Key Direct Dependencies (`go.mod`):**
  - `github.com/gotd/ige`, `github.com/gotd/tl`, `github.com/gotd/neo`, `github.com/gotd/log` — core `gotd` ecosystem primitives.
  - `github.com/awnumar/memguard` — secure memory protection for sensitive key material.
  - `github.com/cenkalti/backoff/v4` — exponential backoff for connection/reconnect loops.
  - `github.com/beevik/ntp` — NTP server time synchronization option.
  - `github.com/refraction-networking/utls`, `github.com/coder/websocket`, `nhooyr.io/websocket` — TLS fingerprint/WebSocket transport support.
  - `go.opentelemetry.io/otel` (+ `metric`, `trace`, `sdk/metric`), `go.uber.org/zap` — observability.
  - `golang.org/x/crypto`, `golang.org/x/net`, `golang.org/x/sync` (`singleflight`, `errgroup`), `rsc.io/qr`.
  - `github.com/pion/webrtc/v4` (+ `ice/v4`, `dtls/v3`, `srtp/v3`, etc.) — pulled into root `go.mod` due to `telegram/calls`.
- **Interpretation:** Root `go.mod` targets `go 1.26.0` and pulls `github.com/pion/webrtc/v4` (plus ICE/DTLS/SRTP/STUN/TURN sub-dependencies) into the **module graph** (`go.mod` / `go.sum`), increasing the dependency, license, and vulnerability-audit surface even when `telegram/calls` is unused. At **build/link time**, Go dead-code elimination prevents unused `telegram/calls` packages from being compiled into the final binary as long as ORVEX does not import `telegram/calls`, though it does not remove those entries from `go.mod` or security/audit scans.

---

## 6. Telegram MTProto Protocol Implementation

- **Verified Fact (`mtproto/` & `crypto/`):**
  - **MTProto 2.0 Encryption:** `mtproto.Cipher` (`crypto/cipher_encrypt.go`, `crypto/cipher_decrypt.go`) with `gotd/ige` (AES-IGE) and `golang.org/x/crypto`.
  - **Auth Key & PFS (`mtproto/conn.go`, `mtproto/pfs.go`):** Supports both standard permanent auth keys and Perfect Forward Secrecy (`permKey` + temporary key with `tempKeyTTL` and `tempKeyRenewalLoop`, reconnecting at 75% of TTL). Handles `AUTH_KEY_PERM_EMPTY` via `pfsBindingLost` (`mtproto/conn.go:102-104`).
  - **Message IDs, SeqNo & Replay Protection:** `MessageIDSource`, `messageIDBuf` (`mtproto/conn.go:90-91`), `msg_seq` handling, `handle_ack.go`, `handle_bad_msg.go`, `handle_future_salts.go`, `handle_session_created.go`, `handle_container.go`, `handle_gzip.go`, `ServerTime` offset.
- **Comparison with R1:** Aligns with R1's MTProto 2.0 specification (`msg_id`, `msg_seqno`, salts, containers, gzip, PFS temp-key binding, `bad_server_salt` recovery via `saltChanged` channel).

---

## 7. Transport and Connection Lifecycle

- **Verified Fact (`transport/protocol.go`, `transport/obfuscated.go`, `transport/websocket.go`):**
  - Implements `Abridged`, `Intermediate`, `PaddedIntermediate`, and `Full` codecs, plus `CodecNoHeader`, obfuscated transport, and WebSocket transport (`telegram/dcs/websocket.go`).
  - `telegram.Client.runUntilRestart` (`telegram/connect.go:23-108`) manages primary connection startup, emits `ConnectionStateConnecting` / `ConnectionStateReady` (`waitReady`), subscribes to updates by calling `c.Self(ctx)` (unless `noUpdatesMode`), and coordinates reconnects via `c.restart` and `backoff.BackOff`.

---

## 8. Authentication and Session Management

- **Verified Fact (`telegram/auth/`, `session/session.go`, `session/storage_file.go`):**
  - **Auth Flows:** User phone/code/2FA SRP password (`flow.go`, `user.go`, `password.go`, `srpguard`), bot token (`bot.go`, `bot_token.go`), QR login (`qrlogin/`), and signup (`signup.go`).
  - **Persisted Session (`session.Data`):** JSON `{"Version":1,"Data":{...}}` containing `Config` (`tg.Config` subset), `DC`, `Addr`, `AuthKey` (`[]byte`), `AuthKeyID` (`[]byte`), `Salt`, `AuthKeyCreatedAt`, `DCs map[int]DCKey` (non-home DC keys), `ServerTimeOffset`, `UserID`, and `Bot`.
  - **File Storage (`session/storage_file.go:39-48`):** `FileStorage.StoreSession` writes plaintext JSON via `os.WriteFile(f.Path, data, 0600)` with a `TODO(tdakkota): use robustio/renameio?` comment. Note that `0600` in `os.WriteFile` applies only when creating a new file; if `f.Path` already exists, `os.WriteFile` does not tighten existing file permissions.
- **Interpretation:** Persisting `AuthKey` and `DCs` in plaintext JSON with non-atomic `os.WriteFile` (and without enforcing permissions on pre-existing files) creates both a **crash-corruption risk** (partial write) and a **secret-at-rest exposure** if ORVEX does not provide an atomic, permission-enforcing, and optionally encrypted `session.Storage` implementation.

---

## 9. Client Lifecycle and Resource Ownership

- **Verified Fact (`telegram/client.go`, `telegram/connect.go`, `tdsync/`):**
  - `Client` owns `conn` (primary `mtproto.Conn`), `dcPoolCache` (`sub_conns.go` for `FILE_MIGRATE`/`STATS_MIGRATE` pools up to `filePoolSize`), `session` (`*pool.SyncSession`), `cfg` (`*manager.AtomicConfig`), and `invoker` (`tg.Invoker` + `Middleware` chain).
  - `runUntilRestart` uses `tdsync.NewCancellableGroup(ctx)` so cancelling `ctx` or signaling `c.restart` cancels all primary connection goroutines (`conn.Run`, `waitReady`, `c.Self`) cleanly and waits via `g.Wait()`.
  - `rpc.Engine` (`rpc/engine.go:34-39, 82-89`) guards `e.wg.Add(1)` and `e.closed` under `e.mux`, preventing `WaitGroup` races during shutdown; `ForceClose` cancels `reqCtx`.

---

## 10. RPC Invocation and Error Semantics

Path: `Application → Client.API() / Client.Invoke → Middleware chain → invokeDirect → invokeConn / invokeSub / invokeMigrate → rpc.Engine.Do → mtproto.Conn → Transport`.

| Concern | `gotd/td` Responsibility | ORVEX Responsibility | Evidence |
| --- | --- | --- | --- |
| **Request Correlation & Retry** | Matches `msg_id`, handles `ack`, retries on transport/timer via `rpc.Engine.Do` | Do **not** build a second RPC engine; set appropriate `ctx` timeouts | `rpc/engine.go:79-120` |
| **DC Migration (`*_MIGRATE`)** | Automatic: `FILE_MIGRATE`/`STATS_MIGRATE` via `invokeSub` pool; primary DC via `invokeMigrate` | None for standard RPCs | `telegram/invoke.go:77-113` |
| **Connection Drop Mid-RPC** | `invokeConn` waits for reconnection loop and retries request | Ensure non-idempotent side effects are guarded if needed | `telegram/invoke.go:118-120` |
| **General `FLOOD_WAIT`** | Exposes `ErrFloodWait` / `AsFloodWait` (`flood_wait.go`: *"wait for that duration before issuing new requests with same method"*); **no** automatic sleep for arbitrary RPCs (handled in `user/auth.go` & `downloader/verifier.go`) | Add thin `Middleware` for bounded **method-scoped** `FLOOD_WAIT` cooldown / surfacing (not a global cooldown across all RPCs) | `telegram/flood_wait.go:7-15`, `telegram/user/auth.go:38` |
| **RPC Errors (`tgerr`)** | Typed `*tgerr.Error` (`Code`, `Type`, `Argument`) | Map to domain/user errors in handlers | `telegram/invoke.go:81` |

---

## 11. Update Processing and State Recovery

- **Verified Fact (`telegram/updates/manager.go`, `sequence_box.go`):**
  - `updates.Manager` implements `telegram.UpdateHandler` and maintains `pts`, `qts`, `seq`, and per-channel `pts` state boxes (`sequenceBox` + `gapBuffer`).
  - Buffers or passes early updates before `Run` (`BeforeRunBuffer` / `BeforeRunPass`), synchronizes RPC-induced `pts` bumps via `HandleAffected`, and bounds concurrent channel difference calls via `chDiffSem` (`MaxChannelDifferenceConcurrency`).
  - **Critical Caveat (`updates/manager.go:24-31`):** Updates emitted after `getDifference`/`getChannelDifference` may carry **negative `Pts`/`Qts`/`Seq`** values; handlers must **never** rely on those sequence numbers.
- **Interpretation:** `updates.Manager` solves the hardest MTProto state-recovery problem (R1 §two-phase sequencing, gap timers, `getDifference`). However, `Manager` delivers updates to `Config.Handler`—application-level per-chat ordering or worker-pool backpressure remains ORVEX's responsibility.

---

## 12. Peer and Entity Management

- **Verified Fact (`telegram/peers/manager.go`, `memory_storage.go`, `updates/access_hash_feeder.go`, `updates/min_backfill.go`):**
  - `peers.Manager` provides `ResolvePhone`, `ResolveUsername`, `GetUser`, `GetChat`, `GetChannel`, `Apply` (extracting entities from updates/responses), and `Storage` / `Cache` interfaces.
  - Integrates with `updates` (`access_hash_feeder.go`, `min_backfill.go`) to feed access hashes and backfill min-constructors.
  - **Caveat (`peers/memory_storage.go:12-104`):** Default `InmemoryStorage` and `InmemoryCache` use **unbounded Go `map`s** with no TTL or LRU eviction.
- **Recommendation:** **Adopt** `peers.Manager` and its `Storage`/`Cache` interfaces; **Replace** `InmemoryStorage` and `InmemoryCache` with separate ORVEX implementations—**persistent `peers.Storage`** (retaining peer identity and access hashes required to construct `InputPeer` per R1 rules, never subject to arbitrary LRU eviction) and **bounded/evictable `peers.Cache`** (for full entity metadata). Treating both as a single map with the same eviction policy would risk losing required `InputPeer` access hashes.

---

## 13. Media and File Transfer

- **Verified Fact (`telegram/uploader/uploader.go`, `telegram/downloader/downloader.go`):**
  - **Uploader (`Uploader`):** `threads` defaults to `1` (`WithThreads`), `autoPartSize: true` (grows part size automatically for large files), reuses `bin.Pool` buffers (`u.pool`), supports `Progress` callbacks and URL `source.Source`.
  - **Downloader (`Downloader`):** `defaultPartSize = 512 * 1024` (512 KiB), uses `bin.Pool`, optional `Scheduler` to limit in-flight part requests (`scheduler.go`), optional CDN redirect flow (`WithAllowCDN`, disabled by default), hash verification (`verifier.go`), and `RetryHandler`.
  - **DC Routing:** `FILE_MIGRATE` errors are automatically routed to `dcPoolCache` sub-connections (`invokeSub`) with dedicated DC auth-key transfer.
- **Interpretation:** Both `Uploader` and `Downloader` already handle chunking, buffer pooling, DC migration, and retries. ORVEX does **not** need a second downloader runtime—only bounded concurrency (`WithThreads`, `Scheduler`) and retained-file lifecycle management.

---

## 14. Concurrency and Runtime Resource Analysis

| Resource | Creator | Owner | Lifetime | Shutdown | Bounded? | Evidence |
| --- | --- | --- | --- | --- | --- | --- |
| **Primary `mtproto.Conn` & Loops** | `telegram.Client` | `Client` (`runUntilRestart`) | Client `Run` / reconnect cycle | `tdsync.CancellableGroup` + `g.Wait()` | Yes (1 primary conn) | `telegram/connect.go:23-108` |
| **DC Sub-Connection Pools (`dcPoolCache`)** | `Client.invokeSub` | `Client` (`dcPoolCache`) | Client `Run` | `dcPoolCache.drain()` | Yes (`filePoolSize` per DC) | `telegram/sub_conns.go:25-60` |
| **RPC Engine In-Flight Map** | `rpc.Engine.Do` | `rpc.Engine` | Per RPC call | `ForceClose` (`reqCancel`) + `wg.Wait()` | By caller concurrency | `rpc/engine.go:22-38` |
| **Updates `Manager` & `chDiffSem`** | `updates.New` | `updates.Manager` | `Manager.Run` | Context cancellation | Yes (`MaxChannelDifferenceConcurrency`, `BeforeRunBufferSize`) | `telegram/updates/manager.go:32-93` |
| **Peer `InmemoryStorage` / `InmemoryCache`** | User-constructed | `peers.Manager` | Process lifetime | None | **No** (unbounded maps) | `telegram/peers/memory_storage.go:12-104` |
| **Media `bin.Pool` & Workers** | `Uploader` / `Downloader` | Per instance | Transfer / instance | GC + transfer `ctx` | Yes (`WithThreads`, `Scheduler`) | `uploader.go:24-68`, `downloader.go:16-25` |

---

## 15. Performance Considerations

- **Verified Fact:** `gotd/td` includes **38 `func Benchmark`** functions across `rpc/`, `crypto/`, `bin/`, `proto/`, etc., and uses `bin.Pool` buffer pooling in `Uploader` and `Downloader` to reduce GC pressure.
- **Theoretical / Qualitative Assessment:** No local benchmarks were executed in R4. `InmemoryStorage`/`InmemoryCache` unbounded maps pose a steady-state memory growth risk in high-traffic userbots; `updates.Manager` `MaxChannelDifferenceConcurrency` and `BeforeRunBufferSize` provide built-in backpressure knobs.

---

## 16. Security Assessment

- **Verified Fact:**
  - `crypto/` uses `crypto/aes`, `gotd/ige`, `golang.org/x/crypto`, and `go.mod` includes `github.com/awnumar/memguard` for sensitive key memory.
  - `session.FileStorage` writes plaintext JSON (including `AuthKey` and `DCs`) via non-atomic `os.WriteFile(f.Path, data, 0600)` (where `0600` applies only on file creation and does not tighten permissions on pre-existing files).
  - `updates.Manager` and `mtproto.Conn` use `gotd/log` / `zap` structured logging without printing raw auth keys in inspected paths, though debug/trace layers (`tgtrace`) must be kept disabled in production.
- **Deployment Responsibility:** Encrypting persisted session bytes at rest, atomic file/DB writes, and redacting user message/PII fields in application logs belong to ORVEX.

---

## 17. Testing and Reliability Assessment

- **Verified Fact:** Repository contains **481 `*_test.go` files** and **38 `func Benchmark` functions**, including dedicated mock/test harnesses (`tgmock/`, `tgtest/`, `testutil/`) covering `mtproto`, `rpc`, `updates` (`sequence_box_test.go`, `state_channel_too_long_test.go`, `gap_buffer_test.go`), `peers`, `uploader`, `downloader` (CDN, resume, verify), and `auth` (FloodWait, QR, SRP).
- **Interpretation:** Within the inspected baselines, `gotd/td` provides dedicated mock/test harnesses (`tgmock/`, `tgtest/`, `testutil/`) and targeted unit/protocol tests (`481` `*_test.go` files covering `updates` gap recovery, PFS renewal, and `downloader` resume/CDN), whereas no `tests/` directory or test harness was observed in the inspected R2/R3 Python baselines (`Pyrogram`, `Kurigram`, `Ultroid`, `Userge`).

---

## 18. ORVEX Integration and Responsibility Boundaries

| Responsibility | Classification | Boundary Owner |
| --- | --- | --- |
| **Connection, Reconnect, Transport, Encryption, PFS** | Already provided by `gotd` (via `telegram.Client` entry point; internal `mtproto.Conn` delegated) | `gotd/td` (`telegram.Client`) |
| **RPC Correlation, DC Migration (`*_MIGRATE`)** | Already provided by `gotd` (internal `rpc.Engine` delegated) | `gotd/td` (`telegram.Client` / `invokeDirect`) |
| **General RPC `FLOOD_WAIT` Backoff / Policy** | Requires thin ORVEX adapter (method-scoped cooldown) | ORVEX `Middleware` on `telegram.Client` |
| **Session Persistence (Atomic + Encrypted at Rest)** | Requires thin ORVEX adapter | ORVEX `session.Storage` implementation |
| **Update Gap / PTS / QTS / Seq Recovery** | Already provided by `gotd` | `gotd/td` (`telegram/updates.Manager`) |
| **Peer Identity (`Storage`) & Entity Cache (`Cache`)** | Requires thin ORVEX adapters (persistent `Storage` vs. bounded `Cache`) | ORVEX `peers.Storage` + `peers.Cache` |
| **Command Routing, Permissions, TaskEngine, JobManager, File Retention** | Requires ORVEX application logic | ORVEX (R5/R6 design) |
| **Second RPC Executor / Retry Engine / Downloader Runtime** | **Should not be duplicated** | Delegate to `gotd/td` |

---

## 19. Adopt / Adapt / Reject / Defer Matrix

| Candidate | Decision | Reason & Trade-Offs | Confidence | Unresolved Questions |
| --- | --- | --- | --- | --- |
| `telegram.Client` (delegating internal `mtproto.Conn` & `rpc.Engine`) | **Adopt** | High-level integration entry point; eliminates building/maintaining custom MTProto, PFS, DC migration, and RPC correlation (ORVEX does not instantiate `mtproto.Conn`/`rpc.Engine` directly); trade-off is Go 1.26 + `gotd` dependency surface. | High | Exact `gotd` Middleware configuration for method-scoped `FLOOD_WAIT` thresholds (R5). |
| `telegram/updates.Manager` | **Adopt** | Production-tested PTS/QTS/Seq/channel gap recovery; must ignore negative `Pts`/`Qts`/`Seq` from diff results. | High | Per-chat ordering/worker-pool dispatch above `Manager` (R5). |
| `telegram/peers.Manager` | **Adapt** | Clean resolution & `access_hash_feeder` integration; replace unbounded `InmemoryStorage`/`InmemoryCache` with separate persistent `peers.Storage` (retaining `InputPeer` access hashes per R1) and bounded/evictable `peers.Cache`. | High | Eviction policy for `Cache` & persistent schema for `Storage` (R5/R6). |
| `session.FileStorage` | **Reject (implementation) / Adapt (interface)** | `session.Storage` interface is clean, but `FileStorage` uses non-atomic `os.WriteFile` and plaintext JSON. | High | Encryption key management for session-at-rest (R5/R6). |
| `telegram/uploader` & `telegram/downloader` | **Adopt** | Built-in chunking, `bin.Pool`, CDN, and `Scheduler`; ORVEX only wraps retained-file lifecycle and concurrency limits. | High | Default `WithThreads` / `Scheduler` limits for userbot workloads (R5/R6). |
| `telegram/calls` (`pion/webrtc/v4`) | **Defer** | Out of MVP scope (per R3 candidate prioritization); avoid importing `telegram/calls` in MVP. | Medium | Post-MVP voice-chat feasibility. |

---

## 20. Known Limitations

1. Static source inspection only; no live Telegram server connection or local benchmark suite was run.
2. `gotd/td` requires `go 1.26.0` in `go.mod` (`0cf3869d`).
3. `session.FileStorage` lacks atomic write (`renameio`) and encryption at rest; `peers.InmemoryStorage`/`InmemoryCache` lack eviction bounds; general RPCs do not auto-sleep on `FLOOD_WAIT`.

---

## 21. Unresolved Questions

1. **RPC `FLOOD_WAIT` Threshold Policy:** What max wait duration should ORVEX's `Middleware` sleep out vs. fail fast to the caller/TaskEngine? *(R5/R6)*
2. **Per-Chat Update Ordering:** Should ORVEX's dispatch layer serialize updates per `chat_id` on top of `updates.Manager`? *(R5)*
3. **Session Encryption at Rest:** Should ORVEX encrypt `session.Data` using an OS keyring, passphrase, or keyfile? *(R5/R6)*

---

## 22. Recommendations

1. **Select `gotd/td` as ORVEX's MTProto Foundation**—integrate via `telegram.Client` (delegating internal `mtproto.Conn` and `rpc.Engine` to `gotd`), `updates.Manager`, `peers.Manager`, `uploader`, and `downloader` without building a parallel runtime.
2. **Build Three Thin Adapters in R5/R6:** (a) atomic, permission-enforcing, and encrypted `session.Storage`, (b) persistent `peers.Storage` (for `InputPeer` access hashes) + bounded/evictable `peers.Cache`, and (c) bounded **method-scoped** `FLOOD_WAIT` `telegram.Middleware`.
3. **Keep `telegram/calls` Excluded from MVP** so WebRTC code is eliminated from the compiled binary (while tracking `pion/webrtc/v4` in `go.mod` dependency/audit reviews).

---

## 23. Conclusion

`gotd/td` (`0cf3869d`) provides a mature, well-tested (`481` test files), MIT-licensed Go MTProto 2.0 foundation at Layer 234. Its protocol, RPC, migration, update-recovery, and media subsystems are strong enough that ORVEX should **delegate** all low-level MTProto mechanics to `gotd/td` and focus ORVEX's own engineering on thin, bounded adapters (session security, peer storage, `FLOOD_WAIT` policy) and userbot application architecture in R5/R6.

---

## 24. Source Evidence Appendix

| File | Inspected Scope | Verified Symbols / Facts |
| --- | --- | --- |
| `go.mod`, `LICENSE`, `td.go`, `Makefile` | Full files | `go 1.26.0`, MIT License, `gotdgen` targets (`tg`, `tg/e2e`, `mt`, `tgtrace`), `tdesktop` schema merge |
| `tg/tl_registry_gen.go` | `L35` | `const Layer = 234` |
| `mtproto/conn.go`, `mtproto/pfs.go` | `L1–120`, `L1–56` | `Conn`, `Handler`, `Cipher`, `permKey`, `tempKeyRenewalLoop`, `pfsBindingLost`, `messageIDBuf` |
| `transport/protocol.go` | `L1–86` | `Abridged`, `Intermediate`, `PaddedIntermediate`, `Full`, `CodecNoHeader`, `Handshake`, `Pipe` |
| `session/session.go`, `session/storage_file.go` | `L1–120`, `L1–48` | `Data` JSON (`AuthKey`, `DCs`, `ServerTimeOffset`, `UserID`, `Bot`), `FileStorage.StoreSession` (`0600`, `os.WriteFile`) |
| `telegram/client.go`, `telegram/connect.go` | `L1–120`, `L1–120` | `Client`, `UpdateHandler`, `runUntilRestart`, `tdsync.NewCancellableGroup`, `waitReady`, `c.Self` |
| `telegram/invoke.go`, `rpc/engine.go`, `telegram/flood_wait.go` | `L1–120`, `L1–120`, `L1–15` | `invokeDirect`, `invokeSub`, `invokeMigrate`, `invokeConn`, `rpc.Engine.Do`, `ErrFloodWait`, `AsFloodWait` |
| `telegram/sub_conns.go` | `L1–60` | `dcPoolCache`, `filePoolSize` |
| `telegram/updates/manager.go`, `sequence_box.go` | `L1–120`, `L1–60` | `Manager`, `BeforeRunBuffer`, `HandleAffected`, `chDiffSem`, negative sequence caveat, `sequenceBox` |
| `telegram/peers/memory_storage.go` | `L1–120` | `InmemoryStorage`, `InmemoryCache` (unbounded maps) |
| `telegram/uploader/uploader.go`, `telegram/downloader/downloader.go` | `L1–100`, `L1–99` | `Uploader` (`threads=1`, `autoPartSize`, `bin.Pool`), `Downloader` (`512 KiB`, `Scheduler`, `WithAllowCDN`) |
