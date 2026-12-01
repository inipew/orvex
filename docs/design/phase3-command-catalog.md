# ORVEX — Phase 3 Command Catalog
## 16 MVP Command Entry Points & 3 Automation Features

**Status:** Approved — P3-A design closure  
**Permission Rules:**
- **Owner:** `c.SenderID == c.SelfID && c.SelfID > 0`
- **Sudo:** `sudo_users` entry AND command primary name in `sudo_commands` (never allowed on `OwnerOnly` commands)
- **Public:** Any sender in allowed scope (still subject to `ChatOptOutMW` `#noub` / `disabled_chats`)

---

## 1. Command Metadata Matrix (16 Entry Points / 3 Automation Features)

| # | Primary | Aliases | Plugin | Scope | Auth | Flags / Args | Hidden | Description |
|---|---|---|---|---|---|---|---|---|
| 1 | `help` | `h` | `core` (Protected) | `ScopeAll` | `Public: true` | `[command]` | `false` | List enabled/authorized commands or show command usage & fuzzy suggestions |
| 2 | `status` | `plugins` | `admin` (Protected) | `ScopeAll` | `OwnerOnly: false` (Sudo via `addscmd`) | `[--all\|-a]` | `false` | Show registered plugin states, registry revision, and runtime counters |
| 3 | `enable` | — | `admin` (Protected) | `ScopeAll` | `OwnerOnly: true` | `<plugin>` | `false` | Enable a registered plugin (persist-first) |
| 4 | `disable` | — | `admin` (Protected) | `ScopeAll` | `OwnerOnly: true` | `<plugin>` | `false` | Disable a non-protected registered plugin (persist-first) |
| 5 | `sudo` | `vsudo` | `admin` (Protected) | `ScopeAll` | `OwnerOnly: true` | — | `false` | Display current sudo users and allowlisted sudo commands |
| 6 | `addsudo` | `delsudo` | `admin` (Protected) | `ScopeAll` | `OwnerOnly: true` | `[--del\|-d] <user_id>` | `false` | Add or remove a sudo user ID (rejects self-escalation / invalid ID) |
| 7 | `addscmd` | `delscmd` | `admin` (Protected) | `ScopeAll` | `OwnerOnly: true` | `[--del\|-d] <command>` | `false` | Add or remove a canonical command from the sudo allowlist (rejects `OwnerOnly` commands) |
| 8 | `ping` | `p` | `diagnostics` | `ScopeAll` | `Public: false` (Owner/Sudo) | — | `false` | Report local command dispatch processing latency (monotonic clock; not Telegram RTT) |
| 9 | `id` | — | `diagnostics` | `ScopeAll` | `Public: false` (Owner/Sudo) | — | `false` | Show canonical `PeerKey`, `SenderID`, and `MessageID` (no access hashes or keys) |
| 10 | `info` | — | `diagnostics` | `ScopeAll` | `Public: false` (Owner/Sudo) | `[user_id]` | `false` | Show permitted entity summary from `EntityContext` (redacts sensitive fields) |
| 11 | `logs` | — | `diagnostics` | `ScopeAll` | `OwnerOnly: true` | `[--lines\|-n <count>]` | `false` | Show last N (`<= 50`) redacted structured log lines from bounded in-memory ring buffer |
| 12 | `setlvl` | — | `diagnostics` | `ScopeAll` | `OwnerOnly: true` | `<debug\|info\|warn\|error>` | `false` | Update process-local `zap.AtomicLevel` |
| 13 | `cancel` | — | `diagnostics` | `ScopeAll` | `OwnerOnly: true` | `[--list\|-l] [task_id]` | `false` | List active `TaskTracker` tasks or request cooperative cancellation by `TaskID` |
| 14 | `afk` | — | `afk` | `ScopeAll` | `OwnerOnly: true` | `[--off\|-o] [reason...]` | `false` | Enable/update AFK with optional bounded reason or disable AFK |
| 15 | `pmpermit` | `a`, `da`, `block` | `pmpermit` | `ScopeAll` | `OwnerOnly: true` | `<on\|off\|approve\|disapprove\|block\|status> [user_id]` | `false` | Manage PM Permit policy and peer approval/block state |
| 16* | `notes` | `note`, `addnote`, `remnote`, `listnote` | `notes` | `ScopeAll` | `OwnerOnly: false` (Sudo via `addscmd` for `notes`/`note`/`listnote`; mutations owner-only or explicit) | `<get\|add\|del\|list> [name] [content...]` | `false` | Manage bounded per-owner saved text notes |

*\*Note:* D15 specifies 16 command entry points when paired items are expanded (`id` and `info`; `logs` and `setlvl`) plus the three automation features `afk`, `pmpermit`, and `notes`.

---

## 2. Alias and Subcommand Semantics

`CommandContext.Command` retains the spelling the user typed; alias resolution selects the same canonical binding but does not rewrite that field. Therefore aliases with action semantics are explicit handler inputs:
- `delsudo <user_id>` is equivalent to `addsudo --del <user_id>`.
- `delscmd <command>` is equivalent to `addscmd --del <command>`.
- `a <user_id>` and `da <user_id>` are equivalent to `pmpermit approve <user_id>` and `pmpermit disapprove <user_id>`; `block <user_id>` is equivalent to `pmpermit block <user_id>`.
- `addnote`, `remnote`, and `listnote` map to `notes add`, `notes del`, and `notes list`; `note` maps to `notes` with the documented subcommand syntax.

The `notes` command's command-level policy may allow sudo users through `addscmd`, but its handler must independently enforce owner identity for `add`/`del` mutations. Sudo authorization for `notes` permits only `get`/`list`; command-level middleware alone cannot express per-subcommand privilege.

---

## 3. User-Facing Response & Error Conventions

- **Deterministic, Bounded Output:** All command responses are capped at `<= 3500` UTF-8 bytes (safe margin below Telegram's 4096-char message limit) with explicit truncation suffix `\n... (truncated)` when needed.
- **Error Redaction:** Never echo raw SQLite error strings, file paths, tokens, or `access_hash` values in Telegram replies; return concise user-facing messages (`"invalid user ID"`, `"plugin is protected"`, `"note limit exceeded"`, `"internal storage error"`) while logging redacted details via `zap`.
- **`help` Fuzzy Matching Rules:**
  - Query length capped at `64` bytes; oversized queries rejected with usage hint.
  - Excludes disabled-plugin commands and `Hidden` commands from normal listing and fuzzy suggestions. An exact `help <name>` lookup may show a hidden command only if the caller is authorized for it.
  - Visibility must follow the actual `CommandPolicy`: owner sees all enabled non-hidden commands; non-owners see `Public` commands; sudo users see non-`OwnerOnly` commands only when the canonical primary name is in `sudo_commands`. `OwnerOnly` and unauthorized sudo-only commands must not appear to ordinary users. Apply the same filter to exact lookup and fuzzy suggestions; authorization-store errors fail closed for the affected restricted command.
  - Exact primary/alias match shows canonical primary name, usage, flags, and description.
  - Unknown command returns up to `MaxHelpSuggestions = 3` authorized candidates within Levenshtein distance `<= 2`.
- **`addscmd` Security Guard:**
  - Resolves aliases to canonical primary command name before persisting.
  - Rejects `OwnerOnly` commands (`enable`, `disable`, `sudo`, `addsudo`, `addscmd`, `logs`, `setlvl`, `cancel`, `afk`, `pmpermit`) so sudo users can never be granted owner-only capabilities.
