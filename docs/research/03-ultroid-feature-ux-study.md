# D04 — Ultroid Feature and UX Study

**Project:** ORVEX  
**Deliverable ID:** D04  
**Workstream:** R3-A — Ultroid Feature and UX Study  
**Master Specification:** [`research.md`](../../research.md)  
**Baseline Reference:** [`00-research-baseline.md`](00-research-baseline.md)  
**Inspection Date:** `2026-12-01T02:36:08Z` (`2026-12-01T09:36:08+07:00`)  
**Status:** Complete (Pending Project Owner Review)

---

## 1. Executive Summary

Ultroid (`TeamUltroid/Ultroid` @ `e3f8493c1e5e0330b1f45080602d768e8a97b1e7`) is a Telethon-based Python userbot with a broad user-facing feature catalog (`84` files in `plugins/`), multi-backend persistence (`UltroidDB`), 24-language YAML localization (`strings/strings/*.yml`), and a tightly coupled dual-client UX pairing a user client (`ultroid_bot`) with an assistant bot (`asst`) for inline help menus, interactive settings, and callbacks.

### Key Verified Findings

- **Verified Fact — Broad UX, Fragile Runtime:** Ultroid delivers high-value UX features (inline paginated help, `.eor`/`.eod` edit-or-reply ergonomics, multi-prefix `HNDLR`/`DUAL_HNDLR`/`SUDO_HNDLR`, 24-language localization, and assistant bot menus). However, its runtime exhibits severe architectural hazards: import-time `os.system("pip install ...")` in `_database.py`, Telethon `Message` monkey-patching (`_wrappers.py`), `ultroid_bot.disconnect()` + `sleep()` on `FloodWaitError` (`_decorators.py`), unbounded module-level caches (`pmpermit.py`), and an unpinned `Telethon-Patch` zip dependency.
- **Recommendation for ORVEX:** **Adapt** Ultroid's user-facing UX patterns (edit-or-reply ergonomics, inline assistant menu pagination, localization, structured command discovery) into clean, bounded Go designs, and **Reject** its global singletons, import-time side effects, runtime `pip install`, and client-disconnecting `FloodWait` behavior.

---

## 2. Research Scope

### Included

- Source-level inspection of `TeamUltroid/Ultroid` (`pyUltroid/`, `plugins/`, `assistant/`, `strings/`, `startup`, `multi_client.py`).
- Plugin discovery, loading, command registration (`@ultroid_cmd`, `@asst_cmd`, `@callback`, `@in_pattern`), permissions, localization, UX, resource ownership, and representative end-to-end feature traces.

### Excluded

- Live runtime execution or connecting Ultroid to Telegram servers.
- External addon/plugin channels or third-party forks not present in `TeamUltroid/Ultroid` @ `e3f8493c`.

---

## 3. Repository Baseline and Sources

| Item | Verified Value |
|---|---|
| Repository | `https://github.com/TeamUltroid/Ultroid` |
| Branch | `main` |
| Baseline Commit SHA | `e3f8493c1e5e0330b1f45080602d768e8a97b1e7` (`2026-11-29T16:34:04Z`, matches R0 baseline) |
| Framework Dependency | `telethon>=1.44.0,<1.45` + `New-dev0/Telethon-Patch` (`main.zip`) |
| License | `AGPL-3.0` (`LICENSE`) |

---

## 4. Repository Structure and Inventory

| Path | Role & Contents |
|---|---|
| `startup`, `multi_client.py` | Shell launcher (`python3 -m pyUltroid` or `multi_client.py` spawning up to 5 subprocesses via `subprocess.Popen`) |
| `pyUltroid/__init__.py`, `__main__.py` | Import-time bootstrap: sets `asyncio` loop, initializes `udB`, `ultroid_bot`, `asst`, `vcClient`, `HNDLR`/`DUAL_HNDLR`/`SUDO_HNDLR`; `main()` runs startup hooks, optional `git` auto-update + `os.execl`, `load_other_plugins`, `keep_redis_alive()`, `asst.run()` |
| `pyUltroid/loader.py`, `startup/loader.py` | `Loader` class (`glob` + `import_module`) and `_after_load()` populating `HELP` from `strings` / `__doc__` |
| `pyUltroid/_misc/` | `_decorators.py` (`ultroid_cmd`), `_assistant.py` (`asst_cmd`, `callback`, `in_pattern`), `_wrappers.py` (monkey-patches `Message.eor`, `Message.try_delete`), `_supporter.py` (`SUDO_M`, `owner_and_sudos`) |
| `pyUltroid/startup/_database.py` | `_BaseDatabase` / `UltroidDB` supporting Redis, MongoDB, PostgreSQL, or `localdb.json` (with import-time `pip install`) |
| `pyUltroid/dB/` | `21` `.py` files: `_core.py` (`HELP`, `LIST`, `LOADED`, `DEVLIST`), `base.py`, plus feature DB modules (`afk_db.py`, `notes_db.py`, `warn_db.py`, etc.) |
| `pyUltroid/fns/` | Shared helpers (`FastTelethon.py`, `admins.py`, `executor.py`, `gDrive.py`, `helper.py`, `info.py`, `misc.py`, `tools.py`, `ytdl.py`) |
| `plugins/` | `84` `.py` files implementing user-facing commands and event handlers |
| `assistant/` | Assistant bot modules (`callbackstuffs.py`, `inlinestuff.py`, `pmbot.py`, `start.py`, `localization.py`, `games.py`, `ytdl.py`, `manager/` with 7 files) |
| `strings/strings/` | `24` YAML localization files (`en.yml`, `id.yml`, `ru.yml`, `ar.yml`, etc.) |

---

## 5. Feature Catalog

*(Verified from `plugins/*.py` and `assistant/` at `e3f8493c`; only categories with source-verified implementations are listed.)*

| Category | Verified Features & Representative Plugins / Commands |
|---|---|
| **5.1 Core Userbot** | Multi-prefix command dispatch (`HNDLR`, `DUAL_HNDLR`, `SUDO_HNDLR`), inline & text help (`_help.py`: `help`; `_inline.py`), localization (`strings/__init__.py`, `assistant/localization.py`), sudo management (`sudo.py`: `addsudo`, `delsudo`, `listsudo`), bot/lifecycle (`bot.py`: `alive`, `ping`, `cmds`, `restart`, `shutdown`, `logs`, `update`), DB key management (`database.py`: `setdb`, `deldb`, `rendb`), variables (`variables.py`: `get`), plugin installer (`core.py`: `install`, `getaddons`) |
| **5.2 Messaging** | Edit-or-reply (`_wrappers.py`: `eor`/`eod`), message forwarding/saving (`other.py`: `send`, `dm`, `fwdreply`, `save`/`fsave`), channel shifting (`channelhacks.py`: `shift`, `asource`, `adest`), scheduled messages (`schedulemsg.py`: `schedule`), polls (`polls.py`: `poll`), tagging (`tag.py`: `tagall`, `tagadmins`, etc.), buttons (`button.py`: `button`) |
| **5.3 Media** | Audio tools (`audiotools.py`: `makevoice`, `atrim`, `extractaudio`), video tools (`videotools.py`: `sample`, `vshots`, `vtrim`), compression (`compressor.py`: `compress`), image tools (`imagetools.py`: `grey`, `blur`, `border`, `pixelator`, etc.), conversion (`converter.py`: `thumbnail`, `rename`, `convert`, `doc`, `open`), PDF tools (`pdftools.py`), stickers (`stickertools.py`: `kang`, `packkang`, `round`, `tiny`), resize (`resize.py`), QR (`qrcode.py`), YouTube/media DL (`youtube.py`: `yta`/`ytv`, `stories.py`: `storydl`) |
| **5.4 Administration & Moderation** | Admin actions (`admintools.py`: `promote`, `demote`, `ban`, `unban`, `kick`, `tban`, `pin`, `unpin`), mute (`mute.py`: `mute`, `unmute`, `tmute`, `dmute`), warn (`warn.py`: `warn`, `resetwarn`, `warns`, `setwarn`), antiflood (`antiflood.py`: `setflood`, `remflood`, `getflood`), blacklist (`blacklist.py`), chat locks (`locks.py`: `lock`/`unlock`), greetings (`greetings.py`: `setwelcome`, `setgoodbye`), nightmode (`nightmode.py`), NSFW/profanity filters (`nsfwfilter.py`, `profanityfilter.py`), autoban (`autoban.py`), clean service actions (`cleanaction.py`), group management (`chats.py`) |
| **5.5 Automation & Productivity** | AFK (`afk.py`: `afk`), PM Permit (`pmpermit.py`: `pmpermit`, `a`/`approve`, `da`/`disapprove`, `block`, `unblock`, `startarchive`), notes (`notes.py`: `addnote`, `remnote`, `listnote`), snips (`snips.py`), AI integrations (`aiwrapper.py`: `gemini`, `antr`, `gpt`, `deepseek`; `chatbot.py`), search (`search.py`: `google`, `github`, `img`, `reverse`, `saavn`), translation/ID/webshot (`tools.py`: `tr`, `id`, `webshot`), weather (`weather.py`), writer/HTML (`writer.py`), web upload (`webupload.py`) |
| **5.6 Fun & Entertainment** | Code beautifiers (`beautify.py`: `carbon`, `rayso`), memes/quotes/wallpapers (`specialtools.py`: `sticker`, `wall`, `q`), assistant games (`assistant/games.py`), misc (`misc.py`: `ascii`, `pntrst`), dictionary (`words.py`: `meaning`, `ud`) |
| **5.7 Advanced Interaction** | Assistant bot inline help & settings menus (`_inline.py`, `assistant/callbackstuffs.py`, `assistant/inlinestuff.py`), PM bot forwarding (`assistant/pmbot.py`), inline whispers (`_wspr.py`: `wspr`), interactive calculator (`calculator.py`: `calc` + `recalc` callback) |
| **5.8 Operational Features** | DevTools (`devtools.py`: `sysinfo`, `bash`, `eval`—in file), usage diagnostics (`usage.py`: `usage`), crash log reporting (`_decorators.py` → `LOG_CHANNEL`), multi-client launcher (`multi_client.py`), Redis keepalive (`funcs.py`: `keep_redis_alive`), voice chat (`vctools.py`: `startvc`, `stopvc`, `vcinvite`, `vctitle`), assistant custom commands (`asstcmd.py`: `addcmd`, `remcmd`, `listcmd`) |

### Representative Per-Feature Traces (Section 6 Format)

1. **AFK (`plugins/afk.py`):**
   - *Entry Point / Registration:* `@ultroid_cmd(pattern="afk( (.*)|$)", owner_only=True)` (`afk.py:38`); dynamically registers `remove_afk` (`NewMessage(outgoing=True)`) and `on_afk` (`NewMessage(incoming=True, func=...)`) at `L58-64`.
   - *Implementation & Flow:* `Update → ultroid_bot → wrapp (owner_only) → set_afk` → downloads replied media if pic/gif and calls `upload_file(file)` (`telegraph`) → `add_afk()` (`pyUltroid/dB/afk_db.py`) → registers dynamic handlers → `event.respond()` / `send_file()` → appends messages to module-level `old_afk_msg`.
   - *Assessment:* **Weakness** — dynamically adds handlers at runtime and stores message objects in an unbounded module-level list `old_afk_msg`.
2. **PM Permit (`plugins/pmpermit.py`):**
   - *Entry Point / Registration:* 9 `@ultroid_cmd` commands (`a`/`approve`, `da`/`disapprove`, `pmpermit`, `block`, etc.) + incoming PM listener + `@callback(data="deletedissht")`.
   - *Implementation & Flow:* Uses `KeyManager("PMPERMIT", cast=list)` (`pyUltroid/dB/base.py`), raw Telethon `BlockRequest`/`ReportSpamRequest`, and module-level dicts `COUNT_PM`, `LASTMSG`, `WARN_MSGS`, `U_WARNS`.
   - *Assessment:* **Strength** — clear user UX with warn counter and auto-archive; **Weakness** — unbounded in-memory warning dicts (`L70-73`).
3. **Help & Inline Menu (`plugins/_help.py`, `assistant/callbackstuffs.py`):**
   - *Entry Point / Registration:* `@ultroid_cmd(pattern="help( (.*)|$)")` (`_help.py:39`) + inline query / callback handlers (`uh_Official_`, `uh_Addons_`, `uh_VCBot_`, `inlone`, `ownr`, `close`).
   - *Implementation & Flow:* Looks up `HELP` / `LIST` dictionaries (`pyUltroid/dB/_core.py`) populated by `_after_load()` (`pyUltroid/startup/loader.py:24`); formats command lists with `HNDLR` or triggers `asst` inline bot results.
   - *Assessment:* **Strength** — high discoverability (fuzzy `"Did you mean ...?"` fallback at `_help.py:86-92` + categorized inline pagination).
4. **DevTools `bash` (`plugins/devtools.py`):**
   - *Entry Point / Registration:* `@ultroid_cmd(pattern="bash", fullsudo=True, only_devs=True)` (`devtools.py:65`).
   - *Implementation & Flow:* Parses `-c`/`-r` flags → `await bash(cmd, run_code=1)` (`pyUltroid/fns/helper.py`) → optionally renders via `Carbon`/`Rayso` or uploads text output.
   - *Assessment:* **Security Risk** — arbitrary shell execution gated by `I_DEV` DB key (`only_devs=True`) and `fullsudo`.

---

## 6. Plugin and Handler Architecture

- **Discovery & Loading (`pyUltroid/loader.py`, `startup/loader.py`):** `Loader.load()` scans `plugins/*.py` via `glob`, excludes `EXCLUDE_OFFICIAL`, imports each module via `importlib.import_module()`, catches `ModuleNotFoundError` / `Exception` per file (so one broken plugin logs and is skipped), and invokes `_after_load()` to register help strings into `HELP[self.key]`.
- **Registration (`pyUltroid/_misc/_decorators.py`):** `@ultroid_cmd` registers Telethon `NewMessage` (and `MessageEdited` if `TAKE_EDITS`, plus `asst.add_event_handler` if `DUAL_MODE` or `manager=True`) directly during module import, and populates global `LIST` and `LOADED` dicts (`L333-344`).
- **Weaknesses:** Import-time registration side effects, global shared dicts (`HELP`, `LIST`, `LOADED`), no unload/cleanup lifecycle per plugin, and potential duplicate handlers if a module is re-imported or dynamic handlers (`afk.py`) are added repeatedly.

---

## 7. Command and Filter System

- **Prefixes & Compilation (`_decorators.py:58-66`):** `compile_pattern(data, hndlr)` strips leading `^` or `.` and prepends `\` + `hndlr` (or `^` when `hndlr` is `" "` / `"NO_HNDLR"`). Supports separate `HNDLR`, `DUAL_HNDLR`, and `SUDO_HNDLR`.
- **Filtering:** Uses Telethon `NewMessage(pattern=..., outgoing=..., incoming=..., forwards=False, func=lambda e: not e.via_bot_id, chats=..., blacklist_chats=...)`.
- **Argument Parsing:** Ad-hoc per plugin via `ult.pattern_match.group(...)` or `event.text.split(...)` rather than a unified flag/argument parser.

---

## 8. Permission and Security Model

- **Enforcement (`_decorators.py:96-125`):**
  1. If `not ult.out`: `owner_only` immediately returns; otherwise checks `ult.sender_id in owner_and_sudos()` (`_supporter.py`), `_ignore_eval`, and `fullsudo` (`SUDO_M.fullsudos`).
  2. Chat opt-out: ignores non-admin commands if `"#noub"` appears in `chat.title.lower()` (`L111`).
  3. Scope & Admin: `groups_only` / `admins_only` checks `ult.is_private` and `chat.admin_rights or chat.creator`.
  4. `only_devs`: checks `udB.get_key("I_DEV")`.
- **Assistant Callback Auth (`_assistant.py:69-92`):** `@callback(data=..., from_users=..., admins=..., owner=...)` validates `admin_check(event)`, `from_users`, or `owner_and_sudos()` and answers unauthorized clicks with alerts.
- **Security Hazards:** Runtime `os.system("pip install ...")` in `_database.py`, `ast.literal_eval` on DB strings (`_database.py:89`), and `devtools.py` `bash`/`eval` execution.

---

## 9. UX and Interaction Analysis

- **High-Value UX Patterns:**
  - `.eor` / `.eod` (`_wrappers.py:17-50`): Seamless edit-in-place for outgoing commands, reply fallback for incoming/sudo commands, and auto-delete timer (`eod` defaults to `8s`).
  - Inline Assistant Menus (`_help.py`, `assistant/callbackstuffs.py`): Categorized buttons (`Official`, `Addons`, `VCBot`, `Inline`, `Settings`), fuzzy `"Did you mean ...?"` command suggestions.
  - Crash Log UX (`_decorators.py:181-230`): Automatically sends detailed tracebacks to `LOG_CHANNEL` and edits the command message to a clickable `[An error occurred]` link.
- **UX Weaknesses:** `FloodWaitError` disconnects the entire `ultroid_bot` (`_decorators.py:135-137`), freezing all userbot activity; inconsistent argument syntax across plugins.

---

## 10. Configuration and Localization

- **Configuration:** `.env` / environment variables (`pyUltroid/configs.py`) combined with `UltroidDB` (`Redis` / `MongoDB` / `PostgreSQL` / `localdb.json`) key-value settings (`udB.get_key` / `set_key`).
- **Localization (`strings/__init__.py`):** `24` YAML files in `strings/strings/{lang}.yml`. `get_string(key)` falls back to English and **calls `translate()` at runtime** if a key is missing (`L45-52`), mutating `languages[lang]` in memory.

---

## 11. Runtime and Resource Ownership

| Resource | Creator & Owner | Cleanup & Boundedness |
|---|---|---|
| **Telethon Clients (`ultroid_bot`, `asst`)** | Created at import time in `pyUltroid/__init__.py` | `asst.run()` blocks main thread; `FloodWaitError` disconnects `ultroid_bot`; `AuthKeyDuplicatedError` calls `sys.exit()` |
| **Multi-Client Subprocesses** | `multi_client.py` (`subprocess.Popen`, up to 5) | Waited via `proc.wait()`; no structured supervisor/cancellation |
| **Background Tasks** | `pyUltroid/__main__.py` (`keep_redis_alive()`), `autopilot()`, per-plugin tasks | Fire-and-forget `create_task`; no unified cancellation registry |
| **In-Memory Caches** | `UltroidDB._cache` (`_database.py:54`), `pmpermit.py` (`COUNT_PM`, `LASTMSG`, `WARN_MSGS`, `U_WARNS`), `afk.py` (`old_afk_msg`) | **Unbounded** dicts/lists; no eviction or TTL |
| **Temp Files & Subprocesses** | `devtools.py` (`neo.txt`, `bash`), `ffmpeg`/media plugins | Ad-hoc `os.remove()`; can leak on exceptions |

---

## 12. Dependency and Integration Analysis

- Core `requirements.txt` (`11` entries) pins `telethon>=1.44.0,<1.45` due to unpinned `https://github.com/New-dev0/Telethon-Patch/archive/main.zip`.
- `resources/startup/optional-requirements.txt` (`29` entries) pulls heavy external tools (`opencv-python-headless`, `yt-dlp`, `apscheduler`, `google-api-python-client`, `pypdf2`).
- External integrations: Telegraph, Catbox, Carbon/Rayso, Google Drive, AI APIs (`aiwrapper.py`), `ffmpeg`/`neofetch`.

---

## 13. Testing and Maintainability

- **Tests:** No `tests/` directory or automated unit/integration test suite exists in `TeamUltroid/Ultroid` @ `e3f8493c`.
- **Maintainability:** Low — import-time side effects, monkey-patched Telethon `Message`, global mutable state, mixed versioning (`v0.7` release vs `v0.8` badge vs `2026.04.03` / `2.1.2`), and tight coupling to Telethon internals.

---

## 14. Go Adaptation Candidates

1. **Edit-or-Reply & Auto-Delete UX Helper (`eor` / `eod`)** — Adapt as a method on ORVEX's `*Context` (no monkey-patching of data structs).
2. **Categorized Inline Help + Fuzzy Command Suggestion** — Adapt using static/registered command metadata and callback-authorized assistant bot menus.
3. **Structured YAML/Embedded Localization** — Adapt static locale bundles with compile-time/startup validation (without runtime auto-translation HTTP calls).
4. **Tiered Permission Model (`Owner` / `Sudo` / `FullSudo` / `Admin` / `Scope`)** — Adapt into explicit middleware checks before handler execution.

---

## 15. Adopt / Adapt / Reject / Defer Matrix

| Pattern / Feature | Decision | Problem Solved | Trade-Off / Reason |
|---|---|---|---|
| **Edit-or-Reply (`eor`/`eod`) & Crash-Log Link** | **Adapt** | Clean command UX without chat clutter | Implement on `*orvex.Context`, never via monkey-patching `Message`. |
| **Categorized Help + Fuzzy Match + Inline Menu** | **Adapt** | High command discoverability | Drive from typed command metadata rather than global `HELP`/`LIST` dicts. |
| **24-Locale String Bundles** | **Adapt** | Multi-language userbot output | Keep static locale tables; **Reject** runtime `translate()` fallback. |
| **Tiered Owner/Sudo/Admin/Callback Auth** | **Adapt** | Granular access control | Enforce centrally in runtime middleware. |
| **Import-time `pip install` & `Message` Monkey-Patch** | **Reject** | Zero-config plugin deps | Supply-chain hazard and impossible in compiled Go binaries. |
| **Client-disconnecting `FloodWaitError` handler** | **Reject** | Avoids hitting flood limits | Freezes entire bot; violates R1/R2 per-RPC `FloodWait` boundary. |
| **Unbounded In-Memory Dicts (`_cache`, `COUNT_PM`)** | **Reject** | Fast state lookup | Violates bounded-resource principle; use bounded/TTL caches or DB. |
| **Optional `vcbot` / External AI & Media Suites** | **Defer** | Rich media/call features | Defer to R5/R6 after core runtime and `gotd/td` (R4) evaluation. |

---

## 16. Known Limitations

1. Static source inspection only (no live Telegram execution or `Telethon-Patch` runtime behavior tested).
2. `VCBot` / external `ADDONS` channel plugins fetched dynamically at runtime are outside the pinned repository tree.

---

## 17. Unresolved Questions

1. Exact runtime behavior of `New-dev0/Telethon-Patch` (`main.zip`) patches over `telethon<1.45` (not needed for ORVEX since ORVEX uses Go).
2. Which subset of Ultroid's 84 plugins are actively used vs. legacy/broken due to external API shutdowns (e.g., `remove.bg` issue `#518` noted in R0).

---

## 18. Recommendations

1. **Extract UX, Not Runtime:** Carry forward Ultroid's `.eor`/`.eod`, fuzzy help, inline assistant pagination, and tiered permissions into **D07** and **R5/R6**; discard its Telethon coupling, global state, and runtime `pip` / `git` self-modification.
2. **Proceed to Userge (`D05`) and Cross-Project Feature Inventory (`D07`)** within R3.

---

## 19. Conclusion

Ultroid (`e3f8493c`) provides a rich catalog of userbot UX and feature expectations across `84` plugin files, dual-client inline menus, and 24-language localization, but its implementation relies on import-time side effects, global mutable state, and unsafe error/resource handling that ORVEX must explicitly reject.

---

## 20. Source Evidence Appendix

- `TeamUltroid/Ultroid` @ `e3f8493c1e5e0330b1f45080602d768e8a97b1e7`:
  - `pyUltroid/__init__.py` (`L20–L126`), `pyUltroid/__main__.py` (`L1139–L1236`), `multi_client.py` (`L1–L27`).
  - `pyUltroid/loader.py` (`Loader`, `L18–L77`), `pyUltroid/startup/loader.py` (`_after_load`, `L24–L40`).
  - `pyUltroid/_misc/_decorators.py` (`compile_pattern` `L58–L66`, `ultroid_cmd` `L69–L346`, `FloodWaitError` disconnect `L128–L143`, `AuthKeyDuplicatedError` `sys.exit()` `L163–L176`, crash log `L181–L230`).
  - `pyUltroid/_misc/_assistant.py` (`asst_cmd` `L45–L66`, `callback` `L69–L92`, `in_pattern` `L95–L120`).
  - `pyUltroid/_misc/_wrappers.py` (`eor` `L17–L44`, `eod` `L47–L49`, `setattr(Message, ...)` `L64–L65`).
  - `pyUltroid/startup/_database.py` (runtime `os.system(... pip install ...)` `L19–L47`, `_BaseDatabase` `L52–L90`).
  - `strings/__init__.py` (`load` `L20–L35`, `get_string` `L38–L63`), `strings/strings/*.yml` (24 files).
  - `plugins/_help.py` (`_help` `L39–L100`), `plugins/afk.py` (`set_afk` `L38–L90`), `plugins/pmpermit.py` (`COUNT_PM`..`U_WARNS` `L70–L90`), `plugins/devtools.py` (`sysinfo` `L43–L62`, `bash` `L65–L90`), `assistant/callbackstuffs.py` (`_buttons` `L51–L90`).
