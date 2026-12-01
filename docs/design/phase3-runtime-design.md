# ORVEX — Phase 3 Runtime Design
## MVP Core & Userbot Plugins

**Status:** Proposed (P3-A Design Closure)  
**Baseline:** `8ec2fd1831e24b5456e1423e7c4930a19213f563` (`main`)  
**Authorities:** `research.md`, `docs/research/13-architecture-decision-records.md` (D01–D15), `docs/design/phase2-runtime-design.md`

---

## 1. Purpose & Architectural Invariants

Phase 3 delivers the 15 MVP userbot commands and 3 automation features on top of the accepted Phase 0–2 runtime **without** introducing a second dispatcher, second task engine, dynamic plugin loader, or new generic persistence framework.

### Ownership Matrix (Preserved from Phase 2)
| Component | Responsibility | Phase 3 Usage / Minimal Extension |
|---|---|---|
| `gotd/td` | MTProto transport, RPC, update sequencing | Unchanged |
| `tgadapter.Runner` | Client & `updates.Manager` lifecycle, readiness | Unchanged |
| `runtime.Dispatcher` | Class A/B/Unknown classification, sharded lanes, ack | Unchanged; incoming non-command private messages routed via `ClassAHandler` hook for AFK/PM Permit |
| `runtime.CommandContext` | Immutable request context + `Responder` | Unchanged |
| `runtime.Middleware` | `Recovery -> Logging -> ChatOptOut -> Scope -> Auth -> Admin` | Unchanged; all commands execute solely through `Registry.ExecuteCommand` |
| `runtime.Responder` | `Reply`, `Edit`, `EditOrReply`, `AutoDelete`, `React` | Unchanged |
| `runtime.TaskTracker` | Bounded background tasks, cooperative cancellation | Used by `cancel` command and `AutoDelete` |
| `plugins.Registry` | Compile-time plugin/command index, persist-first mutations | Minimal extension: `CommandMeta.{Description,Usage,Hidden}`, `PluginDef.Protected`, `Registry.ListCommands()` |
| `appstore.SQLiteStore` | Typed SQLite repositories (`Writer`/`Reader` pools) | Extended with typed AFK, PM Permit, and Notes repositories |
| `migrations` | Sole owner of all SQL DDL | Extended with additive `Phase3()` (Version 5) |
| `observability` | Structured `zap` logging & secret redaction | Minimal extension: bounded redacted in-memory `RingBuffer` for `logs`, existing `zap.AtomicLevel` for `setlvl` |

---

## 2. Command & Automation Execution Flow

### 2.1 Explicit Command Flow
1. `Dispatcher` unpacks `tg.UpdatesClass` and routes Class A message updates to `ClassAHandler`.
2. `ParseCommand` matches configured prefixes (`ORVEX_PREFIXES`, default `.`) and looks up `Registry.LookupCommand(nameOrAlias)`.
3. `Registry.ExecuteCommand(cmdCtx)` runs the pre-composed `BuildCommandChain` middleware pipeline (`Recovery -> Logging -> ChatOptOut -> Scope -> Auth -> Admin -> Handler`).
4. Handlers interact with Telegram **only** through `cmdCtx.Responder` (or narrow typed RPC interfaces passed at startup for PM Permit block/readiness if needed, never raw global singletons).

### 2.2 Passive Automation Flow (AFK & PM Permit)
- **No dynamic handler registration** (avoiding Ultroid `afk.py` anti-pattern) and **no second event bus**.
- AFK and PM Permit passive message hooks run inside the existing `ClassAHandler` path **only** for supported Class A message updates (`*tg.UpdateNewMessage`), after command parsing:
  - **Self/Outgoing owner activity:** If `IsOutgoing` (or `SenderID == SelfID`) and not an `.afk` activation command, AFK auto-clears if enabled (`appstore.ClearAFKIfEnabled`), and PM Permit takes no action.
  - **Incoming private message (`PeerUser`, `SenderID != SelfID`, `!IsBotSender`):**
    - **PM Permit check (first):** If PM Permit is enabled and peer is not owner/sudo/approved:
      - If `blocked`, ignore or drop without spamming.
      - Increment bounded warn counter in `appstore`; send bounded warning reply via `Responder` (rate-limited/guarded by cooldown). If `warn_count >= max_warns`, mark `blocked` in `appstore` (and optionally call narrow `BlockUser` RPC adapter if configured).
    - **AFK check:** If AFK is enabled (and message is either a private PM not blocked by PM Permit, or a group/channel mention/reply to owner):
      - Check bounded fixed-capacity in-memory cooldown map (`MaxAFKCooldownEntries = 256`, TTL `5m`) so repeated messages from the same peer do not spam AFK replies.
      - Send AFK notice (`Responder.Reply`) with activation elapsed time and bounded reason.

---

## 3. Minimal API Extensions Required

1. **`internal/plugins/registry.go`:**
   - Add `Description string`, `Usage string`, `Hidden bool` to `CommandDef` and `CommandMeta`.
   - Add `Protected bool` to `PluginDef`; `DisablePlugin` returns `ErrPluginProtected` if `Protected == true`.
   - Add `Registry.ListCommands() []ResolvedCommand` returning a sorted defensive slice of canonical primary commands (no duplicate alias entries) for `help`.
2. **`internal/observability/`:**
   - Add `RingBuffer` (`MaxEntries = 200`, `MaxLineBytes = 512`) wired *after* `redactingCore` so `logs` reads only bounded, already-redacted structured log lines.
3. **`internal/runtime/tasktracker.go`:**
   - Add `ListActive() []TaskInfo` (sorted by `TaskID`, bounded by `MaxConcurrentTasks`) so `cancel` can list or validate active tasks without a second task registry.

---

## 4. Failure Semantics, Shutdown & Non-Goals

- **Failure Semantics:**
  - All persist-first mutations (`enable`, `disable`, `addsudo`, `addscmd`, `afk`, `pmpermit`, `notes`) fail closed on SQLite error without mutating in-memory state.
  - Unknown commands or disabled plugins never grant privilege fallback.
- **Shutdown:**
  - `Dispatcher.Close(ctx)` -> `TaskTracker.Close(ctx)` -> `Runner.StopUpdates(ctx)` -> `pools.Close()`.
  - Automation plugins hold **no** independent goroutines or worker pools; any delayed `AutoDelete` uses `TaskTracker` and receives cancellation during shutdown.
- **Explicit Non-Goals:**
  - Companion bot / inline menus, i18n, group moderation, fun/media/FFmpeg plugins, dynamic plugin loading, distributed scheduler, multi-account orchestration.
