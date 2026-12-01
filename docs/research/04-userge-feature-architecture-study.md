# D05 — Userge Feature and Architecture Study

**Workstream:** R3 — Userbot Feature and UX Research  
**Deliverable:** D05  
**Target Reference:** `UsergeTeam/Userge` (`alpha` @ `ffdd4cc5c9d91e8f2f2fdec310ac2c4058da4c16`, committed `2024-02-22T14:33:37Z`)  
**Status:** Complete (Pending Review)  
**Authoritative Spec:** `research.md`

> **Epistemic Tagging:** Claims in this document are explicitly separated into **Verified Fact** (directly observed in `UsergeTeam/Userge` @ `ffdd4cc5`), **Interpretation**, **Recommendation**, and **Unknown / Not Verified** (e.g., external plugin repositories or uninspected modules).

---

## 1. Executive Summary

`UsergeTeam/Userge` (`ffdd4cc5`) separates the core userbot runtime (`userge/core/` + `userge/plugins/builtin/`) from external feature plugins (`UsergeTeam/Userge-Plugins`, loaded via `Userge-Loader`). Unlike monolithic userbots that bundle dozens of end-user plugins in the core repository, `UsergeTeam/Userge` ships **7 builtin plugins** totaling **47 `@userge.on_cmd` declarations**, focusing on lifecycle management, dynamic plugin loading/unloading, granular admin permission gating, structured command documentation (`about` dict), message flag parsing (`Message.flags`), and dual-mode (`USER_IS_PREFERRED` / `DUAL_MODE`) execution.

### Key Verified Findings
- **Verified Fact:** `userge/core/types/raw/plugin.py` and `userge/core/types/new/manager.py` model plugins and commands as first-class objects (`Plugin`, `Command`, `Manager`) with explicit `load_commands` / `unload_commands` / `clear_unloaded` lifecycle states and `on_start`, `on_stop`, `on_exit`, and `add_task` hooks.
- **Verified Fact:** `OnCmd.on_cmd` (`userge/core/methods/decorators/on_cmd.py`) and `RawDecorator` (`userge/core/methods/decorators/raw_decorator.py`) enforce scope filters (`allow_private`, `allow_bots`, `allow_groups`, `allow_channels`), `only_admins`, and **7 granular admin permission flags** (`check_*_perm`) backed by 10-second TTL caches (`_U_AD_CHT`, `_B_AD_CHT`, `_TASK_1_START_TO`).
- **Verified Fact:** `Message` (`userge/core/types/bound/message.py`) subclasses Pyrogram `RawMessage` and provides `input_raw`, `input_str`, `input_or_reply_str`, `filtered_input_str`, `flags`, and cooperative cancellation (`process_is_canceled`, `_CANCEL_CALLBACKS`).
- **Verified Fact:** Persistence in `userge/core/database.py` is coupled directly to MongoDB via `motor.motor_asyncio.AsyncIOMotorClient(config.DB_URI)["Userge"]`.
- **Unknown / Not Verified:** End-user plugins outside `userge/plugins/builtin/` (such as AFK, PM Permit, notes, filters, or welcome) are hosted in external repositories (`UsergeTeam/Userge-Plugins` / `Userge-Loader`) and are **Not verified** in `UsergeTeam/Userge` @ `ffdd4cc5`.

---

## 2. Research Scope

### Included
- Core runtime architecture in `userge/__init__.py`, `userge/core/client.py`, and `userge/core/database.py`.
- Decorator, command, filter, plugin, manager, message wrapper, and thread-pool subsystems in `userge/core/methods/decorators/`, `userge/core/types/`, and `userge/core/ext/pool.py`.
- All **7 builtin plugins** and **47 `@userge.on_cmd` declarations** in `userge/plugins/builtin/` (`executor`, `help`, `loader`, `manage`, `sudo`, `system`, `tools`).

### Excluded
- External plugin repositories (`UsergeTeam/Userge-Plugins`, `Userge-Loader`), which are outside the locked R0 baseline `UsergeTeam/Userge` (`ffdd4cc5`).
- `gotd/td` implementation feasibility (deferred to R4) and ORVEX architecture design (deferred to R5).
- Production Go code or prototypes.

---

## 3. Repository Baseline and Sources

| Field | Value |
| --- | --- |
| **Repository** | `UsergeTeam/Userge` |
| **Branch** | `alpha` |
| **Baseline Commit** | `ffdd4cc5c9d91e8f2f2fdec310ac2c4058da4c16` |
| **Commit Timestamp** | `2024-02-22T14:33:37Z` |
| **Pyrogram Substrate** | Pyrogram-based client (`_AbstractUserge`, `UsergeBot`, `RawMessage`, `RawMethods`) |
| **Database Driver** | `motor.motor_asyncio.AsyncIOMotorClient` |

**Verified Fact:** All source citations in this report were inspected directly against the scratch clone of `UsergeTeam/Userge` checked out at `ffdd4cc5c9d91e8f2f2fdec310ac2c4058da4c16`.

---

## 4. Repository Structure and Inventory

**Verified Fact:** The inspected core and builtin layout consists of:
- `userge/__init__.py` — exports global singleton `userge = Userge()`.
- `userge/core/client.py` — `_AbstractUserge`, `UsergeBot`, `Userge.begin()`, signal handlers (`SIGTERM`, `SIGINT`, `SIGABRT`), and `_un_wrap` monkey-patching of Pyrogram `RawMethods` and `types`.
- `userge/core/database.py` — MongoDB Motor client and `get_collection(name: str)`.
- `userge/core/ext/pool.py` — `ThreadPoolExecutor(config.WORKERS)` with `atexit.register(_stop)`, `submit_thread`, and `run_in_thread`.
- `userge/core/methods/decorators/on_cmd.py` — `OnCmd.on_cmd` decorator definition.
- `userge/core/methods/decorators/raw_decorator.py` — `RawDecorator`, permission/admin TTL caches, chat locks, dual-mode routing, and exception logging.
- `userge/core/types/raw/command.py` — `Command.parse()` regex builder and `_outgoing_flt` / `_incoming_flt` / `_public_flt`.
- `userge/core/types/raw/plugin.py` — `Plugin` metadata, command/filter registry, and lifecycle hooks.
- `userge/core/types/new/manager.py` — `Manager` plugin/command/filter coordinator.
- `userge/core/types/bound/message.py` — `Message(RawMessage)` with argument/flag parsing and cancellation callbacks.
- `userge/plugins/builtin/` — 7 builtin plugin packages (`executor`, `help`, `loader`, `manage`, `sudo`, `system`, `tools`).

---

## 5. Feature Catalog

**Verified Fact:** Scanning `userge/plugins/builtin/` (`rg -n "@userge\.on_cmd"`) yields **7 builtin plugins** and **47 `@userge.on_cmd` declarations**:

| Builtin Plugin | Commands (`@userge.on_cmd`) | Count | Primary Responsibility |
| --- | --- | --- | --- |
| `executor` | `exec`, `eval`, `term` | 3 | Python/shell evaluation and execution |
| `help` | `help` | 1 | Interactive/text help built from structured `about` metadata |
| `loader` | `core`, `repos`, `addrepo`, `rmrepo`, `consts`, `addconsts`, `rmconsts`, `clrconsts`, `update` | 9 | External repo/const management and updater (`Userge-Loader` ecosystem) |
| `manage` | `status`, `load`, `unload`, `reload`, `clear_unloaded` | 5 | Runtime plugin/command/filter state inspection and hot-control |
| `sudo` | `sudo`, `addsudo`, `delsudo`, `vsudo`, `addscmd`, `delscmd`, `vscmd` | 7 | Sudo user and sudo-command allowlist management |
| `system` | `restart`, `shutdown`, `die`, `setvar`, `delvar`, `getvar`, `enhere`, `dishere`, `listdisabled`, `convert_usermode`, `convert_botmode`, `sleep (\\d+)` | 12 | Process lifecycle, dynamic env/vars, disabled chats, mode switching, sleep |
| `tools` | `sdelto (\\d+)`, `vdelto`, `sesto (\\d+)`, `vesto`, `cancel`, `json`, `ping`, `s`, `logs`, `setlvl` | 10 | Self-destruct/edit timeouts, task cancellation, JSON dump, ping, search, logs, log level |

*(Note: `3 + 1 + 9 + 5 + 7 + 12 + 10 = 47` `@userge.on_cmd` declarations across the 7 builtin modules: 44 literal command names plus 3 parameterized regex patterns: `sleep (\\d+)`, `sdelto (\\d+)`, `sesto (\\d+)`.)*

### Representative Per-Feature Traces

1. **Dynamic Plugin Management (`manage/__main__.py` + `Manager` + `Plugin`)**
   - **Verified Fact:** `Manager` (`userge/core/types/new/manager.py`) tracks `plugins`, `commands`, `filters`, `loaded_plugins`, and `unloaded_plugins`, exposing `load_commands`, `unload_commands`, and `get_plugins`. `Plugin` (`userge/core/types/raw/plugin.py`) tracks `_state`, `_tasks_todo`, `_running_tasks`, `_on_start_callback`, `_on_stop_callback`, and `_on_exit_callback`, deduplicating filters in `Plugin.add()` by `flt.name`.
   - **Interpretation:** Treating each plugin as a stateful lifecycle unit rather than bare Python module imports makes enable/disable/unload and clean shutdown deterministic.
2. **Granular Sudo & Command Allowlisting (`sudo/__main__.py` + `Command.parse`)**
   - **Verified Fact:** `sudo/__main__.py` provides separate management for sudo users (`addsudo`, `delsudo`, `vsudo`) and sudo-permitted commands (`addscmd`, `delscmd`, `vscmd`), while `Command.parse()` builds `^(?:\{trigger}|\{SUDO_TRIGGER}|\{CMD_TRIGGER})...` regexes with `_outgoing_flt`, `_incoming_flt`, and `_public_flt`.
   - **Interpretation:** Splitting user authorization from command-level allowlisting prevents sudo users from automatically gaining arbitrary shell/eval access.
3. **Cooperative Cancellation (`tools/__main__.py` `cancel` + `Message`)**
   - **Verified Fact:** `Message` (`userge/core/types/bound/message.py`) exposes `process_is_canceled` and `_CANCEL_CALLBACKS`.
   - **Interpretation:** Long-running commands can poll `process_is_canceled` or register cancellation callbacks without killing the entire event loop.

---

## 6. Plugin and Handler Architecture

- **Verified Fact:** `userge/__init__.py` creates a single module-level `userge = Userge()` instance.
- **Verified Fact:** `userge/core/client.py` defines `_AbstractUserge` and `UsergeBot`, starts the client in `Userge.begin()`, registers `SIGTERM`/`SIGINT`/`SIGABRT` handlers, and invokes `_un_wrap` to monkey-patch Pyrogram `RawMethods` and `types`.
- **Verified Fact:** `Plugin` (`userge/core/types/raw/plugin.py`) groups `commands` and `filters` under `cat` and `name`, with `Plugin.add()` deduplicating by `flt.name`, and supports lifecycle hooks (`on_start`, `on_stop`, `on_exit`, `add_task`).
- **Interpretation:** The `Manager` / `Plugin` abstraction is strong and cleanly models ownership of commands and background tasks, but binding everything to a global `userge` singleton and monkey-patching Pyrogram internals (`_un_wrap`) couples the lifecycle tightly to Pyrogram.

---

## 7. Command and Filter System

- **Verified Fact:** `OnCmd.on_cmd` (`userge/core/methods/decorators/on_cmd.py`) accepts:
  - `command`, `about` (dict or str), `group`, `name`, `trigger`
  - `filter_me`, `allow_private`, `allow_bots`, `allow_groups`, `allow_channels`
  - `only_admins`, `allow_via_bot`, `check_client`, `check_downpath`, `propagate`
  - 7 `check_*_perm` boolean flags
- **Verified Fact:** `Command.parse()` (`userge/core/types/raw/command.py`) compiles regex patterns anchored with `^(?:\{trigger}|\{SUDO_TRIGGER}|\{CMD_TRIGGER})...` and pairs them with `_outgoing_flt`, `_incoming_flt`, and `_public_flt`.
- **Verified Fact:** `RawDecorator` (`userge/core/methods/decorators/raw_decorator.py`) executes handlers inside a shared guard pipeline: `DISABLED_ALL`, `DISABLED_CHATS`, `IGNORE_VERIFIED_CHATS`, chat-type scope check, `only_admins`, 7 granular permission checks (`_both_are_admins`, `_both_have_perm`), `DUAL_MODE` + `USER_IS_PREFERRED` routing, `DOWN_PATH` auto-creation, `Message.parse`, and `propagate` (`ContinuePropagation` / `StopPropagation`).
- **Verified Fact:** `Message(RawMessage)` (`userge/core/types/bound/message.py`) parses `input_raw`, `input_str`, `input_or_reply_str`, `filtered_input_str`, and `flags` (e.g., `-f`, `-n 10`).
- **Interpretation:** Declarative per-command metadata (`about` dict, scope bools, permission bools) plus built-in flag parsing (`Message.flags`) eliminates boilerplate inside command implementations and enables auto-generated structured help.

---

## 8. Permission and Security Model

- **Verified Fact:** Authorization and safety checks are centralized in `RawDecorator` (`userge/core/methods/decorators/raw_decorator.py`):
  - **Global/Chat Disable:** `DISABLED_ALL`, `DISABLED_CHATS`, and `IGNORE_VERIFIED_CHATS` (managed via `enhere`, `dishere`, `listdisabled` in `system/__main__.py`).
  - **Scope Gating:** `allow_private`, `allow_bots`, `allow_groups`, `allow_channels`, `allow_via_bot`.
  - **Admin & Granular Permissions:** `only_admins` and 7 `check_*_perm` flags verified via `_both_are_admins` and `_both_have_perm`, using `_U_AD_CHT` and `_B_AD_CHT` caches with 10-second TTL (`_TASK_1_START_TO`), `_B_CMN_CHT` (`_TASK_2_START_TO`), and per-chat locks `_CH_LKS`.
  - **Sudo Isolation:** Separate sudo user list (`addsudo`/`delsudo`) and sudo command allowlist (`addscmd`/`delscmd`).
  - **Dangerous Builtin:** `executor/__main__.py` exposes `exec`, `eval`, and `term` for owner/authorized execution.
- **Interpretation:** Checking *both* user and bot permissions (`_both_are_admins`, `_both_have_perm`) under dual-mode prevents silent failures when assistant/bot mode is active, and 10s TTL caching with `_CH_LKS` avoids repeated `GetParticipant` RPC storms while bounding stale permission windows.

---

## 9. UX and Interaction Analysis

- **Verified Fact:** `help/__main__.py` renders help from the structured `about` dict/string passed to `@userge.on_cmd`, rather than relying on free-form module docstrings alone.
- **Verified Fact:** `Message.flags` (`userge/core/types/bound/message.py`) gives commands a uniform CLI-like flag syntax (`-flag` / `filtered_input_str`), and `tools/__main__.py` provides `sdelto`/`vdelto` (delete timeout), `sesto`/`vesto` (self-edit timeout), `cancel`, `json`, `ping`, `logs`, and `setlvl`.
- **Verified Fact:** `RawDecorator` logs handler tracebacks to `_channel.log` and respects `propagate` (`ContinuePropagation` / `StopPropagation`).
- **Interpretation:** Userge's UX is developer- and power-user-oriented: CLI-style flags, structured `about` dictionaries, runtime log-level adjustment (`setlvl`), and explicit cancellation (`cancel`) make command behavior predictable and composable.

---

## 10. Configuration and Localization

- **Verified Fact:** `system/__main__.py` exposes runtime variable commands (`setvar`, `delvar`, `getvar`) and mode-switching commands (`convert_usermode`, `convert_botmode`).
- **Verified Fact:** `RawDecorator` reads `DISABLED_ALL`, `DISABLED_CHATS`, `IGNORE_VERIFIED_CHATS`, `DUAL_MODE`, `USER_IS_PREFERRED`, and `DOWN_PATH` (creating `DOWN_PATH` automatically when `check_downpath=True`).
- **Unknown / Not Verified:** No multi-language localization system (equivalent to Ultroid's 24-locale YAML `strings/`) was observed in the inspected `userge/core/` and `userge/plugins/builtin/` files.
- **Recommendation:** ORVEX should adopt structured typed configuration with explicit hot-reload boundaries rather than ad-hoc runtime `setvar`/`delvar` mutations across global state.

---

## 11. Runtime and Resource Ownership

- **Verified Fact:** `Userge.begin()` (`userge/core/client.py`) handles `SIGTERM`, `SIGINT`, and `SIGABRT`, coordinating shutdown with `Plugin._on_stop_callback` and `Plugin._on_exit_callback`.
- **Verified Fact:** `userge/core/ext/pool.py` creates a process-wide `_EXECUTOR = ThreadPoolExecutor(config.WORKERS)` with `atexit.register(_stop)` for blocking work (`submit_thread`, `run_in_thread`).
- **Verified Fact:** `RawDecorator` maintains module-level dictionaries (`_U_AD_CHT`, `_B_AD_CHT`, `_B_CMN_CHT`, `_CH_LKS`) and `Message` maintains `_CANCEL_CALLBACKS`.
- **Interpretation:** While `Plugin` tracks `_running_tasks` and `pool.py` bounds worker threads via `config.WORKERS`, module-level caches (`_U_AD_CHT`, `_B_AD_CHT`, `_CH_LKS`) are unbounded over long uptimes if chats are never evicted.

---

## 12. Dependency and Integration Analysis

- **Verified Fact:** `userge/core/database.py` imports `motor.motor_asyncio.AsyncIOMotorClient`, `AgnosticDatabase`, and `AgnosticCollection`, binding persistence to MongoDB (`AsyncIOMotorClient(config.DB_URI)["Userge"]`).
- **Verified Fact:** `userge/core/client.py` wraps Pyrogram (`_AbstractUserge`, `UsergeBot`, `RawMethods`, `types`) and monkey-patches Pyrogram classes via `_un_wrap`.
- **Verified Fact:** `loader/__main__.py` (`core`, `repos`, `addrepo`, `rmrepo`, `update`) integrates with external git plugin repositories (`Userge-Loader`).
- **Interpretation:** Direct MongoDB coupling in `userge/core/database.py` and Pyrogram monkey-patching make storage or transport substitution impossible without core rewrites—an anti-pattern ORVEX must avoid via Go interfaces.

---

## 13. Testing and Maintainability

- **Verified Fact:** No `tests/` directory or automated unit/integration test suite was observed in `UsergeTeam/Userge` (`ffdd4cc5`).
- **Verified Fact:** Commands and plugins are well-structured (`about` dict, `Plugin`, `Manager`, `Message.flags`), which aids readability, but global singleton state (`userge = Userge()`) and `_un_wrap` monkey-patching hinder isolated unit testing.
- **Recommendation:** In ORVEX, pass dependencies (`Client`, `Store`, `Dispatcher`, `Config`) explicitly via constructors/interfaces so every handler, permission guard, and flag parser is unit-testable without a live Telegram connection.

---

## 14. Go Adaptation Candidates

| Userge Mechanism | Go Adaptation Candidate | Notes |
| --- | --- | --- |
| `Plugin` + `Manager` (`load`/`unload`/`status`) | Explicit `Plugin` interface + `Registry` struct with `context.Context` lifecycle | Drop dynamic `import_module`; use compile-time registration + runtime enable/disable state |
| `RawDecorator` guard chain | Composable Go middleware chain (`HandlerFunc` wrappers) | Separate scope, disabled-chat, sudo, admin-permission, and dual-mode checks cleanly |
| `_U_AD_CHT` / `_B_AD_CHT` 10s TTL + `_CH_LKS` | Bounded LRU/TTL cache + `singleflight` or per-chat `sync.Mutex` | Prevents RPC storms and bounds memory |
| `Message.flags` + `filtered_input_str` | Pure Go command/flag parser struct (`CommandContext`) | Zero reflection/monkey-patching; trivially unit-testable |
| `Message.process_is_canceled` | Standard Go `context.Context` cancellation (`ctx.Done()`) | Idiomatic cancellation across goroutines and RPC calls |
| `OnCmd.on_cmd(..., about=dict)` | Typed `CommandMeta` struct (`Name`, `Usage`, `Flags`, `Examples`, `Category`) | Drives auto-generated help and validation |

---

## 15. Adopt / Adapt / Reject / Defer Matrix

| Pattern / Feature | Decision | Rationale |
| --- | --- | --- |
| `Plugin` + `Manager` lifecycle & `on_start`/`on_stop` | **Adopt** | Clean ownership of commands, filters, and background tasks |
| Structured `about` command metadata | **Adopt** | Enables consistent help generation and discoverability |
| `Command` scope flags (`allow_private`, `only_admins`, 7 `check_*_perm`) | **Adopt** | Prevents boilerplate and standardizes safety checks |
| `Message.flags` CLI-style flag parsing | **Adapt** | Implement as a pure Go parser over command arguments |
| 10s TTL admin permission cache + per-chat lock | **Adapt** | Use a bounded-size TTL cache in Go to prevent memory growth |
| Cooperative cancellation (`cancel` command) | **Adapt** | Map directly to `context.WithCancel` per long-running command |
| Sudo user + sudo command allowlist separation (`addsudo` + `addscmd`) | **Adopt** | Least-privilege security model for multi-operator bots |
| Global `userge` singleton & `_un_wrap` monkey-patching | **Reject** | Breaks testability and violates Go dependency-injection idioms |
| Direct MongoDB (`motor`) coupling in core | **Reject** | Replace with storage interfaces in Go |
| Runtime `loader` (`addrepo`/`update` arbitrary code) | **Defer / Reject** | Incompatible with compiled Go binaries; evaluate safe configuration/extension mechanisms in R5 |

---

## 16. Known Limitations

- **Verified Fact:** `UsergeTeam/Userge` (`ffdd4cc5`) contains only the core runtime and 7 builtin plugins; end-user plugins (AFK, PM Permit, notes, filters, etc.) live in external repositories (`UsergeTeam/Userge-Plugins`) not included in this baseline.
- **Verified Fact:** `userge/core/database.py` hardcodes MongoDB (`AsyncIOMotorClient`), and `userge/core/client.py` relies on monkey-patching Pyrogram internals (`_un_wrap`).
- **Verified Fact:** Module-level caches (`_U_AD_CHT`, `_B_AD_CHT`, `_B_CMN_CHT`, `_CH_LKS`) have no maximum size eviction bound.
- **Verified Fact:** No automated test suite exists in the repository.

---

## 17. Unresolved Questions

1. **External Plugin Ecosystem (`UsergeTeam/Userge-Plugins`):** Which specific end-user UX patterns exist in `Userge-Plugins` vs. Ultroid? *(Marked `Not verified` in D07 because external repos are outside the R0 baseline.)*
2. **Permission Cache Stale Window:** Is a 10-second TTL (`_TASK_1_START_TO`) optimal for `gotd/td` userbots, or should ORVEX also invalidate on `UpdateChannelParticipant` / `UpdateChatParticipant`? *(To be evaluated in R4/R5.)*
3. **Dual-Mode Routing:** How should `DUAL_MODE` + `USER_IS_PREFERRED` map onto ORVEX if ORVEX runs a primary user MTProto session with an optional bot companion? *(Deferred to R5.)*

---

## 18. Recommendations

1. **Model Plugins and Commands Explicitly:** Adopt Userge's `Plugin` + `Manager` + `CommandMeta` (`about`) separation in Go so plugins can be enabled/disabled at runtime and inspected via `status`/`help` without dynamic code loading.
2. **Adopt Middleware-Based Permission & Scope Gating:** Port `OnCmd` / `RawDecorator` scope flags, `only_admins`, granular `check_*_perm` checks, and `addsudo` + `addscmd` allowlisting as composable Go middleware.
3. **Use `context.Context` for Cancellation:** Replace Userge's `_CANCEL_CALLBACKS` / `process_is_canceled` with standard Go `context.WithCancel` tracked per active command task.
4. **Reject Singletons, Monkey-Patching, and Hardcoded DBs:** Inject all dependencies explicitly and define storage interfaces rather than coupling core logic to MongoDB or a global client singleton.

---

## 19. Conclusion

`UsergeTeam/Userge` (`ffdd4cc5`) contributes the strongest **architectural and governance patterns** among the Python userbot references: explicit `Plugin`/`Manager` lifecycle state, declarative `OnCmd` scope and granular admin permission flags, 10-second TTL admin caching, structured `about` metadata, `Message.flags` argument parsing, sudo command allowlisting, and cooperative task cancellation. At the same time, its global singleton, Pyrogram `_un_wrap` monkey-patching, hardcoded MongoDB dependency, and externalized end-user plugin split highlight what ORVEX must reject or redesign in Go.

---

## 20. Source Evidence Appendix

| File | Inspected Lines / Scope | Key Verified Symbols / Facts |
| --- | --- | --- |
| `userge/__init__.py` | `L1–16` | Global singleton `userge = Userge()` |
| `userge/core/client.py` | `L1–40`, `L300–421` | `_AbstractUserge`, `UsergeBot`, `Userge.begin()`, `SIGTERM`/`SIGINT`/`SIGABRT`, `_un_wrap` |
| `userge/core/database.py` | `L1–23` | `AsyncIOMotorClient(config.DB_URI)["Userge"]`, `get_collection` |
| `userge/core/ext/pool.py` | `L1–47` | `_EXECUTOR = ThreadPoolExecutor(config.WORKERS)`, `atexit.register(_stop)`, `submit_thread`, `run_in_thread` |
| `userge/core/methods/decorators/on_cmd.py` | `L1–120` | `OnCmd.on_cmd` signature (`about`, scope flags, `only_admins`, 7 `check_*_perm` bools) |
| `userge/core/methods/decorators/raw_decorator.py` | `L1–365` | `_U_AD_CHT`, `_B_AD_CHT` (10s TTL), `_B_CMN_CHT`, `_CH_LKS`, `_both_are_admins`, `_both_have_perm`, `RawDecorator`, `DUAL_MODE`, `USER_IS_PREFERRED`, `_channel.log` |
| `userge/core/types/raw/command.py` | `L1–100` | `Command.parse()`, `_outgoing_flt`, `_incoming_flt`, `_public_flt` |
| `userge/core/types/raw/plugin.py` | `L1–90` | `Plugin`, `Plugin.add()`, `_state`, `_tasks_todo`, `_running_tasks`, lifecycle callbacks |
| `userge/core/types/new/manager.py` | `L1–150` | `Manager` (`plugins`, `commands`, `filters`, `loaded_plugins`, `unloaded_plugins`, `load_commands`, `unload_commands`, `get_plugins`) |
| `userge/core/types/bound/message.py` | `L1–120` | `Message(RawMessage)`, `input_raw`, `input_str`, `input_or_reply_str`, `filtered_input_str`, `flags`, `process_is_canceled`, `_CANCEL_CALLBACKS` |
| `userge/plugins/builtin/help/__main__.py` | `L1–100` | `help` command reading structured `about` metadata |
| `userge/plugins/builtin/sudo/__main__.py` | `L1–80` | `sudo`, `addsudo`, `delsudo`, `vsudo`, `addscmd`, `delscmd`, `vscmd` |
| `userge/plugins/builtin/` (all 7 packages) | `rg -n "@userge\.on_cmd"` across all `.py` files | 7 builtin plugins (`executor`, `help`, `loader`, `manage`, `sudo`, `system`, `tools`), 47 `@userge.on_cmd` declarations |
