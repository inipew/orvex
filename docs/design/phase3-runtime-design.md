# ORVEX — Phase 3 Runtime Design
## MVP Core & Userbot Plugins

**Status:** Approved — P3-A design closure  
**Baseline:** `8ec2fd1831e24b5456e1423e7c4930a19213f563` (`main`)  
**Authorities:** `research.md`, `docs/research/13-architecture-decision-records.md` (D01–D15), `docs/design/phase2-runtime-design.md`

---

## 1. Purpose & Architectural Invariants

Phase 3 delivers 16 MVP command entry points (some grouped as paired features in D15) and 3 automation features on top of the accepted Phase 0–2 runtime **without** introducing a second dispatcher, second task engine, dynamic plugin loader, or new generic persistence framework.

### Ownership Matrix (Preserved from Phase 2)
| Component | Responsibility | Phase 3 Usage / Minimal Extension |
|---|---|---|
| `gotd/td` | MTProto transport, RPC, update sequencing | Unchanged |
| `tgadapter.Runner` | Client & `updates.Manager` lifecycle, readiness | Unchanged |
| `runtime.Dispatcher` | Class A/B/Unknown classification, sharded lanes, ack | Unchanged; its existing `ClassAHandler` callback is the sole Class A integration point. Phase 3 supplies one bounded orchestrator there; Dispatcher itself does not parse commands or run plugin hooks |
| `runtime.CommandContext` | Immutable request context + `Responder` | Unchanged |
| `runtime.Middleware` | `Recovery -> Logging -> ChatOptOut -> Scope -> Auth -> Admin` | Unchanged; all commands execute solely through `Registry.ExecuteCommand` |
| `runtime.Responder` | `Reply`, `Edit`, `EditOrReply`, `AutoDelete`, `React` | Unchanged |
| `runtime.TaskTracker` | Bounded background tasks, cooperative cancellation | Used by `cancel` command and `AutoDelete`; reuse existing sorted `Snapshot() []TaskInfo` for listing (no new `ListActive()` API) |
| `plugins.Registry` | Compile-time plugin/command index, persist-first mutations | Minimal extension: `CommandMeta.{Description,Usage,Hidden}`, `PluginDef.Protected`, `Registry.ListCommands()` |
| `appstore.SQLiteStore` | Typed SQLite repositories (`Writer`/`Reader` pools) | Extended with typed AFK, PM Permit, and Notes repositories |
| `migrations` | Sole owner of all SQL DDL | Extended with additive `Phase3()` (Version 5) |
| `observability` | Structured `zap` logging & secret redaction | Minimal extension: bounded redacted in-memory `RingBuffer` for `logs`, existing `zap.AtomicLevel` for `setlvl` |

---

## 2. Command & Automation Execution Flow

### 2.1 Class A Orchestration Contract
`Dispatcher.ClassAHandler` is only a callback receiving `(context.Context, WorkItem)`; Phase 2 does not provide a command parser, a message router, or passive plugin-hook pipeline. Phase 3 must implement **one** composition/orchestration function in the existing runtime/plugin wiring. It must not add another dispatcher, event bus, or per-feature update subscription.

For supported `*tg.UpdateNewMessage` items, the orchestrator builds one immutable `CommandContext` from the `WorkItem`/`EntityContext`, preserving `IsOutgoing`, `SenderID`, `SelfID`, `Peer`, message ID, text, and entities. Unsupported Class A update types are ignored or handled by an explicitly documented bounded branch; they must not be force-converted into message commands.

### 2.2 Command and Passive-Message Ordering
1. **Outgoing owner message:** recognize whether it is the `.afk` activation/update command before applying passive behavior. For any other owner outgoing message, clear AFK state before/alongside command execution; do not run PM Permit or send an AFK reply to the owner. The `.afk` command itself must not clear the state before its handler executes.
2. **Incoming private message:** apply PM Permit before command execution or AFK response. Owner, sudo, and currently approved peers bypass PM Permit. An unapproved peer is warned/recorded; a locally blocked peer is silently suppressed. If the PM Permit policy suppresses the message, do not execute its command and do not send an AFK reply.
3. **Incoming private message that passes PM Permit:** execute a recognized command through `Registry.ExecuteCommand`; otherwise, if AFK is active, send at most one cooldown-governed AFK response.
4. **Group/channel message:** execute recognized commands through `Registry.ExecuteCommand`; for non-command messages, send AFK only when the message is a supported mention/reply to the owner. Do not run PM Permit in group/channel scope.

The command context's `Command` field retains the parsed spelling (primary or alias); `Registry.ExecuteCommand` resolves that spelling to the canonical binding and always invokes its pre-composed middleware chain. Handlers that intentionally distinguish aliases must do so explicitly and tests must cover it.

### 2.3 PM Permit MVP Meaning
`blocked` is an ORVEX-local suppression state only. It does **not** claim that Telegram has blocked the user and does not invoke a Telegram `BlockUser` RPC. The `block` subcommand updates this local state; adding Telegram-level blocking requires a separate approved design and is out of Phase 3 MVP.

### 2.4 Handler Boundary
All command and passive-handler Telegram sends use the existing `Responder`; no optional raw client or `BlockUser` interface is introduced in Phase 3. SQLite access uses typed `appstore` methods. Any delayed work uses the existing `TaskTracker`.
---

## 3. Minimal API Extensions Required

1. **`internal/plugins/registry.go`:**
   - Add `Description string`, `Usage string`, `Hidden bool` to `CommandDef` and `CommandMeta`.
   - Add `Protected bool` to `PluginDef`; `DisablePlugin` returns `ErrPluginProtected` if `Protected == true`.
   - Add `Registry.ListCommands() []ResolvedCommand` returning one sorted entry per canonical primary command (no duplicate alias entries), with defensive copies of `Aliases`/`Flags` and the current `Enabled` state. Because `ResolvedCommand` also has a `Config` field, `ListCommands` must leave `Config == nil` (do not copy or expose plugin configuration to `help`).
2. **`internal/observability/`:**
   - Add `RingBuffer` (`MaxEntries = 200`, `MaxLineBytes = 512`) wired *after* `redactingCore` so `logs` reads only bounded, already-redacted structured log lines.
3. **`internal/runtime/tasktracker.go`:**
   - Reuse the already implemented `TaskTracker.Snapshot() []TaskInfo` (sorted by `TaskID` and bounded by `MaxConcurrentTasks`) for `cancel`; do not add a duplicate listing method.

---

## 4. Failure Semantics, Shutdown & Non-Goals

- **Failure Semantics:**
  - All persist-first mutations (`enable`, `disable`, `addsudo`, `addscmd`, `afk`, `pmpermit`, `notes`) fail closed on SQLite error without mutating in-memory state.
  - Unknown commands or disabled plugins never grant privilege fallback.
- **Shutdown:**
  - Stop intake first, then drain in ownership order: `Runner.StopUpdates(ctx)` -> `Dispatcher.Close(ctx)` -> `TaskTracker.Close(ctx)` -> `pools.Close()`. The Runner must stop delivering updates before Dispatcher shutdown begins; otherwise an in-flight update can be delivered to a closed Dispatcher and turn normal shutdown into an apply error.
  - Automation plugins hold **no** independent goroutines or worker pools; any delayed `AutoDelete` uses `TaskTracker` and receives cancellation during shutdown.
- **Explicit Non-Goals:**
  - Companion bot / inline menus, i18n, group moderation, fun/media/FFmpeg plugins, dynamic plugin loading, distributed scheduler, multi-account orchestration.
