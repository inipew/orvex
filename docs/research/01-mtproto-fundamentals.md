# R1 Research Report — Telegram MTProto Fundamentals

**Project:** ORVEX  
**Deliverable ID:** D02 (incorporating R1 Deliverables: *MTProto Fundamentals Document*, *Telegram Object Model*, *Update Lifecycle Diagram*, *RPC Error and FloodWait Analysis*, *Telegram Compatibility Considerations*)  
**Workstream:** R1 — Telegram MTProto Fundamentals  
**Master Specification:** [`research.md`](../../research.md)  
**Baseline Reference:** [`00-research-baseline.md`](00-research-baseline.md)  
**Inspection Date:** `2026-12-01`  
**Status:** Complete (Pending Project Owner Review)

---

## 1. Executive Summary

Workstream R1 establishes the authoritative protocol, object-model, update-recovery, error-handling, file-transfer, and schema-compatibility foundations of **Telegram MTProto 2.0** prior to evaluating Python client APIs (R2), userbot UX (R3), or Go transport libraries (R4).

### Key Verified Findings (Facts)

1. **Session & Connection Decoupling:** In MTProto 2.0, an application's identity is bound to `(auth_key_id, session_id)` rather than a single TCP socket. However, **non-media DCs permit only a single main MTProto session** when `tmp_sessions` (advertised in both `config.tmp_sessions` and `auth.authorization.tmp_sessions`) is absent or `<= 1`; when `tmp_sessions > 1`, parallel main sessions are permitted only with mandatory Perfect Forward Secrecy (each session binding its own temporary key). Violating this triggers `406 AUTH_KEY_DUPLICATED` and permanently invalidates the `auth_key`. Main sessions carry updates and share the same `pts`/`seq`/`qts` state (each update is delivered randomly to one active main session), whereas media DC sessions (`media_only`) never carry updates and are always allowed in parallel.
2. **Multi-Sequence Update Ordering:** Telegram does not have a single global update stream. A single `Updates` payload can contain nested message-box updates (`pts`/`qts`) alongside remaining updates governed by top-level `seq`; clients must process nested `pts`/`qts` updates per box **first**, and then evaluate remaining updates against top-level `seq`. Clients must independently track and recover:
   - Common message box `pts` (private chats + basic groups),
   - Secondary `qts` (secret chats + certain bot/business events),
   - Independent per-channel/supergroup `pts` boxes,
   - Basic-group `version` counters,
   - Top-level `seq` (`updates`, `updatesCombined`).
   Gaps trigger `updates.getDifference` or `updates.getChannelDifference` (after an optional 0.5s reordering grace window). Very old gaps beyond the server's message-box window return `differenceTooLong` / `channelDifferenceTooLong`, requiring state reset and selective `messages.getMessages` / `channels.getMessages` backfill only for history ranges actually needed.
3. **Contextual Entity & Media References:** User and channel `access_hash` values are required for most RPC inputs, and `min` constructors omit usable `access_hash` values—requiring `*FromMessage` resolution (`inputPeerUserFromMessage`, `inputPeerChannelFromMessage`) tied to `(peer, msg_id)`. Similarly, `file_reference` bytes on `Photo` and `Document` objects expire and require source-tracked refresh upon `FILE_REFERENCE_EXPIRED` / `FILE_REFERENCE_INVALID`.
4. **Schema Layer Provenance & Drift (Layer 225 vs. Layer 234):** While `https://core.telegram.org/schema` and `https://core.telegram.org/api/layers` document **Layer 225**, both active R0 baselines (`gotd/td` `_schema/telegram.tl`, sourced from Telegram Desktop `api.tl` SHA256 `4f9282f9...`, and `kurigram` `compiler/api/source/main_api.tl`) already implement **Layer 234**. Cross-checking reveals concrete constructor ID and flag additions in Layer 234 (e.g., `user#b1b8cc83`, `channel#7ad15240`, `message#7600b9d3`, `messages.sendMessage#fef48f62`, `messages.editMessage#b106e66c` adding `rich_message` / `bot_guard` / `linked_community_id` fields), while core MTProto 2.0 wire/update/error semantics remain governed by `core.telegram.org`.

---

## 2. Research Scope

### Included in R1

Per [`research.md`](../../research.md) Section 5 (`R1 — Telegram MTProto Fundamentals`):

1. MTProto 2.0 architecture (wire framing, encryption, containers, service messages).
2. Authorization key exchange, Perfect Forward Secrecy (PFS), and user authorization flows.
3. Sessions, `auth_key_id`, `server_salt`, `msg_id`, and `msg_seqno` invariants.
4. Updates, event sequences (`seq`, `pts`, `qts`, `version`), and difference recovery.
5. Telegram Object Model: users, chats, channels, peers, `access_hash`, and `min` constructors.
6. Message operations, ID sequences, and `random_id` / `updateMessageID` semantics.
7. RPC errors, MTProto `bad_msg_notification`, DC migration (`303`), and `FloodWait` (`420`).
8. File references, chunked/streamed uploads, downloads, and CDN verification.
9. Reconnect, session loss (`new_session_created`), and update recovery.
10. Telegram API compatibility and Layer 225 vs. Layer 234 cross-check.

### Excluded from R1

- Python client library comparisons (`kurigram` vs. `pyrogram`, deferred to **R2**).
- Userbot features, plugin UX, and command systems (`Ultroid`, `Userge`, deferred to **R3**).
- `gotd/td` internal Go implementation details (`telegram.Client`, `updates`, `peers`, deferred to **R4**).
- ORVEX Go architecture design or code/prototypes (deferred to **R5**/**R6**).

---

## 3. Baseline and Sources

### 3.1 Official Telegram Documentation (Primary Protocol Authority)

All endpoints verified `HTTP 200` on `2026-12-01`:

| Document | URL | Role in R1 |
|---|---|---|
| Telegram APIs | `https://core.telegram.org/api` | API surface overview, security/optimization index |
| MTProto Mobile Protocol | `https://core.telegram.org/mtproto` | Three-layer protocol overview, OSI mapping |
| MTProto Detailed Description | `https://core.telegram.org/mtproto/description` | MTProto 2.0 AES-256-IGE, `msg_key`, `msg_id`, `msg_seqno`, `server_salt` |
| MTProto Transports | `https://core.telegram.org/mtproto/transports` | TCP, WS, WSS, HTTP, HTTPS framing & ack rules |
| Creating an Authorization Key | `https://core.telegram.org/mtproto/auth_key` | `(p, q)` PoW, RSA_PAD, 2048-bit DH exchange |
| MTProto Service Messages | `https://core.telegram.org/mtproto/service_messages` | `rpc_result`, `rpc_error`, `msg_container`, `gzip_packed`, `new_session_created`, `ping_delay_disconnect` |
| Service Messages about Messages | `https://core.telegram.org/mtproto/service_messages_about_messages` | `msgs_ack`, `bad_msg_notification` / `bad_server_salt` error codes |
| User Authorization | `https://core.telegram.org/api/auth` | `auth.sendCode`, future auth tokens, email setup, 2FA, frozen accounts, unauthed methods |
| QR Code Login | `https://core.telegram.org/api/qr-login` | `auth.exportLoginToken`, `acceptLoginToken`, `importLoginToken` |
| Perfect Forward Secrecy | `https://core.telegram.org/api/pfs` | Temp auth keys (`p_q_inner_data_temp_dc`), `auth.bindTempAuthKey` |
| Working with Updates | `https://core.telegram.org/api/updates` | `Updates` constructors, `seq`/`pts`/`qts`, gap recovery, `random_id` |
| Peers & Peer Database | `https://core.telegram.org/api/peers` | `User`, `Chat`, `Channel`, `InputPeer`, basic group `version`, refreshes |
| Min Constructors | `https://core.telegram.org/api/min` | `*FromMessage` contextual peer resolution |
| Error Handling | `https://core.telegram.org/api/errors` | `303`, `400`, `401`, `403`, `404`, `406`, `420`, `500` semantics |
| Uploading & Downloading Files | `https://core.telegram.org/api/files` | Part rules, streamed upload, `upload.getFile`, hashes |
| File References | `https://core.telegram.org/api/file-references` | `fileReferenceMap`, `FileId`, `FileSource`, refresh actions |
| Handling Different Datacenters | `https://core.telegram.org/api/datacenter` | DC migration, `exportAuthorization`, parallel sessions, `tmp_sessions` |
| Calling API Methods | `https://core.telegram.org/api/invoking` | `invokeWithLayer`, `initConnection`, layer compatibility & old-layer responses |
| Layer Changelog | `https://core.telegram.org/api/layers` | Documented up to **Layer 225** |

### 3.2 Layer 234 Cross-Check Schemas (R0 Baseline)

| Source | Baseline Commit | Provenance |
|---|---|---|
| `gotd/td` `_schema/telegram.tl` | `0cf3869d40b1c085750c12d470c14c80eb664cb3` | `Telegram/SourceFiles/mtproto/scheme/api.tl` (Telegram Desktop `dev`, Layer 234, SHA256 `4f9282f98a5c4044abcbec290143e62ba744a0dcb48b2f5d2f37f7af15b7d454`) merged with `_schema/legacy.tl` |
| `gotd/td` `_schema/mt.tl` | `0cf3869d40b1c085750c12d470c14c80eb664cb3` | MTProto core service/DH constructors (44 entries) |
| `kurigram` `compiler/api/source/main_api.tl` | `d34d12903438b560d48327ae7ae59f324f102d88` | Kurigram Layer 234 TL schema (2,630 `#`-keyed entries) |

---

## 4. Technical Findings

### 4.1 MTProto 2.0 Architecture (Deliverable: MTProto Fundamentals Document)

MTProto 2.0 is structured into three independent layers (`core.telegram.org/mtproto`):

1. **High-Level Component (RPC Query Language / TL):** Serializes API queries and responses into little-endian binary streams aligned to 4-byte boundaries (large RSA/DH integers are transmitted as big-endian byte strings). Supports:
   - RPC calls & responses (`rpc_result`, `rpc_error`),
   - Acknowledgments (`msgs_ack`, max 8,192 IDs),
   - Message status queries (`msgs_state_req`, `msg_resend_req`),
   - Containers (`msg_container`, max 1,024 messages; cannot nest containers),
   - Compression (`gzip_packed`).
2. **Cryptographic (Authorization) Layer:**
   - **External Header (24 bytes):** `auth_key_id` (lower 64 bits of `SHA1(auth_key)`, or `0` for unencrypted DH/time-sync messages) + `msg_key` (128 bits).
   - **Encrypted Payload (AES-256-IGE):** Encrypts `salt (64-bit) + session_id (64-bit) + message_id (64-bit) + seq_no (32-bit) + message_data_length (32-bit) + message_data + padding (12..1024 bytes, total divisible by 16)`.
   - **MTProto 2.0 Key Derivation:** `msg_key` is the middle 128 bits (`substr(..., 8, 16)`) of `SHA256(substr(auth_key, 88+x, 32) + plaintext + random_padding)`, where `x = 0` (client→server) and `x = 8` (server→client). `aes_key` (256-bit) and `aes_iv` (256-bit) are derived from `SHA256(msg_key + substr(auth_key, x, 36))` and `SHA256(substr(auth_key, 40+x, 36) + msg_key)`.
3. **Transport Component:**
   - **Framing Protocols:** *Abridged*, *Intermediate*, *Padded Intermediate*, and *Full* (for TCP/WebSocket). HTTP/HTTPS uses HTTP framing.
   - **Transports:** TCP (ports `80`, `443`, `5222`, or `dcOption.port`; must respect `dcOption.this_port_only` and `config.force_try_ipv6`), WebSocket / WSS (`Sec-WebSocket-Protocol: binary`, requires transport obfuscation), HTTP/HTTPS (`http_wait` long-poll).
   - **TCP Explicit Acknowledgment:** TCP provides no implicit acks at MTProto level; all content-related messages (`(seqNo & 1) == 1`) must be acknowledged via `msgs_ack` (either piggybacked in a container or standalone).

### 4.2 Authorization Key, Sessions, and Invariants

- **Auth Key Generation (`core.telegram.org/mtproto/auth_key`):**
  1. `req_pq_multi` → `resPQ` (server returns `pq` and `server_public_key_fingerprints`).
  2. Client factors `pq` into primes `p < q` (proof of work), builds `p_q_inner_data_dc` (permanent) or `p_q_inner_data_temp_dc` (temporary, with `expires_in`), encrypts with `RSA_PAD` (OAEP+ variant using `AES256_IGE` + `SHA256`), sends `req_DH_params`.
  3. Server returns `server_DH_params_ok` with `g`, `dh_prime` (must be verified as safe 2048-bit prime), `g_a`, and `server_time`.
  4. Client generates 2048-bit `b`, validates `1 < g_a, g_b < dh_prime - 1`, sends `set_client_DH_params` → server confirms `dh_gen_ok` with `new_nonce_hash1`.
  5. Initial `server_salt = substr(new_nonce, 0, 8) XOR substr(server_nonce, 0, 8)`.
- **Perfect Forward Secrecy (`core.telegram.org/api/pfs`):** Client binds an ephemeral RAM-only `temp_auth_key_id` to `perm_auth_key_id` using `auth.bindTempAuthKey`, then re-runs `initConnection`. If `temp_auth_key_id` expires or is evicted from server RAM, server returns `404`.
- **Session & Time Invariants (`core.telegram.org/mtproto/description`):**
  - `session_id`: random 64-bit client-generated ID. Server may unilaterally forget idle sessions and emit `new_session_created` on next message.
  - `server_salt`: rotates every 30 minutes (old salt accepted for +1800s); client can pre-fetch via `get_future_salts` (1–64 salts) or update on `bad_server_salt` (`error_code = 48`).
  - `msg_id`: ~`unixtime * 2^32`, non-zero lower 32 bits, **strictly monotonic** within a session, client `msg_id % 4 == 0` (server responses `mod 4 == 1`, other server msgs `mod 4 == 3`). Rejected if >300s in past or >30s in future.
  - `msg_seqno`: `current_seqno * 2 + 1` for content-related messages (all RPC queries; increments `current_seqno`), `current_seqno * 2` for non-content-related (`msgs_ack`, `msg_container`, `msg_copy`, `gzip_packed`, `ping`).

### 4.3 User Authorization & Account States (`core.telegram.org/api/auth`, `/api/qr-login`)

- **Phone Code Flow:** `auth.sendCode` (with `CodeSettings`) → `auth.sentCode` (`type`, `phone_code_hash`, `next_type`, `timeout`) → `auth.signIn` (or `auth.signUp` if `auth.authorizationSignUpRequired`).
- **Code Delivery Types:** `auth.sentCodeTypeApp` (Telegram service chat `777000`), `Sms`, `SmsWord`, `SmsPhrase`, `Call`, `FlashCall`, `MissedCall`, `EmailCode`, `SetUpEmailRequired` (`account.sendVerifyEmailCode` / `account.verifyEmail`), `FragmentSms`. Note: `FirebaseSms` and `sentCodePaymentRequired` are restricted to official mobile apps.
- **Future Auth Tokens:** `auth.logOut` and `auth.authorization` may return `future_auth_token` (store max 20 tokens, pass in `codeSettings.logout_tokens` to skip SMS/app codes on re-login).
- **2FA (SRP):** `400 SESSION_PASSWORD_NEEDED` → fetch password config via `account.getPassword`, compute `InputCheckPasswordSRP`, invoke `auth.checkPassword`.
- **QR Code Login:** Unauthenticated client calls `auth.exportLoginToken` → displays `tg://login?token=<base64url>` → authorized app calls `auth.acceptLoginToken` → unauthenticated client receives `updateLoginToken`, re-calls `auth.exportLoginToken` (and `auth.importLoginToken` on target DC if `auth.loginTokenMigrateTo` is returned).
- **Session Confirmation & Frozen Accounts:** Other active sessions receive `updateNewAuthorization` (`unconfirmed` flag) and can confirm (`account.changeAuthorizationSettings`) or revoke (`account.resetAuthorization`). ToS-restricted accounts enter read-only mode emitting `420 FROZEN_METHOD_INVALID` / `400 FROZEN_PARTICIPANT_MISSING` (status details fetched via `help.getAppConfig`).

### 4.4 Datacenter Topology, Migration, and Session Parallelism (`core.telegram.org/api/datacenter`)

- Telegram partitions users and media across multiple DCs (`help.getConfig` returns `this_dc` and `dc_options`).
- `auth_key` is **per-DC** (not shared across DCs). Connecting to a new DC requires generating an `auth_key` on that DC and transferring user identity via `auth.exportAuthorization(dc_id)` on home DC + `auth.importAuthorization(id, bytes)` on target DC.
- **Redirects:** `PHONE_MIGRATE_X`, `NETWORK_MIGRATE_X`, `USER_MIGRATE_X` (auth/user migration), `FILE_MIGRATE_X` (media downloads must target `Photo.dc_id` / `Document.dc_id`), and `config.webfile_dc_id` (for `upload.getWebFile`).
- **Parallel Sessions (`config.tmp_sessions` & `auth.authorization.tmp_sessions`):**
  - The server advertises the permitted number of parallel main RPC sessions towards the home DC via **`config.tmp_sessions`** (`help.getConfig`) and **`auth.authorization.tmp_sessions`** (returned on authorization). Clients must evaluate both sources.
  - **When `tmp_sessions` is absent or `<= 1`:** Only a **single main session** is allowed on the home DC; opening extra parallel main sessions triggers `406 AUTH_KEY_DUPLICATED`, invalidating the authorization key.
  - **When `tmp_sessions > 1`:** Up to `tmp_sessions` parallel main sessions may be opened, and **Perfect Forward Secrecy (PFS) is mandatory** for all of them—each session must generate and bind its own temporary authorization key (`auth.bindTempAuthKey`) to the permanent key and never use the permanent key directly.
  - **Main vs. Media Sessions:** Every main session shares the account's full authorization and **may receive updates**, all sharing the same `pts`/`seq`/`qts` state (each update is delivered over only one active main session, chosen randomly). By contrast, **media DC sessions** (`media_only` DCs) **never carry updates** and may always be opened in parallel regardless of `tmp_sessions` (with or without PFS).

### 4.5 Telegram Object Model (Deliverable: Telegram Object Model)

#### A. Peers, Entities, Access Hashes, and Overlapping ID Spaces (`core.telegram.org/api/peers`, `/api/min`)

| Entity / Input Category | Output Constructor(s) | Input Type(s) | `access_hash` Requirement & Semantics |
|---|---|---|---|
| **Self (Current User)** | `user` (`self:flags.10?true`) | `inputUserSelf`, `inputPeerSelf` | **Self input (no `access_hash`).** Resolves implicitly to the authorized session's own user. |
| **User / Bot (Full)** | `user` (without `min`) | `inputUser`, `inputPeerUser` | **Full `access_hash` required** (`user.access_hash`, `flags.0?long`). Valid for general RPC operations. |
| **User / Bot (Contextual / `min`)** | `user` with `min:flags.20?true` | `inputUserFromMessage`, `inputPeerUserFromMessage` | **Contextual `(peer, msg_id, user_id)` resolution.** A `min` constructor's `access_hash` (if present) cannot be used freely as a normal `access_hash` across all API calls and must not overwrite a full cached `access_hash`. |
| **Service Users (Zero Hash Exception)** | `user` | `inputUser` with `access_hash = 0` | **Internal user ID exception (user & bot accounts):** Info for the 5 internal IDs (`777000`, `1271266957`, `1087968824`, `136817688`, `5434988373`) may be fetched via `users.getUsers(id: Vector<InputUser>)` using `inputUser` with `access_hash = 0`, even by user accounts. (`users.getUsers` accepts `Vector<InputUser>`, not `InputPeerUser`.) |
| **Bot Zero-Hash Fallback** | `user`, `channel` | `inputUser`, `inputChannel`, `inputPeerUser`, `inputPeerChannel` with `access_hash = 0` | **Bot-only general fallback:** When a **bot** has only a `min` access hash or no access hash locally but a full access hash is required by an RPC method, `access_hash = 0` may be used (lowest priority tier: `Full > Min > From-message > Zero`). Distinct from the 5-ID `users.getUsers` exception above. |
| **Basic Group** | `chat`, `chatForbidden` | `inputPeerChat` (`chat_id:long`) | **No `access_hash` exists.** Uses `chat.version` for participant/rights ordering; `migrated_to` points to `InputChannel` after upgrade. |
| **Channel / Supergroup (Full)** | `channel` (without `min`), `channelForbidden` | `inputChannel`, `inputPeerChannel` | **Full `access_hash` required** (`channel.access_hash`, `flags.13?long`; required on `channelForbidden`). `broadcast` = channel, `megagroup` = supergroup, `forum` = topics, `monoforum` = direct messages. |
| **Channel / Supergroup (Contextual / `min`)** | `channel` with `min:flags.12?true` | `inputChannelFromMessage`, `inputPeerChannelFromMessage` | **Contextual `(peer, msg_id, channel_id)` resolution.** Same `min` restriction: do not overwrite full cached `access_hash`; resolve via message context. |
| **Empty / Placeholder** | `userEmpty`, `chatEmpty` | `inputUserEmpty`, `inputChannelEmpty`, `inputPeerEmpty` | **No `access_hash` / placeholder.** `userEmpty#d3bc4b7a` and `chatEmpty#29562865` carry only `id:long`; `input*Empty` carry no fields. |

- **Critical Invariant:** User IDs, basic chat IDs, and channel IDs **overlap numerically**. Clients must store them in separate tables/maps (by peer kind + ID) or encode them into distinct namespaces (e.g., Bot API dialog IDs).
- **Access Hash Priority & Preservation:** When a `min` constructor arrives, look up the local peer database first; if a non-`min` record already exists, merge fields without overwriting the stored full `access_hash`. Otherwise, retain `(peer, msg_id)` context from the containing message, forward header (`fwd_from`), or mention (`messageEntityMentionName`) to build `*FromMessage` inputs.

#### B. Messages & ID Sequences (`core.telegram.org/api/updates`)

- **Message variants:** `message`, `messageService` (with `MessageAction`), `messageEmpty`.
- **Independent ID Sequences:**
  1. **Common sequence:** Shared across all private chats and basic groups of one account (session-consistent, **not** cross-account consistent).
  2. **Per-Channel/Supergroup sequence:** One monotonic sequence per channel/supergroup (consistent across all accounts).
  3. **Scheduled queue sequence:** Per-chat/channel while scheduled; reassigned to common/channel ID when sent.
  4. **Quick-reply shortcut sequence:** Shared across all shortcuts.
  5. **Secret chat sequence:** Random 64-bit `random_id` ordered by `seqno`.
- **Idempotency & Correlation (`random_id`):** Outgoing send methods accept `random_id:long` (non-expiring server-side deduplication; inflight duplicate returns `RANDOM_ID_DUPLICATE`). Server emits `updateMessageID(id, random_id)` as a normal update so lost RPC responses can still be correlated via `getDifference`.

#### C. Files & File References (`core.telegram.org/api/files`, `/api/file-references`)

- **Upload:**
  - Allocate random 64-bit `file_id`.
  - `part_size % 1024 == 0` and `524288 % part_size == 0` (recommended max `512 KB` to stay within `upload_max_fileparts_default` / `upload_max_fileparts_premium`).
  - `<= 10 MB`: `upload.saveFilePart` + `inputFile` (with optional `md5_checksum`).
  - `> 10 MB` (or streamed unknown length): `upload.saveBigFilePart` + `inputFileBig` (for streamed uploads, pass `file_total_parts = -1` until the final part).
- **Download:**
  - `upload.getFile` with `InputFileLocation` (`inputPhotoFileLocation`, `inputDocumentFileLocation`, `inputPeerPhotoFileLocation`, etc.).
  - Alignment: without `precise`, `offset % 4096 == 0`, `limit % 4096 == 0`, `1048576 % limit == 0`; with `precise`, `1024`-byte alignment, `limit <= 1 MB`. Every request must stay within a single 1 MB chunk (`offset / 1MB == (offset + limit - 1) / 1MB`).
  - CDN: `upload.fileCdnRedirect` requires fetching from CDN DC and verifying SHA-256 chunks via `upload.getFileHashes`.
- **File Reference Lifecycle:** `Photo.file_reference` and `Document.file_reference` expire over time. Clients must persist `(FileId -> file_reference)` and `(FileId -> FileSource)` (e.g., message `(peer, id)`, story, profile photo) to refresh expired references on `FILE_REFERENCE_EXPIRED` / `FILE_REFERENCE_INVALID` (or `FILE_REFERENCE_%d_EXPIRED` in `sendMultiMedia`).

### 4.6 Updates and Gap Recovery (Deliverable: Update Lifecycle Diagram)

1. **Initialization:** Call `updates.getState()` on first login (stores `pts`, `qts`, `seq`, `date`). On subsequent startups, call `updates.getDifference()` directly (which emits `updateChannelTooLong` for channels needing catch-up).
2. **Two-Phase Ordering on the Same Payload (`core.telegram.org/api/updates`):**
   - A single `Updates` packet (`updates` or `updatesCombined`) can contain **both** nested message-box updates (`pts`/`qts`) **and** non-box updates governed by top-level `seq`. Therefore, `pts`/`qts` and `seq` are **not mutually exclusive branches**—they are distinct state machines evaluated in sequence on the same payload:
   - **Step A (Nested Box Updates First):** Walk all nested `Update` objects. Any update carrying `pts` (common box or per-channel box), `qts` (secondary sequence, implicit `qts_count = 1`), or `version` (basic groups) is checked against its own local box state:
     - `local_pts + pts_count == pts` → **Apply** and advance `local_pts = pts`.
     - `local_pts + pts_count > pts` → **Ignore** (duplicate).
     - `local_pts + pts_count < pts` → **Gap** (wait up to `0.5s` for out-of-order arrival, then call `updates.getDifference` / `updates.getChannelDifference` / `messages.getFullChat`).
   - **Step B (Remaining Updates via Top-Level `seq`):** After nested message-box updates are handled, if any remaining updates exist in `updates` or `updatesCombined`, evaluate top-level `seq_start` / `seq`:
     - `seq_start == 0` → **Apply** remaining updates immediately without updating `local_seq`.
     - `local_seq + 1 == seq_start` → **Apply** remaining updates and set `local_seq = seq` (unless `seq == 0`).
     - `local_seq + 1 > seq_start` → **Ignore** (duplicate).
     - `local_seq + 1 < seq_start` → **Gap** (call `updates.getDifference`).
   - *(Note: `updateShortMessage`, `updateShortSentMessage`, and `updateShortChatMessage` are converted to `updateShort` upon receipt and carry `pts`/`pts_count` rather than `seq`; `updatesTooLong` triggers `updates.getDifference` directly.)*
3. **Additional Recovery Triggers:** `updatesTooLong`, `updateChannelTooLong`, `new_session_created`, unparseable/incomplete short updates (missing local user/chat data), or **15+ minutes** with no updates.
4. **Pagination & Truncation:**
   - `updates.differenceSlice` / non-final `updates.channelDifference` → persist intermediate state and loop until final.
   - `updates.differenceTooLong` / `updates.channelDifferenceTooLong` → indicates the requested `pts` fell behind the server's retained message-box window (Telegram notes ~`5,000,000` common / ~`100,000` channel as a server implementation detail, not a fixed guarantee). Clients must reset local state to the latest `pts` and **do not** need to re-download the entire history; `messages.getMessages` / `channels.getMessages` (up to 200 IDs per call) are used selectively only when specific older message ranges are actually needed (e.g., user scrolling back).
   - **Channel Short-Polling:** Actively viewed channels/supergroups (capped at **10** concurrent channels) should be polled via `updates.getChannelDifference` at `timeout` (or `1s` if absent).

```mermaid
flowchart TD
    A["Incoming Updates Payload / Startup"] --> B{"Startup, updatesTooLong, new_session_created, or 15m idle?"}
    B -- Yes --> G["Call updates.getDifference"]
    B -- No --> C["Normalize updateShort* to updateShort"]
    C --> D["Phase 1: Walk All Nested Updates"]
    D --> D1{"Nested Update has pts / qts / version?"}
    D1 -- Yes --> E{"Compare local + count vs remote"}
    E -- "Equal" --> F1["Apply Box Update & Advance Box State"]
    E -- "Greater (Duplicate)" --> I1["Ignore Box Update"]
    E -- "Less (Gap)" --> W1["Wait 0.5s for Reorder"]
    W1 -- "Still Missing" --> G
    D1 -- No --> R1["Keep in Remaining Updates"]
    F1 --> P2["Phase 2: Check Remaining Updates in updates / updatesCombined"]
    I1 --> P2
    R1 --> P2
    P2 --> S{"Remaining updates & top-level seq_start?"}
    S -- "None / Non-sequenced" --> DONE["Done"]
    S -- "seq_start == 0" --> F2["Apply Remaining Updates"]
    S -- "local_seq + 1 == seq_start" --> F2U["Apply Remaining Updates & Set local_seq = seq"]
    S -- "local_seq + 1 > seq_start" --> DONE
    S -- "local_seq + 1 < seq_start" --> G
    G --> H{"Difference Result?"}
    H -- "differenceSlice" --> G
    H -- "difference (final)" --> F3["Apply & Check updateChannelTooLong"]
    H -- "differenceTooLong" --> RST["Reset State; Backfill via getMessages Only If History Needed"]
    F1 --> CH{"updateChannelTooLong?"}
    F3 --> CH
    CH -- Yes --> CD["Paginate updates.getChannelDifference"]
    CD -- "Non-final" --> CD
    CD -- "channelDifferenceTooLong" --> RST
```

### 4.7 RPC Errors, MTProto Notifications, and FloodWait (Deliverable: RPC Error and FloodWait Analysis)

#### A. MTProto-Layer Notifications (`core.telegram.org/mtproto/service_messages_about_messages`)

| Error Code | Constructor | Cause & Required Recovery |
|---|---|---|
| `16`, `17`, `20` | `bad_msg_notification` | `msg_id` too low / too high / too old → synchronize client clock offset with server time and resend with fresh `msg_id`. |
| `18`, `19`, `64` | `bad_msg_notification` | Invalid `msg_id` parity, duplicate container `msg_id`, or invalid container → client bug / rebuild container. |
| `32`, `33` | `bad_msg_notification` | `msg_seqno` too low / too high → resync/create new session. |
| `34`, `35` | `bad_msg_notification` | Wrong content-related bit (`34`: odd on container/ack; `35`: even on RPC query). |
| `48` | `bad_server_salt` | Stale `server_salt` → adopt `new_server_salt` and resend original message. |

#### B. API-Layer RPC Errors (`core.telegram.org/api/errors`)

| Code | Category | Key Types & Required Client Handling |
|---|---|---|
| `303` | `SEE_OTHER` | `PHONE_MIGRATE_X`, `NETWORK_MIGRATE_X`, `USER_MIGRATE_X`, `FILE_MIGRATE_X` → connect to DC `X` (export/import auth if already logged in) and retry. |
| `400` | `BAD_REQUEST` | Input/validation errors (`PHONE_CODE_EXPIRED`, `SESSION_PASSWORD_NEEDED`, `FILE_REFERENCE_EXPIRED`, `FROZEN_PARTICIPANT_MISSING`, `CHANNEL_INVALID`). Fix input, refresh state/reference, or surface error. |
| `401` | `UNAUTHORIZED` | `AUTH_KEY_UNREGISTERED`, `AUTH_KEY_INVALID`, `SESSION_REVOKED`, `SESSION_EXPIRED`, `USER_DEACTIVATED`, `AUTH_KEY_PERM_EMPTY` → session invalid; re-auth or bind temp key. |
| `403` | `FORBIDDEN` | Privacy or permission denial (e.g., blocked by user). Do not retry blindly. |
| `404` | `NOT_FOUND` | Unknown method/object, or evicted `temp_auth_key_id` under PFS. |
| `406` | `NOT_ACCEPTABLE` | Normal `406`: wait for `updateServiceNotification` popup. **Exception:** `AUTH_KEY_DUPLICATED` (parallel main sessions when `tmp_sessions <= 1`) invalidates the auth key permanently → must regenerate auth key and re-login. |
| `420` | `FLOOD` | `FLOOD_WAIT_X`, `FLOOD_PREMIUM_WAIT_X`, `SLOWMODE_WAIT_X`, `2FA_CONFIRM_WAIT_X`, `FROZEN_METHOD_INVALID` → respect wait duration `X` seconds; do not hammer retries. |
| `500` / Other | `INTERNAL` | Server-side failure; apply bounded backoff/retry and note `random_id` idempotency for sends. |

### 4.8 Telegram API Compatibility: Layer 225 vs. Layer 234 (Deliverable: Telegram Compatibility Considerations)

Cross-checking `core.telegram.org` (Layer 225) against `gotd/_schema/telegram.tl` (`0cf3869d`) and `kurigram/compiler/api/source/main_api.tl` (`d34d1290`, both Layer 234):

1. **Schema Synchronization:** All 45 core constructors and methods listed in **Appendix A** are **100% identical** between `gotd/td` and `kurigram` at Layer 234.
2. **Verified Layer 225 → Layer 234 Differences:**
   - `user#31774388` (L225) → `user#b1b8cc83` (L234): adds `bot_guard:flags2.20?true`, `bot_forum_sidebar:flags2.22?true`, `linked_community_id:flags2.21?long`.
   - `channel#1c32b11c` (L225) → `channel#7ad15240` (L234): adds `in_news:flags2.21?true`, `forum_sidebar:flags2.23?true`, `linked_community_id:flags2.20?long`, `pinned_msg_id:flags2.22?int`.
   - `message#95ef6f2b` (L225) → `message#7600b9d3` (L234): adds `rich_message:flags2.13?RichMessage`.
   - `messages.sendMessage#545cd15a` (L225) → `messages.sendMessage#fef48f62` (L234): adds `rich_message:flags.23?InputRichMessage`.
   - `messages.editMessage#51e842e1` (L225) → `messages.editMessage#b106e66c` (L234): adds `rich_message:flags.23?InputRichMessage`.
   - `config#cc1a241e` (L225 vs L234): retains explicit ID `#cc1a241e` while adding `fpnv_allowed:flags.17?true` in Layer 234.
3. **Constructor ID Rules & `config#cc1a241e` Verification (`core.telegram.org/api/invoking`):**
   - **Default CRC32 Mechanism vs. Explicit `#hex` IDs:** In Telegram's TL specification, a constructor ID is **by default** computed as the 32-bit `CRC32` of its normalized combinator signature (when no ID is explicitly assigned). Published `.tl` schemas (`gotd/_schema/telegram.tl`, `kurigram/compiler/api/source/main_api.tl`) also embed explicit `#<hex>` IDs (`kurigram/compiler/api/compiler.py` reads the explicit `#hex` ID directly).
   - **Why `config#cc1a241e` Retains `#cc1a241e` in Layer 234:** Under TL CRC32 normalization, `#<hex>`, trailing `;`, angle brackets `<`/`>`, and zero-bit `flags.N?true` fields are stripped before hashing. Because `fpnv_allowed:flags.17?true` is a `flags.N?true` optional boolean, stripping it produces the **exact same normalized signature** for both Layer 225 and Layer 234 `config`, and both compute to `CRC32 = 0xcc1a241e` (which also matches the explicit `#cc1a241e` in both schemas). See **Appendix B** for the full reproducible inputs and outputs.
4. **Layer Declaration & Compatibility (`core.telegram.org/api/invoking`):**
   - `invokeWithLayer#da9b0d0d` is used together with `initConnection` (and re-sent after `auth.bindTempAuthKey`) to **declare** the client's supported layer and persist it on the server alongside client metadata for subsequent requests on that key/connection.
   - **Old-Layer vs. New-Feature Compatibility:** Declaring an older layer (e.g., Pyrogram's Layer 158) does **not** make a client universally unable to communicate with modern Telegram servers for methods/constructors defined in that layer. Rather, an old-layer client cannot invoke newly introduced methods/flags or decode new constructors/fields added in later layers without updating its schema.
   - **Decoding Risk & Server Edge Case:** If a client receives an unknown constructor ID (for example, due to schema mismatch or when the server returns an older-layer constructor in edge cases such as big-channel updates per `core.telegram.org/api/invoking`), binary deserialization fails. Telegram instructs clients encountering older-layer responses to treat them as a `500` server error (close/reopen TCP socket, re-run `initConnection`, and invoke `updates.getDifference`).

---

## 5. Source Code Evidence

- `gotd/_schema/telegram.tl` (`0cf3869d`): Header confirms `Layer: 234`, `Source: https://raw.githubusercontent.com/telegramdesktop/tdesktop/dev/Telegram/SourceFiles/mtproto/scheme/api.tl`, `Merge: _schema/legacy.tl`, `SHA256: 4f9282f98a5c4044abcbec290143e62ba744a0dcb48b2f5d2f37f7af15b7d454`. Line-level declaration count: **2,647** non-empty, non-comment, non-marker `#`-keyed lines (`1,767` under `---types---` + `880` under `---functions---`; excludes `7` `//` comment lines and `3` section markers).
- `kurigram/compiler/api/source/main_api.tl` (`d34d1290`): Ends with `// LAYER 234`. Line-level declaration count: **2,630** non-empty, non-comment, non-marker `#`-keyed lines (`1,751` under `---types---` + `879` under `---functions---`; excludes `12` `//` comment lines and `2` section markers).
- `gotd/_schema/mt.tl` (`0cf3869d`): Defines 44 core MTProto service/DH constructors (`req_pq_multi#be7e8ef1`, `msg_container#73f1f8dc`, `bad_msg_notification#a7eff811`, `bad_server_salt#edab447b`, `msgs_ack#62d6b459`, `new_session_created#9ec20908`, `ping_delay_disconnect#f3427b8c`).

---

## 6. Architecture Analysis (Consequences for ORVEX)

*Interpretation for future ORVEX design (no architecture selected yet):*

1. **Single Main Session Constraint:** ORVEX must default to a single main MTProto session per account on the home DC when `tmp_sessions` (from `config.tmp_sessions` and `auth.authorization.tmp_sessions`) is absent or `<= 1` to prevent `406 AUTH_KEY_DUPLICATED`. If `tmp_sessions > 1` is ever utilized, PFS (`auth.bindTempAuthKey` per session) is mandatory. Media uploads/downloads must use separate media-DC sessions (which never carry updates) so large transfers do not block update delivery or RPC replies.
2. **Persistent Protocol State Required:** ORVEX cannot be purely stateless across restarts. It must persist: `auth_key` + `dc_id` (and `future_auth_token`s if used), update state (`pts`, `qts`, `seq`, `date`, plus per-channel `pts`), peer `id + access_hash` mappings (with `min` `*FromMessage` context), and `FileId -> (file_reference, FileSource)` mappings.
3. **Code-Generated TL Layer:** Because Telegram regularly bumps layers (e.g., L225 → L234) and adds/modifies constructors, ORVEX's transport layer should rely on code-generated TL bindings rather than hand-coded struct layouts.

---

## 7. Performance and Resource Considerations

- **File Transfer Parallelism:** Official docs recommend `512 KB` part sizes for uploads and bounded concurrent queues (respecting `small_queue_max_active_operations_count` / `large_queue_max_active_operations_count` at the 20 MB threshold).
- **Channel Polling Cap:** Active channel short-polling via `updates.getChannelDifference` must be capped at **10** channels simultaneously.
- **Passive Peer Caching:** Peers and `file_reference`s should be populated passively from incoming constructors/updates to avoid polling RPCs (`contacts.getStatuses` is explicitly rate-limited to once every 70,000–100,000s).

---

## 8. Security Considerations

- **Key Protection (Protocol Fact vs. ORVEX Design Recommendation):** `auth_key` (2048-bit) grants full account access. Telegram's `mtproto/description` *suggests* optional local passphrase encryption (SHA-256 + AES-CBC), which is **not** a mandatory protocol requirement; encrypted local session persistence is an **ORVEX design recommendation** whose storage mechanism will be evaluated in **R6 (D13)**.
- **PFS & Ephemeral Keys:** When PFS is enabled, temporary keys should remain RAM-only and be bound via `auth.bindTempAuthKey`.
- **Replay & Clock Integrity:** Clients must enforce `msg_id` parity/monotonicity and `msg_key` verification on decrypted messages, and handle `406 AUTH_KEY_DUPLICATED` and `updateNewAuthorization` safely.
- **Login Code Protection:** Never forward or leak messages from service user `777000` (triggers server-side or client `account.invalidateSignInCodes`).

---

## 9. Adopt / Adapt / Reject Decisions

*R1 Scope Note:* R1 investigates Telegram protocol rules, which are mandatory constraints rather than optional design choices. Architectural Adopt / Adapt / Reject decisions for ORVEX remain deferred to **R2**, **R5**, and **R6**.

---

## 10. Known Limitations

1. **Official Web Docs Lag:** `core.telegram.org/schema` and `core.telegram.org/api/layers` are at Layer 225, while active clients use Layer 234.
2. **Protocol-Only Verification:** R1 inspected official documentation and TL schemas statically; live server behavior (e.g., exact `FloodWait` thresholds or `tmp_sessions` values on production user accounts) was not tested against Telegram DCs.
3. **Secret Chats / Calls Out of Primary Focus:** E2E secret chats (`DecryptedMessage`) and VoIP/group calls were noted where they intersect with `qts` and `mt.tl`, but deep call/secret-chat protocol flows are deferred unless required in R3/R6.

---

## 11. Unresolved Questions

1. Does `gotd/td`'s `telegram/updates` package implement the full Layer 225+ `differenceTooLong` / `channelDifferenceTooLong` recovery and 10-channel short-polling cap? *(To be verified in **R4**).*
2. Does `gotd/td` support `min` `*FromMessage` peer resolution and automatic `file_reference` refresh out of the box, or must ORVEX implement those above `gotd/td`? *(To be verified in **R4**).*
3. How does `kurigram` handle `AUTH_KEY_DUPLICATED`, `FloodWait`, and `file_reference` expiry compared to `gotd/td`? *(To be investigated in **R2** and **R4**).*

---

## 12. Recommendations

1. **Use Official Docs for Semantics, Layer 234 TL for Wire Types:** Maintain the dual-source discipline established in R1 throughout R2–R4.
2. **Treat Update Recovery, Peer Access Hashes, and File References as Core Requirements:** Ensure R4 explicitly audits how `gotd/td` handles each of these invariants before deciding ORVEX's boundary.
3. **Proceed to Workstream R2 (`Python Client API Research`) Upon Approval:** Stop after R1 and await explicit project owner review.

---

## 13. Conclusion

Workstream **R1 — Telegram MTProto Fundamentals** is **Complete** (pending project owner review). All required protocol topics and all five R1 deliverables (*MTProto Fundamentals Document*, *Telegram Object Model*, *Update Lifecycle Diagram*, *RPC Error and FloodWait Analysis*, and *Telegram Compatibility Considerations*) have been documented with traceable references to `core.telegram.org` and Layer 234 TL schemas.

---

## Appendix A — Reproducible Layer 234 Schema Comparison (45 Inspected Declarations)

### Comparison Scope and Method

- **Sources Compared (R0 Baselines):**
  1. `gotd/td` `_schema/telegram.tl` at commit `0cf3869d40b1c085750c12d470c14c80eb664cb3` (`2,647` non-empty, non-comment, non-marker `#`-keyed lines: `1,767` under `---types---` + `880` under `---functions---`; excludes `7` `//` comment lines and `3` section markers).
  2. `kurigram-org/kurigram` `compiler/api/source/main_api.tl` at commit `d34d12903438b560d48327ae7ae59f324f102d88` (`2,630` non-empty, non-comment, non-marker `#`-keyed lines: `1,751` under `---types---` + `879` under `---functions---`; excludes `12` `//` comment lines and `2` section markers).
- **Counting Note:** Alternative parsers that filter specific subsets (e.g., excluding legacy/unqualified/certain combinators) can produce lower totals (such as `2,497` / `2,482`); the figures above reflect the exact line-level parser definition stated here.
- **Method:** Deterministic Python script parsing `---types---` and `---functions---` sections, normalizing each `<name>#<hex_id> <body...>` declaration string (lowercase hex constructor ID), and comparing the exact 45 core declarations below between both files.
- **Limitations:** Textual TL schema equality confirms only that both repositories target identical Layer 234 wire definitions for these declarations; it does **not** prove identical code-generation output, serialization edge-case handling, or client runtime behavior (which will be evaluated separately in R2 and R4).

| # | Declaration | Kind | Constructor ID | Key Fields / Flags & Return Type | Result |
|---|---|---|---|---|---|
| 1 | `user` | Constructor | `#b1b8cc83` | `flags`, `flags2`, `min`, `bot_guard`, `bot_forum_sidebar`, `id`, `access_hash`, `linked_community_id`, ... (54 fields) -> `User` | Identical |
| 2 | `chat` | Constructor | `#41cbf256` | `flags`, `creator`, `left`, `deactivated`, `noforwards`, `id`, `title`, `version`, `migrated_to`, ... (16 fields) -> `Chat` | Identical |
| 3 | `channel` | Constructor | `#7ad15240` | `flags`, `flags2`, `broadcast`, `megagroup`, `min`, `forum`, `in_news`, `forum_sidebar`, `id`, `access_hash`, `linked_community_id`, `pinned_msg_id`, ... (55 fields) -> `Chat` | Identical |
| 4 | `userEmpty` | Constructor | `#d3bc4b7a` | `id` -> `User` | Identical |
| 5 | `chatEmpty` | Constructor | `#29562865` | `id` -> `Chat` | Identical |
| 6 | `chatForbidden` | Constructor | `#6592a1a7` | `id`, `title` -> `Chat` | Identical |
| 7 | `channelForbidden` | Constructor | `#17d493d5` | `flags`, `broadcast`, `megagroup`, `monoforum`, `id`, `access_hash`, `title`, `until_date` -> `Chat` | Identical |
| 8 | `inputPeerUser` | Constructor | `#dde8a54c` | `user_id`, `access_hash` -> `InputPeer` | Identical |
| 9 | `inputPeerChat` | Constructor | `#35a95cb9` | `chat_id` -> `InputPeer` | Identical |
| 10 | `inputPeerChannel` | Constructor | `#27bcbbfc` | `channel_id`, `access_hash` -> `InputPeer` | Identical |
| 11 | `inputPeerUserFromMessage` | Constructor | `#a87b0a1c` | `peer`, `msg_id`, `user_id` -> `InputPeer` | Identical |
| 12 | `inputPeerChannelFromMessage` | Constructor | `#bd2a0840` | `peer`, `msg_id`, `channel_id` -> `InputPeer` | Identical |
| 13 | `message` | Constructor | `#7600b9d3` | `flags`, `flags2`, `out`, `id`, `from_id`, `peer_id`, `date`, `message`, `media`, `entities`, `rich_message`, ... (51 fields) -> `Message` | Identical |
| 14 | `messageService` | Constructor | `#7a800e0a` | `flags`, `out`, `id`, `from_id`, `peer_id`, `date`, `action`, ... (17 fields) -> `Message` | Identical |
| 15 | `messageEmpty` | Constructor | `#90a6ca84` | `flags`, `id`, `peer_id` -> `Message` | Identical |
| 16 | `updatesTooLong` | Constructor | `#e317af7e` | (no fields) -> `Updates` | Identical |
| 17 | `updateShort` | Constructor | `#78d4dec1` | `update`, `date` -> `Updates` | Identical |
| 18 | `updateShortMessage` | Constructor | `#313bc7f8` | `flags`, `out`, `id`, `user_id`, `message`, `pts`, `pts_count`, `date`, ... (16 fields) -> `Updates` | Identical |
| 19 | `updateShortChatMessage` | Constructor | `#4d6deea5` | `flags`, `out`, `id`, `from_id`, `chat_id`, `message`, `pts`, `pts_count`, `date`, ... (17 fields) -> `Updates` | Identical |
| 20 | `updateShortSentMessage` | Constructor | `#9015e101` | `flags`, `out`, `id`, `pts`, `pts_count`, `date`, `media`, `entities`, `ttl_period` -> `Updates` | Identical |
| 21 | `updatesCombined` | Constructor | `#725b04c3` | `updates`, `users`, `chats`, `date`, `seq_start`, `seq` -> `Updates` | Identical |
| 22 | `updates` | Constructor | `#74ae4240` | `updates`, `users`, `chats`, `date`, `seq` -> `Updates` | Identical |
| 23 | `updates.state` | Constructor | `#a56c2a3e` | `pts`, `qts`, `date`, `seq`, `unread_count` -> `updates.State` | Identical |
| 24 | `updates.difference` | Constructor | `#b78fca40` | `flags`, `topics`, `new_messages`, `new_encrypted_messages`, `other_updates`, `chats`, `users`, `state` -> `updates.Difference` | Identical |
| 25 | `updates.differenceSlice` | Constructor | `#7c52f53` | `flags`, `topics`, `new_messages`, `new_encrypted_messages`, `other_updates`, `chats`, `users`, `intermediate_state` -> `updates.Difference` | Identical |
| 26 | `updates.differenceTooLong` | Constructor | `#4afe8f6d` | `pts` -> `updates.Difference` | Identical |
| 27 | `updates.differenceEmpty` | Constructor | `#5d75a138` | `date`, `seq` -> `updates.Difference` | Identical |
| 28 | `updates.channelDifference` | Constructor | `#d29de13d` | `flags`, `final`, `pts`, `timeout`, `topics`, `new_messages`, `other_updates`, `chats`, `users` -> `updates.ChannelDifference` | Identical |
| 29 | `updates.channelDifferenceTooLong` | Constructor | `#15b37781` | `flags`, `final`, `timeout`, `topics`, `dialog`, `messages`, `chats`, `users` -> `updates.ChannelDifference` | Identical |
| 30 | `updates.channelDifferenceEmpty` | Constructor | `#3e11affb` | `flags`, `final`, `pts`, `timeout` -> `updates.ChannelDifference` | Identical |
| 31 | `auth.sentCode` | Constructor | `#5e002502` | `flags`, `type`, `phone_code_hash`, `next_type`, `timeout` -> `auth.SentCode` | Identical |
| 32 | `auth.sentCodeSuccess` | Constructor | `#2390fe44` | `authorization` -> `auth.SentCode` | Identical |
| 33 | `auth.authorization` | Constructor | `#2ea2c0d4` | `flags`, `setup_password_required`, `otherwise_relogin_days`, `tmp_sessions`, `future_auth_token`, `user` -> `auth.Authorization` | Identical |
| 34 | `codeSettings` | Constructor | `#ad253d78` | `flags`, `allow_flashcall`, `current_number`, `allow_app_hash`, `allow_missed_call`, `allow_firebase`, `logout_tokens`, ... (10 fields) -> `CodeSettings` | Identical |
| 35 | `auth.bindTempAuthKey` | Method | `#cdd42a05` | `perm_auth_key_id`, `nonce`, `expires_at`, `encrypted_message` -> `Bool` | Identical |
| 36 | `messages.sendMessage` | Method | `#fef48f62` | `flags`, `no_webpage`, `silent`, `peer`, `reply_to`, `message`, `random_id`, `rich_message`, ... (23 fields) -> `Updates` | Identical |
| 37 | `messages.sendMedia` | Method | `#330e77f` | `flags`, `silent`, `peer`, `reply_to`, `media`, `message`, `random_id`, ... (22 fields) -> `Updates` | Identical |
| 38 | `messages.editMessage` | Method | `#b106e66c` | `flags`, `no_webpage`, `invert_media`, `peer`, `id`, `message`, `media`, `rich_message`, ... (13 fields) -> `Updates` | Identical |
| 39 | `upload.saveFilePart` | Method | `#b304a621` | `file_id`, `file_part`, `bytes` -> `Bool` | Identical |
| 40 | `upload.saveBigFilePart` | Method | `#de7b673d` | `file_id`, `file_part`, `file_total_parts`, `bytes` -> `Bool` | Identical |
| 41 | `upload.getFile` | Method | `#be5335be` | `flags`, `precise`, `cdn_supported`, `location`, `offset`, `limit` -> `upload.File` | Identical |
| 42 | `upload.file` | Constructor | `#96a18d5` | `type`, `mtime`, `bytes` -> `upload.File` | Identical |
| 43 | `upload.fileCdnRedirect` | Constructor | `#f18cda44` | `dc_id`, `file_token`, `encryption_key`, `encryption_iv`, `file_hashes` -> `upload.File` | Identical |
| 44 | `config` | Constructor | `#cc1a241e` | `flags`, `force_try_ipv6`, `fpnv_allowed`, `this_dc`, `dc_options`, `tmp_sessions`, ... (49 fields) -> `Config` | Identical |
| 45 | `dcOption` | Constructor | `#18b7a10d` | `flags`, `ipv6`, `media_only`, `tcpo_only`, `cdn`, `static`, `this_port_only`, `id`, `ip_address`, `port`, `secret` -> `DcOption` | Identical |

---

## Appendix B — Reproducible TL CRC32 Verification (`config#cc1a241e`)

### 1. Default CRC32 vs. Explicit `#hex` IDs

In Telegram's Type Language (TL), a combinator's 32-bit constructor ID is **by default** computed as the `CRC32` of its normalized signature when no `#hex` ID is explicitly specified. Published `.tl` schema files (`gotd/_schema/telegram.tl`, `kurigram/compiler/api/source/main_api.tl`) also embed explicit `#<hex>` IDs directly in each declaration.

### 2. Normalization Rules Applied Before CRC32 Hashing

1. Remove `#<hex_id>` from the combinator name and strip trailing `;`.
2. Remove zero-bit boolean flag fields matching `<field>:flags[0-9]*\.[0-9]+\?true` (since `flags.N?true` encodes no additional wire bytes beyond the `flags:#` bitfield).
3. Replace `<` and `>` in generic types (e.g., `Vector<DcOption>` → `Vector DcOption`).
4. Collapse consecutive whitespace to single spaces and trim.
5. Compute `zlib.crc32(normalized.encode("utf-8")) & 0xffffffff`.

*(Cross-check on `user#b1b8cc83` in Layer 234 using the exact same normalization yields `0xb1b8cc83`, confirming the normalization matches Telegram's TL compiler.)*

### 3. Input Signatures (`config`)

- **Layer 225 (`core.telegram.org/api/datacenter`, explicit ID `#cc1a241e`):**
  ```tl
  config#cc1a241e flags:# default_p2p_contacts:flags.3?true preload_featured_stickers:flags.4?true revoke_pm_inbox:flags.6?true blocked_mode:flags.8?true force_try_ipv6:flags.14?true date:int expires:int test_mode:Bool this_dc:int dc_options:Vector<DcOption> dc_txt_domain_name:string chat_size_max:int megagroup_size_max:int forwarded_count_max:int online_update_period_ms:int offline_blur_timeout_ms:int offline_idle_timeout_ms:int online_cloud_timeout_ms:int notify_cloud_delay_ms:int notify_default_delay_ms:int push_chat_period_ms:int push_chat_limit:int edit_time_limit:int revoke_time_limit:int revoke_pm_time_limit:int rating_e_decay:int stickers_recent_limit:int channels_read_media_period:int tmp_sessions:flags.0?int call_receive_timeout_ms:int call_ring_timeout_ms:int call_connect_timeout_ms:int call_packet_timeout_ms:int me_url_prefix:string autoupdate_url_prefix:flags.7?string gif_search_username:flags.9?string venue_search_username:flags.10?string img_search_username:flags.11?string static_maps_provider:flags.12?string caption_length_max:int message_length_max:int webfile_dc_id:int suggested_lang_code:flags.2?string lang_pack_version:flags.2?int base_lang_pack_version:flags.2?int reactions_default:flags.15?Reaction autologin_token:flags.16?string = Config;
  ```
- **Layer 234 (`gotd/_schema/telegram.tl` @ `0cf3869d` & `kurigram/compiler/api/source/main_api.tl` @ `d34d1290`, explicit ID `#cc1a241e`):**
  Adds `fpnv_allowed:flags.17?true` after `force_try_ipv6:flags.14?true`; full declaration:
  ```tl
  config#cc1a241e flags:# default_p2p_contacts:flags.3?true preload_featured_stickers:flags.4?true revoke_pm_inbox:flags.6?true blocked_mode:flags.8?true force_try_ipv6:flags.14?true fpnv_allowed:flags.17?true date:int expires:int test_mode:Bool this_dc:int dc_options:Vector<DcOption> dc_txt_domain_name:string chat_size_max:int megagroup_size_max:int forwarded_count_max:int online_update_period_ms:int offline_blur_timeout_ms:int offline_idle_timeout_ms:int online_cloud_timeout_ms:int notify_cloud_delay_ms:int notify_default_delay_ms:int push_chat_period_ms:int push_chat_limit:int edit_time_limit:int revoke_time_limit:int revoke_pm_time_limit:int rating_e_decay:int stickers_recent_limit:int channels_read_media_period:int tmp_sessions:flags.0?int call_receive_timeout_ms:int call_ring_timeout_ms:int call_connect_timeout_ms:int call_packet_timeout_ms:int me_url_prefix:string autoupdate_url_prefix:flags.7?string gif_search_username:flags.9?string venue_search_username:flags.10?string img_search_username:flags.11?string static_maps_provider:flags.12?string caption_length_max:int message_length_max:int webfile_dc_id:int suggested_lang_code:flags.2?string lang_pack_version:flags.2?int base_lang_pack_version:flags.2?int reactions_default:flags.15?Reaction autologin_token:flags.16?string = Config;
  ```

### 4. Normalized String & Computed CRC32 Output

Because `fpnv_allowed:flags.17?true` (along with the other `flags.N?true` fields) is stripped by Rule 2, **both Layer 225 and Layer 234 normalize to the identical string**:

```text
config flags:# date:int expires:int test_mode:Bool this_dc:int dc_options:Vector DcOption dc_txt_domain_name:string chat_size_max:int megagroup_size_max:int forwarded_count_max:int online_update_period_ms:int offline_blur_timeout_ms:int offline_idle_timeout_ms:int online_cloud_timeout_ms:int notify_cloud_delay_ms:int notify_default_delay_ms:int push_chat_period_ms:int push_chat_limit:int edit_time_limit:int revoke_time_limit:int revoke_pm_time_limit:int rating_e_decay:int stickers_recent_limit:int channels_read_media_period:int tmp_sessions:flags.0?int call_receive_timeout_ms:int call_ring_timeout_ms:int call_connect_timeout_ms:int call_packet_timeout_ms:int me_url_prefix:string autoupdate_url_prefix:flags.7?string gif_search_username:flags.9?string venue_search_username:flags.10?string img_search_username:flags.11?string static_maps_provider:flags.12?string caption_length_max:int message_length_max:int webfile_dc_id:int suggested_lang_code:flags.2?string lang_pack_version:flags.2?int base_lang_pack_version:flags.2?int reactions_default:flags.15?Reaction autologin_token:flags.16?string = Config
```

| Schema Version | Explicit ID in `.tl` | Computed `CRC32` of Normalized Signature | Match? |
|---|---|---|---|
| Layer 225 (`core.telegram.org/api/datacenter`) | `#cc1a241e` | `0xcc1a241e` | Exact Match |
| Layer 234 (`gotd/_schema/telegram.tl` & `kurigram/main_api.tl`) | `#cc1a241e` | `0xcc1a241e` | Exact Match |

**Conclusion:** `config#cc1a241e` keeps `#cc1a241e` in Layer 234 both because `fpnv_allowed:flags.17?true` is a `flags.N?true` zero-bit flag omitted from TL CRC32 calculation (so the CRC32 itself remains `0xcc1a241e`) and because `#cc1a241e` is explicitly written in the `.tl` declarations.
