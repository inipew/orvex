# PRB-C — Corrective Lifecycle Contract & Audit

**Stage:** PRB-C (Corrective Closure)  
**Audit Baseline:** `c23b64ef9c5f219b6f67bb4fe5e42fc7d47ad19b`  
**Scope:** Close the remaining lifecycle coordination gap between `Runner.Run` / `OnAuthenticated` and `orderedShutdown`, without changing Phase 0–3 designs, pinned `gotd/td`, or introducing a second runtime/executor/event bus.

---

## 1. Audit of Current Implementation (`c23b64e`)

```mermaid
sequenceDiagram
    participant Main
    participant Runner
    participant Hook as OnAuthenticated
    participant Dispatcher
    participant Shutdown
    participant Tracker
    participant SQLite

    Main->>Runner: Run()
    Runner->>Hook: OnAuthenticated()
    Hook->>Dispatcher: Create and Start()
    Note over Hook,Dispatcher: Komposisi masih berlangsung

    Main->>Shutdown: SIGTERM
    Shutdown->>Runner: StopUpdates()
    Shutdown->>Runner: Cancel + Join()

    Note over Shutdown,Runner: Join bisa timeout

    Shutdown->>Dispatcher: Ambil Dispatcher
    Shutdown->>Tracker: Close()
    Shutdown->>SQLite: Close()
    Hook->>Dispatcher: Publish / Close()
```

### Deviations Found
1. **No in-flight `OnAuthenticated` barrier during shutdown:**  
   When `Runner.Run` join timed out (`runnerJoined == false`), `orderedShutdown` called `takeDispatcherForShutdown()`, saw `lc.disp == nil`, and proceeded to `TaskTracker.Close()` while `onAuthenticated` was still running. If `onAuthenticated` subsequently finished creating `Dispatcher`, it closed `Dispatcher` **after** `TaskTracker` had already been closed.
2. **`TaskTracker.Close` was attempted while `OnAuthenticated` was still active:**  
   Under a hook join timeout, `onAuthenticated` can still hold/use `TaskTracker` and SQLite-backed controllers; closing `TaskTracker` before in-flight hooks have finished violates dependency order.
3. **Shutdown coordinator idempotency & explicit 8-step sequence:**  
   `orderedShutdown` must explicitly close the shutdown gate first (`closeShutdownGate()`), wait for in-flight hooks bounded by `shutCtx` after `Runner.Run` join, and guard `TaskTracker.Close` on `hooksJoined` and `pools.Close` on `runnerJoined && hooksJoined && dispJoined && trackerJoined`.
4. **Acceptance test coverage (`C-01`–`C-13`):**  
   `c23b64e` lacked explicit separate deterministic tests for `C-06` (shutdown before callback), `C-09` (hook still active at deadline → `TaskTracker` & SQLite NOT closed), and `C-12` (repeated/concurrent shutdown idempotency).

---

## 2. Authoritative Component Ownership & Contracts

| Component | Responsibility | Constraint |
| --- | --- | --- |
| Production Runtime (`cmd/orvex`) | Owns composition, shutdown gate, and 8-step shutdown sequence | Single lifecycle coordinator; no second runtime |
| `tgadapter.Runner` | Owns `telegram.Client`, auth, `peers.Manager`, `updates.Manager` | Does not own or close `Dispatcher` |
| `OnAuthenticated` hook | Constructs `ClassAHandler` & `Dispatcher`, starts `Dispatcher` | Must check shutdown gate on entry and before publish; tracked as active lifecycle work |
| `runtime.Dispatcher` | Bounded sharded update admission and execution | Must be closed before `TaskTracker` |
| `runtime.TaskTracker` | Bounded cooperative background tasks | Must be closed after `Dispatcher` and only when no hook is active; closed before SQLite |
| `sqlite.Pools` | Runtime SQLite writer & reader pools | Closed **only** when `Runner`, in-flight hooks, `Dispatcher`, and `TaskTracker` have all joined |
| `zap.Logger` | Redacting structured logging | `Sync()` called last |

---

## 3. Concurrency & In-Flight Hook Barrier Contract

`liveComposition` owns a single `sync.Mutex` (`mu`) protecting:
- `shutdownStarted bool`: set to `true` by `closeShutdownGate()` at step 1 of shutdown.
- `inFlightHooks int`: incremented on `enterHook()` only if `!shutdownStarted` and `ctx.Err() == nil`; decremented in `defer leaveHook()`.
- `hooksDone chan struct{}`: created on demand by `waitInFlightHooks(shutCtx)` when `inFlightHooks > 0` and closed by `leaveHook()` when `inFlightHooks` drops to `0`.
- `disp managedDispatcher`: published under `mu` only if `!shutdownStarted && ctx.Err() == nil`. If `shutdownStarted || ctx.Err() != nil` after `disp.Start()`, `onAuthenticated` closes the unpublished `Dispatcher` immediately before returning.

---

## 4. Authoritative 8-Step Shutdown Sequence

```mermaid
flowchart TD
    A["Production Runtime"] --> B["Initialize Config, Logger, SQLite"]
    B --> C["Initialize Stores, Plugins, TaskTracker"]
    C --> D["Create Runner"]
    D --> E["Runner.Run"]
    E --> F["OnAuthenticated"]
    F --> G{"Shutdown gate open?"}
    G -->|No| H["Reject composition"]
    G -->|Yes| I["Build ClassAHandler"]
    I --> J["Create Dispatcher"]
    J --> K["Start Dispatcher"]
    K --> L{"Shutdown gate still open?"}
    L -->|No| M["Close unpublished Dispatcher"]
    L -->|Yes| N["Publish Dispatcher"]
    N --> O["Start accepting updates"]

    P["SIGINT / SIGTERM / Runtime failure"] --> Q["Close shutdown gate"]
    Q --> R["Stop accepting new updates"]
    R --> S["Cancel Runner"]
    S --> T["Join Runner and in-flight hooks"]
    T --> U["Close Dispatcher"]
    U --> V["Close TaskTracker"]
    V --> W["Close SQLite pools"]
    W --> X["Sync Logger"]
```

Bounded by a single shared `shutCtx` (`ORVEX_SHUTDOWN_TIMEOUT`):

1. **Close shutdown gate** (`closeShutdownGate()`): reject new `OnAuthenticated` callbacks and new `Dispatcher` publications.
2. **`Runner.StopUpdates(shutCtx)`**: stop accepting new updates and stop `updates.Manager`.
3. **Cancel `runCtx` + join `Runner.Run`**: cancel startup/client context and wait for `runDone` bounded by `shutCtx` (`runnerJoined`).
4. **Join in-flight `OnAuthenticated` hooks** (`waitInFlightHooks(shutCtx)`): wait for any already-entered composition hook bounded by `shutCtx` (`hooksJoined`).
5. **`Dispatcher.Close(shutCtx)`**: take published `Dispatcher` under `mu` and close it bounded by `shutCtx` (`dispJoined`).
6. **`TaskTracker.Close(shutCtx)`**: **only if `hooksJoined && dispJoined`**, cancel and join tracked tasks bounded by `shutCtx` (`trackerJoined`). If any hook or `Dispatcher` failed to stop, skip `TaskTracker.Close` so active dependents are not broken.
7. **`SQLite pools.Close()`**: **only if `runnerJoined && hooksJoined && dispJoined && trackerJoined`**.
8. **`logger.Sync()`**: last step, called once by `orderedShutdown` (never duplicated by early-exit defer). Because `zap.Logger` and `observability.RingBuffer` are concurrency-safe, best-effort `Sync()` at Step 8 is safe even if a timed-out component logs before process exit, flushing shutdown diagnostics while preserving primary errors.

---

## 5. Acceptance Matrix (`C-01` – `C-13`)

| ID | Scenario | Required Outcome |
| --- | --- | --- |
| `C-01` | Normal startup | All components initialized in dependency order |
| `C-02` | Authentication succeeded | `Dispatcher` created and published once; duplicate hook rejected |
| `C-03` | Authentication failed | No `Dispatcher` created; `TaskTracker` and SQLite cleaned up |
| `C-04` | `Dispatcher` creation failed | `Runner` stops; `TaskTracker` and SQLite cleaned up |
| `C-05` | `Dispatcher.Start` failed | Unpublished `Dispatcher` closed; `TaskTracker` and SQLite cleaned up |
| `C-06` | Shutdown before callback | `OnAuthenticated` rejected without constructing `Dispatcher` |
| `C-07` | Shutdown while callback running (finishes before deadline) | Shutdown waits for hook, closes `Dispatcher` before `TaskTracker`, then SQLite |
| `C-08` | Shutdown after `Dispatcher` published | `StopUpdates` → `Runner.Run` join → `Dispatcher.Close` → `TaskTracker.Close` → `pools.Close` |
| `C-09` | Runner/hook join timeout while callback active | `TaskTracker` and SQLite NOT closed; timeout error returned; late hook cleans up unpublished `Dispatcher` |
| `C-10` | `Dispatcher.Close` timeout | `TaskTracker` and SQLite are NOT closed |
| `C-11` | `TaskTracker.Close` timeout | SQLite NOT closed |
| `C-12` | Repeated or concurrent shutdown | Idempotent via `sync.Once` / mutex; no double-close or race |
| `C-13` | Live pipeline | Update flows `Runner` → `Dispatcher` → `ClassAHandler` → `Registry` → `TGResponder` |
