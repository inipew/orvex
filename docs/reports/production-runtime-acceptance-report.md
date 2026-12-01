# ORVEX — Production Runtime Acceptance Report (`PRB-E`)

**Stage:** `PRB-E` — Live Telegram Verification & Acceptance Report  
**Target Source Commit:** `a46f1f54d6941de1841cd3784734bdb8865acfe2`  
**Environment:** `go version go1.27.4-X:nodwarf5 linux/amd64` on `Linux 7.3.6-arch1-1 x86_64`  
**Pinned `gotd/td`:** `v0.167.0-alpha.0.0.20261130222920-0cf3869d40b1`  
**Phase 4 Status:** Unauthorized (pending explicit Project Owner closure of `PRB-E` and separate authorization)

---

## 1. Live Findings Resolved During `PRB-E`

Two real-world Telegram runtime issues surfaced during live testing and were fixed, verified, and committed prior to final live acceptance:

1. **`33e166e` (`fix(runtime): count, debug-log, and ignore unhandled tg.UpdateClass items on live Telegram`):**  
   Live Telegram sessions emit valid `tg.UpdateClass` variants outside ORVEX's 14 modeled types (e.g., `*tg.UpdateConfig`, reactions, read/delete/draft updates). Previously `Dispatcher.Handle` returned `ErrUnknownInnerUpdate`, halting `updates.Manager` (`StopOnApplyError: true`). `Dispatcher.Handle` now counts `UnknownInnerUpdates`, debug-logs the type name (`%T`), and skips unhandled `tg.UpdateClass` items safely while preserving `ErrUnknownUpdatesEnvelope` fail-closed behavior.
2. **`a46f1f5` (`fix(builtin): support UpdateNewChannelMessage for supergroup and channel commands/AFK`):**  
   Supergroups and channels deliver messages via `*tg.UpdateNewChannelMessage`. `ClassAHandler` (`extractNewMessage`) now handles both `*tg.UpdateNewMessage` and `*tg.UpdateNewChannelMessage`.

---

## 2. Acceptance Matrix (`PR-01` – `PR-12`)

| ID | Category | Status | Evidence Summary (Unit / Integration vs. Live) |
| --- | --- | --- | --- |
| `PR-01` | Config | **PASS** | **Unit:** `internal/config` (`TestLoadTelegramFromLookupValidAndDefaults`, `TestLoadTelegramFromLookupValidationAndNoSecretEcho`, `TestLoadTelegramFromLookupNilLookup`) pass with no secret echo. **Live:** `/tmp/orvex` loaded typed config from `/tmp/orvex-live/env.sh`. |
| `PR-02` | Security | **PASS** | **Unit:** `internal/store/sessionstore` and `internal/observability` pass (`0700` dir, `0600` key/session, symlink rejection, AES-256-GCM, redaction). **Live:** `/tmp/orvex-live/session` (`700`) and `/tmp/orvex-live/session.key` (`600`) enforced; no secrets logged. |
| `PR-03` | Auth: first login | **PASS** | **Unit:** `internal/tgadapter` (`TestInteractiveAuthenticatorPromptsAndValidation`, `TestTerminalInputLinuxPTYReadSecretAndCancel`) pass. **Live (Operator):** Interactive first login completed (phone, OTP, 2FA) and persisted encrypted `session.enc`. |
| `PR-04` | Auth: reuse / non-interactive | **PASS** | **Unit:** `internal/tgadapter` (`TestRunnerNonInteractiveUnauthorizedSession`) passes with `tgmock` `401 AUTH_KEY_UNREGISTERED`. **Live (Operator):** Restart with `ORVEX_AUTH_NON_INTERACTIVE=true /tmp/orvex` reused the authorized encrypted session without prompting. |
| `PR-05` | Auth: cancellation | **PASS** | **Unit:** `internal/tgadapter` (`TestInteractiveAuthenticatorCancellation`, `TestTerminalInputLinuxPTYReadSecretAndCancel`) verify prompt cancellation, terminal `ECHO` restoration, and zero leaked reader goroutines. |
| `PR-06` | Startup ordering | **PASS** | **Integration:** `cmd/orvex` (`TestRunProductionCompositionLivePipelineAndOrderedShutdown`, `TestRunProductionAuthDispatcherFailureAndPreCallbackShutdown`) and `internal/tgadapter` (`TestRunnerOnAuthenticatedHookOrderingAndFailure`) pass. |
| `PR-07` | Readiness | **PASS** | **Integration:** `internal/tgadapter` (`TestRunnerLifecycleTransitionsAndReadinessSeam`, `TestRunnerDispatcherReadinessStaleRevisionRejected`) verify `StateInitialized && dispatcherAccepting` gate and stale revision rejection. |
| `PR-08` | Live pipeline | **PASS** | **Integration:** `cmd/orvex` (`TestPhase3CommandPipelinePersistenceAndShutdown`, `TestPhase3CombinedRunnerAndPluginsAcceptance`) and `internal/plugins/builtin` (`TestOrchestratorSupergroupChannelMessageAndAFK`). **Live (Operator):** `.help`, `.ping`, `.id`, `.p` executed in private chat (`peer_kind=1`); commands verified in group and channel; `.pmpermit on`, `.pmpermit status`, `.a`/`.da`, warn progression (`warns=3` → `blocked`), `.notes`, `.afk`, and `.sudo` verified across private chat and group with second test account. |
| `PR-09` | Reconnect / checkpoint | **PASS** | **Integration:** `cmd/orvex` (`TestRunProductionCheckpointPreservedAcrossRestart`) and `internal/tgadapter` (`TestUpdatesBeforeRunDropStopOnApplyErrorAndForgetFalseRestart`, `TestRunnerBootstrapGateFreshExistingAndFailClosed`, `TestRunnerDispatcherStartupGetDifferenceIntegration`) pass. **Live (Operator):** Restart reused persisted state/checkpoint and transport disconnect/reconnect recovered updates. |
| `PR-10` | Error classification | **PASS** | **Unit / Integration:** `cmd/orvex` (`TestRunProductionTerminalErrorsNoRetryLoop`) and `internal/tgadapter` (`TestFloodWaitMWMethodScopingAndConcurrency`, `TestFloodWaitMWContextCancellationAndMaxSleep`, `TestFloodWaitMWCapacityOverflowNoActiveEvictionAndRecovery`) pass with zero internal retry loops. |
| `PR-11` | Shutdown | **PASS** | **Integration:** `cmd/orvex` (`TestRunProductionShutdownDuringOnAuthenticatedWaitsAndOrdersClose`, `TestRunProductionHookTimeoutSkipsTaskTrackerAndSQLiteClose`, `TestOrderedShutdownSequentialTimeoutsAndSQLiteSafety`) verify 8-step shutdown and SQLite safety. **Live (Operator):** `SIGTERM` shutdown completed cleanly. |
| `PR-12` | Architecture integrity | **PASS** | **Audit & Suite:** `go vet ./...`, `go test -count=1 ./...`, `go test -race -count=1 ./...`, `go build ./...`, `git diff --check`, and `rg -n "CREATE TABLE" internal/ cmd/` confirm single `Runner`, `Dispatcher`, `TaskTracker`, `TGResponder`, `FloodWaitMW`, and migrations-only production DDL. |

---

## 3. Sanitized Live Evidence Summary

- **Setup:** Non-secret helper `/tmp/orvex-live-setup.sh` prepared `/tmp/orvex-live/session` (`700`) and `/tmp/orvex-live/session.key` (`600`).
- **Observed live command logs (sanitized):**
  - `{"level":"info","msg":"command executed","command":"help","peer_kind":1,"outcome":"executed"}`
  - `{"level":"info","msg":"command executed","command":"ping","peer_kind":1,"outcome":"executed"}`
  - `{"level":"info","msg":"command executed","command":"id","peer_kind":1,"outcome":"executed"}`
  - `{"level":"info","msg":"command executed","command":"p","peer_kind":1,"outcome":"executed"}`
- **Observed live PM Permit status (sanitized):**  
  `PM Permit: enabled=true, max_warns=3`, `Peer <redacted-test-peer-id>: blocked (warns=3)`.

### Clarified Phase 3 By-Design Behaviors (Observed Live)
1. **No auto-approve on outgoing owner PM:** Phase 3 `pmpermit` requires explicit `.pmpermit approve` / `.a`; outgoing owner PMs do not auto-approve peers.
2. **PM Permit scope:** Private chats (`PeerUser`) only; groups and channels are never gated by `pmpermit`.
3. **Silent AFK auto-clear:** Non-`.afk` owner activity clears AFK silently without sending an un-AFK message to the active chat; explicit `.afk --off` replies `"AFK disabled."`.
4. **Local suppression on `blocked`:** `PMStatusBlocked` suppresses further warning replies and blocks commands/AFK locally without calling Telegram's `contacts.block` RPC (consistent with `PRB-A` design).

---

## 4. Automated Verification Gate Results (`a46f1f54d6941de1841cd3784734bdb8865acfe2`)

All 13 Go packages passed after the final source edit:

- `go vet ./...` — exit code `0`
- `go test -count=1 ./...` — exit code `0` (13/13 packages `ok`)
- `go test -race -count=1 ./...` — exit code `0` (13/13 packages `ok`)
- `go build ./...` — exit code `0`
