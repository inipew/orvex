# ORVEX — Phase 3 Acceptance Matrix
## Test Scenarios, Resource Budgets, & Exit Criteria

**Status:** Approved — P3-A design closure  
**Target:** `P3-B` through `P3-G`

---

## 1. Acceptance Matrix

| ID | Area | Scenario | Expected Outcome | Subphase |
|---|---|---|---|---|
| A1 | `help` | Lookup by primary name and alias | Returns canonical usage, flags, description | P3-B |
| A2 | `help` | Unknown command & fuzzy match (`dist <= 2`) | Returns `<= 3` suggestions; rejects `> 64B` query | P3-B |
| A3 | `help` | Visibility and authorization | Hides `Hidden`, disabled, `OwnerOnly`, and sudo-only commands not allowlisted for caller; exact lookup and fuzzy suggestions use same filter | P3-B |
| A4 | Admin | `status`, `enable`, `disable` | Persist-first; rejects unknown & `Protected` plugins | P3-C |
| A5 | Admin | `addsudo`, `addscmd`, `sudo`, aliases | Owner-only; alias delete semantics are explicit; `addscmd` rejects `OwnerOnly` commands; no privilege escalation | P3-C |
| A6 | Admin | SQLite error during mutation | Registry in-memory state & revision unchanged | P3-C |
| A7 | Diag | `ping` | Monotonic local dispatch timing; no Telegram RPC | P3-D |
| A8 | Diag | `id`, `info` | Permitted IDs only; no `access_hash`/keys/tokens | P3-D |
| A9 | Diag | `logs`, `setlvl` | Bounded (`<= 50`) redacted lines; valid `AtomicLevel` only; owner-only | P3-D |
| A10 | Diag | `cancel` | Cancels `TaskTracker` task; handles unknown/completed/uncooperative tasks | P3-D |
| A11 | Store | `migrations.Phase3()` fresh + Phase 2 upgrade | Version 5 applied non-destructively | P3-E |
| A12 | Store | AFK / PM Permit / Notes bounds & expiry | Rejects oversized/over-limit writes and reads; prunes expired pending and approved peers in bounded batches; local blocked rows remain until explicitly cleared | P3-E |
| A13 | Auto | AFK lifecycle & cooldown | Persists across restart; clears on owner outgoing; suppresses spam | P3-F |
| A14 | Auto | PM Permit lifecycle & concurrency | Warns new PMs, applies local suppression at `max_warns` (not Telegram BlockUser), spares owner/sudo/unexpired approved peers | P3-F |
| A15 | Auto | Notes CRUD & limits | Add/overwrite/get/list(paginated)/del; enforces 100 notes & 128 KiB cap | P3-F |
| A16 | E2E | Full pipeline (`Runner` + `Dispatcher` + `Registry` + `appstore` + `TaskTracker`) | `-race` clean, bounded shutdown, zero leaked goroutines | P3-G |

---

## 2. Resource & Observability Budgets

- **Zero unbounded maps/slices:** AFK cooldown map capped at 256; `logs` ring buffer capped at 200 entries; `pmpermit_peers` capped at 1000/owner; `notes` capped at 100/owner & 128 KiB/owner; `ListNotes` paginated (`<= 50`).
- **Low-cardinality logging/metrics:** Never log raw `access_hash`, session keys, tokens, or full user message bodies; never attach `user_id`/`peer_id` as metric labels.
- **Shutdown:** stop update intake before closing consumers: `Runner.StopUpdates` -> `Dispatcher.Close` -> `TaskTracker.Close` -> `pools.Close` under one bounded shutdown context.
