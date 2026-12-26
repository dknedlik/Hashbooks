# HashBooks — Lazy Per-User Libraries & Idle Eviction Plan (v5 — Final Agreed Plan With GPT-6.3-Astra)

> **Status:** **Stages 1–6 implemented & verified** (all 9 packages green under `-race`, `0 issues.` lint, hot `ViewLibrary` at `0 allocs/op`, 10k-user cold open `44.9 ms` / `6.72 MiB` live heap). **Next:** Deep adversarial hardening pass (`FuzzUserLibraryFileLoad` prolonged run + `FuzzSnapshotV2Manifest` + `FuzzUserGenPathAndFilename` + `FuzzSalvageV2CorruptStore`, frozen `v2_golden` wire fixtures, byte/section corruption sweep, 64-goroutine torture chaos, 25k-user scale/GC proof) + final **GPT-6.3-Astra** cross-model audit over Stages 3–6 & hardening.

> **Design verdict:** Keep the single globally ordered WAL, binary-search lookups over sorted per-user slices, four strictly validated global high-water counters, active-import summary, and pre-admission pinning. Replace mutable `<id>.bin` overwrites with **immutable per-user `PZU1` file generations referenced by a versioned `PZS1` v2 snapshot manifest**, treating uncommitted runtime eviction generations as disposable across crashes.

---

## 1. Core Guarantees & Honest Complexity Bounds

- **Pure Go stdlib only** (`go.mod` stays zero-dependency).
- **100% backwards-compatible with `v1_golden` and WAL-only legacy stores** (including `./data/`): `PZS1` v1 reader and untagged `opLog` legacy recovery stay intact; old binaries fail closed on `PZS1` v2.
- **Bounded resident user memory:** `Catalog` (works, editions, `search.idx`) and `Accounts` (users, identities, sessions, MCP tokens) remain hot in RAM. Resident per-user libraries are bounded by `UserIdleTTL` and `MaxResidentUsers` (plus flush concurrency/byte caps) via a resident-only LRU structure.
- **Honest startup complexity:** Startup cost is `catalog + search.idx + accounts + slot descriptors + WAL scan + libraries touched by WAL since last Compact()` (+ legacy migration on first upgrade from v1). It is *not* strictly `O(active users)` if 100k distinct users wrote to the WAL since the last compaction; periodic compaction bounds WAL user spread.
- **Zero global `[]location` slices in RAM:** Eliminates `s.books`, `s.reads`, `s.logs`, `s.jobs` (~240 MB at 10k users, ~2.4 GB at 100k users).

---

## 2. Eliminating Global `[]location` Slices & Strict Global ID Invariants

### 2.1 Four High-Water Counters + Per-User Binary Search
- `Store` maintains committed `maxBookID`, `maxReadID`, `maxLogID`, `maxJobID` (`uint32`, mutated only on **publication** or **recovery**, NEVER during `staging`).
- Inside each resident `userLibrary`:
  - `lib.books`, `lib.reads`, `lib.logs` keep their **1-based sentinel at index 0** (`ID` strictly ascending from index 1).
  - `lib.jobs` remains **0-based with no sentinel** (`ID` strictly ascending from index 0). Lookup helpers return `(idx uint32, found bool)` — never using `0` as a "not found" sentinel.
  - All per-user ID lookups use `slices.BinarySearchFunc` (`O(log N)`, zero extra maps, zero extra GC pointers).
- **Strict invariants (matching existing `assignID` semantics):**
  - New allocations use widened arithmetic `committedMax + uint64(added[op]) + 1`, rejecting overflow past `math.MaxUint32`.
  - Updates require the record to exist in the caller's own library; an explicit ID `> maxID` returns `ErrNotFound` (cannot create holes); an explicit ID in `1..maxID` absent from the caller's library returns `ErrForbidden` without touching any foreign user's slot.
  - Recovery rejects any encoded ID `> maxID + 1` as `ErrCorrupt` (never blind `max()`).
  - Preserve existing error precedence (`ErrForbidden` vs `ErrNotFound` for nonexistent user supplying an existing foreign ID on `putBookText`, `putLibraryNote`, `putImportRow` — check global `id` ownership before/alongside user existence where existing tests expect it, or document & test exact precedence).

### 2.2 Self-Routing WAL (`opLog`) & Legacy Migration
- Add an **internal WAL-only wrapper** for `opLog` carrying additive TLV **tag 6 = `UserID`** (avoiding expanding every resident `model.ProgressLog` struct!).
- All new `opLog` WAL frames write tag 6 = `UserID` and validate during recovery that the encoded owner matches the resolved `ReadThrough` parent (never silently falling back on a mismatch).
- **Legacy untagged `opLog` recovery (covers v1 snapshots, WAL-only legacy stores like `./data/`, and mixed WALs):**
  - During `Open` on a v1 snapshot or WAL-only store (when `snapshotVersion <= 1`), maintain a temporary dense `legacyReadOwner []uint32` from the very start of snapshot/WAL loading (populated on every `opRead` seen in snapshot or WAL) so any untagged `opLog` (`tag 6 == 0`) resolves its owner in O(1) and is freed immediately after `Open` finishes!

---

## 3. On-Disk Formats: Immutable `PZU1` Generations & `PZS1` v2 Manifest

### 3.1 Immutable Per-User Generation Files: `users/<id%256>/<id>.<gen:016x>.bin`
- **Strictly immutable & replace-only:** Every flush allocates a strictly monotonic store-wide generation ID `gen := s.lastGen.Add(1)` (rejecting overflow before `math.MaxUint64`; `0` means no persisted generation).
  - `opGlobalSeq` persists `lastGen` (captured under `walMu` AFTER all Phase B flushes complete, guaranteeing `persistedLastGen >= max(all manifest gens)`).
  - On `Open`, recovery validates `opGlobalSeq.lastGen >= max(all manifest gens)` AND advances `s.lastGen` past any valid `snapshot.prev.bin` manifest generations as well, preventing collisions with preserved salvage files or restored backups.
  - **Pre-write generation pinning & race-free GC:** Store-level `genMu` exclusively owns `{currentGens, prevGens, activeGens[userID], genPins}`. Every newly allocated `(userID, gen)` is pinned in `s.genPins` (under `genMu`) **BEFORE** creating or renaming its file, and unpinned only when `activeGens[userID]` is atomically updated under `genMu` (or on write failure). Generation GC is serialized under `gcMu` and **enumerates on-disk candidate files in `users/*` FIRST**, THEN takes a single atomic retention snapshot of `{currentGens} ∪ {prevGens} ∪ {activeGens} ∪ {genPins}` under `genMu`, and deletes ONLY enumerated candidates absent from that retention set — any file created after enumeration is untouched, and any file present during enumeration is already pinned or published!
- **Wire format (`PZU1` v1, little-endian):**
  - Fixed 64-byte header:
    - `[0:4]` magic `"PZU1"`, `[4:6]` version `uint16 = 1`, `[6:8]` flags `uint16` (`0` reserved)
    - `[8:12]` `userID uint32`, `[12:20]` `gen uint64`, `[20:28]` `includedLSN uint64`
    - `[28:32]` `bookCount`, `[32:36]` `readCount`, `[36:40]` `logCount`, `[40:44]` `jobCount`
    - `[44:48]` `smartShelfNext uint32`, `[48:52]` `activeImportCount uint32`
    - `[52:64]` reserved (`0`)
  - Body: length-prefixed `[op byte][len uint32][TLV payload]` records (only user-library opcodes allowed; duplicate-section/order validation enforced; preserves deleted manual/smart-shelf semantics, sparse text/reasons/notes, `smartShelfNext` even when 0 shelves remain, and import-row `RawJSON`).
  - Trailer: 4-byte IEEE CRC32 over header + body.
- **Isolated bounded decoder (`decodeUserLibraryFile`):**
  - Does NOT call `applyPayload` and NEVER mutates store-wide counters, LSN, accounts, or active-import indexes.
  - Validates exact magic, version, flags==0, reserved==0, matching `(userID, gen, includedLSN, byteLen, crc32)` against the expected descriptor, counts bounded against file size before allocation, strictly ascending IDs per primary type, parent existence & ordering, reconstructed child lists, exact `activeImportCount` matching decoded jobs, and zero trailing bytes.
- **Durable publication:** Create bucket dir (`users/<id%256>`) if needed, write `os.CreateTemp(bucketDir, ".u-<id>-*.tmp")` → `Write` → `Sync` → `Close` → `os.Rename` → recursive `syncDir` on bucket dir (and `users/` + root dir when newly created!).

### 3.2 Versioned `PZS1` v2 Snapshot Manifest (100% Backwards-Compatible With `v1_golden`)
- Keep `PZS1` magic `"PZS1"` and **bump snapshot format version to `2`** for per-user manifests while retaining the complete **v1 reader** (with its `recCounts` and 12-byte raw per-user trailers) untouched!
  - Old binaries fail closed on v2 (`ErrCorrupt` / unsupported version).
  - `v1_golden` opens identically, passes `TestGoldenWireCompatibility` (keeping logical `recordCounts()` separate from physical inline counts!), and `regenGoldenV1()` is guarded so it cannot accidentally overwrite `v1_golden` with a v2 snapshot.
- **`PZS1` v2 grammar (strictly separated snapshot-only opcodes; WAL-valid opcodes frozen):**
  - Keep explicit constants `snapVersionV1 = 1` (used by `bulk.go` `SeedBuilder` for 0-user catalog seeds and v1 legacy reader) and `snapVersionV2 = 2` (used by `Compact()` and `Backup()`).
  - Header (`PZS1`, ver `2`, `snapshotLSN`) + `recCounts` (logical totals for compatibility + catalog/account counts; rejects inline user records in v2!).
  - `opGlobalSeq` (snapshot-only, exactly once): `maxBookID`, `maxReadID`, `maxLogID`, `maxJobID`, `lastGen uint64`.
  - Catalog & Account records (works, workMeta, editions, users — without v1's 12-byte inline library trailers — identities, sessions, tokens).
  - `opUserGen` (snapshot-only, at most once per `userID`, strictly ascending `userID`, only for users with persisted state — including sequence-only `smartShelfNext > 0`!):
    - `(userID uint32, gen uint64, includedLSN uint64, byteLen uint64, crc32 uint32, bookCount uint32, readCount uint32, logCount uint32, jobCount uint32, activeImportCount uint32)`
  - Trailing IEEE CRC32.
- **Authoritative presence invariant:**
  - If `userID` has a manifest descriptor (`gen != 0`), its file `users/<u%256>/<u>.<gen>.bin` MUST exist and match `(userID, gen, includedLSN, byteLen, crc32)` — missing/corrupt/stale returns **`ErrCorrupt`**, NEVER an empty library!
  - Only a user with `gen == 0` (no persisted state, including `smartShelfNext == 0`) starts with an empty library.

---

## 4. Concurrency, Lock Graph, Pinning, Eviction & Lifecycle

### 4.1 Per-User Slot (`userSlot`) & Lazy Coordination
- `s.libs` holds `[]*userSlot` (append-only under `libsMu`; never copies mutex-bearing structs).
- Each `*userSlot` carries:
  - `id uint32`
  - `stateMu sync.Mutex` (strict leaf lock — microseconds only, NEVER held across I/O or any other lock)
  - `state uint8` (`stateCold`, `stateLoading`, `stateHot`)
  - `loading *loadAttempt` (lazily allocated immutable `{done chan struct{}, err error}` — cleared to `nil` on completion; waiters retain their own pointer to `attempt`, eliminating retry error races!)
  - `pins int32`, `lastAccess int64` (monotonic clock offset), `dirty bool`, `lastMutLSN uint64`
  - `activeImportCount uint32` (exact count of `ImportPending` + `ImportRunning` jobs for this user)
  - `flushMu sync.Mutex` (serializes disk flushes for this user)
  - `mu sync.RWMutex` + `lib *userLibrary` (`nil` when `stateCold`)
  - *(Note: per-user generation descriptors `s.activeGens[userID]` and `s.currentGens[userID]` live on `Store` under `genMu`, NOT on `userSlot`!)*
- Track **resident users** in a dedicated resident-only doubly-linked LRU (`lruMu` + `residentCount` + `residentBytesEst`, touched only on hydrate/evict/access-promotion — NEVER scanning all `N` cold users!) and **dirty users** in a `dirtyUsers map[uint32]struct{}` guarded by a strict leaf `dirtyMu`.
- **Single synchronization protocol for `dirty`, `lastMutLSN`, `dirtyUsers`, and generation maps:**
  - `slot.stateMu` exclusively owns per-slot runtime state: `slot.state`, `slot.loading`, `slot.pins`, `slot.lastAccess`, `slot.dirty`, `slot.lastMutLSN`, `slot.activeImportCount`.
  - `dirtyMu` (pure leaf lock, never calls into any other lock) exclusively owns `s.dirtyUsers map[uint32]struct{}`.
  - `genMu` (pure leaf lock, never calls into any other lock) exclusively owns `{currentGens, prevGens, activeGens[userID], genPins}` — so Generation GC reads `activeGens` under `genMu` alone without touching any `slot.stateMu`.
  - Allowed nesting: `slot.stateMu → dirtyMu` and `slot.stateMu → genMu` (never reversed, never across I/O, never across two slots).
  - Every mutation publication sets `slot.lastMutLSN = frameLSN`, `slot.dirty = true`, and inserts `userID` into `dirtyUsers` in one `slot.stateMu → dirtyMu` critical section (while `slot.mu.Lock()` is held).
  - Every flush completion updates `activeGens[userID]` + unpins `(userID, gen)` under `genMu`, and re-checks `slot.lastMutLSN == snapLSN` to clear `slot.dirty = false` + delete `userID` from `dirtyUsers` in one `slot.stateMu → dirtyMu` critical section. Zero races and zero lost dirty entries!

### 4.2 Deadlock-Free Lock Hierarchy (Preserves `ViewLibrary` Callback Contract!)
`ViewLibrary` callbacks are explicitly allowed to read `catalogMu.RLock()` and `accountsMu.RLock()` while holding `slot.mu.RLock()`. Therefore:
- **Iron rules:**
  1. **NEVER** acquire `slot.mu` while holding `catalogMu.Lock()` or `accountsMu.Lock()`.
  2. **NEVER** hydrate from disk or wait on `loadAttempt.done` while holding `walMu`, `catalogMu`, `accountsMu`, `libsMu`, `slot.stateMu`, `dirtyMu`, or `genMu`.
  3. **NEVER** acquire `walMu` while holding `slot.flushMu`.
  4. Preserve existing `accountsMu → libsMu` (account creation) and `searchMu → catalogMu` (search) ordering.
  5. `slot.stateMu` may nest ONLY into pure leaf locks `dirtyMu` or `genMu` (never reversed, never across I/O); `dirtyMu` and `genMu` never acquire any other lock.
- **`VerifyInvariants()` consistency & deadlock safety:**
  - On a live `Store`: pre-hydrate and pin any cold users outside `walMu` (looping until all `1..N` users are hot & pinned), then acquire `walMu` (blocking concurrent commits; if a new user was created before `walMu` was acquired, release `walMu`, hydrate that user, and re-acquire `walMu`!). Once all users are hot under `walMu`, zero concurrent mutations can occur, so `VerifyInvariants()` verifies a 100% consistent point-in-time snapshot with zero false positives and zero lock inversions, then unpins all users after releasing `walMu`!
  - On offline `VerifyBackup`: runs single-threaded on an unshared `newStore` with zero concurrent writers.

### 4.3 Unified Operation Routing & Pre-Admission Pinning
- Introduce ONE exhaustive `recordUser(op byte, rec any, explicitUser uint32) (uint32, bool)` covering every single library mutation (`PutUserBook`, `PutReadThrough`, `AppendProgress`, `PutUserBookText`, `PutReadThroughReason`, `PutProgressNote`, `PutUserShelf`, `DeleteUserShelf`, `PutSmartShelf`, `DeleteSmartShelf`, `PutImportJob`, `PutImportRow`).
- **Write path:**
  1. Admit operation under lifecycle `opWG` (`enterOp()`).
  2. If user-library op: resolve `userID`, call `slot, err := s.pinHotLibrary(userID)` **BEFORE** calling `groupCommit` / `directCommit`, store `slot` on `commitReq`, and `unpinLibrary(slot)` immediately when `req.done` receives its result (so the group-commit leader draining subsequent batches does NOT keep earlier callers' pins held!).
  3. `groupAccesses()` builds old-value conflict keys strictly from `req.slot.lib` (never touching foreign libraries!).
  4. **Fix latent bug in `allocationID()`:** include `*smartShelfRecord` so byte-limit batch splits reset its speculatively assigned smart-shelf ID cleanly!
  5. During `publishing`: apply mutation under `slot.mu.Lock()`, update `slot.lastMutLSN = frameLSN`, `slot.dirty = true`, `dirtyUsers[userID]`, `activeImportCount`, and `max*ID` atomically before releasing `slot.mu.Unlock()`. On WAL error, leave all committed state unchanged and preserve poisoning/rollback semantics!

### 4.4 Eviction Protocol (Clean + Dirty Runtime Generations)
- Configurable via `Options`: `UserIdleTTL time.Duration` (default `0` in `store.Open`; CLI `serve` defaults to `30m` via `-user-idle-ttl`), `MaxResidentUsers int` (default `0` = unlimited; CLI `-max-resident-users`), plus `MaxConcurrentFlushes` (default `max(2, runtime.NumCPU()/2)`) to bound simultaneous serialization memory!
- **Candidate selection:** Pop oldest unpinned entries from the resident-only LRU (`idle` or `residentCount > MaxResidentUsers`).
- **Clean fast path (`!dirty`):** Under `slot.stateMu`, verify `stateHot && pins == 0 && !dirty` → set `stateCold`, `slot.lib = nil`, remove from resident LRU. (~50 ns, zero I/O!)
- **Dirty eviction path:**
  1. Pin slot (`pins++`) under `stateMu`, acquire flush semaphore + `slot.flushMu.Lock()`.
  2. Re-check `dirty` under `stateMu`.
  3. Capture serialized `PZU1` bytes + `snapLSN := slot.lastMutLSN` + exact counts under `slot.mu.RLock()` (bounded buffer, not retained in pools if oversized). Release `slot.mu.RUnlock()`.
  4. Allocate new `gen := s.lastGen.Add(1)` and **pin `(userID, gen)` in `s.genPins` under `genMu` BEFORE writing**, then write + `Sync` + atomic `Rename` `users/<u%256>/<u>.<gen>.bin` + recursive `syncDir` (`defer unpinGen` on error).
  5. Under `genMu`: atomically publish `s.activeGens[userID] = newDesc` (leaving `s.currentGens[userID]` untouched for checkpoint GC!) and remove `(userID, gen)` from `s.genPins` (now protected by `s.activeGens[userID]`).
  6. Under `slot.stateMu → dirtyMu`: release temp slot pin; if `slot.lastMutLSN == snapLSN`, mark `dirty = false`, remove from `dirtyUsers`, and if `pins == 0` still eligible, set `stateCold`, `slot.lib = nil`! If a newer write arrived (`lastMutLSN > snapLSN`), keep `dirty = true`, `stateHot`.
  7. Note on **crash safety & `DisableSync`**: Runtime eviction generations are **disposable across crash** until `Compact()` records them in `snapshot.bin` v2! During live process execution, hydrating a cold user reads its descriptor from `s.activeGens[userID]` under `genMu` (which equals `s.currentGens[userID]` if untouched since checkpoint, or the verified runtime eviction generation if evicted since checkpoint — guaranteed valid in-process because the WAL write already succeeded in-process before eviction!).

### 4.5 Shutdown & Lifecycle Coordination (`Close()`)
- Add `closing atomic.Bool` + `opWG sync.WaitGroup` (with `enterOp()` checking `!closing` under a tiny `closeMu` so no new `opWG.Add(1)` races `opWG.Wait()`!).
- `Close()` sequence:
  1. Set `closing = true` (rejects new operations, stops background evictor ticker).
  2. Under `walMu`: mark WAL/store closed (`wal = nil`), release `walMu`.
  3. Wait for ALL admitted filesystem operations (`opWG.Wait()` — covering evictor, hydrations, flushes, compactions, backups, and `sidecarWG`) **without holding `walMu`**.
  4. Close `walFile` and release exclusive `LOCK` **last**.
  5. Safe under concurrent `Close()` calls.

---

## 5. Crash Recovery, Compaction, Generation GC, Backup & Salvage

### 5.1 Crash Recovery (`store.Open`)
1. Acquire exclusive `LOCK`; **BEFORE any temp cleanup, check for `.backup.incomplete` and reject immediately with `ErrCorrupt`** (preventing opening an interrupted backup!). Then clean stale temp files (`snapshot.tmp`, `snapshot.prev.tmp`, `.search.idx-*.tmp`, `users/*/.u-*.tmp`).
2. Decode `snapshot.bin`:
   - **If v1 monolithic:** decode inline user libraries into `stateHot`, mark `dirty = true` (`s.currentGens[u].gen = 0`), populate `legacyReadOwner` if reads exist.
   - **If v2 manifest:** decode Catalog + Accounts + `opGlobalSeq` + `opUserGen` descriptors; allocate `s.libs[1..N]` in `stateCold` and populate `s.currentGens[u] = s.activeGens[u] = desc` (and `activeImportUsers` from `desc.activeImportCount > 0`). Validate every `desc.includedLSN <= snapshotLSN` and `opGlobalSeq.lastGen >= max(all manifest gens)` (and advance `s.lastGen` past any valid `snapshot.prev.bin` manifest gens too!).
3. Replay `wal.log` frames with `LSN > snapshotLSN` **in exact LSN order** (no skipped-frame holes, no ahead-of-checkpoint user files!):
   - Every user-library op hydrates `slot` from `s.currentGens[userID]` (if `stateCold`), applies the op strictly validating catalog references and `max*ID` bounds, updates `lastMutLSN`, `dirty`, `dirtyUsers`, and `activeImportCount`.
   - Zero chance of loading a future user generation ahead of its catalog dependencies, zero chance of `DisableSync` inconsistency, zero active-import divergence!
4. After recovery finishes: GC any unreferenced `users/*/*.bin` files not referenced by `snapshot.bin` OR `snapshot.prev.bin`!

### 5.2 `Compact()` (Per-User Coverage Proof & Generation GC)
Checkpoint invariant for every user `u`:
`selectedGen(u).includedLSN >= lastMutationForUser(u, checkpointLSN)` AND `selectedGen(u).includedLSN <= checkpointLSN`, and `selectedGen(u)` represents `u`'s exact state at `checkpointLSN`!
1. **Phase A (outside `walMu`):** Snapshot `dirtyUsers` keys, flush each dirty user via `flushUser(slot)` (producing immutable `PZU1` generations with `includedLSN <= currentLSN`).
2. **Phase B (inside `walMu`):**
   - Flush any newly-dirtied users in `dirtyUsers` (typically 0–2 hot users).
   - Now every user `u` has `!dirty` and a durable `s.activeGens[u]` matching `u`'s exact state at `snapLSN = s.lsn.Load()` (or `gen == 0` if genuinely empty with `smartShelfNext == 0`).
   - Collect the exact manifest of `s.activeGens` descriptors; write `snapshot.tmp` (v2) → `Sync` → read/verify `snapshot.tmp` → preserve `snapshot.prev.bin` (recording `s.prevGens = oldCurrentGens` under `genMu` for GC!) → atomic `Rename` `snapshot.tmp` → `snapshot.bin` → `syncDir` → truncate `wal.log`.
   - Under `genMu`, promote `s.currentGens = manifestGens`.
   - Release `walMu`.
3. **Phase C (outside `walMu`, under `opWG`):**
   - Refresh `search.idx` (when `deltaDocs == 0`).
   - Run **Generation GC** serialized under `gcMu`: **enumerate on-disk `users/*/*.bin` candidates FIRST**, THEN take one atomic retention snapshot under `genMu` of `{currentGens} ∪ {prevGens} ∪ {activeGens} ∪ {genPins}`, then delete ONLY enumerated candidates absent from that retention set.

### 5.3 Non-Blocking Hot Backups (`Store.Backup`), Read-Only Verification & Salvage
- **Backup protocol (Immutable Generations + `genPins` + Incomplete Marker — zero link/copy work under `walMu`!):**
  1. Admit under `opWG`; create `outDir` exclusively (rejecting pre-existing `snapshot.bin`, `wal.log`, `users/`, or `.backup.incomplete`), immediately write + `Sync()` `outDir/.backup.incomplete`, and call **`syncDir(outDir)`** so the incomplete marker is durable BEFORE any backup files are staged!
  2. Phase A (outside `walMu`): preflush dirty users in `dirtyUsers`.
  3. Phase B (inside `walMu`):
     - Flush any newly-dirtied users so every user has `!dirty` at `backupLSN = s.lsn.Load()`.
     - Write & verify `outDir/snapshot.tmp` (v2 manifest referencing exact `(userID, gen, includedLSN, byteLen, crc32)` with `includedLSN <= backupLSN`).
     - Register all referenced `(userID, gen)` pairs in `s.genPins` (under `genMu`, preventing Generation GC from deleting them!).
     - Copy `totp.key` (under `totpMu`) and write `outDir/wal.tmp` (empty WAL staged as `.tmp` so an interrupted backup can NEVER look like a valid empty WAL-only store!).
     - **Release `walMu`!**
  4. Phase C (outside `walMu`, `defer unpinGens(refs)`):
     - For each referenced `(userID, gen)`: hardlink (`os.Link`, falling back to independent file copy on `EXDEV`) `src/users/<b/u>.<gen>.bin` → `outDir/users/<b/u>.<gen>.bin` (replace-only immutable inodes; add `-copy` option if independent non-hardlinked copy is desired).
     - Recursively `syncDir` all created `outDir/users/*`, `outDir/users`, and `outDir`.
     - **Atomic completion sequence:** `os.Rename(outDir/wal.tmp, outDir/wal.log)` → `os.Rename(outDir/snapshot.tmp, outDir/snapshot.bin)` → **`syncDir(outDir)`** (ensure `snapshot.bin` is durable BEFORE removing marker!) → `os.Remove(outDir/.backup.incomplete)` → `syncDir(outDir)`!
- **Incomplete-backup rejection guard (both `VerifyBackupStructural` and `VerifyBackup`):**
  - Reject any directory containing `.backup.incomplete`, `snapshot.tmp`, or `wal.tmp`, OR containing any `users/` files without a v2 `snapshot.bin`!
- **`VerifyBackupStructural(dir)` (Read-Only, O(1) RAM):**
  - Enforces the incomplete-backup guard, then streams `snapshot.bin` (v1 or v2), `wal.log`, and `totp.key`.
  - For v2: verifies **every single manifest-referenced user file** exists at its exact path, matches `(userID, gen, includedLSN, byteLen, crc32)`, has valid `PZU1` header + TLV framing, and strictly enforces **`includedLSN <= snapshotLSN`** (NOT WAL-inclusive LSN!).
- **`VerifyBackup(dir)` (100% Read-Only — NEVER calls `Open()`!):**
  - Enforces the incomplete-backup guard, then uses read-only `newStore` + `readSnapshot` + `scanWAL` (zero writes, zero `LOCK`, zero temp deletion, zero `search.idx` creation!).
  - **Memory bound:** For clean post-compaction / hot backups (`wal.log` empty), decodes and verifies **one user library at a time** (O(1) user memory) using temporary **global ID bitsets** (~3.75 MB for 30M IDs) to verify zero duplicate global IDs and exact `1..max*ID` coverage across all users, plus full foreign-key (`WorkID`/`EditionID`), child-list, smart-shelf, and active-import validation! When `wal.log` is non-empty, retains only users touched by `wal.log` during replay and streams all untouched cold users one at a time afterward.
- **`InspectDir(dir)`:** Reports snapshot version, manifest user-file count, missing/corrupt referenced user files, and WAL state.
- **`SalvageDir(dir, outDir)`:** Reconstructs a single coherent store from the best valid checkpoint (`snapshot.bin` or `snapshot.prev.bin` + its exact matching `PZU1` generations!) + longest valid WAL prefix, verifies invariants, and publishes a clean self-contained destination (never mixing files from different histories, never silently substituting empty libraries for missing referenced generations!).

---

## 6. Web, Catalog & CLI Integration
- **Active import recovery (`internal/web/import_queue.go`):**
  - `Store.ActiveImportUsers() []uint32` returns a sorted copy of users with `activeImportCount > 0`.
  - Start import recovery **before** starting workers (or coordinate cleanly), propagate hydration errors (never silently discard staged CSVs when `ViewLibrary` fails!), and iterate in deterministic ascending `userID` order.
  - Add a bounded job-level library pin/lease option (`PinLibrary(userID)` / release) or keep per-call pins cleanly without holding catalog-layer locks across cold hydration (`internal/catalog/importer.go`!).
- **Audit all `_ = s.st.ViewLibrary(...)` callers (`internal/web/handlers.go`, etc.):** Check and surface real hydration/corruption errors (`500` / error flash) instead of silently rendering empty shelves or `404`s!
- **Bootstrap & CLI guards:**
  - `internal/store/bulk.go` (`checkEmptySeedDir`) and `cmd/hb-seed`: reject directories containing non-empty `users/` subdirectories!
  - `cmd/hashbooks/main.go`: add `-user-idle-ttl` (env `HB_USER_IDLE_TTL`, default `30m`), `-max-resident-users` (env `HB_MAX_RESIDENT_USERS`, default `0`), wire evictor cleanly to `Store.Close()`.

---

## 7. Phased Implementation Order & Mandatory Verification Gate

Every stage leaves a fully working, tested, recoverable store (passing `gofmt`, `go build`, `go vet`, `staticcheck`, `golangci-lint`, and `go test -race ./...`):

1. **Stage 1 — Self-Routing WAL (`opLog` tag 6 wrapper) & Latent Smart-Shelf Fix (monolithic v1 snapshot intact):**
   - Add WAL-only `opLog` tag 6 (`UserID`) without growing `model.ProgressLog` + temporary dense `legacyReadOwner []uint32` for v1/WAL-only untagged log recovery (mirroring `./data/`).
   - Fix latent `*smartShelfRecord` staging rollback bug in `allocationID()` + boundary test.
2. **Stage 2 — ID Routing & Mutation Publication Refactor (monolithic v1 snapshot intact):**
   - Replace `s.books`/`s.reads`/`s.logs`/`s.jobs` with `max*ID` counters + per-user binary search (0-based `jobs`, 1-based `books`/`reads`/`logs`).
   - Add unified `recordUser`, update `groupAccesses()`, update `VerifyInvariants()` (with global ID bitsets), pin `bulk.go` explicitly to `snapVersionV1 = 1`, and update `TestOracle`, `TestSIGKILLCrashRecovery`, `TestGroupCommitColdDependencies`.
3. **Stage 3 — Isolated `PZU1` Codec, Bounded Decoder, Fuzzer & Lifecycle/GC Primitives:**
   - Implement `users/<b/u>.<gen>.bin` encoder, isolated bounded decoder, recursive dir-sync publication, `FuzzUserLibraryFileLoad`, `opWG`/`Close()` lifecycle draining, and `genMu`/`genPins`/`gcMu` generation retention.
4. **Stage 4 — `PZS1` v2 Manifest + Generation-Aware Backup, Read-Only Verify, Inspect & Salvage (enabled together atomically, eager load until Stage 5):**
   - Implement `PZS1` v2 writer/reader (keeping v1 reader + `TestGoldenWireCompatibility` + `regenGoldenV1()` guard), `opGlobalSeq` (`lastGen`), `opUserGen`, per-user coverage `Compact()`, Generation GC (enumerate-first), non-blocking `genPins` hot hardlink backup (with `.backup.incomplete` guard in `Open()`/`Verify*` + `wal.tmp`/`snapshot.tmp` + `syncDir` before removing marker), manifest-checking `VerifyBackupStructural` (`includedLSN <= snapshotLSN`), read-only bitset `VerifyBackup`, `InspectDir`, and coherent `SalvageDir` — switching `Compact()` to v2 ONLY once all five paths are generation-aware! During Stage 4, `Open()` eagerly loads all v2 user generations into `stateHot` so the store remains 100% functional until Stage 5 enables lazy cold hydration.
5. **Stage 5 — Pinning, Singleflight Hydration, Resident-Only LRU Eviction & Background Evictor:**
   - Switch `Open()` on v2 manifests to `stateCold` + immutable `loadAttempt` singleflight hydration, pre-admission pinning on all reads/writes, `slot.stateMu → dirtyMu`/`genMu` sync protocol, resident-only LRU + dirty registry, bounded flush concurrency, `VerifyInvariants()` pre-hydrate + `walMu` snapshot check, and background idle evictor.
6. **Stage 6 — Web, Importer, Seed & CLI Integration + Full Adversarial Hardening:**
   - Wire `ActiveImportUsers()`, audit & fix all `_ = ViewLibrary` callers, update `bulk.go`/`hb-seed` `users/` emptiness guard, add `-user-idle-ttl` / `-max-resident-users` CLI flags, and execute the full adversarial test suite (50k-step `TestOracle` in both sync modes, `TestSIGKILLCrashRecovery`, fault injection on user-file writes/syncs/renames/links/GC, concurrent compact+evict+backup+close chaos, and 10k-user scale/GC benchmark!).
