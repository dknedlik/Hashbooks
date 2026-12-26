# HashBooks — Implementation Plan

Pure Go stdlib, zero external dependencies (backend + frontend: `go.mod` has zero `require` lines; zero `npm`, `node_modules`, bundler, or third-party JS libraries), and a **100% Zero-JS functional baseline** with a hard **`≤ 1 KB` gzipped vanilla JS progressive-enhancement budget** (plus an optional strict Zero-JS user setting sending `CSP: script-src 'none'`). **Storage-first, bottom-up complete modules:** prove the storage engine's integrity, recovery, latency, and memory footprint on a minimal core schema first, then layer full domain entities, business logic, catalog/importers, MCP, and Zero-JS-first UI on top.

---

## 1. Package Layout & Dependency DAG

```text
internal/model/      # 1. Core domain types, enums, bitmasks, keys, validation (zero I/O)
internal/store/      # 1. Tier 1/1.5 engine: Catalog/Accounts, lazy PZU1 user libraries, TLV+CRC32 WAL, PZS1 v1/v2 snapshots
internal/olarchive/  # 1b. Read-only mmap OLA1 L2 archive (42M works / 55M editions / 33M ISBNs, Bloom + slab cache)
internal/service/    # 2. Shared reading/account/analytics/export ops + ownership checks
internal/catalog/    # 3. L1/L2/L3 Open Library client, cover thumbnailer, CSV importers, classifier
internal/mcp/        # 4. Stdlib JSON-RPC 2.0 MCP server + scoped Bearer token auth
internal/web/        # 5. Zero-JS-first SSR UI (+ 842 B gzipped app.js), CSP/CSRF/auth middleware, SVG charts
cmd/hashbooks/       # 5. Binary entrypoint: config, store open, HTTP server, graceful shutdown
cmd/hb-seed/         # 5b. Parallel streaming Open Library dump seeder (L1 snapshot.bin + L2 ol-archive.bin)
```

---

## 2. Storage Engine Contract (`internal/store`)

**Design & Schema Evolution:**
- **3 lock domains:** `Catalog` (`sync.RWMutex`), `Accounts` (`sync.RWMutex`), and per-user `UserLibrary` (`sync.RWMutex`). Single WAL serializer mutex orders commits and compaction.
- **GC-friendly dense slices:** 1-indexed `uint32` IDs indexing flat value slices (`[]Work`, `[]Edition`, `[]UserBook`, `[]ReadThrough`, `[]ProgressLog`). Hot per-user structs (`UserBook`, `ReadThrough`, `ProgressLog`) are **pointer-free** to minimize Go GC scan overhead and memory footprint.
- **No escaping live pointers:** Reads return value copies or run inside read-locked `ViewLibrary` callbacks; locks are never held across network I/O.
- **Versioned TLV wire format:** WAL frames (`[magic][ver][opType][LSN][len][TLV fields][CRC32]`) and snapshots (`[magic][ver][snapshotLSN][typed TLV records][CRC32]`) use field tags so expanding the schema in later modules is non-breaking.
- **Durability & recovery:** Configurable `fsync` per commit (enabled by default). Startup verifies `snapshot.bin`, replays WAL frames `> snapshot_lsn`, cleanly truncates torn tail frames, and rejects mid-file corruption. `Compact()` writes `snapshot.tmp` → `fsync` → atomic `os.Rename` → `fsync(dir)` → retires WAL.

---

## 3. Bottom-Up Module Build Order (Status: All 6 Core Modules Complete)

| # | Module | Status | Complete Scope |
|---|---|---|---|
| **1** | `internal/model` + `internal/store` + `internal/olarchive` | **Done** | Pointer-free dense slices, arena text, delta-varint postings, 2-level Eytzinger router, Top-64 high-DF exact cache, disposable `search.idx`, group-commit TLV+CRC32 WAL, `PZS1` v2 manifests + immutable `PZU1` per-user generations with lazy cold hydration & idle eviction (`0 allocs/op` hot `ViewLibrary`), read-only `OLA1` L2 archive (42.1M works), non-blocking hot hardlink backup, `O(1)`-RAM structural verify, read-only verify/inspect/salvage, 50k shadow oracle, `SIGKILL` crash loops, fault injection, golden v1/OLA1 fixtures, and fuzzers. |
| **2** | Full `internal/model` + `internal/store` extensions | **Done** | Full canonical schema (`AuthIdentity`, `Session`, `AccessToken`, `ImportJob`/`ImportRow`, `Classification`, `WorkMeta`, `UserShelf`, `SmartShelf`, `User.YearlyGoals`, quarter-star `Rating`, BCE years, `Format`/`Mood`/`Pace`/`Focus`/`GenreTheme` masks, 5 external-ID hash tables) with 100% backwards-compatible TLV evolution. |
| **3** | `internal/service` | **Done** | Reading/shelf/re-read/progress ops (including 100% auto-finish and edition switching), Smart Shelves, Author/Series collection filtering, cross-import Goodreads ↔ StoryGraph merge hardening, single-pass analytics, chunked CSV/JSON export, PBKDF2 + TOTP MFA + per-render XOR-masked CSRF. |
| **4** | `internal/catalog` | **Done** | L1-first search + Open Library L2 client (batch ISBN prefetch via `/api/books?jscmd=details`, author/work caches, `archive.org` cover redirect allowlist, 12-slot cover pool, multi-path + lazy work-cover recovery, in-memory preview thumbnails), 8-worker deterministic Goodreads & StoryGraph CSV importers with review/rematch/picker queue, and classifier hook. |
| **5** | `internal/mcp` | **Done** | Stdlib JSON-RPC 2.0 MCP server over `net/http`, scoped `Bearer hb_...` token auth, batching, and all 9 read/write tools backed by `internal/service`. |
| **6** | `internal/web` + `cmd/hashbooks` | **Done** | Complete Zero-JS SSR app (strict CSP `script-src 'none'`, OAuth2 Google/GitHub/Apple, pure-Go QR SVG, zero-reflection sub-ms `/shelf` renderer with 48/page pagination, auto-apply `<details>` filters, Smart Shelves UI, remote edition browser, pooled `gzip` middleware, clickable SVG analytics suite, live chunked import/rematch streaming) + CLI binary & `default.pgo`. |

---

## 4. Verification Gate (Every Module — 100% Clean Required)

Zero compiler warnings, formatting diffs, vet issues, or static-analysis findings are permitted before committing any module:

1. `gofmt -l .` produces zero output.
2. `go build ./...`, `go vet ./...`, `staticcheck ./...`, and `golangci-lint run ./...` pass with **0 warnings and 0 errors**.
3. `go test -race ./...` passes cleanly.
4. Zero external deps (backend + frontend): `go.mod` contains zero `require` directives (enforced by test); zero `npm`, `node_modules`, bundler, or third-party/vendored JS libraries.
5. Frontend JS & CSP guardrails (Module 6+):
   - Every route, search, filter, mutation, import, and SVG chart must pass automated tests with JavaScript completely disabled (100% Zero-JS fallback baseline).
   - `internal/web/static/app.js` is hard-capped at `len(gzip(app.js)) <= 1024` bytes (enforced by an automated Go unit test once implemented).
   - Strict CSP: `script-src 'self'` in standard progressive mode, and `script-src 'none'` (with `<script>` omitted) when strict Zero-JS mode is enabled; zero inline `<script>` blocks, zero `on*=` attributes, zero `javascript:` URLs, zero `eval` across all responses.

---

## 5. Architecture Decision: Why ≤ 1 KB Progressive JS Instead of Strict 0 B

- **What we proved first:** We built and dogfooded the entire application — 15 µs search over 2M works, sub-millisecond SSR, clickable SVG analytics, OAuth2, Smart Shelves, and live streaming CSV imports — with 0 Go dependencies and 0 bytes of JavaScript.
- **Where strict 0-byte JS hit real browser/HTML limits:** Dogfooding on real libraries exposed three concrete gaps where 1997 HTML form semantics genuinely hurt everyday usability:
  1. **Pressing Enter to search:** The 7 µs in-RAM search engine is built to make searching a multi-million-book catalog (`/add`) feel instantaneous on every keystroke; `<datalist>` is a non-starter (it bloats every page with 20–200 KB of `<option>` markup and cannot represent 2M works).
  2. **Full-page flash / scroll jump on tiny mutations:** HTML `<form>` cannot target an element on the current page, so quick actions like tapping a quarter-star rating or bumping progress trigger a full document reload.
  3. **Clipboard copy:** HTML provides no native one-click copy for Share Card URLs or MCP Bearer tokens.
- **Why ≤ 1 KB vanilla JS instead of htmx or a framework:**
  - Adopting a SPA framework or bundler violates the core minimal-code / zero-dependency ethos.
  - Even vendoring `htmx` (~14 KB gzipped, ~4,000 LOC third-party) pulls in features HashBooks does not need and breaks zero-third-party-code purity.
  - The 3 missing hypermedia primitives — **live keystroke search** (`data-live-search` via debounced `fetch` + `AbortController` + fragment swap + `history.replaceState`, local-only: L1-first with optional L2 `OLA1` archive fallback and never hitting remote Open Library HTTP on keystroke), **in-place form swaps** (`data-swap="#target"`), and **1-click copy** (`data-copy`) — take ~65 lines (`< 1 KB` gzipped) of dependency-free vanilla JS, effectively a tiny polyfill for HTML attributes browsers have not standardized yet.
  - **Modern HTML/CSS first everywhere else:** Native `popover="auto"` for dismissible menus/modals, `@view-transition { navigation: auto; }` for smooth navigations, and CSS `:has()` for hover/input states keep `app.js` well under 1 KB gzipped.
- **Implementation guardrails:**
  - **No duplicate partial templates for `data-swap`:** `data-swap="#target"` posts to the exact same PRG endpoint as Zero-JS, parses the returned HTML with `DOMParser`, and swaps `#target` (using a coarse container like `#book-main` or `#shelf-results` so coupled server-side effects such as 100% auto-finish stay in sync — zero template duplication and guaranteed 0-JS parity).
  - **IME & focus safety on `data-live-search`:** Ignore `e.isComposing` events (so CJK/IME book titles do not fire mid-character fetches) and always swap a results container *outside* `<input>` so focus and cursor position never drop.
  - **Cookie-backed strict Zero-JS toggle:** Persist the strict Zero-JS preference in a cookie (`hb_nojs` / `__Host-hb_nojs`, toggled from Settings) so `CSP: script-src 'none'` (with `<script>` omitted) works seamlessly on both authenticated and unauthenticated pages (`/`, `/login`, `/s/{token}`) with zero store schema changes.
- **Non-negotiable guardrail:** 100% zero-JS fallback parity remains mandatory and tested, `app.js` is hard-capped at `≤ 1,024 bytes` gzipped by an automated test, and the strict Zero-JS setting preserves the pure no-JS experience for anyone who wants it.

---

## 6. Post-MVP Product Roadmap

See [product-roadmap.md](product-roadmap.md) for the HashBooks positioning and post-MVP roadmap covering the **Reading Journal & Monthly/Annual Wraps**, **Opt-In Public Share Cards (`og:image` 1200×630 JPEG)**, **Longitudinal Book Records**, **Reading Goals**, and launch milestones.
