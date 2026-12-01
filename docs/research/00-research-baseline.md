# R0 Research Report — Research Baseline and Repository Inventory

**Project:** ORVEX  
**Deliverable ID:** D01 (incorporating R0 Deliverables: *Research Baseline*, *Reference Inventory*, *Source Reliability Assessment*, *License and Dependency Report*)  
**Workstream:** R0 — Research Baseline and Repository Inventory  
**Master Specification:** [`research.md`](../../research.md)  
**Inspection Timestamp:** `2026-12-01T01:54:02Z` (`2026-12-01T08:54:02+07:00`)  
**Status:** Complete (Pending Project Owner Review)

---

## 1. Executive Summary

Workstream R0 establishes the reproducible research baseline, repository inventory, source reliability assessment, and initial license/dependency audit for **ORVEX** prior to protocol and architecture investigations (R1–R6).

### Key Verified Findings (Facts)

1. **Active vs. Unmaintained Protocol Baselines:**
   - **`gotd/td`** (Go) and **`kurigram-org/kurigram`** (Python) are substantively and actively maintained, both targeting Telegram API **Layer 234** as of late November 2026 (`2026-11-30` and `2026-11-29` respectively).
   - **`pyrogram/pyrogram`** is officially **archived** (`archived: true` on GitHub), pinned at tag `v2.0.106` (`2023-04-30`) and Telegram API **Layer 158** (76 layers behind `gotd/td` and `kurigram`).
   - **`UsergeTeam/Userge`** is dormant: its last release (`v1.0.0`) was on `2022-03-05`, its last dependency/code change (`dd651fdf`, pinning `pyrogram==2.0.58`) was on `2022-12-05`, and its latest commit (`ffdd4cc5`, adding `tea.yaml`) was on `2024-02-22`.
   - **`TeamUltroid/Ultroid`** has recent commits in 2026 (`e3f8493c` on `2026-11-29`), **but** exhibits weak release and engineering discipline: no GitHub releases since `v0.7` (`2022-08-31`), conflicting internal version strings (`Ultroid-v0.8` badge in `README.md`, `__version__ = "2026.04.03"` and `ultroid_version = "2.1.2"` in `pyUltroid/version.py`), an unpinned external zip dependency (`https://github.com/New-dev0/Telethon-Patch/archive/main.zip`), a capped Telethon dependency (`telethon>=1.44.0,<1.45`), and no top-level test suite.
2. **Official Telegram Documentation Baseline:**
   - All seven primary Telegram documentation URLs listed in `research.md` Section 4 returned `HTTP 200` during inspection on `2026-12-01`.
   - Observed discrepancy: `https://core.telegram.org/schema` currently advertises **Layer 225**, whereas `kurigram` (`compiler/api/source/main_api.tl`) and `gotd/td` (`_schema/telegram.tl`) are already on **Layer 234**.
3. **Documentation URL Drift Observed:**
   - `https://docs.kurigram.org/` (listed in `research.md`) returned `HTTP 403 Forbidden`; Kurigram migrated its documentation domain on `2026-11-29` (commit `d34d1290`) to `https://kurigram.dev/` and `https://docs.kurigram.dev/` (both `HTTP 200`).
   - `https://ultroid.org/`, `https://userge.tech/`, and `https://docs.gotd.dev/` failed DNS resolution (`Name or service not known`), while `https://theuserge.github.io/` and `https://pkg.go.dev/github.com/gotd/td` and `https://ref.gotd.dev/pkg/github.com/gotd/td/tg.html` returned `HTTP 200`. `https://gotd.dev/` returned `HTTP 200` but rendered a Docusaurus `baseUrl` client-side loading warning.
4. **Licensing Landscape:**
   - `gotd/td` is licensed under **MIT**, and all 42 direct module entries in `gotd/go.mod` (`29` `github.com/` module paths spanning `28` GitHub repositories because `gotd/log` contributes two module paths, plus `13` non-GitHub module paths; `29 + 13 = 42`) use verified permissive licenses (`MIT`, `BSD-2-Clause`, `BSD-3-Clause`, `Apache-2.0`, `ISC`).
   - `kurigram` and `pyrogram` are licensed under **LGPL-3.0-or-later**; `Userge` is **GPL-3.0**; `Ultroid` is **AGPL-3.0**. ORVEX must not copy source code from these copyleft Python repositories if ORVEX intends to keep permissive or independent licensing.

### Architecture Neutrality Statement

Consistent with `research.md` Section 7 and Section 4.3 of the execution instructions, **no final transport or architectural selection (including whether to adopt `gotd/td`) is made in R0**. R0 only establishes the verified baseline for subsequent workstreams R1–R6.

---

## 2. Research Scope

### Included in R0

Per [`research.md`](../../research.md) Section 5 (`R0 — Research Baseline and Repository Inventory`):

- Verification of official repositories, ownership, URLs, default branches, latest releases/tags, and exact commit SHAs for:
  1. Kurigram (`kurigram-org/kurigram`)
  2. Pyrogram (`pyrogram/pyrogram`)
  3. Ultroid (`TeamUltroid/Ultroid`)
  4. Userge (`UsergeTeam/Userge`)
  5. `gotd/td` (`gotd/td`)
- Verification of official Telegram documentation endpoints (`core.telegram.org/*`).
- Evidence-based maintenance status evaluation (distinguishing commit activity from substantive maintenance quality).
- License and dependency inspection for all five reference projects.
- Repository directory structure and source code entry-point mapping.
- Source reliability assessment and identification of limitations/gaps.

### Explicitly Excluded from R0

- Deep protocol analysis of MTProto, update recovery, peers, or RPC error handling (deferred to **R1**).
- Detailed API, filter, handler, and method comparisons between Kurigram and Pyrogram (deferred to **R2**).
- Detailed feature/UX/plugin analysis of Ultroid and Userge (deferred to **R3**).
- Deep technical assessment of `gotd/td` internals, concurrency, and transport boundaries (deferred to **R4**).
- Cross-reference synthesis and ORVEX architecture proposals (deferred to **R5** and **R6**).
- Any production code, prototype code, Go module initialization, or dependency installation in `/home/dhimas/any/orvex`.

---

## 3. Baseline and Sources (Deliverable: Research Baseline)

### 3.1 Environment and Verification Baseline

| Item | Verified Value |
|---|---|
| Inspection Date/Time (UTC) | `2026-12-01T01:54:02Z` |
| Inspection Date/Time (Local) | `2026-12-01T08:54:02+07:00` |
| Workspace Path | `/home/dhimas/any/orvex` |
| Workspace Git HEAD | `ba94a89` (`main` branch, clean except untracked `research.md` and new `docs/research/`) |
| Local Go Toolchain | `go version go1.27.4-X:nodwarf5 linux/amd64` |
| Local Python Runtime | `Python 3.14.10` |
| Verification Methods | GitHub REST API via authenticated `gh api`, shallow clones (`git clone --depth 1`) in conversation scratch directory, HTTP GET checks via Python `urllib`, PyPI JSON API (`https://pypi.org/pypi/<pkg>/json`), `pkg.go.dev` license headers |

> **Note on CI Rule:** Per `research.md` Section 8 Rule 12, GitHub Actions/CI logs and workflow runs were not polled or investigated.

### 3.2 Reproducible Reference Repository Baseline

| Project | Official Repository | Owner (Type) | Default Branch | Baseline Commit SHA | Baseline Commit Date (UTC) | Latest Release / Tag | Telegram API Layer |
|---|---|---|---|---|---|---|---|
| **Kurigram** | `https://github.com/kurigram-org/kurigram` | `kurigram-org` (Organization) | `main` | `d34d12903438b560d48327ae7ae59f324f102d88` | `2026-11-29T21:55:04Z` | Release `v2.2.28` (`2026-11-27T21:11:54Z`, SHA `b44c9ba7cf5c44fa666921ea7b365c047ee1b92e`) | **Layer 234** (`compiler/api/source/main_api.tl`) |
| **Pyrogram** | `https://github.com/pyrogram/pyrogram` | `pyrogram` (Organization) | `master` | `30de1e21e3e8b5949971ba0bba56bb818ba43b71` | `2024-12-23T20:20:42Z` | Tag `v2.0.106` (`2023-04-30T18:24:00Z`, SHA `efac17198b5fcaec1c2628c4bba0c288a4d617d4`; no GitHub Releases) | **Layer 158** (`compiler/api/source/main_api.tl`) |
| **Ultroid** | `https://github.com/TeamUltroid/Ultroid` | `TeamUltroid` (Organization) | `main` | `e3f8493c1e5e0330b1f45080602d768e8a97b1e7` | `2026-11-29T16:34:04Z` | Release `v0.7` (`2022-08-31T05:59:41Z`, SHA `f8d9429e7ee03554e8f8f9dc641c159b1746b868`) | Delegated to `telethon>=1.44.0,<1.45` + `Telethon-Patch` *(exact layer not inspected in Telethon wheel during R0)* |
| **Userge** | `https://github.com/UsergeTeam/Userge` | `UsergeTeam` (Organization) | `alpha` | `ffdd4cc5c9d91e8f2f2fdec310ac2c4058da4c16` | `2024-02-22T14:33:37Z` | Release `v1.0.0` (`2022-03-05T18:02:23Z`, SHA `118b3247317029f994fcee9d0e48012200b2b5b6`) | Delegated to `pyrogram==2.0.58` *(predates Pyrogram `v2.0.106` Layer 158)* |
| **gotd/td** | `https://github.com/gotd/td` | `gotd` (Organization) | `main` | `0cf3869d40b1c085750c12d470c14c80eb664cb3` | `2026-11-30T22:29:20Z` | Stable `v0.166.1` (`2026-11-15T18:04:44Z`, SHA `a45380bcabc7d60a05077ae7a960722fb294233f`); Pre-release `v0.167.0-alpha.0` (`2026-11-16T13:27:19Z`, SHA `7aa10c91d64d8246a81ee3d6d0a96d85f8f7718a`) | **Layer 234** (`_schema/telegram.tl`) |

---

## 4. Technical Findings

### 4.1 Workspace Pre-Existing State (Facts)

Before R0 began, `/home/dhimas/any/orvex` contained only:
- `.git/` (origin remote, initial commit `ba94a89`)
- `README.md` (1 line: `# orvex`)
- `research.md` (819 lines, untracked master research specification)

No Go module (`go.mod`), source directory, or `docs/` directory existed.

### 4.2 Reference Inventory (Deliverable: Reference Inventory)

#### A. Reference Repositories

1. **Kurigram (`kurigram-org/kurigram`)**
   - **Role in ORVEX Research:** Primary modern Python MTProto client API reference (R2).
   - **Status Flags:** `fork: false` (GitHub repository metadata; codebase is an active continuation/fork of `pyrogram/pyrogram`), `archived: false`, `stars: 861`, `forks: 234`.
   - **Declared Version:** `__version__ = "2.2.28"` (`pyrogram/__init__.py`).
   - **Documentation:** `https://kurigram.dev/` (HTTP 200), `https://docs.kurigram.dev/` (HTTP 200). Legacy `https://docs.kurigram.org/` returned `HTTP 403`.
   - **Relevance:** R2 (client lifecycle, handlers, filters, entity/peer resolution, `min` peer resolution fixes, file streaming, `BadMsgNotification` handling, Layer 234 schema mapping).

2. **Pyrogram (`pyrogram/pyrogram`)**
   - **Role in ORVEX Research:** Historical origin reference for public client API design and decorator/filter idioms (R2).
   - **Status Flags:** `archived: true`, `stars: 4,616`, `forks: 1,369`.
   - **Declared Version:** `__version__ = "2.0.106"` (`pyrogram/__init__.py`).
   - **Documentation:** `https://docs.pyrogram.org/` (HTTP 200; `https://pyrogram.org/` redirects to `https://docs.pyrogram.org/`).
   - **Relevance:** R2 baseline comparison against Kurigram to distinguish legacy patterns from modern Telegram API adaptations.

3. **Ultroid (`TeamUltroid/Ultroid`)**
   - **Role in ORVEX Research:** Primary reference for userbot UX, plugin catalog, assistant bot integration, localization, and settings (R3).
   - **Status Flags:** `archived: false`, `stars: 2,986`, `forks: 8,008`.
   - **Declared Version:** Conflicting metadata — `README.md` badge shows `Ultroid-v0.8`, `pyUltroid/version.py` defines `__version__ = "2026.04.03"` and `ultroid_version = "2.1.2"`, latest GitHub Release is `v0.7`.
   - **Documentation:** `https://ultroid.org/` failed DNS resolution. Documentation resides in `README.md`, `strings/strings/*.yml` (24 localization files), and plugin docstrings.
   - **Relevance:** R3 (plugin loading, `ultroid_cmd`, help/menu system, assistant dual-mode, multi-client launcher `multi_client.py`, localization).

4. **Userge (`UsergeTeam/Userge`)**
   - **Role in ORVEX Research:** Secondary reference for plugin structure, decorator ergonomics, and core userbot utilities (R3).
   - **Status Flags:** `archived: false`, `stars: 670`, `forks: 1,943`, default branch `alpha`.
   - **Declared Version:** Latest GitHub Release `v1.0.0` (`2022-03-05`); `min_loader.txt` specifies `5.0`.
   - **Documentation:** `https://theuserge.github.io/` (HTTP 200); GitHub homepage `https://userge.tech/` failed DNS resolution. Companion external plugins/loader referenced in `README.md` (`UsergeTeam/Userge-Plugins`).
   - **Relevance:** R3 (builtin plugin isolation vs external plugins, `RawClient`/`Userge`/`UsergeBot` abstraction, command conflict handling, PM permit/AFK/sudo/executor UX).

5. **gotd/td (`gotd/td`)**
   - **Role in ORVEX Research:** Primary candidate foundation for Go MTProto transport, auth, updates, peers, and file transfer (R4; evaluation pending R4).
   - **Status Flags:** `archived: false`, `stars: 2,396`, `forks: 228`.
   - **Documentation:** `https://pkg.go.dev/github.com/gotd/td` (HTTP 200), `https://ref.gotd.dev/pkg/github.com/gotd/td/tg.html` (HTTP 200), in-repo `ARCHITECTURE.md`, `ROADMAP.md`, `ISSUES.md`, `docs/update-latency.md`, `examples/`. Note: `https://gotd.dev/` returned `HTTP 200` with a Docusaurus `baseUrl` misconfiguration banner, and `https://docs.gotd.dev/` failed DNS.
   - **Relevance:** R4 (layered Go MTProto client, `telegram.Client`, `tg.Client`, `telegram/updates`, `telegram/peers`, `telegram/auth`, `telegram/uploader`, `telegram/downloader`, `pool`, `mtproto`).

#### B. Official Telegram Documentation Inventory

All 7 URLs in `research.md` Section 4 were verified accessible (`HTTP 200`) on `2026-12-01`:

| Reference URL | Verified Page Title | Major Documented Sections Observed | Relevance |
|---|---|---|---|
| `https://core.telegram.org/api` | `Telegram APIs` | Bot API, TDLib, Gateway API, Telegram API, Getting started, Security, Optimization, API methods, Managed bots, Peer database | R1, R2, R4 |
| `https://core.telegram.org/mtproto` | `MTProto Mobile Protocol` | General Description, Brief Component Summary, MTProto transport, Transport, Recap | R1, R4 |
| `https://core.telegram.org/schema` | `Schema` | TL schema reference (**observed at `Layer 225`** on webpage) | R1, R4 |
| `https://core.telegram.org/api/updates` | `Working with Updates` | Subscribing to Updates, Event sequences (`pts`/`qts`/`seq`), Fetching state, Recovering gaps, Channel/supergroup updates, PUSH Notifications | R1, R4, R6 |
| `https://core.telegram.org/api/errors` | `Error handling` | `303 SEE_OTHER`, `400 BAD_REQUEST`, `401 UNAUTHORIZED`, `403 FORBIDDEN`, `404 NOT_FOUND`, `406 NOT_ACCEPTABLE`, `420 FLOOD`, `500 INTERNAL`, Other Error Codes | R1, R2, R4, R6 |
| `https://core.telegram.org/api/files` | `Uploading and Downloading Files` | Uploading files, Uploading profile/chat pictures, Downloading files, Downloading webfiles, General Considerations | R1, R2, R4 |
| `https://core.telegram.org/api/auth` | `User Authorization` | Sending verification code, Email verification, Sign in/up, 2FA, Confirming login, Invalidating login codes, Test Accounts, Frozen accounts | R1, R4, R6 |

### 4.3 Source Reliability Assessment (Deliverable: Source Reliability Assessment)

Following the R0 rule to **separate repository commit counts from substantive maintenance quality**:

| Source | Activity Metrics (Verified) | Substantive Maintenance Evidence | Reliability Rating & Permitted Use |
|---|---|---|---|
| **Official Telegram Docs** (`core.telegram.org`) | All 7 pages live (`HTTP 200`); `schema` page shows `Layer 225`. | Authoritative protocol specification, though `core.telegram.org/schema` web page lags behind Layer 234 schemas used in live clients. | **High (Primary Specification)** for MTProto semantics, update gap rules, auth, and error semantics; cross-check latest TL constructors against Layer 234 schemas in `gotd/td` and `kurigram`. |
| **gotd/td** | `0cf3869d` (`2026-11-30`), `v0.166.1` (`2026-11-15`), `v0.167.0-alpha.0` (`2026-11-16`); `6` open / `298` closed issues; `4` open / `1,295` merged PRs. | **High-quality active maintenance.** Maintainer (`Aleksandr Razumov` / `ernado`) actively ships protocol fixes (`keep a connection that receives data alive on a late pong`), benchmarking (`cmd/idlebench`), Layer 234 schema updates, and maintains systematic issue triage in `ISSUES.md` (updated `2026-06-11`) plus `ROADMAP.md`. Note: `ROADMAP.md` explicitly states "mostly feature-complete... Bug fixes if capacity allows without any SLA." | **High** for Go MTProto implementation evidence and Layer 234 TL coverage. In-repo `ARCHITECTURE.md` and Go source are more reliable than `gotd.dev` (broken Docusaurus `baseUrl`). |
| **Kurigram** | `d34d1290` (`2026-11-29`), `v2.2.28` (`2026-11-27`); `7` open / `111` closed issues; `31` open / `299` merged PRs. | **High-quality active maintenance.** Two active maintainers (`KurimuzonAkuma`, `Danipulok`) resolve edge-case MTProto bugs (`BadMsgNotification` resend, `"min"` peer resolution in #478, `download_media()` 0 B fix #62), maintain Layer 234, run `ruff`/`ty`/`pytest` test suites (`tests/unit`, `tests/guards`, `tests/integrations`). | **High** for modern Pyrogram-family client API patterns and Telegram Layer 234 behavior. Use `docs.kurigram.dev`, not `docs.kurigram.org` (403). |
| **Ultroid** | `e3f8493c` (`2026-11-29`); `1` open / `54` closed issues; `13` open / `169` merged PRs; last GitHub Release `v0.7` (`2022-08-31`). | **Sporadic community-patched activity; low engineering reliability.** Recent 2025–2026 commits are mostly plugin additions (AI providers, stories, forward filters), copyright year bumps, and workarounds (Python 3.14 `asyncio.new_event_loop()` patch). Lacks GitHub releases since 2022, has mismatched version metadata, lacks a `tests/` suite, pins `telethon>=1.44.0,<1.45` due to a broken/unpinned zip dependency (`Telethon-Patch` `main.zip`, last pushed `2024-06-13`), and has an open PR (`#517`) proposing a Rust port plan. `ultroid.org` DNS is dead. | **Medium for UX / Feature Ideas (R3 only); Low for Architecture/Reliability.** Do not treat Ultroid's startup, dependency model, or Telethon patching as a reliable architectural pattern. |
| **Pyrogram** | Last push `2024-12-23` (README/metadata only); last code tag `v2.0.106` (`2023-04-30`); `archived: true`; `0` open issues; `58` open PRs. | **Archived / Unmaintained.** Frozen at Layer 158 (2023). | **Low for current Telegram API behavior; High as historical origin reference (R2).** Never cite Pyrogram alone as proof of current Telegram API compatibility. |
| **Userge** | Last commit `2024-02-22` (`tea.yaml`); last code/dep commit `2022-12-05`; last release `v1.0.0` (`2022-03-05`); `9` open / `114` closed issues; `4` open / `248` merged PRs (open PRs unmerged from 2023–2025). | **Unmaintained / Dormant.** Frozen on `pyrogram==2.0.58`. `userge.tech` DNS is dead, though `theuserge.github.io` remains live. | **Medium for UX / Plugin Architecture Patterns (R3 only); Low for Protocol/Runtime.** Valuable for understanding plugin organization and core userbot conventions, not modern MTProto execution. |

### 4.4 License and Dependency Report (Deliverable: License and Dependency Report)

#### A. Repository Licenses

| Project | Verified License (`SPDX` / File) | Copyright Holder(s) Observed | ORVEX Compatibility & Legal Interpretation |
|---|---|---|---|
| **Kurigram** | `LGPL-3.0-or-later` (`pyproject.toml`, `COPYING`, `COPYING.lesser`, `NOTICE`) | Dan (`2017-present`), KurimuzonAkuma (`2024-present`) | Copyleft (weak/library). Study of concepts is unrestricted; copying code into ORVEX triggers LGPL-3.0 obligations (for Go static binaries, LGPL-3.0 combined-work relinking rules apply if linked/copied). |
| **Pyrogram** | `LGPL-3.0-or-later` (`COPYING`, `COPYING.lesser`, `NOTICE`, `setup.py` `LGPLv3`) | Dan (`2017-present`) | Same LGPL-3.0 implications as Kurigram. |
| **Ultroid** | `AGPL-3.0` (`LICENSE`) | TeamUltroid (`2021-2026`) | Strong network copyleft. Any derived code requires AGPL-3.0 licensing. Use strictly as behavioral/UX study reference; **do not copy code**. |
| **Userge** | `GPL-3.0` (`LICENSE`) | UsergeTeam (`2020-2022`) | Strong copyleft. Any derived code requires GPL-3.0 licensing. Use strictly as behavioral/UX study reference; **do not copy code**. |
| **gotd/td** | `MIT` (`LICENSE`) | Aleksandr Razumov (`2020`) | Permissive. Allows direct library dependency and static binary compilation in Go under MIT terms (preserve copyright & license notice). |

#### B. Core and Notable Dependencies by Project

1. **Kurigram (`pyproject.toml`)**
   - **Build:** `hatchling>=1.26.3` with custom build hook `hatch_build.py` running `compiler.api.compiler` and `compiler.errors.compiler` at build time.
   - **Python:** `>=3.10`.
   - **Runtime dependencies (2):** `pyaes>=1.2.0` (`MIT`), `python-socks[asyncio]>=2.4.0` (`Apache-2.0`).
   - **Optional extras:** `fast` (`kuricrypt>=0.1.0` [`LGPLv3`], `uvloop>=0.21.0` on Linux/macOS), `qrcode` (`qrcode>=5.2.2`).
   - **Dev/Test/Docs groups:** `ruff>=0.16.3`, `ty>=0.0.78`, `pytest>=8.3.5`, `pytest-asyncio>=0.24.0`, `Sphinx>=7.4.7`.

2. **Pyrogram (`setup.py`, `requirements.txt`)**
   - **Build:** `setuptools` running `compiler.api` and `compiler.errors` in `setup.py`.
   - **Python:** `~=3.7`.
   - **Runtime dependencies (2):** `pyaes==1.6.1` (`MIT`), `pysocks==1.7.1` (`BSD`). (Optional speedup `tgcrypto==1.2.5` [`LGPLv3+`] documented separately, not in `requirements.txt`).

3. **Ultroid (`requirements.txt`, `resources/startup/optional-requirements.txt`)**
   - **Core `requirements.txt` (11 entries):**
     - `telethon>=1.44.0,<1.45` (`MIT` on PyPI)
     - `https://github.com/New-dev0/Telethon-Patch/archive/main.zip` (`GPL-3.0` on GitHub, unpinned `main` branch, last pushed `2024-06-13`)
     - `gitpython>=3.1.52`, `python-decouple>=3.8`, `python-dotenv>=1.2.2`, `telegraph>=2.2.0`, `enhancer>=0.3.4`, `requests>=2.34.2`, `aiohttp>=3.14.1`, `catbox-uploader>=2.9`, `cloudscraper>=1.2.71`.
   - **Optional local deploy (`optional-requirements.txt`):** 29 entries including `apscheduler`, `bs4`, `google-api-python-client`, `opencv-python-headless`, `pillow`, `psutil`, `pypdf2`, `tgcrypto`, `yt-dlp`, plus commit-pinned git URLs for `instagrapi` and `img2html`.
   - **Dependency Risk:** Relying on a `GPL-3.0` unpinned zip (`Telethon-Patch`) alongside `AGPL-3.0` core and `telethon` `<1.45` upper bound introduces supply-chain drift and upgrade lock-in.

4. **Userge (`requirements.txt`, `min_loader.txt`)**
   - **Core `requirements.txt` (5 entries):** `dnspython`, `heroku3`, `motor` (`Apache-2.0`), `pyrogram==2.0.58` (`LGPLv3`), `tgcrypto` (`LGPLv3+`).
   - **External Loader Requirement:** `min_loader.txt` specifies `5.0` (Userge expects an external loader/plugin repository to run full deployments).

5. **gotd/td (`go.mod`, `_tools/go.mod`, `examples/go.mod`)**
   - **Go Version:** `go 1.26.0` (`gotd/td/go.mod`).
   - **Direct Dependencies (42 direct module entries: 29 `github.com/` module paths across 28 GitHub repositories — `gotd/log` provides both `gotd/log` and `gotd/log/logzap` — plus 13 non-GitHub module paths; all verified permissive):**
     - *Core MTProto / TL / Crypto / Binary:* `github.com/gotd/tl` (`v0.4.0`, `MIT`), `github.com/gotd/ige` (`v0.3.0`, `MIT`), `github.com/gotd/getdoc` (`v0.54.0`, `MIT`), `github.com/go-faster/errors` (`v0.8.0`, `BSD-3-Clause`), `github.com/go-faster/jx` (`v1.2.0`, `MIT`), `github.com/go-faster/xor` (`v1.0.0`, `BSD-3-Clause`), `github.com/klauspost/compress` (`v1.19.2`, `BSD-3-Clause`), `github.com/awnumar/memguard` (`v0.23.0`, `Apache-2.0`), `golang.org/x/crypto` (`v0.54.0`, `BSD-3-Clause`).
     - *Transport / Concurrency / Time:* `github.com/coder/websocket` (`v1.8.15`, `ISC`), `nhooyr.io/websocket` (`v1.8.17`, `ISC`), `github.com/refraction-networking/utls` (`v1.8.2`, `BSD-3-Clause`), `github.com/cenkalti/backoff/v4` (`v4.3.0`, `MIT`), `github.com/beevik/ntp` (`v1.5.0`, `BSD-2-Clause`), `golang.org/x/net` (`v0.57.0`, `BSD-3-Clause`), `golang.org/x/sync` (`v0.22.0`, `BSD-3-Clause`).
     - *Observability / Logging:* `go.opentelemetry.io/otel` + subpackages (`v1.47.0`, `Apache-2.0`), `go.uber.org/zap` (`v1.28.0`, `MIT`), `go.uber.org/multierr` (`v1.11.0`, `MIT`), `github.com/gotd/log` + `logzap` (`v0.1.0`/`v0.1.1`, `Apache-2.0`).
     - *WebRTC / Calls (`telegram/calls`):* `github.com/pion/webrtc/v4` (`v4.2.18`, `MIT`) and `pion/ice/v4`, `pion/interceptor`, `pion/logging`, `pion/rtcp`, `pion/rtp`, `pion/transport/v4` (all `MIT`).
     - *Codegen / Utilities / Testing:* `github.com/gotd/neo` (`v0.1.5`, `BSD-3-Clause`), `github.com/ogen-go/ogen` (`v1.23.0`, `Apache-2.0`), `github.com/google/uuid` (`v1.6.0`, `BSD-3-Clause`), `github.com/go-openapi/inflect` (`v1.0.0`, `Apache-2.0`), `github.com/k0kubun/pp/v3` (`v3.5.2`, `MIT`), `github.com/rogpeppe/go-internal` (`v1.16.0`, `BSD-3-Clause`), `github.com/stretchr/testify` (`v1.12.1`, `MIT`), `github.com/yuin/goldmark` (`v1.8.5`, `MIT`), `golang.org/x/tools` (`v0.48.0`, `BSD-3-Clause`), `gopkg.in/yaml.v3` (`v3.0.1`, `Apache-2.0`/`MIT`), `rsc.io/qr` (`v0.2.0`, `BSD-3-Clause`).
   - **Note:** `gotd/td` also contains separate Go modules in `_tools/go.mod` and `examples/go.mod` that are isolated from the library module dependency graph. (Full transitive dependency verification for ORVEX's selected Go stack remains part of D11 in R6).

---

## 5. Source Code Evidence (Structure & Entry Points)

### 5.1 Kurigram (`kurigram-org/kurigram` @ `d34d1290`)

- **Top-level layout:** `compiler/` (`api/`, `docs/`, `errors/`), `pyrogram/` (`connection/`, `crypto/`, `enums/`, `errors/`, `handlers/`, `methods/`, `parser/`, `raw/`, `session/`, `storage/`, `types/`, `utils/`), `tests/` (`guards/`, `integrations/`, `unit/`), `hatch_build.py`, `pyproject.toml`, `uv.lock`.
- **Entry points:**
  - Package export: `pyrogram/__init__.py` (exports `Client`, `compose`, `idle`, `enums`, `filters`, `handlers`, `raw`, `types`, `StopPropagation`, `ContinuePropagation`, `StopTransmission`).
  - Client class: `pyrogram/client.py` (`Client`, 1,802 lines; note `pyrogram/raw/` types are generated at wheel/install build time by `hatch_build.py` via `compiler/api/compiler.py`).

### 5.2 Pyrogram (`pyrogram/pyrogram` @ `30de1e21`)

- **Top-level layout:** `compiler/` (`api/`, `docs/`, `errors/`), `pyrogram/` (`connection/`, `crypto/`, `enums/`, `errors/`, `handlers/`, `methods/`, `parser/`, `raw/`, `session/`, `storage/`, `types/`), `tests/` (`filters/`, `parser/`), `setup.py`, `requirements.txt`.
- **Entry points:**
  - Package export: `pyrogram/__init__.py` (also instantiates module-level `crypto_executor = ThreadPoolExecutor(1, thread_name_prefix="CryptoWorker")`).
  - Client class: `pyrogram/client.py` (`Client`, 1,048 lines; raw API compiled during `setup.py bdist_wheel`/`install`/`develop`).

### 5.3 Ultroid (`TeamUltroid/Ultroid` @ `e3f8493c`)

- **Top-level layout:** `pyUltroid/` (`_misc/`, `dB/`, `fns/`, `startup/`), `plugins/` (84 plugin files), `assistant/` (`manager/`), `strings/strings/` (24 YAML locale files), `resources/` (`extras/`, `fonts/`, `session/`, `startup/`), `startup` (bash launcher), `multi_client.py`, `Dockerfile`, `app.json`.
- **Entry points:**
  - Shell launcher: `startup` (`python3 multi_client.py` if `$SESSION1` is set, else `python3 -m pyUltroid`).
  - Package bootstrap: `pyUltroid/__init__.py` (detects `run_as_module`, forces `asyncio.set_event_loop(asyncio.new_event_loop())` for Python 3.14 compatibility, initializes `UltroidDB`, builds `ultroid_bot` and `asst` `UltroidClient` instances, initializes `vcClient`, sets command handlers `HNDLR`/`DUAL_HNDLR`/`SUDO_HNDLR`).
  - Main execution: `pyUltroid/__main__.py` (`main()` runs startup hooks, optional auto-update via `git` + `os.execl`, `load_other_plugins`, channel plugins, `asst.run()`).
  - Client wrapper: `pyUltroid/startup/BaseClient.py` (`UltroidClient` subclassing `telethonpatch.TelegramClient`).

### 5.4 Userge (`UsergeTeam/Userge` @ `ffdd4cc5`)

- **Top-level layout:** `userge/` (`core/`, `plugins/builtin/`, `utils/`, `config.py`, `logger.py`, `main.py`, `sys_tools.py`, `versions.py`), `resources/`, `min_loader.txt`, `requirements.txt`.
- **Entry points:**
  - Package initialization: `userge/__init__.py` (instantiates singleton `userge = Userge()`).
  - Client runtime: `userge/core/client.py` (`_AbstractUserge`, `UsergeBot`, `Userge` with `begin(self, coro=None)` managing `asyncio` event loop, signal handlers `SIGABRT`/`SIGTERM`/`SIGINT`, dual/bot/user modes, and plugin loading; also monkey-patches Pyrogram `RawMethods` and `types` via `_un_wrap()` for cross-thread coroutine execution).
  - Transport wrapper: `userge/core/ext/raw_client.py` (`RawClient(Client)`).
  - Built-in plugins (`userge/plugins/builtin/`): `executor`, `help`, `loader`, `manage`, `sudo`, `system`, `tools`. (Note: `userge/__main__.py` is not present in this repository; `Userge` expects an external loader per `min_loader.txt` or `userge.begin()` invocation).

### 5.5 gotd/td (`gotd/td` @ `0cf3869d`)

- **Top-level layout:**
  - Core protocol & transport: `bin/`, `proto/`, `transport/`, `mtproto/`, `crypto/`, `exchange/`, `rpc/`, `pool/`, `mtproxy/`, `wsutil/`.
  - Generated Telegram schema: `_schema/` (`telegram.tl`, `mt.tl`, `tdlib.tl`, `tdesktop.tl`, `encrypted.tl`, `legacy.tl`, `trace.tl`), `tg/` (3,192 files), `gen/`, `cmd/gotdgen/`.
  - High-level client & helpers: `telegram/` (`client.go`, `lifecycle.go`, `middleware.go`, `metrics.go`, `auth/`, `bot/`, `user/`, `dcs/`, `updates/`, `peers/`, `message/`, `uploader/`, `downloader/`, `query/`, `calls/`, `takeout/`, `thumbnail/`), `session/` (`tdesktop/`), `fileid/`, `tgerr/`.
  - Testing, diagnostics & tools: `tgtest/`, `tgmock/`, `testutil/`, `wiretrace/`, `oteltg/`, `tdsync/`, `clock/`, `cmd/` (`idlebench`, `wiretrace`, `mtprint`, etc.), `examples/` (26 example dirs including `userbot/` and `userbot-echo/`).
- **Entry points:**
  - High-level client: `telegram/client.go` (`telegram.NewClient`, `Client.Run(ctx, f)`), `telegram/lifecycle.go` (`Start`/`Close`/`Wait`/`Shutdown`), and `tg.Client` (`client.API()`).
  - One-call bootstraps: `telegram/user` and `telegram/bot` (`ARCHITECTURE.md` lines 1630–1633).

---

## 6. Architecture Analysis (R0 Baseline Observations)

*Interpretation based strictly on R0 inventory (architectural decisions remain deferred to R5/R6):*

1. **Clear Split of Reference Utility:**
   - **Protocol & Go Transport Foundation (`gotd/td`):** Provides a layered, MIT-licensed pure-Go MTProto 2.0 stack at Layer 234 with explicit separation between wire transport, `mtproto` connection, `pool.DC`, `tg.Client`, and high-level `telegram.Client` helpers.
   - **Modern Client API Idioms (`kurigram` vs `pyrogram`):** Both share a similar high-level `Client`/handler/filter surface, but `kurigram` has evolved significantly (`pyrogram/client.py` grew from 1,048 lines to 1,802 lines; `enums/` grew from 16 to 46 files; `handlers/` grew from 14 to 34 files; schema advanced from Layer 158 to Layer 234).
   - **Userbot UX & Anti-Patterns (`Ultroid` vs `Userge`):** Both demonstrate what users expect from a full-featured userbot (command prefixes, dynamic help, sudo/permissions, dual user+assistant bot mode, builtin vs external plugins), **and** illustrate architectural hazards to avoid in ORVEX (import-time side effects and global singletons in `pyUltroid/__init__.py` and `userge/__init__.py`, monkey-patching client methods in `userge/core/client.py`, auto-`os.execl` self-updating, and unpinned upstream monkey-patches like `Telethon-Patch`).
2. **Schema Version Alignment:** Both active codebases (`gotd/td` and `kurigram`) are synchronized at **Layer 234**, providing a consistent baseline for R1–R4 cross-checking even where `core.telegram.org/schema` web docs lag at Layer 225.

---

## 7. Performance and Resource Considerations

*R0 Scope Note:* Performance benchmarking and memory profiling are outside R0 scope and are deferred to **R4** (`gotd/td` concurrency/overhead) and **R6** (D12 *Resource and Performance Strategy*).

**R0 factual observations relevant to later performance analysis:**
- `gotd/td` explicitly includes a dedicated Linux idle-overhead benchmark (`cmd/idlebench`, added `2026-11-29`, commit `faf60338`) and OpenTelemetry client metrics (`telegram/metrics.go`), which will be inspected in R4.
- `Ultroid` launches separate OS Python processes per extra client (`multi_client.py` via `subprocess.Popen`) and spawns background tasks such as `keep_redis_alive()` at startup (`pyUltroid/__main__.py`).
- `Kurigram` offers an optional `fast` extra (`kuricrypt`, `uvloop`), while `Pyrogram` uses a single-thread `ThreadPoolExecutor(1, thread_name_prefix="CryptoWorker")` in `pyrogram/__init__.py`.

---

## 8. Security Considerations

*R0 Scope Note:* Threat modeling, session storage encryption, and credential isolation belong to **R1/R4/R6** (D13 *Security and Reliability Strategy*).

**R0 factual supply-chain and licensing observations:**
1. **Unpinned Dependency Hazard in Ultroid:** `Ultroid/requirements.txt` installs `https://github.com/New-dev0/Telethon-Patch/archive/main.zip` without a commit SHA or checksum, and `optional-requirements.txt` includes `git+https://...` pins. ORVEX must enforce immutable Go module checksums (`go.sum`) and avoid unpinned branch archives.
2. **Sensitive Memory Handling in `gotd/td`:** `gotd/go.mod` directly depends on `github.com/awnumar/memguard v0.23.0` (`Apache-2.0`); its usage in key/session handling will be inspected in R4.
3. **Copyleft Isolation:** Adopting code snippets from `Ultroid` (`AGPL-3.0`), `Userge` (`GPL-3.0`), or `Pyrogram`/`Kurigram` (`LGPL-3.0-or-later`) creates copyleft compliance constraints; ORVEX will study concepts cleanly and write original Go implementations.

---

## 9. Adopt / Adapt / Reject Decisions

*R0 Scope Note:* Per `research.md` Section 7 and execution rule 4.3, architectural **Adopt / Adapt / Reject** decisions are **not authorized in R0** (they are produced in R2, R5, and R6).

**R0 Source-Usage Decisions Only:**

| Subject | R0 Classification | Rationale |
|---|---|---|
| `gotd/td` (`0cf3869d`, `v0.166.1`) | **Selected for R4 Deep Assessment** (not yet final transport decision) | Active, MIT-licensed, Layer 234, pure Go. Final adoption depends on R4 evaluation. |
| `kurigram-org/kurigram` (`d34d1290`, `v2.2.28`) | **Primary R2 API Reference** | Active, Layer 234, actively fixes modern MTProto/client edge cases. |
| `pyrogram/pyrogram` (`30de1e21`, `v2.0.106`) | **Historical R2 Reference Only** | Archived, Layer 158; use only to trace origin of Pyrogram/Kurigram idioms. |
| `TeamUltroid/Ultroid` (`e3f8493c`) | **R3 UX/Feature Reference Only (Reject Engineering Model)** | Useful plugin/UX patterns, but poor release hygiene and unpinned patch dependencies. |
| `UsergeTeam/Userge` (`ffdd4cc5`) | **R3 UX/Plugin Reference Only (Reject Runtime Model)** | Useful plugin structure/UX, but dormant since 2022–2024 and relies on external loader/monkey-patching. |
| `core.telegram.org` (7 primary URLs) | **Primary Protocol Authority** | All 7 URLs live; cross-check schema layer differences (`Layer 225` vs `Layer 234`). |

---

## 10. Known Limitations

1. **Documentation Link Availability:**
   - `https://docs.kurigram.org/` is inaccessible (`HTTP 403`) and superseded by `https://docs.kurigram.dev/`.
   - `https://ultroid.org/`, `https://userge.tech/`, and `https://docs.gotd.dev/` fail DNS resolution.
   - `https://gotd.dev/` serves a broken Docusaurus `baseUrl` page at inspection time.
2. **Shallow Clones:** Cloned reference repositories in scratch used `--depth 1` (combined with GitHub API commit/release/issue queries) so full multi-year git commit logs were not pulled locally.
3. **Transitive Dependency Audit Deferred:** In R0, `gotd/td` direct Go dependencies (`go.mod` primary `require` block) were license-checked; full transitive dependency (`// indirect`) license auditing and `uv.lock` full tree auditing are deferred until ORVEX selects its actual Go dependencies in R6 (D11).
4. **No Runtime Execution in R0:** Per R0 scope, none of the five repositories were compiled, executed, or connected to Telegram servers.
5. **External Companion Repositories:** `UsergeTeam/Userge-Plugins` and `Userge-Loader` (referenced in `Userge/README.md` and `min_loader.txt`) and `New-dev0/Telethon-Patch` source internals were not cloned in R0 because they were outside the 5 primary repositories; only `Telethon-Patch` repository metadata/license was verified via `gh api`.

---

## 11. Unresolved Questions

1. **Telegram Schema Layer Divergence (`Layer 225` vs `Layer 234`):** Why does `core.telegram.org/schema` show `Layer 225` while `gotd/td` and `kurigram` ship `Layer 234`? (Likely sourced from Telegram Desktop / official client repositories; exact schema provenance to be verified in R1/R4).
2. **Ultroid's Exact Underlying Telethon Layer:** Because `telethon>=1.44.0,<1.45` + `Telethon-Patch` are installed from PyPI/GitHub zip at runtime rather than checked into `TeamUltroid/Ultroid`, the exact Telegram API layer currently active in Ultroid runtime was not verified in R0 (assess if needed in R3).
3. **Userge External Loader & Plugin Repository:** `Userge` (`UsergeTeam/Userge`) has only 7 builtin plugins and no `userge/__main__.py`; how `Userge-Loader` and `UsergeTeam/Userge-Plugins` interact with `userge.begin()` should be checked if needed during R3.
4. **Kurigram `uv.lock` & `kuricrypt` Internals:** Only `pyproject.toml` and PyPI metadata for `kuricrypt` were inspected in R0; exact C-extension/crypto details of `kuricrypt` remain for R2 if relevant.
5. **gotd/td `v0.167.0-alpha.0` vs `main` (`0cf3869d`):** Whether breaking API changes exist between `v0.166.1`, `v0.167.0-alpha.0`, and `0cf3869d` must be checked in R4.

---

## 12. Recommendations

1. **Freeze R0 Baselines for Subsequent Workstreams:** Use the exact commit SHAs recorded in Section 3.2 (`d34d1290`, `30de1e21`, `e3f8493c`, `ffdd4cc5`, `0cf3869d`) for all R1–R5 source inspections so findings remain reproducible.
2. **Update Reference URLs in Research Navigation (without modifying `research.md`):** Use `https://docs.kurigram.dev/` (instead of `docs.kurigram.org`) and `https://pkg.go.dev/github.com/gotd/td` + `gotd/ARCHITECTURE.md` (instead of `gotd.dev` / `docs.gotd.dev`). Keep `research.md` unmodified.
3. **Treat `gotd/td` and `kurigram` as Co-Authoritative Layer 234 References Alongside `core.telegram.org`:** During R1 and R4, cross-reference `core.telegram.org` protocol rules against `gotd/_schema/telegram.tl` and `kurigram/compiler/api/source/main_api.tl` where web docs lag at Layer 225.
4. **Proceed Sequentially to R1 (`Telegram MTProto Fundamentals`) Upon Approval:** Do not begin R2, R4, or any Go code/prototyping until R0 is reviewed and R1 is explicitly authorized.

---

## 13. Conclusion

Workstream **R0** is **Complete** (pending project owner review). All five reference repositories and all seven official Telegram documentation pages have been inventoried, verified against live metadata and cloned source trees, evaluated for substantive maintenance quality, and audited for licenses and dependencies. No production code or prototypes were created, and no premature architectural decisions were made.
