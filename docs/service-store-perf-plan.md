# HashBooks — Service & Store Request-Path Optimization Plan

> **Status:** Design spec based on **Claude Opus 5.5 (High)** full-stack `pprof` measurements (Apple M1 Max, Go 1.27.5).
> **Scope:** `internal/service/` and read-only catalog helpers in `internal/store/` (zero WAL/snapshot/eviction wire format changes, zero `internal/model/` changes, zero external dependencies).
> **Companion doc:** [html-rendering-optimization.md](html-rendering-optimization.md) covers `internal/web/` rendering, SVG, gzip, and static landing-page optimizations.

---

## 1. Why This Matters (Measured Full-Stack `pprof`)

Opus 5.5's vertical `HTTP → web → service → store` CPU and heap profiles revealed that on `/shelf` and `/book/{id}`, **data-layer materialization and sorting — not HTML rendering — dominate request cost**:

| Route (Benchmark) | Current Time | Current Allocs | Dominant Service / Store Bottleneck (`pprof`) |
|---|---:|---:|---|
| `/shelf` 48 (`BenchmarkSSRShelfPage`) | `0.50 ms` | `2,898` (`777 KB`) | **`service.ListBooks` ~55% CPU** (`slices.SortFunc` moving ~260 B `BookSummary` structs by value = **~29%**); **`store.getWork`/`getEdition` string copies = ~71% of handler allocs** (materializes all 500 books before paging to 48) |
| `/shelf?show=all` 500 (`BenchmarkSSRShelf`) | `0.79 ms` | `5,796` (`1.39 MB`) | Same value-sort + per-card `GetWork`/`GetEdition` lock-and-copy overhead |
| Live `/shelf` (`BenchmarkLiveSearchShelf`) | `0.51 ms` | `4,375` (`577 KB`) | Runs full `ListBooks` (materializing all 500 books) on every keystroke |
| `/book/{id}` (`BenchmarkSSRBook`) | `0.47 ms` | `3,401` (`205 KB`) | **`service.SimilarWorks` = ~36% of total `/book/{id}` CPU** (runs up to 12 `SearchWorks(q, 32)` calls = up to **384 full `model.Work` allocations** just to score numeric bitmasks and keep 6!) |

Every millisecond shaved here directly increases sustained requests/sec per vCPU on rented VPS iron and keeps Go GC pause times flat under multi-user load.

---

## 2. Hard Invariants

1. **Zero lock-ordering regressions:** `slot.mu.RLock()` and `catalogMu.RLock()` are **never** held simultaneously by the new fast paths (snapshot compact pointer-free user records inside `ViewLibrary`, release `slot.mu.RLock()`, then filter/materialize under `catalogMu.RLock()`).
2. **100% Go memory safety:** Zero `unsafe`, zero escaping live pointers from `store` arenas past `catalogMu.RLock()`.
3. **Exact behavioral parity:** Every sort order (`added_desc`, `updated_desc`, `finished_desc`, `rating_desc`, `title_asc`, and series-number default sort), tie-breaker (`UserBook.ID` ascending), filter predicate, `Total` count, `Offset`/`Limit` slice, and `SimilarWorks` score/tie-breaker MUST remain 100% identical to today — enforced by side-by-side equivalence tests across all filter/sort combinations.
4. **Zero external dependencies & zero wire changes:** `go.mod`, `PZS1`, `PZU1`, `WAL`, `v1_golden`, and `OLA1` remain untouched.

---

## 3. Concrete Optimizations

### S1 — `service.ListBooks`: Eliminate Unnecessary Copies, Sort 16-Byte Keys, Page *Before* Materializing (`internal/service/library.go`, `internal/store/catalog.go`)

**What `ListBooks` (`internal/service/library.go:835–975`) wastes today:**
1. Calls `s.librarySnapshot(userID, needReads, false, false)` (`:796`), which:
   - Allocates and discards `v.Shelves()` on every call.
   - Copies every `UserBook` into a `libraryBook` struct containing a `[]ReadThroughDetail` slice (allocating a slice per book whenever `YearFinished != 0 || Sort == "finished_desc"`, purely to compute a single `model.Date` `LastFinished` and `yearMatch bool`!).
2. Calls `s.summary(b)` (`:870`) for **every** book in the library (500 to 10,000+), acquiring `catalogMu.RLock()` twice per book (`GetWork` + `GetEdition`) and heap-allocating `Work.Key`, `Work.Title`, `Work.Authors` slice + author strings, `Edition.Title`, `OpenLibraryKey`, `ISBN13`, `ISBN10` — **before** knowing whether the book even passes facet/page/year filters or lands on the requested page!
3. Sorts the full `[]BookSummary` (~260 B per element) by value in `slices.SortFunc`, copying 260 B structs ~`N log N` times.
4. Inside the `title_asc` and series comparators (`:949, :962`), calls `strings.ToLower(a.Work.Title)` and `strings.ToLower(b.Work.Title)` **on every comparison** (`O(N log N)` string allocations!).
5. Slices `rows[start:end]` (typically `48` of `500–5,000` books) and throws the rest away.

**Clean two-step replacement:**

1. **Step 1 — Compact pointer-free user scan inside `ViewLibrary` (zero `ReadThroughDetail`, zero `Shelves`):**
   ```go
   type shelfCandidate struct {
       book         model.UserBook // pointer-free
       lastFinished model.Date     // uint32, computed inline while iterating reads
   }
   ```
   - Inside `ViewLibrary(userID, ...)`: apply all pure-`UserBook` filters immediately (`Status`, `MinRating`, `MaxRating`, `OwnedOnly`, `ShelfSlot`).
   - If `YearFinished != 0 || Sort == "finished_desc"`, compute `lastFinished` and `yearMatch` inline inside `v.ReadThroughs(b.ID, ...)` with **0 allocations** (no `[]ReadThroughDetail` slice!).
   - Append surviving `shelfCandidate` values to a compact pointer-free slice and release `slot.mu.RLock()`.

2. **Step 2 — Single-lock catalog filter + 16-byte index sort + page-first materialization:**
   - Add a read-only `store` helper (`ViewCatalog(fn func(CatalogView))` — or focused `FilterAndMaterializeBooks` / `WorkMeta` arena readers) holding **`catalogMu.RLock()` once** for the filter & page-materialization pass (zero per-book lock churn, zero escaping arena pointers):
     - Check numeric filters directly against `workSlot` & `editionSlot` (`Format`, `EffectiveMoods`, `EffectivePace`, `EffectiveFocus`, `GenreThemes`, `MinPages`/`MaxPages`, `MinPubYear`/`MaxPubYear`) with **zero string allocations**.
     - For optional text filters (`authorFilter`, `seriesFilter`, `tokens` query): check against arena bytes (`workTitleBytes`, `workAuthorBytes`, `editionTitleBytes`) with zero-alloc ASCII-fast case-insensitive substring matching (`containsFoldBytes`), avoiding `strings.ToLower(string(...))` heap copies!
     - Build a compact pointer-free `[]sortEntry` for surviving candidates:
       ```go
       type sortEntry struct {
           candIdx uint32
           bookID  uint32 // tie-breaker
           primary int64  // AddedAt / UpdatedAt / LastFinished / Rating
       }
       ```
       - For `added_desc`, `updated_desc`, `finished_desc`, `rating_desc` (the vast majority of `/shelf` traffic): sort `[]sortEntry` (16 bytes/element — **16× smaller** than `BookSummary`!).
       - For `title_asc`: compare arena `workTitleBytes` directly via a zero-alloc Unicode/ASCII case-insensitive comparator (`compareFoldBytes`) while holding `catalogMu.RLock()` (zero `strings.ToLower` allocations during sort!), or pre-compute a compact index sort key once per surviving book.
       - For `seriesFilter != "" && Sort == ""`: parse `seriesPos` once per surviving book (not inside the comparator!).
     - **Slice `[start:end]` to the requested page FIRST** (e.g. `48` items out of `500–5,000`), recording `Total = len(entries)`.
     - Call `s.getWork(b.WorkID)` + `s.getEdition(b.EditionID)` **ONLY for the `[start:end]` visible books** (e.g. `48` calls instead of `500–5,000`!).

**Expected impact:**
- 48-book `/shelf` (`500` total books): `GetWork`/`GetEdition` allocations drop **~10×** (`500 → 48`), sort memory traffic drops **~16×**, `/shelf` drops from **`0.50 ms` → `~0.12–0.18 ms`** (and on a 5,000-book library, **~30–50×** faster!).
- Live `/shelf` keystroke search (`BenchmarkLiveSearchShelf`): drops from `0.51 ms / 4,375 allocs` → **`~0.08–0.12 ms / <400 allocs`**!

---

### S2 — `service.SimilarWorks`: Score Candidate Work IDs in-Arena Before Materializing Top `K` (`internal/service/library.go`, `internal/store/search.go`, `internal/store/catalog.go`)

**What `SimilarWorks(workID, limit)` (`internal/service/library.go:1093–1160`) wastes today:**
- Runs up to **12 separate `s.st.SearchWorks(q, 32)` calls** = up to **384 full `model.Work` materializations** (allocating `Key`, `Title`, `Authors` `[]string` for every candidate), allocates a `map[uint32]bool`, runs `strings.EqualFold` over author strings, sorts all candidates by value (`[]SimilarWork` embedding `model.Work`), and discards 378 of them to return `limit = 6`!

**Clean replacement:**
- Add a store-level helper `SearchWorkIDs(query string, limit int, dst []uint32) []uint32` (reusing the caller's scratch slice — **0 `model.Work` allocations**!) OR a single store method `ScoreSimilarWorks(workID uint32, queries []string, perQuery, limit int) []ScoredWork` that:
  1. Runs the queries against the search index collecting raw candidate `uint32` work IDs into a tiny stack/reused slice (deduplicated with a small fixed open-addressed table or `map[uint32]struct{}` — zero `model.Work` copies).
  2. Under a single `catalogMu.RLock()`, scores every unique candidate ID directly against `s.works[id]` bitmasks (`moods`, `genreThemes`, `pace()`, `focus()`) and **integer author IDs** (`s.authorIDs(slot)` — exact interned author-ID match + case-folded fallback only when needed, zero `[]string` allocations!).
  3. Sorts tiny **8-byte `{workID uint32, score int32}`** structs (or maintains a top-`limit` insertion list of size 6!).
  4. Calls `s.getWork(id)` **ONLY for the final `limit` (6) winners** instead of up to 384 candidates!

**Expected impact:**
- Eliminates **~95%** of `SimilarWorks` allocations (`384 → 6` `getWork` calls).
- Cuts `/book/{id}` (`BenchmarkSSRBook`) CPU by **~30%** (`0.47 ms → ~0.32 ms` before web optimizations, **`~0.18–0.22 ms`** combined with HTML pass!).

---

### S3 — Optional Micro-Bonus: `Store.GetWorkSummary` / `GetEditionSummary` for Hot Shelf Cards (Evaluate After S1)
- Even after S1 reduces `GetWork`/`GetEdition` from 500 calls → 48 calls per `/shelf` page, `getWork` still allocates `Work.Key` (`"ol:/works/OL..."`) and `getEdition` allocates `OpenLibraryKey`, `ISBN13`, `ISBN10`, and `Contributors` — none of which are rendered on `/shelf` cards!
- Only worth adding if post-S1 `pprof` shows those 48 calls still represent >20% of `/shelf` allocations (keep API surface minimal unless measurements justify it).

---

## 4. Phased Implementation Order

1. **Phase 1 — `ListBooks` (`S1`):** Compact `shelfCandidate` scan in `ViewLibrary` + single-lock catalog numeric/arena-byte filter + 16-byte `sortEntry` sort + page-before-materialize.
2. **Phase 2 — `SimilarWorks` (`S2`):** Raw ID search + in-arena `workSlot`/author-ID scoring + materialize top `limit` winners only.
3. **Phase 3 — Re-profile & PGO:** Re-run `pprof` on `BenchmarkSSRShelfPage`, `BenchmarkSSRShelf`, `BenchmarkLiveSearchShelf`, and `BenchmarkSSRBook`; evaluate `S3` only if justified; regenerate `cmd/hashbooks/default.pgo`.

---

## 5. Verification & Benchmark Gate

1. **Exact Equivalence Tests:**
   - Property/table test comparing every `ListBooks` sort (`added_desc`, `updated_desc`, `finished_desc`, `rating_desc`, `title_asc`, series sort with fractional/prefixed positions like `#1.5`, tie-breaking by `UserBook.ID`) and every filter (`Status`, `MinRating`/`MaxRating`, `OwnedOnly`, `ShelfSlot`, `Format`, `Mood`/`Pace`/`Focus`/`GenreTheme` including user overrides, `MinPages`/`MaxPages`, `MinPubYear`/`MaxPubYear`, `Author`, `Series`, `Query`, `YearFinished`, `Offset`/`Limit`) against a simple reference implementation — including non-ASCII/Unicode titles & authors.
   - `SimilarWorks` exact score & tie-breaker parity test (including multi-author case-insensitive matching, unknown facets, and `limit` truncation).
2. **Benchmarks (`go test -run='^$' -bench='BenchmarkSSR(Shelf|Book)|BenchmarkLiveSearchShelf' -benchmem -count=10 ./internal/web` + new `5,000`-book library bench):** Report `ns/op`, `B/op`, and `allocs/op` before vs after with `benchstat`.
3. **Full 6-Step Repo Gate:** `gofmt -l .`, `go build -pgo=auto ./...`, `go vet ./...`, `staticcheck ./...`, `golangci-lint run ./...`, `go test -race ./...`.
