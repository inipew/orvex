# ORVEX — Production Runtime Design

**Stage:** Stage 2 — PRB-A (Design Only)
**Status:** Approved
**Baseline:** 665ce25f2ebf8d2e9777cac4606422fed6480988
**Scope:** Compose the approved Phase 0–3 foundation into a live Telegram userbot process without introducing parallel runtime, persistence, RPC, or retry engines.

## 1. Purpose and binding constraints

PRB-A defines the implementation contract for PRB-B through PRB-E. It does not authorize production code changes. Phase 0–3 contracts remain authoritative unless a narrowly scoped additive extension is explicitly identified below and approved as part of PRB-A.

The implementation MUST preserve these constraints:

- gotd/td owns MTProto transport, connection recovery, RPC invocation, and update sequencing.
- One tgadapter.Runner owns the telegram.Client, peers.Manager, and updates.Manager lifecycle.
- One runtime.Dispatcher owns bounded Class A and Class B admission and execution.
- One runtime.TaskTracker owns bounded cooperative background tasks.
- One plugins.Registry owns compile-time plugin registration, hydration, and command dispatch.
- internal/store/migrations remains the only owner of production DDL.
- appstore remains typed application persistence; sessionstore remains encrypted gotd session storage; updatestore remains durable update checkpoint storage.
- All plugin message output goes through runtime.Responder / TGResponder.
- No second Dispatcher, TaskTracker, outbound RPC executor, retry supervisor, event bus, scheduler, generic inbox/outbox, dynamic plugin loader, or persistence framework.
- All queues, caches, worker counts, task counts, and retained histories remain bounded.
- No universal exactly-once delivery guarantee is claimed. Cancellation does not prove a side effect did not happen.

## 2. Correct runtime ownership model

The phrase “single TGResponder instance” is not an accurate description of the existing implementation. ClassAHandler creates a TGResponder for the current WorkItem/message through runtime.NewTGResponder. These are message-scoped Responder instances sharing the same gotd API/client. This is the required model: one Responder abstraction and one transport owner, not a global singleton Responder object.

| Component | Owner | Contract |
|---|---|---|
| Config | cmd/orvex | Load typed Phase 0 and Telegram runtime configuration; validate before opening resources |
| Logger and RingBuffer | cmd/orvex / observability | One redacting logger and bounded ring buffer |
| SQLite pools | cmd/orvex / sqlite | One writer pool and bounded reader pool; close only after all users have stopped |
| Migrations | migrations | Run Phase3 migration set once before constructing SQLite repositories |
| AppStore | appstore | Typed plugin/admin/AFK/PMPermit/Notes persistence |
| PeerStore and bounded cache | cmd/orvex → Runner | Passed to RunnerConfig; Runner owns peers.Manager |
| UpdateStore | cmd/orvex → Runner | One CheckpointStore used by Runner and updates.Manager |
| SessionStore | cmd/orvex → gotd Client | AES-256-GCM encrypted session.Storage |
| TaskTracker | cmd/orvex | One bounded cooperative task tracker; capacity 16 unless separately approved |
| Registry | cmd/orvex | Register builtins and Hydrate before update acceptance |
| ClassAHandler | cmd/orvex → Dispatcher | One P3 orchestrator configured with authenticated SelfID |
| Dispatcher | cmd/orvex | One bounded Dispatcher; readiness publication wired to Runner |
| Runner | cmd/orvex | One lifecycle owner for Client, peers.Manager, and updates.Manager |
| TGResponder | ClassAHandler, per WorkItem | Message-scoped response object using the shared gotd API and TaskTracker |
| FloodWaitMW | telegram.Client options | One bounded method-scoped cooldown middleware |

## 3. Required minimal Runner composition hook

The current Runner.Run implementation authenticates, obtains client.Self(ctx), and immediately calls StartUpdates(..., nil). It does not currently expose a callback between Self acquisition and StartUpdates. Therefore the proposed composition sequence cannot be implemented exactly as written without a small additive Runner API.

PRB-C MUST add one narrow, error-returning authenticated-session hook to RunnerConfig (proposed name: OnAuthenticated). Its contract:

1. Runner.Run calls it after authentication and successful client.Self(ctx), and before StartUpdates.
2. It receives the callback context and authenticated Self identity (prefer the minimum required values: user ID and bot flag; do not expose mutable application state).
3. It may construct ClassAHandler and Dispatcher, wire Dispatcher.OnReadyChange to Runner.SetDispatcherAcceptingRev, and call Dispatcher.Start().
4. It returns an error. A construction or Dispatcher.Start error aborts startup and is returned by Runner.Run; it must not be swallowed.
5. Startup-failure cleanup: if OnAuthenticated constructs and starts Dispatcher and a subsequent step (StartUpdates, prepareBootstrap, or updates.Manager.Run) fails or is cancelled, the composition owner MUST close Dispatcher before Runner.Run returns so no worker goroutines remain alive after failed startup.
6. It must not start another Runner, client, update manager, or worker system, and must never construct a second live Dispatcher without closing any prior instance.
7. Pinned-source verification (`gotd/td` commit `0cf3869d40b1c085750c12d470c14c80eb664cb3`, `telegram/connect.go` and `telegram/lifecycle.go`): `Client.Run` is single-use; its callback is invoked once the primary connection is ready, is NOT re-invoked on internal `reconnectUntilClosed` transport reconnects, and returning an error from the callback stops `Run`. Consequently, `OnAuthenticated` serves cleanly as a pre-`StartUpdates` composition seam without recreating `Dispatcher` on transport reconnects, while `PRB-C` tests must still pin invocation count and failure-cleanup behavior.

This hook is an additive lifecycle integration seam, not a second runtime. The existing Runner.Run behavior should remain source-compatible when the hook is nil. The exact exported signature must be finalized against the pinned gotd and current Runner API during PRB-C.

## 4. Configuration contract

Phase 0 config.Default(), LoadFromEnv(), and Config.Validate() remain compatible with tests and tools that only need the foundation configuration. PRB-B adds a separate typed Telegram/runtime loader and validator; it must not make Telegram credentials mandatory for existing Phase 0 configuration tests.

| Environment variable | Requiredness and default | Validation / use |
|---|---|---|
| ORVEX_LOG_LEVEL | Existing default: info | debug, info, warn, error |
| ORVEX_LOG_FORMAT | Existing default: json | json or console |
| ORVEX_DB_PATH | Existing default: orvex.db | Non-empty; reject NUL/CR/LF |
| ORVEX_TG_API_ID | Required for live runtime | Integer greater than zero |
| ORVEX_TG_API_HASH | Required for live runtime | Non-empty; reject whitespace/control characters; never log or echo |
| ORVEX_SESSION_DIR | Default: ./data/session | Non-empty safe path; session directory is hardened to 0700 by FileStore |
| ORVEX_SESSION_KEY_FILE | Required for live runtime | Use sessionstore.LoadKeyFromFile / NewFileStoreFromEnv; no key material in errors |
| ORVEX_SESSION_PREV_KEY_FILE | Optional | Previous key for the existing rotation mechanism |
| ORVEX_COMMAND_PREFIXES | Default: dot prefix | Comma-separated; trim; reject empty elements, control characters, and duplicates |
| ORVEX_BOOTSTRAP_TIMEOUT | Default: 15s | Positive duration; maps to RunnerConfig.BootstrapTimeout |
| ORVEX_SHUTDOWN_TIMEOUT | Default: 10s | Positive duration; one shared shutdown deadline |
| ORVEX_AUTH_NON_INTERACTIVE | Default: false | When true, do not construct an interactive Authenticator; unauthorized session fails fast |

Do not add a generic ORVEX_RPC_TIMEOUT in PRB-B. The existing design does not provide a universal per-RPC deadline layer, and adding one would imply a new cross-cutting policy not present in Phase 0–3. Apply context deadlines only at call sites that own a bounded operation, including bootstrap. FloodWaitMW retains its own bounded MaxSleep policy (default 30s) and bounded method cardinality (default 256); expose additional configuration only if a concrete operational need is demonstrated.

Validation errors must identify the variable and rule without echoing raw values. Never print API hash, session keys, phone numbers, OTP codes, 2FA passwords, or raw authentication input. Sanitize top-level stderr and structured log fields. Do not rely on redaction as permission to log credentials in the first place.

## 5. Session storage and filesystem security

Use the existing sessionstore implementation; do not create a second session format or plaintext fallback.

- Resolve the session file under ORVEX_SESSION_DIR using a fixed application-owned filename.
- Load the primary key with sessionstore.LoadKeyFromFile or NewFileStoreFromEnv. The key must be 32 raw bytes or 64 hexadecimal characters.
- The key file must be a regular non-symlink file and must not grant group/world permissions. Its parent directory must be non-symlink and must not grant group/world permissions.
- FileStore rejects symlink path components. It hardens the session directory to 0700 and session file/temp file to 0600 when loading/storing. Do not describe this as rejecting every overly permissive existing session mode: the current implementation attempts to chmod the session directory/file to the required mode and returns an error if hardening fails.
- Session writes use the existing encrypted atomic replacement and fsync path. Atomic replacement prevents a torn envelope; it does not promise that a cancelled login leaves no session file or no intermediate auth state.
- After cancellation or interrupted login, retain the encrypted file, then let gotd Auth.Status determine whether the session is authorized on the next start. Never silently delete or overwrite a session because authentication failed.
- Key rotation uses the existing previous-key read and primary-key rewrite behavior. Operators must retain the previous key until the new session envelope has been successfully rewritten and verified.

## 6. Authentication contract

Use the pinned gotd/td version in go.mod and verify the exact auth.UserAuthenticator interface and auth.Flow behavior from that revision before implementation. Do not copy signatures from a different gotd release.

Interactive authentication is permitted only when ORVEX_AUTH_NON_INTERACTIVE is false and a supported interactive terminal is available. A non-TTY daemon must fail fast rather than block on stdin. Production must not fall back to a background goroutine blocked forever in ReadString or ReadPassword.

The authenticator contract:

1. Phone(ctx) prompts for the account phone number.
2. Code(ctx, sentCode) prompts for the Telegram login code.
3. Password(ctx) prompts for the optional 2FA password without echo.
4. AcceptTermsOfService(ctx, tos) displays the relevant terms and requires an explicit affirmative user action; never auto-accept.
5. SignUp(ctx) always returns an explicit “sign-up disabled” error. ORVEX must not create a new Telegram account.
6. No phone number, OTP, password, or terms response is written to logs, command-line arguments, or diagnostic ring buffer.

Cancellation must be real, not merely checked before a blocking read. The production terminal reader must use a cancellation-aware input mechanism (for the Linux deployment target, a poll/readiness-based terminal implementation with bounded polling is acceptable), restore terminal state on every return path, and avoid leaving a blocked reader goroutine. If a platform has no supported cancellable terminal backend, interactive login must fail closed on that platform until one is implemented. Unit tests inject a deterministic input backend and verify cancellation during phone, code, password, and terms prompts.

With ORVEX_AUTH_NON_INTERACTIVE=true, Runner receives no Authenticator. Runner.Run must check Auth.Status and return a clear unauthorized-session error without prompting. With an authorized stored session, gotd must reuse the session without invoking prompts.

Invalid/revoked authorization, corrupt encrypted session, missing key, and failed decryption are terminal startup failures. Do not silently delete session/key files or create an automatic login retry loop.

## 7. Startup and readiness sequence

The production sequence is:

1. Load Phase 0 configuration and typed Telegram runtime configuration; validate all fields before opening resources.
2. Create RingBuffer and redacting logger.
3. Open SQLite pools.
4. Run migrations.Phase3() through sqlite.Migrate before constructing any SQLite repository.
5. Construct AppStore, PeerStore plus bounded cache, UpdateStore, and encrypted SessionStore.
6. Construct one TaskTracker with bounded capacity. Its RootCtx must not be the signal context if shutdown ordering requires TaskTracker.Close to own cancellation; use a process-lifetime context that is cancelled by TaskTracker.Close.
7. Construct Registry, register the approved builtins, and complete Registry.Hydrate(ctx).
8. Construct FloodWaitMW and Runner with the existing stores, UpdateHandler, middleware, and the narrow OnAuthenticated hook.
9. Start Runner.Run(runCtx).
10. Runner authenticates (IfNecessary when an Authenticator exists, otherwise Auth.Status), then obtains client.Self(ctx).
11. Runner invokes OnAuthenticated. The hook constructs ClassAHandler with SelfID, command prefixes, Registry, client.API(), TaskTracker, AFK/PMPermit controllers, logger, and ResolvePeer backed by Runner.PeersManager(). It constructs Dispatcher with that handler and OnReadyChange wired to Runner.SetDispatcherAcceptingRev, then calls Dispatcher.Start().
12. Runner calls StartUpdates. Runner's existing prepareBootstrap path inspects bootstrap state and, only for a fresh database, obtains UpdatesGetState and commits the initial baseline.
13. updates.Manager.Run invokes OnStart. Runner publishes active manager/generation and StateInitialized. Since Dispatcher is already accepting, Runner.IsReady() becomes true only when both readiness halves are true.
14. Incoming updates flow through telegram.Client's UpdateHandler → Runner.dispatchIncoming gate → active updates.Manager.Handle → configured Dispatcher handler → Dispatcher → ClassAHandler → Registry.ExecuteCommand → message-scoped Responder/TGResponder → shared gotd API.

The gate is intentionally false before both Runner StateInitialized and Dispatcher accepting. The Dispatcher may be started in OnAuthenticated while Runner is still StateStopped/Starting; this does not admit updates because Runner's state half of the gate remains false.

The current Runner.Run does not expose step 11 yet. The additive hook specified in section 3 is a PRB-C deliverable and must be covered by ordering and error-propagation tests.

## 8. Error classification and reconnect policy

| Category | Examples | Required behavior |
|---|---|---|
| Configuration | Missing required API ID/hash/key path; invalid prefixes or duration | Fail before resource startup; non-zero exit |
| Filesystem/security | Symlink, unsafe key path, key permissions, decrypt failure | Fail closed; sanitized operator guidance; no silent file deletion |
| Authentication | Unauthorized session in non-interactive mode, revoked auth key, user deactivated, rejected login | Terminal for this process; no internal infinite retry |
| Database/bootstrap | Migration failure, corrupt/incomplete initialized checkpoint | Fail closed; no updates accepted |
| Transport interruption | Network drop, reconnectable DC/network error | gotd telegram.Client reconnect loop owns recovery internally |
| Update apply/manager error | StopOnApplyError after Class A failure | Runner returns error; process performs bounded shutdown and exits non-zero |
| FloodWait | FLOOD_WAIT_X from an RPC | FloodWaitMW records a bounded method-scoped cooldown and returns the original RPC error. Subsequent calls to that method wait up to MaxSleep or return FloodWaitError when the cooldown exceeds the bound. It is not a same-request retry engine. |
| Dispatcher admission/handler | Class A queue full, ack deadline, handler error | Return non-nil error to updates.Manager; StopOnApplyError halts advancement; Class B remains shed-only |
| Shutdown timeout | Runner, Dispatcher, or TaskTracker cannot join by deadline | Report bounded unfinished state, do not close SQLite pools while a component may still use them, exit non-zero |

gotd telegram.Client.Run owns transport reconnection internally. Its callback is invoked on successful session initialization; the pinned source contains the internal reconnect loop. ORVEX must not wrap Client.Run in another connection retry loop.

Runner owns updates.Manager generations and exposes explicit StartUpdates, StopUpdates, and RestartUpdates operations. Production must not add an automatic restart supervisor in PRB-D. A fatal updates.Manager/apply error returns from Runner.Run and causes the process to exit non-zero. An external service manager may restart the process according to operator policy; that is outside ORVEX and must not be duplicated in code. Process restart uses the same durable UpdateStore and Forget:false.

## 9. Graceful shutdown contract

**Authoritative contract & supersession:** The Phase 3 shutdown contract (`docs/design/phase3-runtime-design.md`, Section 4) is the **sole authoritative operational shutdown sequence** for ORVEX. Earlier high-level architecture summaries in the research baseline (D09 / D13, where `TaskTracker` was listed before `Runner` or `Dispatcher`) are superseded by the Phase 3 ownership order below.

Use one shared shutdown context (`shutdownCtx`) created from `context.Background()` with `ORVEX_SHUTDOWN_TIMEOUT` when the shutdown signal is received. Do not create a fresh full timeout for each step.

1. Receive shutdown signal (`SIGINT` / `SIGTERM`) and create one shared `shutdownCtx` bounded by `ORVEX_SHUTDOWN_TIMEOUT`.
2. Stop accepting new updates via `Runner.StopUpdates(shutdownCtx)`, which marks `Runner` not ready, requests manager cancellation, and joins the active `updates.Manager` and any in-flight `RestartUpdates`.
3. Cancel `runCtx` (if still active from pre-`StartUpdates` startup/auth) and wait for `Runner.Run` / `gotd Client.Run` to return so the `Client.Run` callback and its cleanup have completed. Cancelling `runCtx` bounds startup/auth cancellation without altering the Phase 3 ownership order.
4. Call `Dispatcher.Close(shutdownCtx)`. It stops admission, cancels worker contexts, resolves/fails queued work according to the existing `Dispatcher` contract, and joins workers. Do not describe this as guaranteeing every queued side effect completed.
5. Call `TaskTracker.Close(shutdownCtx)`. It rejects new tasks, cancels active task contexts, and waits cooperatively for task goroutines. This is cancel-and-join, not an unconditional drain guarantee. Use `TaskTracker.Snapshot()` for bounded unfinished-task diagnostics.
6. Close SQLite pools (`pools.Close()`) **only** after `Runner`, `Dispatcher`, and `TaskTracker` have all joined successfully. Never close SQLite pools while an update handler or tracked task may still access them.
7. Call `logger.Sync()` last, preserving the primary runtime/shutdown error and reporting sync errors without exposing secrets.

If any step fails or times out, continue safe best-effort cancellation and close of subsequent lifecycle components (e.g., `Dispatcher.Close` and `TaskTracker.Close` must still be attempted if `Runner.StopUpdates` or `Runner.Run` join times out), **never** close SQLite pools while any component may still be running, exit non-zero, and let process termination reclaim remaining resources. Do not claim goroutines were forcibly stopped; Go cancellation is cooperative.

The signal context must not be passed as TaskTracker.RootCtx if that would cancel tracked tasks before the ordered shutdown begins. TaskTracker.Close owns cancellation. Dispatcher worker cancellation is owned by Dispatcher.Close.

## 10. Security and observability

- API hash, session keys, phone, OTP, 2FA password, and raw terminal input are never logged.
- Use redactingCore and SanitizeText for logs and top-level stderr; do not rely on sanitization instead of avoiding secret logging.
- Diagnostic ring buffer remains bounded and stores only already-redacted output.
- Do not return raw SQLite, filesystem, gotd, or access-hash details in Telegram replies.
- Session key and session file permissions follow the existing sessionstore contract; reject symlinks.
- No session file or key file is included in diagnostic output, crash reports, acceptance artifacts, or repository commits.
- Dedicated test account only for PRB-E; do not use the owner's production account for destructive acceptance tests.

## 11. Explicit non-goals

No Phase 4 features, new plugin capabilities, scheduler, event bus, retry supervisor, generic RPC executor, universal timeout layer, generic persistence framework, second runtime, or new account-management behavior. PRB-A–E are solely for making the approved Phase 0–3 foundation run as a live userbot and proving its lifecycle.
