# HashBooks — Product Direction & Post-MVP Roadmap

> **Positioning:** Personal data ownership, literary depth, a permanent visual reading journal, and sub-millisecond SSR performance (100% Zero-JS baseline, ≤ 1 KB progressive vanilla JS) — without social-network bloat.

| Platform | Primary Appeal |
|---|---|
| Goodreads | Community & comprehensive review history |
| StoryGraph | Analytics & mood/pace discovery |
| Fable | Social identity & visually rewarding reading wraps |
| Hardcover | Modern cataloging & discovery |
| **HashBooks** | **Personal ownership, literary depth, beautiful reading journal & analytics, extraordinary speed** |

All features below preserve the non-negotiable constraints in [plan.md](plan.md): **0 external dependencies (backend + frontend)**, **100% Zero-JS functional baseline + hard `≤ 1 KB` gzipped vanilla JS budget** (strict `CSP: script-src 'self'`, plus optional strict Zero-JS mode with `script-src 'none'`), **100% clean build/lint gate**, and **\$5 VPS efficiency**.

---

## 1. Permanent Reading Journal & Monthly/Annual Wraps *(Very High Priority)*

Make statistics an aesthetic, browsable journal — not just a dashboard — and make it work **immediately upon importing** a Goodreads or StoryGraph CSV (retroactively covering every historical month and year).

- **Routes:**
  - `GET /journal` → current year & month overview with quick switcher to all historical years/months
  - `GET /journal/{year}` → Annual Reading Retrospective
  - `GET /journal/{year}/{month}` → Monthly Reading Wrap (e.g., *December 2026 — Your Month in Literature*)
- **Metrics & Visuals (100% server-rendered from L1 RAM in `< 2 ms`):**
  - Books completed, pages read, audiobook hours, average rating (quarter-star precision)
  - Longest book, favorite / highest-rated book, most-read author
  - **Original publication centuries** (derived cleanly from signed `int16` `Work.Year`, including BCE/Ancient)
  - Reading activity calendar for the period
  - **Cover collage** of every completed book using cached local covers from `data/covers/`
- **Selectable visual themes / bookplate styles** via pure CSS classes (zero JS).

---

## 2. Opt-In Public Share Cards & Social Preview Links *(High Priority)*

Capture the organic sharing loop of Fable wraps **without building a social network, follower graph, or moderation surface**.

- **Opt-In & Revocable Public URLs:**
  - Every library stays 100% private by default.
  - Users can click **"Create share link"** on any Monthly Wrap, Annual Wrap, 5-Star Reads, Currently Reading, Favorite Authors, or Smart Shelf / Custom Collection.
  - Mints an unguessable 128-bit base64url token (`https://hashbooks.org/s/<token>`) with 1-click revoke/regenerate.
- **Rich Social Preview Cards (Open Graph / Twitter Cards):**
  - `GET /s/{token}` renders a fast, zero-JS public showcase page with `<meta property="og:image" content="https://hashbooks.org/s/{token}/card.jpg">`, `og:title`, `og:description`, and `twitter:card="summary_large_image"`.
  - Pasting the link into iMessage, Discord, Bluesky, X, Reddit, or Slack renders a crisp **1200×630** preview card automatically; clicking it opens the live showcase with a discreet `hashbooks.org` colophon.
  - Same `/s/{token}/card.jpg` endpoint powers a 1-click **"Download card image"** button for platforms that don't expand links (e.g., Instagram Stories).
- **Pure-Go Stdlib Raster Card Generator (0 External Deps):**
  - Social scrapers require raster PNG/JPEG (not SVG) for `og:image`.
  - Composite cached book covers from `data/covers/` onto a `1200×630` `image.RGBA` canvas using the existing bilinear scaler + editorial framing, with anti-aliased typography rendered from a tiny embedded alpha-bitmap glyph atlas (~12 KB, 2× supersampled downscale).
  - Cache rendered JPEGs keyed by `(shareToken, libraryVersion)` so viral link previews cost near-zero CPU on a \$5 VPS.
- **Strict Privacy Boundary:**
  - Public share views expose only public catalog metadata (title, author, cover), status/finish dates, wrap totals, and optional user-approved rating/review excerpts.
  - **Never** expose `PrivateNotes`, `ContentWarningNote`, email, unshared books, or other shelves.

---

## 3. Longitudinal Book Record & Literary Depth *(High Priority)*

Turn `/book/{id}` into a 10-year record of your relationship with a book — and directly outperform Fable/Goodreads on classical & literary metadata.

- **"Also reading at the same time" (zero schema change):** Computed live in `< 5 µs` from overlapping `[StartedDate, EndedDate]` intervals across other `ReadThrough`s.
- **Quotes & favorite passages:** Allow tagging progress notes as *Thought* vs *Quote / Passage* (with page/timestamp) so key passages live alongside reading history.
- **Per-read-through rating & reflection:** Optionally record a rating/short reflection per `ReadThrough` so re-reads show how your opinion changed over the years (*e.g., 3.5★ in 2021 → 5★ in 2029*).
- **First-class literary metadata on `/book/{id}`:**
  - Surface **Translators** and **Narrators** from `Edition.Contributors` as clickable collection links (matching clickable Authors & Series).
  - Clearly distinguish **Original publication year** (`Work.Year`) vs **Edition publication year** (`Edition.PublishYear`), and **Abridged vs Unabridged** editions.
  - Visual bookshelves with cover-centric default + optional compact/table view.

---

## 4. Reading Goals & Gentle Activity Rhythm *(Medium Priority)*

Inspired by Apple Books' calm visual restraint, without reading streaks or streak anxiety:

- **Annual reading goals:** Configurable personal targets (books, pages, or listening hours) with a clean server-rendered SVG progress arc.
- **Format-agnostic weekly activity strip (`S M T W T F S`):** Driven by `ProgressLog` and `ReadThrough` dates across print, ebook, and audio together, with retroactive/backdated logging supported.
- **No reading streaks (by design):** HashBooks intentionally omits reading streaks, showing only the calm 365-day activity-calendar heatmap so readers are never pressured or penalized for switching formats or taking days off.

---

## 5. Collective Reader Intelligence (Without Social Media) *(Medium Priority)*

Surface the shared signal of a community of readers — ratings, consensus moods/pacing, collaborative discovery, and thoughtful reviews — while keeping **zero social-media features** (no feeds, followers, likes/upvotes, DMs, or reply/comment threads).

- **Anonymous Aggregate Ratings & Mood/Pace/Focus Consensus:** Aggregate user ratings and private facet overrides into public work-level rating averages/distributions and mood/pace/focus percentages (zero moderation surface, zero PII).
- **Collaborative Recommendations ("Readers who loved this also loved…"):** Run a periodic background item-to-item lift/PMI sweep across ≥4.25★ ratings, caching the top-12 neighbor `WorkID`s per work (`~48 B/work`, sub-µs lookup) alongside the existing content-based `SimilarWorks`.
- **Opt-In Public Reviews:** Reviews stay private by default with an explicit **"Share review publicly"** toggle, pure-CSS `<details>` spoiler hiding, no likes/replies/public profiles, a verified-account gate, and a simple admin report flag.

---

## 6. Deliberate Non-Goals (Keep HashBooks Lean)

- **No social feed, follower graphs, likes/upvotes, DMs, reply threads, or engagement algorithms.**
- **No buddy-read / chapter-based UGC discussions or book clubs** (avoids moderation, spam, notifications, and multi-user UGC complexity on a \$5 VPS).
- **No auto-guessed "Countries represented" map** until a clean, accurate dataset exists (Open Library author nationality/setting metadata is too sparse/noisy; prefer accurate **Original Publication Centuries**, **Translators**, and **Languages**).

---

## 7. Storage Scaling Path: Lazy Per-User Files & Incremental Backups *(Superseding Tier 2 B-Tree)*

Keep Tier 1 (pointer-free in-RAM structures + group-commit TLV WAL + atomic snapshots) as the permanent production storage engine rather than building and maintaining a pure-Go on-disk B-tree.

- **Lazy Load & Idle Eviction (~350–450 LOC when scale warrants):**
  - Keep `Catalog` and `Accounts` (sessions and access tokens) always hot in RAM.
  - Persist per-user libraries in `users/<bucket>/<id>.bin` TLV files and transparently `singleflight`-load evicted users (`~0.3 ms`) on login, persisted PWA/iPhone session, or MCP token access.
  - Flush and evict idle user libraries after ~30 minutes, guarding WAL truncation with `minFlushedLSN` so no unflushed mutations can be lost.
- **Incremental & Single-User Backups:**
  - Hot hardlink staging (`os.Link`) of `users/*.bin` paired with a copy of `catalog.bin`, `wal.log`, and `totp.key` (crash-consistent via `flushedLSN` + WAL replay).
  - Enables tiny daily incremental uploads to R2/B2 (e.g., `restic`) and fast single-user point-in-time restore.
- **Long-Term Horizontal Path (250k → 5M+ users):**
  - Start with streaming WAL replication to a warm standby for HA and fast failover.
  - Scale beyond a single node via tenant-sharded cells, each holding a local `~1 GB` read-only replica of the central Catalog Authority.

---

## 8. Upcoming Engineering & Launch Milestones

- **Off-Site Encrypted Backup Ops & Restore Drills:**
  - *Built in binary:* `hashbooks serve` runs periodic WAL compaction (`-compact-interval=6h`, `-compact-wal-bytes=64MiB`, idle no-op) and exposes a `0600` Unix domain socket (`<data>/admin.sock`, overridable with `-admin-sock`) so `hashbooks backup` and `hashbooks compact` execute online with zero downtime (and fall back to offline mode when stopped).
  - *Deployment ops:* Pair `hashbooks backup` with a cron/systemd timer + `restic` to push client-side encrypted backups to Cloudflare R2 / Backblaze B2 with hourly/daily/weekly retention (protecting `totp.key` alongside `snapshot.bin` and `wal.log`), exclude the rebuildable `covers/` cache (or sync it separately at lower frequency), and run periodic automated restore drills onto a fresh directory. Evolves cleanly into Section 7's hot-hardlink incremental & single-user backups at scale.
- **Mobile-First Visual UI Pass & `≤ 1 KB` Progressive Enhancement (`internal/web/static/app.js`):**
  - *Modern HTML/CSS first:* Mobile-first base styles with `min-width` breakpoints, thumb-friendly mobile navigation, `≥ 44 px` touch targets, cover-centric + compact shelf view toggle, native `popover="auto"` for dismissible menus/modals, `@view-transition { navigation: auto; }` for smooth navigations, and CSS `:has()` for hover/input states.
  - *Hard `≤ 1 KB` gzipped vanilla JS budget (zero npm/bundler/libraries, enforced by Go unit test `len(gzip(app.js)) <= 1024`):*
    1. **Live keystroke search (`data-live-search`)** on `/add` (2M-book catalog) and `/shelf` via debounced `fetch` + `AbortController` + fragment swap + `history.replaceState` — strictly L1 RAM, never hitting Open Library on keystroke.
    2. **In-place form swaps (`data-swap="#target"`)** on quick mutations (ratings, progress, shelves, edition switches) to eliminate full-page flash and scroll jump.
    3. **1-click Copy (`data-copy`)** for Share Card URLs and MCP tokens.
  - *100% Zero-JS fallback & strict mode:* Every route, search, filter, mutation, import, and SVG chart must stay 100% functional without JS; add an optional user setting for strict Zero-JS mode (omits `<script>` and sends `CSP: script-src 'none'`); update web CSP/JS guard tests alongside `app.js` (`script-src 'self'` default / `script-src 'none'` strict mode, zero inline `<script>`, zero `on*=`, zero `javascript:`, zero `eval`, and `len(gzip(app.js)) <= 1024`).
- **\$5 VPS Concurrency Load Test:** Benchmark sustained multi-user RPS, p50/p95/p99 latency, GC pauses, and peak RSS under `GOMAXPROCS=1` / realistic cgroup `GOMEMLIMIT` (matched to catalog tier) with 90/10 read/write mix through the group-commit WAL, plus startup/compaction/backup peak RSS gates.
- **Production Auth Flag:** `-disable-local-auth` (`HB_DISABLE_LOCAL_AUTH`) for OAuth-only public deployments.
- **Catalog Scaling, Seeding & Search Quality:** Execute the phased plan in [catalog-scaling-plan.md](catalog-scaling-plan.md) — fixing edition identity in CSV imports & `/add`, adding zero-RAM-overhead `SeedPopularity` ranking, building `cmd/hb-seed` with a store-owned offline bulk snapshot builder (500k–1.5M launch seed → 2M–5M+ tier), hardening compaction/live-backup memory ceilings and Open Library rate limits, and layering optional secondary L2 providers (Google Books / Audnexus).
