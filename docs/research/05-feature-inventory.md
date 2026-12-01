# D07 — Unified Feature Inventory and Comparison (Ultroid vs Userge)

**Workstream:** R3 — Userbot Feature and UX Research  
**Deliverable:** D07  
**Inputs:** `docs/research/03-ultroid-feature-ux-study.md` (D04) & `docs/research/04-userge-feature-architecture-study.md` (D05)  
**Baselines:** `TeamUltroid/Ultroid` (`main` @ `e3f8493c1e5e0330b1f45080602d768e8a97b1e7`) & `UsergeTeam/Userge` (`alpha` @ `ffdd4cc5c9d91e8f2f2fdec310ac2c4058da4c16`)  
**Status:** Complete (Pending Review)  
**Authoritative Spec:** `research.md` (R3 Section 10)

> **Epistemic Tagging & Status Rules:**  
> - **Verified Fact:** Directly observed in the locked baseline repositories.  
> - **Not verified:** Features that may exist in Userge's external plugin ecosystem (`UsergeTeam/Userge-Plugins` / `Userge-Loader`) but are **absent from `UsergeTeam/Userge` @ `ffdd4cc5`**. They are explicitly marked `Not verified` rather than claimed non-existent.  
> - **Interpretation / Recommendation:** Architectural synthesis and ORVEX scope prioritization.

---

## 1. Executive Summary *(R3 §10.1)*

Comparing `TeamUltroid/Ultroid` (`e3f8493c`) and `UsergeTeam/Userge` (`ffdd4cc5`) reveals a fundamental **scope and packaging split**:

- **Ultroid** is a **batteries-included monolithic userbot** (`84` `.py` plugin files + `assistant/` + `24` YAML locales) that excels in **userbot UX** (`eor`/`eod`, inline assistant menus, fuzzy help, multi-language strings, and rich end-user automation like AFK, PM Permit, notes, moderation, and media tools), while suffering from weak engineering boundaries (runtime `pip install`, `Message` monkey-patching, `FloodWaitError` disconnecting the client, and unbounded module-level state).
- **Userge** is a **core runtime + modular plugin platform** (`userge/core/` + `7` builtin plugins with `47` `@userge.on_cmd` declarations) that excels in **lifecycle and governance architecture** (`Plugin`/`Manager` load/unload/status, `on_start`/`on_stop`/`on_exit` hooks, `OnCmd` scope & 7 granular `check_*_perm` flags, 10s TTL admin caches, structured `about` metadata, `Message.flags` parser, sudo command allowlists, and cooperative cancellation), while offloading end-user plugins to external repositories (`UsergeTeam/Userge-Plugins`).

For **ORVEX**, the clear path is to **combine Userge's architectural discipline with Ultroid's proven core UX**—implemented idiomatically in Go without monkey-patching, global singletons, or runtime package/code installation.

---

## 2. Methodology and Scope *(R3 §10.2)*

- **Baseline Locking:** All findings trace directly to D04 (`TeamUltroid/Ultroid` @ `e3f8493c`) and D05 (`UsergeTeam/Userge` @ `ffdd4cc5`).
- **Comparison Taxonomy:** Every feature row in the Unified Matrix uses one of five explicit comparison statuses:
  - `Both` — Verified in both repositories with equivalent purpose.
  - `Different implementation` — Verified in both repositories with materially different architecture or UX.
  - `Ultroid only` — Verified in `Ultroid`; **not** present in `UsergeTeam/Userge` core/builtin (and not part of Userge's builtin surface).
  - `Userge only` — Verified in `UsergeTeam/Userge` core/builtin; not present in `Ultroid`.
  - `Not verified` (for Userge) — Verified in `Ultroid` (`plugins/`), whereas in Userge such end-user features live outside `UsergeTeam/Userge` (`ffdd4cc5`) in external repositories (`UsergeTeam/Userge-Plugins`) not inspected in R3.
- **Out of Scope:** External unpinned repositories, `gotd/td` feasibility (R4), ORVEX internal Go architecture (R5), and production code.

---

## 3. Unified Feature Inventory Matrix *(R3 §10.3)*

| Feature / Capability | Ultroid (`e3f8493c`) | Userge (`ffdd4cc5`) | Comparison Status | ORVEX Disposition |
| --- | --- | --- | --- | --- |
| **Command Dispatch & Prefixing** | `@ultroid_cmd`, `HNDLR` / `DUAL_HNDLR` / `SUDO_HNDLR` | `@userge.on_cmd`, `Command.parse()` (`trigger` / `SUDO_TRIGGER` / `CMD_TRIGGER`) | `Different implementation` | **Adapt** (Go router + prefix config) |
| **Help & Discoverability** | `help` (`_help.py`), fuzzy `"Did you mean ...?"`, `HELP`/`LIST`, inline pagination (`_inline.py`) | `help` (`help/__main__.py`), structured `about` dict per command | `Different implementation` | **Adopt both** (structured `CommandMeta` + fuzzy lookup + optional inline menu) |
| **Plugin Lifecycle Management** | `Loader.load()` (`glob` + `import_module`), `core.py` (`install`/`getaddons`) | `Manager` + `Plugin` (`status`, `load`, `unload`, `reload`, `clear_unloaded`, `on_start`/`on_stop`/`on_exit`) | `Different implementation` | **Adopt Userge** lifecycle state (`Plugin` + `Registry`), reject runtime code install |
| **External Repo / Addon Loader** | `core.py` (`install`, `getaddons`), `bot.py` (`update` + `os.execl`) | `loader/__main__.py` (`core`, `repos`, `addrepo`, `rmrepo`, `consts`, `update`) | `Different implementation` | **Reject** runtime arbitrary code loading in Go binary |
| **Sudo & Access Control** | `owner_and_sudos`, `fullsudo`, `only_devs`, `sudo.py` (`addsudo`, `delsudo`, `listsudo`) | `sudo/__main__.py` (`addsudo`, `delsudo`, `vsudo` + per-command `addscmd`, `delscmd`, `vscmd`) | `Different implementation` | **Adopt Userge** (separate user list + command allowlist) |
| **Granular Chat Scope & Admin Perms** | Ad-hoc helpers (`pyUltroid/fns/admins.py`), `#noub` chat opt-out | `OnCmd` scope bools (`allow_private/bots/groups/channels`), `only_admins`, 7 `check_*_perm` + 10s TTL cache + `enhere`/`dishere` | `Different implementation` | **Adopt Userge** declarative middleware + bounded TTL cache |
| **Dual Mode (User + Bot)** | `DUAL_MODE`, `asst` (`_assistant.py`), `manager=True` | `DUAL_MODE`, `USER_IS_PREFERRED`, `UsergeBot`, `convert_usermode`/`convert_botmode` | `Different implementation` | **Defer** to R5 (evaluate primary userbot + optional bot companion) |
| **Edit-or-Reply & Auto-Delete UX** | `Message.eor` / `eod` (default `time=8`), `try_delete` | `tools/__main__.py` (`sdelto`, `vdelto`, `sesto`, `vesto` timeout configs) | `Different implementation` | **Adopt** explicit helper (`EditOrReply` / auto-delete helper, no monkey-patching) |
| **CLI-Style Flag Parsing** | Manual regex/flag checks per plugin (e.g., `-c`/`-r` in `devtools.py`) | Built-in `Message.flags` & `filtered_input_str` (`userge/core/types/bound/message.py`) | `Userge only` (centralized) | **Adopt** pure Go `CommandContext` flag parser |
| **Cooperative Task Cancellation** | None centralized | `Message.process_is_canceled`, `_CANCEL_CALLBACKS`, `tools/__main__.py` (`cancel`) | `Userge only` | **Adopt** via Go `context.WithCancel` per task |
| **DevTools / Shell / Eval** | `devtools.py` (`bash`, `eval`, `sysinfo`) | `executor/__main__.py` (`exec`, `eval`, `term`) | `Both` | **Exclude / Optional** (high-risk; if ever added, strictly owner-only & opt-in) |
| **Diagnostics & Logging** | `bot.py` (`ping`, `logs`), `usage.py`, crash logs to `LOG_CHANNEL` | `tools/__main__.py` (`ping`, `json`, `logs`, `setlvl`), traceback to `_channel.log` | `Both` | **Adopt** (`ping`, structured logs, runtime log level, safe error sink) |
| **Process & Runtime Vars** | `bot.py` (`restart`, `shutdown`), `database.py` (`setdb`/`deldb`/`rendb`), `variables.py` (`get`) | `system/__main__.py` (`restart`, `shutdown`, `die`, `setvar`, `delvar`, `getvar`, `sleep`) | `Both` | **Adapt** (typed Go config + controlled reload; avoid arbitrary global mutation) |
| **Multi-Language Localization** | `24` YAML locales (`strings/strings/*.yml`), `strings.translate()` | None observed in core/builtin | `Ultroid only` | **Defer / Post-MVP** (i18n message catalog if needed) |
| **Multi-Backend DB / Persistence** | `UltroidDB` (`Redis`, `MongoDB`, `PostgreSQL`, `localdb.json`) + runtime `pip install` | `motor` (`AsyncIOMotorClient` -> MongoDB only) | `Different implementation` | **Adapt** (Go `Store` interface: SQLite/Postgres/BoltDB, zero runtime install) |
| **AFK Auto-Responder** | `plugins/afk.py` (`afk`, media via telegraph, dynamic handlers) | External (`Userge-Plugins`) | `Not verified` (Userge) | **MVP** (clean state store, no dynamic handler leaks) |
| **PM Permit / Anti-PM** | `plugins/pmpermit.py` (`pmpermit`, `a`/`approve`, `da`/`disapprove`, `block`, warn counter) | External (`Userge-Plugins`) | `Not verified` (Userge) | **MVP** (bounded state store, configurable warnings) |
| **Notes & Snips** | `plugins/notes.py`, `plugins/snips.py` | External (`Userge-Plugins`) | `Not verified` (Userge) | **MVP** (per-chat/global saved templates) |
| **Group Admin & Moderation** | `admintools.py`, `mute.py`, `warn.py`, `antiflood.py`, `blacklist.py`, `locks.py`, `greetings.py`, `nightmode.py`, `nsfwfilter.py`, `profanityfilter.py`, `autoban.py` | External (`Userge-Plugins`) | `Not verified` (Userge) | **Post-MVP** (core admin actions first; filters/antiflood later) |
| **Messaging Utilities** | `other.py` (`send`, `dm`, `fwdreply`, `save`), `schedulemsg.py`, `polls.py`, `tag.py`, `channelhacks.py`, `button.py` | External (`Userge-Plugins`) | `Not verified` (Userge) | **MVP / Post-MVP** (`save`/`id`/`info` MVP; bulk tag/shift Post-MVP) |
| **Media & FFmpeg/Image Tools** | `audiotools.py`, `videotools.py`, `compressor.py`, `imagetools.py`, `converter.py`, `pdftools.py`, `stickertools.py`, `youtube.py`, `stories.py` | External (`Userge-Plugins`) | `Not verified` (Userge) | **Post-MVP** (external tool wrappers like `ffmpeg`/`yt-dlp` via bounded worker pool) |
| **AI, Search, Web, Fun, VC** | `aiwrapper.py`, `chatbot.py`, `search.py`, `weather.py`, `beautify.py`, `vctools.py`, `calculator.py`, `_wspr.py` | External (`Userge-Plugins`) | `Not verified` (Userge) | **Post-MVP / Excluded** (optional integrations; VC excluded from MVP) |

---

## 4. Feature Category Breakdown *(R3 §10.4)*

1. **Core Runtime & Governance:** Both projects implement command dispatch, help, sudo, logs, and restart/shutdown. **Userge** is markedly stronger in lifecycle modeling (`Plugin`, `Manager`, `status`/`load`/`unload`/`reload`), declarative command metadata (`about`), and least-privilege sudo command allowlisting (`addscmd`).
2. **Command Ergonomics & UX:** **Ultroid** leads in end-user responsiveness (`eor`/`eod`, inline assistant menus, fuzzy help suggestions, 24 YAML locales). **Userge** leads in developer/power-user ergonomics (`Message.flags` CLI-style parsing, `cancel` cooperative cancellation, `sdelto`/`sesto` auto-cleanup timeouts).
3. **Authorization & Safety:** **Userge** centralizes scope gating (`allow_private/bots/groups/channels`), `only_admins`, and 7 `check_*_perm` checks behind a 10s TTL cache (`_U_AD_CHT`, `_B_AD_CHT`) and per-chat locks (`_CH_LKS`). **Ultroid** relies on per-decorator flags (`owner_only`, `fullsudo`, `only_devs`, `manager`) plus `#noub` chat opt-out.
4. **End-User Automation, Moderation & Media:** **Ultroid** bundles 84 plugin files directly in `plugins/` (AFK, PM Permit, notes, moderation, media, AI, VC). In **Userge** (`ffdd4cc5`), these are **Not verified** because they reside in external plugin repositories (`UsergeTeam/Userge-Plugins`).

---

## 5. UX and Interaction Pattern Synthesis *(R3 §10.5)*

- **Pattern 1 — Edit-or-Reply (`eor`) + Auto-Delete (`eod` / `sdelto`):** Users expect outgoing commands to edit the triggering message in place when possible (avoiding chat clutter) and optionally self-destruct status confirmations after a short TTL. In Go, this should be an explicit response helper (`Responder.EditOrReply`) rather than monkey-patching Telegram message types.
- **Pattern 2 — Discoverable Help (`about` + Fuzzy Fallback):** Combining Userge's structured `about` metadata (syntax, flags, examples) with Ultroid's fuzzy `"Did you mean ...?"` suggestion gives both precision and forgiveness for typos.
- **Pattern 3 — Predictable Flag Syntax & Cancellation:** Userge's `Message.flags` + `cancel` pattern prevents every plugin from inventing incompatible argument formats and gives users a clean way to abort long-running operations.
- **Pattern 4 — Safe Error & Flood Handling:** Ultroid's `FloodWaitError` handler disconnects the client and sleeps in-place, whereas Userge logs tracebacks to `_channel.log`. ORVEX must never disconnect the MTProto session on `FLOOD_WAIT`; instead, it should surface rate-limit backoff via middleware/scheduler without blocking unrelated updates.

---

## 6. Architecture Lessons for ORVEX *(R3 §10.6)*

| Area | Anti-Pattern Observed | ORVEX Architectural Principle |
| --- | --- | --- |
| **State & Dependencies** | Global singletons (`ultroid_bot`, `userge = Userge()`) and monkey-patching (`_wrappers.py`, `_un_wrap`) | Explicit dependency injection (`Client`, `Store`, `Router`, `Config`) via Go interfaces and structs |
| **Plugin Lifecycle** | Runtime `pip install` (`Ultroid`), runtime `git` cloning/reloading (`core.py`, `loader`) | Compile-time plugin registration (`Plugin` interface) + runtime enable/disable state in `Registry` |
| **Concurrency & Memory** | Unbounded module-level dicts/lists (`old_afk_msg`, `COUNT_PM`, `_cache`, `_U_AD_CHT`) | Bounded LRU/TTL caches, per-chat mutexes/singleflight, and `context.Context` cancellation |
| **Persistence** | Hardcoded MongoDB (`Userge` Motor) or `ast.literal_eval` JSON/KV (`Ultroid`) | Typed Go `Store` interface (e.g., SQLite / PostgreSQL) with explicit schemas and migrations |
| **Testing** | Zero `tests/` directory in both `Ultroid` (`e3f8493c`) and `Userge` (`ffdd4cc5`) | Pure-Go command parser, middleware, and plugin handlers testable with mock `Client`/`Store` |

---

## 7. Prioritized Scope: MVP vs Post-MVP vs Excluded *(R3 §10.7)*

| Tier | Scope Items | Rationale |
| --- | --- | --- |
| **MVP** | Core MTProto session + Go `Router`/`Middleware` (prefix, scope, sudo user + command allowlist, bounded admin perm cache); `Plugin`/`Registry` (`status`/`enable`/`disable`); `CommandContext` flag parser + `EditOrReply`/`AutoDelete` helper; `help` (structured metadata + fuzzy match), `ping`, `id`/`info`, `logs`/`setlvl`, `cancel`; essential userbot automation (`afk`, `pmpermit`, `notes`) backed by typed `Store`. | Delivers a safe, testable, daily-usable Go userbot with high UX quality and zero dynamic-code or unbounded-state debt. |
| **Post-MVP** | Group moderation (`ban`/`mute`/`warn`/`antiflood`/`locks`/`greetings`); scheduled messages & polls; media/FFmpeg/yt-dlp wrappers behind bounded worker pools; optional companion bot inline menus; multi-language i18n catalog; external API integrations (AI, search, weather). | High value once core MTProto stability, storage, and permission middleware are proven. |
| **Excluded (from Core)** | Runtime `pip install` / arbitrary `git` plugin installation; monkey-patching client/message types; arbitrary `eval`/`exec`/`term`/`bash` enabled by default; voice-chat (`py-tgcalls`) bridging in MVP; multi-process `subprocess.Popen` launcher hacks. | Incompatible with Go binary safety, maintainability, or out of scope for core userbot architecture. |

---

## 8. Research Traceability *(R3 §10.8)*

| Claim / Decision | Source Deliverable | Primary Evidence Reference |
| --- | --- | --- |
| Ultroid 84 `plugins/*.py` + `assistant/` + 24 YAML locales | D04 (`03-ultroid-feature-ux-study.md`) | `TeamUltroid/Ultroid` @ `e3f8493c` (`plugins/`, `assistant/`, `strings/strings/`) |
| Ultroid `eor`/`eod`, `FloodWaitError` disconnect, runtime `pip install`, `_cache` | D04 (`03-ultroid-feature-ux-study.md`) | `pyUltroid/_misc/_wrappers.py`, `_decorators.py`, `startup/_database.py` |
| Ultroid fuzzy `help`, `afk`, `pmpermit`, `devtools` | D04 (`03-ultroid-feature-ux-study.md`) | `plugins/_help.py`, `plugins/afk.py`, `plugins/pmpermit.py`, `plugins/devtools.py` |
| Userge 7 builtin plugins & 47 `@userge.on_cmd` declarations | D05 (`04-userge-feature-architecture-study.md`) | `UsergeTeam/Userge` @ `ffdd4cc5` (`userge/plugins/builtin/`) |
| Userge `Plugin` + `Manager` lifecycle & `Plugin.add()` deduplication | D05 (`04-userge-feature-architecture-study.md`) | `userge/core/types/raw/plugin.py`, `userge/core/types/new/manager.py` |
| Userge `OnCmd`, `RawDecorator`, 7 `check_*_perm`, 10s TTL admin caches | D05 (`04-userge-feature-architecture-study.md`) | `userge/core/methods/decorators/on_cmd.py`, `raw_decorator.py` |
| Userge `Message.flags` & `process_is_canceled` | D05 (`04-userge-feature-architecture-study.md`) | `userge/core/types/bound/message.py` |
| Userge `userge` singleton, `_un_wrap`, Motor MongoDB, no `tests/` | D05 (`04-userge-feature-architecture-study.md`) | `userge/__init__.py`, `userge/core/client.py`, `userge/core/database.py` |
| Userge external end-user plugins (`AFK`, `PM Permit`, etc.) marked `Not verified` | D05 (`04-userge-feature-architecture-study.md`) | External to `UsergeTeam/Userge` @ `ffdd4cc5` (`UsergeTeam/Userge-Plugins`) |
