# HashBooks — Catalog Scaling, Seeding & Search Quality Plan

> Reconciled architecture plan for giving HashBooks the **full Open Library catalog locally from Day 1** — pairing a **500k–1.5M hot L1 RAM catalog** (`6–15 µs` type-ahead search) with an immutable, read-only **L2 local NVMe archive (`ol-archive.bin`, ~2–4 GB)** covering all ~20M Open Library editions, ISBNs, descriptions, and cold search in `< 0.5–3 ms` — while preserving **0 external Go dependencies**, **backwards-compatible TLV persistence (`PZW1`/`PZS1`, `v1_golden`)**, and **predictable single-VPS operational headroom**.

---

## 1. Realistic Sizing & Deployment Tiers

Real-world catalog data shows that **coverage of actual reader demand** matters far more than raw ISBN count:

- **Active reading graph:** The UCSD Goodreads dataset (876k real readers, 228.6M shelf entries) contains **1.52M unique works** and **2.36M editions**.
- **Long-tail inflation:** Goodreads' 9–10M+ core works and Open Library's 20M+ editions are heavily padded with zero-reader stubs, historical scans, government serials, and duplicate printings.
- **Proven playbook (StoryGraph, Fable, Hardcover):** Seed a filtered high-signal core (500k–1.5M works) and grow organically via CSV imports and live L2 lookups.

### Three-Tier Lookup Architecture (Full Open Library Locally From Day 1)

```text
L1 — Hot RAM (internal/store)          500k–1.5M popular works · 0–1 canonical edition/work
     ~250–650 MiB RAM                  6–15 µs live type-ahead search (/add, /shelf)
            │
            ▼  (miss on ISBN, edition picker, description hydration, or Enter-key cold search)
L2 — Local Immutable Archive (NVMe)    ALL ~20M OL editions, ISBNs, descriptions & cold index
     ol-archive.bin (~2–4 GB disk)     0.3–0.5 ms key pread · ~2–5 ms cold search · ~20–30 MiB RAM
     O_RDONLY · 0 locks · 0 WAL        Built offline monthly by cmd/hb-seed, swapped atomically
            │
            ▼  (miss: last ~30 days' new releases, KDP/ASIN-only, Audible durations)
L3 — Live APIs (< 5% of traffic)       Open Library (≤ 3 req/s) + optional Google Books / Audnexus
     Lazy cover JPEG fetches           Covers cached locally in data/covers/<sha256>.jpg
```

**Why `ol-archive.bin` is *not* a mutable Tier 2 B-tree:** Mutable on-disk B-trees require page splits, buffer pools, latches, WAL, and crash recovery (5k–15k LOC). `ol-archive.bin` is written **once offline** per month and opened **`O_RDONLY`** (~250 LOC reader in pure Go stdlib):
- **Header + 4 read-only sections** (`16 KiB` `flate`-compressed TLV blocks + sorted `4 KiB` index pages + tiny in-RAM sparse fence pointers):
  1. **`Works` (keyed by numeric `OLWorkNum uint32`):** Stores work fields, `SeedPopularity`, `Description`/`Subjects`/`Series`, and all `Editions[]` together so one lookup (`2 pread`s, `~0.3 ms`) powers Edition Picker + lazy description hydration + materialization into L1.
  2. **`ISBN13 uint64 → (OLWorkNum, OLEditionNum)`:** Canonicalized ISBN-13 sorted table (`16 B/entry`, `~1.2 MiB` RAM fence pointers for 20M ISBNs; `3 pread`s, `~0.4 ms`) — eliminates >95% of Open Library API calls during CSV imports.
  3. **`OLEditionNum uint32 → OLWorkNum`:** Direct `/books/OL...M` lookup (`8 B/entry`, `~0.6 MiB` RAM fence pointers).
  4. **Cold Inverted Postings (optional section for Enter-key `/add` fallback):** Reuses HashBooks' delta-varint postings + skip pointers on NVMe (`~2–5 ms`, `~20–30 MiB` RAM vocab fence pointers) so obscure titles beyond the hot 1M RAM catalog still resolve locally with zero Open Library HTTP calls.
- Because `ol-archive.bin` is a reproducible read-only build artifact from public dumps, it requires **zero** locks, **zero** WAL, and **zero** backups (and scales horizontally by putting the same file behind a thin internal HTTP wrapper for multi-cell hosting).

### Memory & Operational Reality

Steady-state L1 `Work` slots (`48 B`) + `Edition` slots (`84 B`) + text arenas + identifier `idHash` tables (each doubling to `64 MiB` past 4.19M entries) + search postings total `~160–250 MiB` at 500k works, `~500–750 MiB` at 1.5M works, and `~2–3+ GiB` at 5M works — *before* user libraries, `WorkMeta`, or peak transient allocations during startup search rebuild, compaction, and backup verification.

With `ol-archive.bin` serving the full ~20M Open Library catalog from NVMe, L1 RAM stays lean and fast across two deployment tiers:

1. **Launch Tier (500k–1.5M hot L1 works + full ~20M L2 `ol-archive.bin` on NVMe):** Full Open Library coverage on day 1 with comfortable steady-state, startup, compaction, and backup headroom on a single 2–4 GiB VPS.
2. **Large Catalog Tier (2M–5M hot L1 works):** Unlocked if needed after adding a derived disposable search-index sidecar, cold `WorkMeta` tier, structural live backup verification, and lazy per-user library files (see [product-roadmap.md](product-roadmap.md#7-storage-scaling-path-lazy-per-user-files--incremental-backups-superseding-tier-2-b-tree)).

---

## 2. Four Non-Negotiable Architecture Rules (Reconciled Review)

1. **Resolve work identity and edition identity independently before shipping a seed.**
   - *Importer fix (`internal/catalog/importer.go`):* An unknown valid ISBN/ASIN must **not** silently fall through to a local title/author match and attach a conflicting seeded edition (e.g., mapping an audiobook ASIN onto a seeded paperback) while discarding `RawJSON`. Resolve unknown identifiers remotely (or via an offline alias index), attach the verified edition to the matched work, or retain unresolved edition evidence; when matching by title/author only without edition evidence, prefer `EditionID = 0` over a wrong edition.
   - *Web `/add` fix (`internal/web/handlers.go`, `add.html`):* Fix `toAddHitViews` / `handleAddPost` so a remotely discovered edition for an existing local work (`Work.ID != 0, Edition.ID == 0`) is materialized rather than silently replaced by the first local edition; also wire local ISBN lookup into live `/add` search (instead of bypassing `SearchCombined`'s ISBN path).
   - *Shared Open Library key normalization:* Share one canonical `olID()` normalizer (`/works/OL...W`, `/books/OL...M`, `/authors/OL...A`) across `hb-seed`, `internal/catalog`, and `internal/web` (preserving legacy keys such as `OL12345M` in `v1_golden` on decode). Validate ISBN checksums and ISBN10↔ISBN13 equivalence at ingestion.
   - *Dedicated identity lookup:* Replace the importer's `SearchWorks(title, 100)` call (which exceeds `highDFTopK = 64` and triggers exhaustive high-DF fallback scans) with a dedicated identity lookup API so relevance tuning cannot silently alter import deduplication.

2. **Launch with immutable `SeedPopularity` and preserve `highDFTopK` exactness.**
   - Pack `popularity uint16` into the existing **48-byte `workSlot`** by packing `pace` (2 bits), `focus` (2 bits), `hasAuthors` (1 bit), and `classified` (1 bit) into a single `flags uint8` — **0 extra bytes/work** in RAM. Persist as additive TLV **tag 11** on `model.Work` (keeping existing wire tags 1–10 untouched and `v1_golden` 100% compatible; omit internal ranking priors from user JSON exports).
   - **Never mutate `Work` via WAL on every shelf add/rating** — mutating popularity in place without invalidating base postings breaks `highDFTopK`'s exactness proof and causes massive write amplification. Launch with static `SeedPopularity` (derived from Open Library edition/rating/cover signals); introduce dynamic local reader popularity later as an atomic, periodically rebuilt ranking generation published together with a fresh `highDFTopK` cache.
   - Place `SeedPopularity` inside the existing lexicographic comparator (`phrase quality → exact tokens → title coverage → cross-field → SeedPopularity → -titleLen → -workID`), **never** as an unconstrained additive score that could promote prefix-only matches above exact-token matches.
   - Assign dense `WorkID`s in **deterministic descending `SeedPopularity` order** during offline bootstrap so `maxScoreCandidates = 4096` truncation naturally favors canonical works over study guides and homonyms.

3. **Build seed snapshots offline without incremental search repacks.**
   - Do **not** implement `cmd/hb-seed` as a loop calling `PutWork`/`PutEdition` (at `searchDeltaLimit = 4096`, 500k–5M works would trigger 122–1,220 full search repacks).
   - Implement a narrow, store-owned bulk snapshot builder inside `internal/store` that reuses the real TLV codec and validation, suppresses incremental search maintenance during construction, writes all works before editions with deterministic dense IDs starting at 1, emits a verified `PZS1` snapshot + empty `wal.log` + build manifest (dump dates, hashes, counts, filter stats), and validates by reopening cleanly.
   - Strictly separate **Bootstrap** (creating a fresh empty installation) from **Refresh** (identity-preserving updates/appends to an existing installation — never overwrite a populated store's snapshot with reassigned `WorkID`s).

4. **Prove operational capacity ceilings (startup, compaction, live backup, recovery) before scaling catalog size.**
   - **Decouple compaction from search rebuilds (`internal/store/snapshot.go`):** Stop triggering a full `rebuildSearch()` inside `Compact()` whenever `deltaDocs != 0`; use search-specific incremental repack criteria, make compaction thresholds proportional to snapshot size, instrument `walMu` wait latency, and turn `search_build.go` `uint32` arena panics into explicit admission errors before committing writes.
   - **Prevent live backup verification from OOMing `serve`:** `hashbooks backup` currently runs full `store.VerifyBackup` (decoding a second full store + rebuilding search) on the same machine while `serve` is resident. Split verification into:
     - **Structural online check** (default for live `hashbooks backup`: streaming TLV framing + CRC32 + `totp.key` presence in `O(1)` RAM).
     - **Full semantic verification** (`hashbooks verify`: full decode + search + invariant check run on an isolated verifier / restore-drill host).
   - **Budget disk & recovery honestly:** Account for ~3× snapshot disk headroom during compaction (`snapshot.bin`, `snapshot.prev.bin`, `snapshot.tmp`) plus WAL, backups, and covers; note that `snapshot.prev.bin` is a salvage fallback, not a gapless PITR guarantee after WAL truncation.

---

## 3. Metadata Hygiene & Multi-Source Enrichment

- **Sparse, lazy `WorkMeta` with explicit hydration:**
  - `cmd/hb-seed` does **not** bulk-populate `Description` / `Subjects` into `map[uint32]model.WorkMeta` (~1.5 KiB/work would cost `~7.5 GiB` at 5M works).
  - Track metadata completeness/freshness explicitly (so a series-only or classification-only `WorkMeta` does not suppress description hydration) and hydrate missing details asynchronously on reader views with coalescing, bounded queues, and backoff.
  - Extract a lightweight `GetSeries()` accessor so `ListBooks` series filtering never touches cold descriptions, and fix `SimilarWorks` not to award similarity points when both works have `PaceUnknown` / `FocusUnknown`.
  - When active `WorkMeta` exceeds retained-byte/GC budgets, spill cold description/subject blobs into a **derived, rebuildable** generation file (`workmeta.<gen>.bin` with 64-bit offsets, lengths, and CRC32 checksums + bounded LRU cache) regenerated from authoritative `snapshot.bin` + `wal.log` — never blocking on disk I/O under `catalogMu`.
- **1 canonical edition per seeded work (or 0 when unreliable):**
  - Emit at most 1 best edition per seeded work (valid checksummed ISBN13 + cover ID + page count), permitting `EditionID = 0` rather than seeding bad page counts or durations.
  - Track `editionText` / `workText` allocated, live, and dead bytes separately and trigger arena reclamation before approaching the `uint32` (4 GiB) cap.
- **Contributor role classification & narrator preservation (offline catalog curation):**
  - Open Library frequently packs non-authors into `Work.Authors` (translators, illustrators, editors, forewords, adaptors, duplicate/mojibake spellings, fictional characters, publisher/study-guide spam, and **audiobook narrators** — e.g., `Marguerite Gavin`, `Kirby Heyborne`, `Robert Bathurst`, `Cassandra Campbell`, `Francois Chau`, `Sarah Fields`, `Kathe Mazur` in Tier 1).
  - Offline role-classification passes **must include `narrator` as an explicit role** alongside `primary_author`, `co_author`, `translator`, `illustrator`, `editor`, `foreword_or_intro`, `adaptor`, `duplicate_same_person`, and `unrelated_or_spam` — so audiobook narrators are moved out of `Work.Authors` and **preserved on audiobook `Edition.Contributors` (`Role: "narrator"`)** rather than discarded as `unrelated_or_spam` (powering the clickable Narrators view in [product-roadmap.md](product-roadmap.md#3-longitudinal-book-record--literary-depth-high-priority)).
- **Fix Open Library rate limiting before adding secondary L2 providers:**
  - Apply provider-level rate limiting across **all** Open Library request paths (respecting Open Library's published ≤3 req/s identified-client guidance with operational contact info, backoff, negative caching, and bounded queues) rather than `8 req/s` scoped only to imports.
  - Introduce a provider-neutral `Resolution` abstraction before adding optional, config-gated secondary adapters (**Google Books API** for new releases/ISBN misses, **Audnexus / Apple Books** for audiobook ASINs/narrators/durations) with explicit provenance/precedence rules so secondary sources never overwrite verified identifiers or reparent editions.
  - Enforce a strict public-only metadata allowlist on CSV crowd backfill so `RawJSON`, private notes, reviews, shelves, and tags can never leak into global catalog records or external enrichment calls.

---

## 4. Phased Implementation Plan & Exit Criteria

| Phase | Deliverable | Exit Criterion |
|---|---|---|
| **0 — Baseline** | Real Open Library dump sample, memory accounting, peak RSS & recovery harness | Measured bytes/work, bytes/edition, peak rebuild RSS, and cold-open time on real data |
| **1 — Identity Correctness** | Shared `olID()` normalization, ISBN checksum/equivalence, independent edition resolution in importer, `/add` remote-edition + local-ISBN fixes, dedicated importer identity lookup | Zero silent substitution of conflicting editions; regression tests pass under `-race` |
| **2 — Static Popularity** | 48 B packed `workSlot` + additive TLV tag 11 (`SeedPopularity`), lexicographic comparator, `SimilarWorks` unknown-facet fix | `v1_golden` untouched + exhaustive `TestHighDFExactEquivalence` across thresholds, limits, and repacks |
| **3 — Offline Bootstrap & Local L2 Archive (`internal/olarchive`, `cmd/hb-seed`)** | Streaming Open Library dump join/filter + store-owned L1 bulk snapshot builder (`PZS1` + manifest) + read-only immutable L2 `ol-archive.bin` (`Works+Editions+Meta`, `ISBN13`, `EditionNum`, optional cold postings) + `catalog` L2 integration | Reproducible 500k–1.5M L1 snapshot + full ~20M-edition `ol-archive.bin` built offline, independently verified, `< 0.5 ms` ISBN/edition/meta lookup with 0 OL API calls |
| **4 — Operational Hardening** | Decouple `Compact()` from `rebuildSearch()`, structural vs. semantic backup verification, OL provider-level rate limiter (≤3 req/s), arena capacity metrics & non-panicking search limits | Startup, compaction, live backup, and restore drills pass within real VPS memory/latency budgets |
| **5 — Launch Catalog** | 500k–1.5M filtered works, sparse `WorkMeta`, 0–1 reliable edition/work, `/add` preferred-edition projection | Real `/add` live-search p99 `< 1 ms` + golden relevance suite (`Dune`, `1984`, `The Hobbit`, `Pride and Prejudice`, `Shōgun`, `三体`, `ノルウェイの森`, `أولاد حارتنا`, ISBNs) passes |
| **6 — Organic Growth** | Async lazy `WorkMeta` hydration with freshness state, `GetSeries()` split, edition alias lookup | Measured RAM growth stays bounded under sustained imports and browsing |
| **7 — Large-Scale Tier (2M–5M+)** | Derived disposable search-index sidecar, derived cold `workmeta.<gen>.bin` tier, periodic dynamic popularity generations (alongside lazy per-user files) | Combined 2M–5M catalog + multi-user workload passes steady-state, restart, compaction, and backup gates |
| **8 — Secondary L2 Providers** | Provider-neutral `Resolution` + optional Google Books / Audnexus / Apple Books adapters with strict provenance & public-only allowlists | Measurable drop in unresolved CSV imports with zero metadata corruption or privacy leaks |
