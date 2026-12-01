# D13 — Security and Reliability Strategy

**Project:** ORVEX  
**Workstream:** R6 — Go Userbot Architecture Proposal  
**Deliverable ID:** D13  
**Master Specification:** [`research.md`](../../research.md)  
**Companion Documents:** [`08-architecture-proposal.md`](08-architecture-proposal.md) (D09), [`13-architecture-decision-records.md`](13-architecture-decision-records.md) (D14)  
**Date:** `2026-12-01`  
**Status:** Complete (Pending Review)

---

## 1. Session Storage Security, Permissions & Key Lifecycle (`sessionstore`)

Because `gotd/td`'s `session.FileStorage` writes plaintext JSON (`AuthKey`, `DCs`) via non-atomic `os.WriteFile(f.Path, data, 0600)` (where `0600` only applies on creation), ORVEX implements a dedicated `session.Storage` adapter separating five distinct guarantees:

1. **Encryption at Rest & Envelope Format (`R6-C5`):** Encrypt serialized `session.Data` using **AES-256-GCM** in a versioned binary envelope:
   - `[Version: 1B (0x01)] || [KeyID: 8B (SHA-256(key)[:8])] || [Nonce: 12B] || [Ciphertext + 16B GCM Tag]`, with `AAD = Version || KeyID`.
   - **Unique Nonce:** Generate a fresh 96-bit (`12`-byte) nonce via `crypto/rand.Read` on **every** `StoreSession` write (never reuse a nonce under the same key).
   - **Key Lifecycle & Rotation:** Load primary 32-byte key from `ORVEX_SESSION_KEY_FILE` (or env/keyring); keyfile must reside outside the repo, inside a `0700` directory with `0600` file permissions. Support optional `ORVEX_SESSION_PREV_KEY_FILE` during rotation: `LoadSession` matches `KeyID` against primary/previous keys, and on successful decrypt with the previous key immediately re-encrypts and persists under the primary key.
   - **Missing / Wrong Key Failure:** Fail fast at startup (`ErrSessionKeyMissing` / `ErrSessionDecryptFailed`); never silently overwrite or delete the encrypted session file.
2. **Atomicity & Symlink Safety (`R6-C2`):** Verify via `os.Lstat` that neither the session directory nor target file is a symlink (`ModeSymlink`). Create a same-directory temp file exclusively (`O_CREATE|O_EXCL|O_WRONLY`, `0600`), write the envelope, and atomically replace via `os.Rename`.
3. **Durability:** Call `f.Sync()` on the temporary file before closing/renaming, and `dir.Sync()` on the parent directory after `os.Rename` where supported by the OS.
4. **Separate Directory vs. File Permissions (`R6-C2`):**
   - **Session & keyfile directories:** `0700` (owner rwx/search; enforced via `os.MkdirAll(dir, 0700)` + `os.Chmod(dir, 0700)`). Never apply `0600` to directories.
   - **Session & key files:** `0600` (owner rw; enforced via explicit `os.Chmod(..., 0600)` on temp files and pre-existing target files).
5. **Failure Handling:** On write, `Chmod`, or `Sync` failure, remove the temporary file and leave the previous valid session file untouched.

---

## 2. Authorization, Access Control & Attack Surface Reduction

- **Least-Privilege Sudo (`addsudo` + `addscmd`):** Adapted from Userge—sudo users can only execute explicitly allowlisted commands, never owner-only commands.
- **No Dynamic Code Execution:** Rejects Ultroid's runtime `pip install`, Userge's runtime `git` plugin loader, and default-enabled `eval`/`exec`/`term`/`bash`.
- **Log Redaction (`observability`):** Redact `AuthKey`, session payloads, phone numbers, 2FA passwords, and sensitive message bodies from structured logs; keep `tgtrace` disabled in production.
- **Plugin Panic Isolation:** Wrap every plugin handler execution in `recover()` so an unexpected panic logs a sanitized error and never crashes the MTProto session.

---

## 3. Reliability, Update Recovery & Graceful Shutdown

- **MTProto Session Safety:** Never run duplicate main sessions on the same `auth_key` when `tmp_sessions <= 1` (preventing `406 AUTH_KEY_DUPLICATED` per R1). Never disconnect the `telegram.Client` on `FLOOD_WAIT`.
- **Method-Scoped `FLOOD_WAIT` Policy (`C4-Next`):** `tgadapter.FloodWaitMW` keys cooldowns by TL `TypeID()`. Pre-flight checks `overflowUntil` and `cooldowns[id]` under lock (sleeping up to `MaxFloodWaitSleep` or `ctx.Done()`, failing fast above it). When concurrent RPCs fail with `FLOOD_WAIT(d)`, `FloodWaitMW` purges expired entries first; if `id` exists or `len(cooldowns) < maxMethods`, it atomically extends `cooldowns[id] = max(existing, now+d)`. If `cooldowns` is full of active entries (including concurrent race completions), it **never evicts active cooldowns**—instead atomically setting `overflowUntil = max(overflowUntil, now+d)` (failing closed / holding new requests until `now >= overflowUntil`, then auto-recovering). Already in-flight wire requests cannot be recalled.
- **Update Recovery & Bootstrap Integrity (`updates.Manager` + `BeforeRunDrop` + `StopOnApplyError: true` + `ClassAAckDeadline`):** Delegate `pts`/`qts`/`seq`/channel gap recovery to `gotd` with **`BeforeRun: updates.BeforeRunDrop`** and **`StopOnApplyError: true`**.
  - **Initial Bootstrap Distinction (`C1-Final4`):** `updatestore` persists the **initial baseline** and **initialization marker** (`init_completed`) in one atomic SQLite transaction (`writeDB`). On a **fresh installation** (no **initialization marker**, no **existing checkpoint**), `UpdatesGetState` establishes the **initial baseline** (pre-baseline updates are not guaranteed to be replayed; bootstrap failure leaves the marker unset and fails startup). On a **previously initialized installation** (**initialization marker** present) with a missing, corrupt, or invalid checkpoint, ORVEX **must fail closed** (explicit not-ready state; never silently re-bootstrap as fresh). On a valid **existing checkpoint**, `BeforeRunDrop` + startup `getDifference` (`Forget: false`) reconciles missed updates. Class A checkpoint protection begins **only** after the **initial baseline** is persisted and `Manager.Run` enters its active loop.
  - **Bounded Synchronous Class A Acknowledgment (`C1-Final5`):** Class A updates are acknowledged synchronously within a bounded total **`ClassAAckDeadline`** covering queue admission/wait + worker scheduling + handler execution + completion acknowledgment. Expiry triggers **handler cancellation** via `context.Context` and returns an apply error to `updates.Manager` (`StopOnApplyError: true`); **late completion** cannot turn a reported timeout into success. Note the four distinct states: (1) **handler cancellation** requested (`ctx.Done()`), (2) handler actually stopped, (3) external side effect completed, and (4) acknowledgment delivered to `updates.Manager`. Because `context.Context` cancellation cannot forcibly stop arbitrary Go code or undo committed external side effects, handlers **must be idempotent** and guard duplicate external side effects at the domain/handler level (never claiming exactly-once; noting `gotd`'s channel-difference caveat for unsequenced forwards to common state). ORVEX handlers **must not** use negative `Pts`/`Qts`/`Seq` metadata from `getDifference`/`getChannelDifference` for ordering or state advancement, and **must still process the update payload**.
- **Graceful Shutdown Sequence:** On `SIGINT`/`SIGTERM`, cancel root `ctx` -> drain `TaskTracker` (with bounded shutdown timeout) -> stop `runtime.Dispatcher` -> stop `tgadapter.Runner` (`Client.Run`) -> flush/close SQLite `store`.
  - **Supersession Note:** The early high-level shutdown summary above is superseded by the authoritative Phase 3 and `PRB-A` shutdown contract (`docs/design/phase3-runtime-design.md` and `docs/design/production-runtime-design.md`): `Runner.StopUpdates` -> cancel `runCtx` & join `Runner.Run` -> `Dispatcher.Close` -> `TaskTracker.Close` -> SQLite `pools.Close` -> `logger.Sync`.
