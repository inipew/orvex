# ORVEX — Phase 3 Command Catalog
## All 15 MVP Commands & Automation Features

**Status:** Proposed (P3-A Design Closure)  
**Permission Rules:**
- **Owner:** `c.SenderID == c.SelfID && c.SelfID > 0`
- **Sudo:** `sudo_users` entry AND command primary name in `sudo_commands` (never allowed on `OwnerOnly` commands)
- **Public:** Any sender in allowed scope (still subject to `ChatOptOutMW` `#noub` / `disabled_chats`)

---

## 1. Command Metadata Matrix (15 MVP Commands / Features)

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

*\*Note:* All 15 MVP features from D15 (`help`, `status`, `enable`, `disable`, `sudo`, `addsudo`, `addscmd`, `ping`, `id`, `info`, `logs`, `setlvl`, `cancel`, `afk`, `pmpermit`, `notes`) are accounted for (`id` and `info` are distinct commands sharing the `diagnostics` plugin).

---

## 2. User-Facing Response & Error Conventions

- **Deterministic, Bounded Output:** All command responses are capped at `<= 3500` UTF-8 bytes (safe margin below Telegram's 4096-char message limit) with explicit truncation suffix `\n... (truncated)` when needed.
- **Error Redaction:** Never echo raw SQLite error strings, file paths, tokens, or `access_hash` values in Telegram replies; return concise user-facing messages (`"invalid user ID"`, `"plugin is protected"`, `"note limit exceeded"`, `"internal storage error"`) while logging redacted details via `zap`.
- **`help` Fuzzy Matching Rules:**
  - Query length capped at `64` bytes; oversized queries rejected with usage hint.
  - Filters out commands belonging to disabled plugins and `OwnerOnly` commands when caller is non-owner.
  - Exact primary/alias match shows detailed usage + flags.
  - Unknown command returns up to `MaxHelpSuggestions = 3` candidates within Levenshtein distance `<= 2`.
- **`addscmd` Security Guard:**
  - Resolves aliases to canonical primary command name before persisting.
  - Rejects `OwnerOnly` commands (`enable`, `disable`, `sudo`, `addsudo`, `addscmd`, `logs`, `setlvl`, `cancel`, `afk`, `pmpermit`) so sudo users can never be granted owner-only capabilities.
