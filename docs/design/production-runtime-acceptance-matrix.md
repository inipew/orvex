# ORVEX — Production Runtime Acceptance Matrix

**Stage:** Stage 2 — PRB-A (Design Only)
**Status:** Revised for Project Owner Review (Corrective Pass)
**Baseline:** 24df39b301eae5594ff01cf0a9fe551388bc1d43
**Scope:** Verification and acceptance criteria for PRB-B through PRB-E, ending with live Telegram userbot verification. This matrix does not authorize Phase 4.

## 1. Acceptance matrix

| ID | Category | Requirement | Verification | Evidence | Target |
|---|---|---|---|---|---|
| PR-01 | Config | Required live values ORVEX_TG_API_ID, ORVEX_TG_API_HASH, and ORVEX_SESSION_KEY_FILE fail validation when missing/invalid. Prefixes and configured timeouts reject malformed values; optional values use documented defaults. Phase 0 config loading remains compatible without Telegram credentials. No secret value is echoed. | Unit | Typed config tests, missing/invalid matrix, secret non-echo assertions | PRB-B |
| PR-02 | Security | Session/key paths reject symlinks and non-regular key/session targets. Key file and its parent directory reject group/world permission bits. Existing session directory/file are hardened to 0700/0600 by FileStore; inability to harden is fatal. No plaintext session fallback. | Unit + startup negative | sessionstore tests for symlinks, permissive key modes, chmod/hardening success and failure, encrypted envelope, startup failure | PRB-B |
| PR-03 | Auth: first login | Interactive auth supports phone, OTP, optional 2FA, explicit TOS decision, and SignUp refusal. Successful auth is persisted through encrypted session.Storage. No credential is logged. | Unit + live | Injected authenticator/input tests; sanitized live login evidence | PRB-B, PRB-E |
| PR-04 | Auth: reuse/non-interactive | Authorized encrypted session starts without invoking prompts. Non-interactive unauthorized session fails fast and never reads stdin. | Unit + live | Auth status tests and sanitized restart evidence | PRB-B, PRB-E |
| PR-05 | Auth: cancellation | Cancellation during phone, OTP, 2FA, or TOS prompt returns promptly, restores terminal mode/echo, leaves no blocked reader goroutine, and does not corrupt an existing encrypted session. A cancelled login may leave a complete encrypted but unauthorized/intermediate session; next start must check Auth.Status. | Unit | Cancellable input backend tests, terminal restoration tests, cancellation and session-integrity tests | PRB-B |
| PR-06 | Startup ordering | Migrations → repositories/stores → TaskTracker → Registry registration/Hydrate → Runner.Run auth/Self → OnAuthenticated hook builds ClassAHandler and starts Dispatcher → prepareBootstrap → updates.Manager.OnStart/StateInitialized. OnAuthenticated hook is additive and error-returning; failure aborts startup, never constructs a duplicate live Dispatcher, and failure/cancellation after Dispatcher starts (before updates are ready) closes Dispatcher cleanly. Callback invocation semantics are verified against pinned gotd/td. | Unit + integration | Composition ordering test, hook error test, post-hook StartUpdates failure cleanup test, pinned gotd invocation test, Runner lifecycle test | PRB-C |
| PR-07 | Readiness | Runner.IsReady is false until Runner state is StateInitialized AND Dispatcher accepting is true. Stopped/starting/stopping states remain not ready. Stale readiness revisions are rejected. Updates received before both gates are true are not admitted to Dispatcher. | Unit + integration | tgadapter and runtime tests including stale revision and pre-ready update cases | PRB-C, PRB-D |
| PR-08 | Live pipeline | End-to-end tgmock and live tests execute the actual Phase 3 command catalog: .help, .ping, .id, .info, .logs, .setlvl, .cancel, .status, .afk, .pmpermit, and .notes. No nonexistent .diag command is assumed. Test command scope/owner rules and message-scoped Responder output. | Integration + live | tgmock pipeline suite and sanitized Telegram evidence for selected commands | PRB-C, PRB-E |
| PR-09 | Reconnect/checkpoint | gotd transport reconnect remains owned by telegram.Client. Process restart and explicit Runner manager restart preserve pts/qts/date/seq/channel_pts through the same UpdateStore and Forget:false. BeforeRunDrop and StopOnApplyError remain configured. | Integration + live restart | Runner restart/checkpoint tests, persisted checkpoint assertions, live restart evidence | PRB-D, PRB-E |
| PR-10 | Error classification | Config, missing key, corrupt session/bootstrap, revoked authorization, migration failure, and fatal update apply errors terminate without an ORVEX retry loop. FloodWaitMW behavior is tested accurately: first FLOOD_WAIT RPC returns its error and records a bounded method cooldown; later calls wait up to MaxSleep or return FloodWaitError. | Unit + integration | Negative lifecycle tests, FloodWaitMW tests, process exit classification | PRB-D |
| PR-11 | Shutdown | Authoritative Phase 3 sequence with one shared ORVEX_SHUTDOWN_TIMEOUT: signal → Runner.StopUpdates → cancel runCtx & join Runner.Run → Dispatcher.Close → TaskTracker.Close → pools.Close only after all three joined → logger.Sync last. Sequential failure/timeout paths (Runner.StopUpdates timeout, Runner.Run join timeout, Dispatcher.Close timeout, TaskTracker.Close timeout) continue safe best-effort close of later components, return non-zero, and never close SQLite pools under active users. | Integration + live | Ordering test, per-stage timeout & best-effort continuation tests, active task snapshot, Runner/Dispatcher stopped state, no-premature-pools-close test, sanitized SIGTERM evidence | PRB-C, PRB-E |
| PR-12 | Architecture integrity | No second Runner, Dispatcher, TaskTracker, transport/RPC executor, FloodWaitMW, retry supervisor, event bus, scheduler, or DDL outside migrations. Per-WorkItem TGResponder instances are expected; a second outbound execution subsystem is not. | Code audit + tests | DDL search review, dependency/ownership audit, vet, normal and race suites | PRB-B–E |

## 2. Evidence rules

- Every acceptance item records PASS, FAIL, or NOT APPLICABLE with a reason. No blank status is treated as pass.
- Record the exact commit SHA, Go version, operating system, command executed, exit status, and relevant test names.
- Live evidence must be sanitized. Never include phone numbers, OTP, 2FA password, API hash, session key, session file contents, access hashes, or private message bodies.
- A test account must be dedicated to ORVEX acceptance. Do not use a production/personal account for destructive tests.
- Live tests must identify which actions were actually performed. A mock test is not evidence of a live Telegram operation.
- Do not use raw process-wide goroutine counts as the sole leak criterion. Assert Runner stopped, Dispatcher workers joined, TaskTracker.ActiveCount/Snapshot empty, and SQLite closed only after safe joins.

## 3. Standard verification gates for every code stage PRB-B through PRB-D

Before a stage commit is submitted for review:

1. gofmt -w internal/ cmd/ && test -z "$(gofmt -l .)"
2. go vet ./...
3. go test -count=1 ./...
4. go test -race -count=1 ./...
5. go build ./...
6. git diff --check
7. rg -n "CREATE TABLE" internal/ cmd/ and manually classify every hit. Production DDL is allowed only in internal/store/migrations; explicit SQL test fixtures are allowed and must be identified as fixtures.

Documentation-only PRB-A and PRB-E report commits do not require Go formatting or Go test commands unless they also change Go source. Do not poll CI unless the Project Owner explicitly asks.

## 4. Final pre-Phase 4 gate

Phase 4 remains unauthorized until all of the following are true:

1. PR-01 through PR-12 have recorded passing evidence in docs/reports/production-runtime-acceptance-report.md, or an explicitly approved NOT APPLICABLE disposition.
2. PRB-B, PRB-C, and PRB-D have been reviewed and approved at their respective gates.
3. PRB-E live tests pass on the dedicated Telegram account for first login, encrypted session reuse, command pipeline, AFK/PMPermit/Notes persistence, process restart/checkpoint recovery, and graceful SIGTERM shutdown.
4. The acceptance report references the exact final source commit and sanitized evidence.
5. The Project Owner explicitly approves PRB-E closure.

Passing the matrix does not itself authorize Phase 4. A separate explicit Project Owner decision is required.
