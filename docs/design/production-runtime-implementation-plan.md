# ORVEX — Production Runtime Implementation Plan

**Stage:** Stage 2 — PRB-A (Design Only)
**Status:** Revised for Project Owner Review (Corrective Pass)
**Baseline:** 24df39b301eae5594ff01cf0a9fe551388bc1d43
**Scope:** Bring the approved Phase 0–3 foundation into a live Telegram userbot process and verify it through PRB-E. Phase 4 is not included or authorized.

## 1. Execution model and gates

PRB-A is documentation-only. No production Go code, configuration behavior, dependencies, migrations, or runtime wiring may change until all three PRB-A documents are approved.

| Stage | Name | Scope | Exit gate |
|---|---|---|---|
| PRB-A | Production Runtime Design | Design, implementation plan, acceptance matrix only | Project Owner approves all three documents |
| PRB-B | Configuration & Authentication | Typed live config, secure session/key wiring, cancellable auth prompts | PR-01–PR-05 pass; review approval |
| PRB-C | Runtime Composition & Shutdown | Minimal Runner authenticated hook, composition in cmd/orvex, readiness, shutdown | PR-06–PR-08 and PR-11 pass; review approval |
| PRB-D | Reconnect & Reliability Hardening | Checkpoint/restart behavior, terminal error classification, lifecycle hardening | PR-07, PR-09, PR-10, PR-12 pass; review approval |
| PRB-E | Live Telegram Acceptance | Dedicated test account, real login/commands/restart/shutdown, report | All PR-01–PR-12 evidenced and explicit owner approval |

Do not begin a later stage before the previous stage is reviewed and approved. No Phase 4 work is permitted during these stages.

## 2. PRB-B — Configuration & Telegram Authentication

### Deliverables

1. Add a typed Telegram runtime configuration loader separate from the Phase 0 loader. Preserve config.Default(), LoadFromEnv(), and existing Config.Validate() behavior for non-Telegram foundation use.
2. Add live validation for API ID/hash, session directory/key paths, command prefixes, bootstrap timeout, shutdown timeout, and non-interactive mode. Required and optional fields must follow the configuration table in production-runtime-design.md.
3. Reuse sessionstore.LoadKeyFromFile, NewFileStore, or NewFileStoreFromEnv and the existing AES-256-GCM FileStore. No plaintext fallback, second session format, or session deletion on auth failure.
4. Implement the pinned gotd auth.UserAuthenticator only after checking the exact interface and auth.Flow implementation at the pinned commit. The authenticator must support Phone, Code, Password, explicit TOS decision, and SignUp refusal.
5. Implement a cancellable terminal input backend. Do not use a goroutine permanently blocked in bufio.Reader.ReadString or term.ReadPassword. Support the Linux deployment target with readiness polling and terminal state restoration; unsupported non-TTY/platform paths fail fast.
6. In non-interactive mode, pass nil Authenticator and let Runner.Run check Auth.Status. An unauthorized session returns promptly without reading stdin.
7. Keep authentication and filesystem errors sanitized and credential-free.

### Required tests

- Required config values missing, malformed, and valid; defaults for optional values; Phase 0 compatibility.
- Prefix parsing, duplicate/empty/control-character rejection.
- Key file format, missing key, symlink path, unsafe directory/file modes, session encryption, and atomic replacement.
- First login prompt sequence, 2FA, explicit TOS acceptance/rejection, SignUp refusal.
- Authorized session reuse without invoking prompt methods.
- Non-interactive unauthorized fail-fast.
- Cancellation at every prompt stage, terminal echo restoration, no blocked prompt goroutine, and preservation of existing encrypted session data.

### Constraints

No production Runner composition in PRB-B. No migration changes. No retry engine. Do not change gotd pin unless a separately reviewed compatibility blocker proves it necessary.

## 3. PRB-C — Live Runtime Composition & Shutdown

### Deliverables

1. Compose the production process in cmd/orvex in this order: config validation → logger/ring → SQLite pools → migrations → typed stores → TaskTracker → Registry/register/Hydrate → FloodWaitMW → Runner.
2. Add the narrow additive Runner authenticated-session hook (`OnAuthenticated`) specified in production-runtime-design.md. Before finalizing its wiring, inspect the pinned `gotd/td` `Client.Run` source (`v0.167.0-alpha.0.0.20261130222920-0cf3869d40b1`) to verify callback invocation count and reconnect semantics. It must run after auth and Self and before StartUpdates, propagate errors, and never construct a duplicate live Dispatcher.
3. In that hook, construct the P3 ClassAHandler with authenticated SelfID, prefixes, Registry, shared client.API(), TaskTracker, logger, AFK/PMPermit controllers, and ResolvePeer backed by Runner.PeersManager().
4. Construct one Dispatcher with the ClassAHandler and OnReadyChange wired to Runner.SetDispatcherAcceptingRev. Start it before Runner starts updates. Do not construct a process-global singleton TGResponder; the existing ClassAHandler creates a message-scoped TGResponder for each WorkItem. If `StartUpdates`, `prepareBootstrap`, or `updates.Manager.Run` fails or is cancelled after `OnAuthenticated` succeeds, ensure `Dispatcher` is closed cleanly so no worker goroutines leak.
5. Let Runner.StartUpdates execute its existing prepareBootstrap → updates.Manager.Run lifecycle. OnStart publishes StateInitialized; IsReady becomes true only when the Dispatcher readiness flag is also true.
6. Add production signal/error handling following the authoritative Phase 3 shutdown sequence with one shared `ORVEX_SHUTDOWN_TIMEOUT`: receive signal & create `shutdownCtx` → `Runner.StopUpdates(shutdownCtx)` → cancel `runCtx` & join `Runner.Run` / `Client.Run` → `Dispatcher.Close(shutdownCtx)` → `TaskTracker.Close(shutdownCtx)` → `pools.Close()` only after all three joined → `logger.Sync()` last. Continue safe best-effort close of subsequent components if an earlier step times out, without closing SQLite pools prematurely.
7. Do not pass the signal context as TaskTracker.RootCtx if that would cancel tracked tasks before the ordered shutdown. TaskTracker.Close owns task cancellation.
8. Update main tests and add composition tests using the existing tgmock/fakes. No live Telegram credentials in automated CI.

### Required tests

- Exact startup order and failure at each construction stage.
- Authenticated hook is invoked after Self and before StartUpdates, with invocation semantics verified against pinned `gotd/td`.
- Hook error prevents updates.Manager startup.
- Startup failure or cancellation after `OnAuthenticated` starts `Dispatcher` (e.g., `StartUpdates` / `prepareBootstrap` failure) closes `Dispatcher` cleanly with no leaked workers.
- Dispatcher starts before updates are admitted; IsReady remains false until both gates are true.
- End-to-end Runner → Dispatcher → ClassAHandler → Registry → Responder using tgmock.
- Signal and fatal-error shutdown paths use one shared deadline and preserve Phase 3 dependency close order.
- Sequential shutdown failure/timeout paths (`Runner.StopUpdates` timeout, `Runner.Run` join timeout, `Dispatcher.Close` timeout, `TaskTracker.Close` timeout): subsequent safe best-effort close steps still run, and SQLite pools are NOT closed while any component may still access them.

## 4. PRB-D — Reconnect, Checkpoint & Reliability Hardening

### Deliverables

1. Verify gotd telegram.Client internal transport reconnect against the pinned version. Do not add an ORVEX transport reconnect loop.
2. Verify Runner uses one UpdateStore for bootstrap assessment and updates.Manager StateStorage; retain BeforeRunDrop, StopOnApplyError: true, and Forget: false.
3. Test explicit Runner.RestartUpdates single-flight behavior, StopUpdates racing with restart, active manager exit, generation publication, and readiness revision ordering.
4. Verify checkpoint persistence for pts, qts, date, seq, and channel_pts across process restart and explicit manager restart. Distinguish these from transport reconnect, which is managed by gotd.
5. Classify terminal configuration, session/auth, migration/bootstrap, and update apply failures. A fatal updates.Manager error must terminate the process non-zero; do not add an automatic restart supervisor. External systemd restart policy is operator-owned.
6. Verify FloodWaitMW method-scoped cooldown, bounded method cardinality, overflow behavior, cancellation, and MaxSleep. The first RPC returning FLOOD_WAIT is not retried by this middleware; later same-method calls are delayed or fail with FloodWaitError.
7. Audit architecture ownership and DDL location.

### Required tests

- Runner manager restart and stop/restart race tests.
- Checkpoint preservation and corrupt/incomplete bootstrap fail-closed tests.
- Stale readiness revision rejection and no pre-ready Dispatcher admission.
- gotd client transport behavior verified against pinned source/tests where feasible; do not claim a live network reconnect based only on mocks.
- Terminal error classification and no internal restart loop.
- FloodWaitMW bounded behavior.
- Full normal and race test suites.

## 5. PRB-E — Live Telegram Acceptance

### Preconditions

- PRB-B, PRB-C, and PRB-D are approved.
- A dedicated non-production Telegram account is available.
- Operator can access its phone, OTP, and optional 2FA credentials interactively.
- Session key file and session directory are provisioned with required permissions.
- Live evidence collection is sanitized and excludes credentials, private messages, access hashes, and session material.

### Live procedure

1. Start from no authorized session using interactive terminal login. Verify phone, OTP, optional 2FA, explicit TOS handling if presented, and refusal of account sign-up.
2. Verify encrypted session persistence. Do not inspect or publish plaintext session data.
3. Restart the process. Verify the authorized session is reused without prompting and durable update checkpoint state is retained.
4. In a private chat with the test account, exercise .help, .ping, .id, .info, .notes, and owner-only automation commands.
5. Verify AFK activation, response, and owner-activity clearing behavior.
6. Verify PMPermit warning/approval/block-local-suppression behavior with a second controlled test user. Confirm the feature does not claim Telegram-level blocking.
7. Verify Notes add/get/list/delete and persistence across restart.
8. Exercise selected diagnostics and admin commands with correct owner/sudo identities. Never expose secret data in .logs or .info.
9. Send SIGTERM during normal operation. Verify Runner stops, Dispatcher workers join, TaskTracker has no active tasks, SQLite closes only after safe joins, and logger sync is attempted.
10. Record actual observed results. A simulated tgmock result must not be represented as a live Telegram result.

### Deliverable

Create docs/reports/production-runtime-acceptance-report.md. Map PR-01 through PR-12 to PASS/FAIL/NOT APPLICABLE, exact source commit, environment, commands, sanitized logs, and live actions. The report must explicitly distinguish unit, integration, and live evidence.

PRB-E closes only after the Project Owner approves the report. This approval does not implicitly authorize Phase 4.

## 6. Global implementation rules

- Check current main HEAD and record it before each stage; pull fast-forward only when working in a local checkout.
- Do not inspect or poll CI unless explicitly requested.
- Format Go changes and run the full standard verification gate for every code stage.
- Update tests when behavior, lifecycle, or public APIs change.
- Keep approved Phase 0–3 designs closed. Reopen only for a concrete implementation blocker and document the minimal additive change.
- Do not silently change the gotd pin, schemas, command semantics, or checkpoint contract.
- No code changes during PRB-A.
- No production Telegram account or credentials in CI.
- Do not claim a command, reconnect, or live acceptance passed unless its evidence was actually observed.
- No Phase 4 implementation or planning without separate explicit authorization.

## 7. Final outcome before Phase 4

At successful PRB-E closure, ORVEX will have a production entrypoint that validates config, securely loads/reuses encrypted Telegram sessions, performs controlled interactive authentication, composes the already-approved Phase 0–3 runtime, processes Telegram updates through the existing bounded pipeline, preserves update checkpoints, handles transport reconnect through gotd, and shuts down in a bounded and dependency-safe order.

This outcome is only a verified live Phase 0–3 userbot foundation. It does not imply Phase 4 has started or been approved.
