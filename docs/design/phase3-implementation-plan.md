# ORVEX — Phase 3 Implementation Plan
## Execution Roadmap (`P3-A` through `P3-G`)

**Status:** Approved — P3-A design closure  
**Baseline:** `8ec2fd1831e24b5456e1423e7c4930a19213f563` (`main`)

---

## 1. Subphase Roadmap & Gates

| Subphase | Scope | Exit Gate |
|---|---|---|
| **P3-A** | Design & contract closure (docs + source inspection only) | 5 design docs approved by project owner |
| **P3-B** | `CommandDef`/`CommandMeta` extension (`Description`, `Usage`, `Hidden`), `Registry.ListCommands()`, `help` command + bounded fuzzy match | Primary/alias lookup, visibility/authorization filtering, bounded fuzzy results, and zero duplicate catalog pass under `-race` |
| **P3-C** | `PluginDef.Protected`, `status`, `enable`, `disable`, `sudo`, `addsudo`, `addscmd` | Owner/sudo/addscmd matrix & DB-failure tests pass under `-race` |
| **P3-D** | `observability.RingBuffer`, reuse `TaskTracker.Snapshot()`, `ping`, `id`, `info`, `logs`, `setlvl`, `cancel` | Redaction, bounded logs, monotonic ping, and task cancellation tests pass |
| **P3-E** | `migrations.Phase3()` (Version 5) + typed bounded `appstore` repositories for AFK, PM Permit, Notes | Fresh + Phase 2 upgrade, bounds, expiry, and `-race` CRUD tests pass |
| **P3-F** | Automation plugins in strict order: `afk` -> `pmpermit` -> `notes` + `ClassAHandler` passive hook | Unit, concurrency, restart persistence, and shutdown tests pass |
| **P3-G** | End-to-end integration, `cmd/orvex` wiring, full verification, `docs/reports/phase3-acceptance-report.md` | All tests pass under `-race`, independent review & owner approval |

---

## 2. Production Entrypoint Boundary (`cmd/orvex/main.go`)

- Phase 2 intentionally deferred live Telegram client credentials (`APP_ID`, `APP_HASH`, session login) and `tgadapter.Runner.StartUpdates` loop to Phase 3+.
- During **P3-B through P3-F**, all builtin and automation plugins are wired into `plugins.Registry` and verified end-to-end through `tgadapter.Runner` + `runtime.Dispatcher` + `tgmock` in `cmd/orvex/integration_test.go`.
- In **P3-G**, `cmd/orvex/main.go` registers the compile-time Phase 3 plugin set into `Registry` prior to `Hydrate(ctx)`. Live MTProto login and credential/session integration remain deferred unless separately authorized; Phase 3 acceptance must not imply that a live Telegram account is connected.

---

## 3. Verification & Governance Rules

For every implementation subphase (`P3-B` through `P3-G`):
1. Verify `git status`, branch `main`, `git pull --ff-only`, and record starting HEAD.
2. Implement **only** the current subphase's scope.
3. Run:
   ```bash
   gofmt -w cmd/ internal/
   gofmt -l .
   go vet ./...
   go test -count=1 ./...
   go test -race -count=1 ./...
   go build ./...
   git diff --check
   ```
4. Commit and push to `origin/main` before independent review.
5. **Phase 3 completion does NOT authorize Phase 4.**
