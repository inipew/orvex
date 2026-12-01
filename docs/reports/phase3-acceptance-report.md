# ORVEX — Phase 3 Acceptance Report (`P3-G`)

**Repository:** `inipew/orvex`  
**Branch:** `main`  
**Starting HEAD (P3-G):** `371371995ca8338cdb968ed62bf98d95af6dfc4a`  
**Status:** Submitted for Final Phase 3 Acceptance (**Phase 4 NOT started**)

---

## 1. Subphase Implementation Summary (`P3-A` through `P3-G`)

| Subphase | Status | Key Deliverables |
|---|---|---|
| `P3-A` | Closed & Approved | `docs/design/phase3-*.md` (5 design documents, `374f963`) |
| `P3-B` | Closed & Approved | `CommandDef`/`CommandMeta` extensions, `Registry.ListCommands()`, `core` (`help`/`h`) (`f4bf239`) |
| `P3-C` | Closed & Approved | `PluginDef.Protected`, `ErrPluginProtected`, `admin` (`status`, `enable`, `disable`, `sudo`, `addsudo`, `addscmd`) (`17b8452`) |
| `P3-D` | Closed & Approved | `observability.RingBuffer`, `CommandContext.DispatchedAt`, `diagnostics` (`ping`, `id`, `info`, `logs`, `setlvl`, `cancel`), `builtin.NewClassAHandler` (`fbab648`..`eff143c`) |
| `P3-E` | Closed & Approved | `migrations.Phase3()` (Version 5), typed bounded `appstore` repositories (`afk.go`, `pmpermit.go`, `notes.go`) (`6e30f87`..`f6a23cb`) |
| `P3-F` | Closed & Approved | `afk`, `pmpermit`, `notes` plugins & passive `ClassAHandler` ordering (`d98d857`..`3713719`) |
| `P3-G` | Delivered | `cmd/orvex/main.go` Phase 3 foundation bootstrap, `cmd/orvex/phase3_acceptance_test.go`, and this acceptance report |

---

## 2. Acceptance Matrix Verification (`A1`–`A16`)

| ID | Area | Verification Evidence | Result |
|---|---|---|---|
| A1–A3 | `help` metadata, fuzzy match, visibility | `TestHelpVisibilityAuthorizationAndRedaction`, `TestHelpFuzzyLimitsDisabledAndFailClosedStore`, `TestHelpOutputTruncationAndConcurrentRace` (`internal/plugins/builtin/help_test.go`), `TestRegistryListCommandsCanonicalDefensiveNoConfig` | PASS |
| A4–A6 | Admin commands, protected plugins, SQLite failure | `TestAdminPluginManagementProtectedAndPersistence`, `TestAdminSudoManagementAndPrivilegeEscalationGuards`, `TestAdminSQLiteFailureAndConcurrentMutations`, `TestRegistryProtectedPluginCannotBeDisabled`, `TestPhase3CommandPipelinePersistenceAndShutdown` | PASS |
| A7–A10 | Diagnostics (`ping`, `id`, `info`, `logs`, `setlvl`, `cancel`) | `TestDiagnosticsAuthPingIDInfoLogsAndSetLevel`, `TestDiagnosticsCancelLifecycleAndUncooperativeShutdown`, `TestRingBufferBoundsAndRedaction`, `TestPhase3PingDispatchTimestampIntegration`, `TestPhase3CommandPipelinePersistenceAndShutdown` | PASS |
| A11–A12 | `migrations.Phase3()` & `appstore` bounds/expiry | `TestPhase3MigrationsFreshAndUpgradeFromPhase2`, `TestAppStoreAFKLifecycleBoundsAndErrors`, `TestAppStorePMPermitLifecycleExpiryPruningAndCap`, `TestAppStoreNotesCRUDLimitsAndConcurrency` | PASS |
| A13–A15 | `afk`, `pmpermit`, `notes` behavior & ordering | `TestAFKPluginLifecycleCooldownPersistenceAndRace`, `TestPMPermitAndOrchestratorOrdering`, `TestNotesPluginSubcommandAuthAliasesAndConcurrency`, `TestAFKReplyToOwnerAndCooldownFailureRetry`, `TestPhase3CommandPipelinePersistenceAndShutdown` | PASS |
| A16 | End-to-end integration, restart, shutdown | `TestPhase2EndToEndPipelineAndAutoDelete`, `TestPhase2FailureMatrixAndObservabilityRedaction`, `TestPhase3CommandPipelinePersistenceAndShutdown`, `TestRunPhase3FoundationSuccess`, `TestRunPhase3FoundationInvalidConfig` | PASS |

---

## 3. Migration & Resource-Bound Summary

- **Migrations:** All SQL DDL remains centralized in `internal/store/migrations/migrations.go`. `migrations.Phase3()` adds Version 5 (`create_phase3_automation_tables`: `afk_state`, `pmpermit_config`, `pmpermit_peers` + `idx_pmpermit_peers_expiry`, `notes`) non-destructively above `Phase2()`.
- **Resource Bounds:**
  - `observability.RingBuffer`: clamped at `200` entries, `512` bytes/line, populated *after* `redactingCore`.
  - `AFKController`: cooldown map strictly capped at `256` entries (`5m` TTL, committed only on successful delivery); owner message cache capped at `512` entries.
  - `appstore` PM Permit: `max_warns` `[1..10]`, `1024`-byte message, `1000` peer rows/owner, `30d` TTL with bounded `<= 64`-key pruning per transaction; read/write invariants (`pending`/`approved` require `expires_at > 0`; `blocked` requires `expires_at == 0`).
  - `appstore` Notes: `[a-z0-9_-]` `1..64`B key, `1..4096`B content, `100` notes/owner, `128 KiB` total/owner, `ListNotes` paginated `<= 50` metadata-only; all limits enforced on both writes and reads.

---

## 4. Active Implementation vs. Deferred Scope

- **Active in Phase 3:**
  - `cmd/orvex/main.go` initializes `observability.RingBuffer`, applies `migrations.Phase3()`, opens `appstore.SQLiteStore`, creates `TaskTracker`, registers all six Phase 3 builtin plugins, hydrates `plugins.Registry`, then closes managed resources and exits. It does **not** construct or start a Dispatcher.
  - The Phase 3 command pipeline is independently exercised end-to-end in `TestPhase3CommandPipelinePersistenceAndShutdown` through `runtime.Dispatcher` → `builtin.NewClassAHandler` → `plugins.Registry` → `TGResponder` backed by `tgmock`; the test also verifies automation ordering, persistence/reopen, and shutdown.
- **Explicitly Deferred Scope:**
  - **Live Telegram MTProto client/auth startup in `cmd/orvex/main.go`:** Production bootstrap (`runPhase3Foundation(ctx)`) initializes the Phase 3 persistence/plugin foundation and exits `nil`. It does not construct/start `runtime.Dispatcher`, create a Telegram client, or start `tgadapter.Runner`. Live Telegram `APP_ID`/`APP_HASH` configuration, interactive session login, Dispatcher wiring, and the long-running `tgadapter.Runner.StartUpdates` loop remain deferred and are **not** claimed as active in `main.go`.
  - **Phase 4:** Companion bot/inline menus, i18n, group moderation, media/FFmpeg tools, dynamic plugin loading, and multi-account orchestration remain out of scope. **Phase 4 has NOT started.**

---

## 5. Verification Results

The implementation report supplied with the reviewed commit recorded all 13 Go packages passing after its final edit. The corrective commit below must be re-verified independently before P3-G is accepted:
- `gofmt -l .` — clean
- `go vet ./...` — exit code `0`
- `go test -count=1 ./...` — 13/13 packages PASS
- `go test -race -count=1 ./...` — 13/13 packages PASS
- `go build ./...` — exit code `0`
- `git diff --check` — exit code `0`
- `rg -n "CREATE TABLE" internal/ cmd/` — zero application DDL outside `internal/store/migrations/migrations.go`
