# Planning update 1

The original column reconstructs the initial planning text from the first read of the workspace. The later update column captures the discussion edits before review markers were added. Only changed passages appear. A dash indicates no corresponding text.

## README

### PageZero

| Original | Later update |
| --- | --- |
| <code>PageZero is a personal and multi-user reading tracker, library catalog, and reading-analytics app built to prove how far modern HTML, CSS, SVG, and the Go standard library can go without a single byte of client-side JavaScript or a single third-party Go dependency.</code> | <code>PageZero is an open-source reading tracker in the planning stage. One codebase should serve an individual reader, a self-hosted group, and a public service. Readers can track editions and formats without uploading ebooks or audiobooks or maintaining a physical inventory.</code><br><code>The engineering experiment is central. How little code and infrastructure can deliver the shelf management readers like in Goodreads, the analytics they like in StoryGraph, and a first-class interface for their own AI agents? We count both code we write and code we take on through dependencies.</code> |

### Non-Negotiable Constraints

| Original | Later update |
| --- | --- |
| <code>1. **0 bytes of JavaScript** — Every HTTP response enforces strict `Content-Security-Policy: script-src &#x27;none&#x27;`. No bundlers, no `node_modules`, no hydration, no client-side XSS surface.</code> | <code>1. **0 bytes of JavaScript** — Every HTTP response enforces strict `Content-Security-Policy: script-src &#x27;none&#x27;`. No bundlers, no `node_modules`, no hydration.</code> |
| <code>4. **Minimal code, maximum speed** — Sub-millisecond SSR page renders, server-rendered SVG analytics, single static binary, runs comfortably for \$0–\$6/month.</code> | <code>4. **Minimal code, maximum speed** — Sub-millisecond SSR page renders, server-rendered SVG analytics, single static binary, and low hosting costs. We aim to serve 10,000 registered readers on a $5/month VM. This is an untested compute target.</code> |

### Core Capabilities

| Original | Later update |
| --- | --- |
| <code>* **Optional Global Mood/Pace Enrichment** — One-time async classification per unique cached `Work` (e.g., Gemini Flash/Batch via raw `net/http`) to supply StoryGraph-style moods, pacing, and themes for pennies per thousand books, shared across users and overridable per user.</code> | <code>* **Optional Global Mood/Pace Enrichment** — One-time async classification per unique cached `Work` (e.g., Gemini Flash/Batch via raw `net/http`) to supply StoryGraph-style moods, pacing, and themes using a versioned, shared vocabulary. Readers and their agents can override classifications privately.</code> |

## architecture

### Guiding Principles & Iron Rules

| Original | Later update |
| --- | --- |
| <code>4. **Sub-Millisecond Read Path:** Eliminating SQL/ORM/N+1 overhead keeps full-page SSR + SVG chart generation under ~1 ms server-side, preserving almost the entire 100 ms human-perception budget for network RTT and browser paint.</code> | <code>4. **Measured performance.** Aim for sub-millisecond server-side rendering of typical library and analytics pages. Measure cold loads, external calls and durable writes separately.</code><br><code>5. **Two first-class interfaces.** HTML and MCP call the same reading operations with the same ownership checks. A reader can log progress in the browser, add a note through an agent and see both in the same history.</code> |

### Storage Engine

| Original | Later update |
| --- | --- |
| <code>### V1 Choice: Tier 1 — WAL + Atomic Snapshots + Split In-Memory Stores</code><br><code>Because global book discovery is backed by Open Library and only books users actually add are materialized locally (Zipf&#x27;s Law keeps the active corpus small), a pure-Go in-memory engine backed by a durable WAL covers personal, household, and multi-hundred-user SaaS workloads in ~400 lines of storage code.</code> | <code>### Tier 1 — Resident catalog and user libraries</code> |
| <code>Crucially, **Library (Catalog) Data** and **User Data** are explicitly separated in memory (and in locking/isolation boundaries):</code> | <code>Start with one process, a shared catalog and independent user libraries. Open Library handles discovery misses. Only materialize selected or imported books. A second reader adding an existing edition adds a personal record and reuses its metadata and classification.</code> |
| <code>1. **Global Catalog Store (Shared, Append-Mostly):**</code><br><code>   * Holds canonical `Works`, `Editions`, interned authors/tags, ISBN/OpenLibrary lookup maps, and one-time global mood/pace classifications.</code><br><code>   * 99.9% reads, rare appends (only on cache-miss materialization or classification) → near-zero write contention under a simple `sync.RWMutex`.</code><br><code>2. **Per-User Store (Isolated, Mutable, Zero Cross-Tenant Contention):**</code><br><code>   * Holds `UserBook`, `ReadThrough`, `ProgressLog`, `ImportJob`, custom shelves, pre-sorted views, and the user&#x27;s personal inverted FTS index, referencing Catalog items strictly by `work_id` / `edition_id`.</code><br><code>   * Isolated per `user_id` with its own per-user `sync.RWMutex` (or per-user `atomic.Pointer` snapshot if ever desired) → Alice importing 1,000 books never blocks Bob&#x27;s reads, tenant isolation is enforced structurally, and per-user data export/deletion is trivial.</code> | <code>* **Catalog.** Keep works, editions, identifiers and classifications in memory behind a catalog lock. Use stable external keys for persistent references if dense indexes can change during compaction.</code><br><code>* **User libraries.** Each library owns its reading records, shelves, imports and indexes under its own lock. Derive the library from the authenticated principal. Shared disk, catalog access and the WAL writer can still introduce contention.</code><br><code>* **Accounts.** Keep authentication and routing independent of reading data so a library can later move without changing account identity.</code> |
| <code>  * Periodic compaction writes `snapshot.tmp` → `fsync` → atomic `os.Rename` → `fsync` parent directory → rotate/truncate WAL.</code> | <code>  * Periodic compaction writes `snapshot.tmp` → `fsync` → atomic `os.Rename` → `fsync` parent directory → retire only WAL frames covered by that snapshot.</code> |
| <code>  * Resized book cover thumbnails (~15–35 KB JPEG/PNG) live on disk as content-addressed files (`covers/&lt;sha256&gt;.jpg`) with `Cache-Control: public, max-age=31536000, immutable`. Zero cover bytes live in RAM.</code> | <code>  * Resized book cover thumbnails (~15–35 KB JPEG/PNG) live on disk as content-addressed files (`covers/&lt;sha256&gt;.jpg`) with `Cache-Control: public, max-age=31536000, immutable`. Keep cover bytes out of the resident catalog.</code> |
| <code>  * **No escaping live pointers:** `Store.View` never returns mutable internal pointers or backing slices past the read-lock boundary; callers build immutable request-local value projections (`PageData` / `StatsView`) inside `View` and render HTML/JSON after releasing the lock (never holding locks across network I/O). Enforced with `go test -race ./...`.</code> | <code>  * **No escaping live pointers:** `Store.View` never returns mutable internal pointers or backing slices past the read-lock boundary; callers build immutable request-local value projections (`PageData` / `StatsView`) inside `View` and render HTML/JSON after releasing the lock (never holding locks across network I/O). Check for races with `go test -race ./...`.</code> |
| <code>### Evolution Seam (Only If Needed Later)</code><br><code>Hide persistence behind a minimal BoltDB-style internal `Store` interface (`View(func(Tx) error)` / `Update(func(Tx) error)`). If multi-tenant scale ever outgrows single-node RAM (hundreds of thousands of books / thousands of users), the exact same interface can be backed by:</code><br><code>* **Tier 2A (Pure-Go CoW B+Tree + `noscan` 4 KB Buffer Pool)** on disk holding all users + cached works, paired with</code><br><code>* **Lazy Per-User Tier 1 `UserWorkspace` Hydration** (1 sequential prefix scan on login/first request, per-user `sync.RWMutex`, write-through durability, LRU idle eviction, plus a shared `Works` LRU cache).</code> | <code>### Scale only when measurements justify it</code> |
| <code>We deliberately do **not** build Tier 2 until real scale or curiosity justifies it.</code> | <code>1. **Tier 1.5 — Lazy user libraries.** If personal histories dominate memory, keep the catalog resident and give each user an independent snapshot and WAL. On first authenticated browser or MCP access, load the snapshot and replay the WAL once. Pin active workspaces through requests and background jobs. Evict idle ones under a memory budget. Make catalog references durable before committing dependent user records.</code><br><code>2. **Tier 2 — Disk-backed catalog.** If the shared catalog itself outgrows memory, explore a pure-Go copy-on-write B+Tree with a bounded cache of 4 KB pages. This is independent of lazy user loading.</code><br><code>3. **Optional sharding.** Route both interfaces by stable user ID to one writable home node. Share a canonical catalog service with node-local caches. A move must fence the old writer, transfer and verify the snapshot and WAL, then switch routing. Sharding need not wait for Tier 2.</code> |

### Catalog Discovery & Optional Enrichment

| Original | Later update |
| --- | --- |
| <code>* **Approach:** Optional background job making a single raw `net/http` call (e.g., Gemini Flash / Batch API — zero SDK) **once per unique cached `Work`**, stored globally and shared across all users (with per-user overrides).</code><br><code>* **Cost:** Pennies per thousand unique books; \$0 per-user chat/recommendation inference cost on the PageZero server.</code><br><code>* **No In-App AI Chatbot:** Core app stays 100% deterministic, calm, and zero-bloat.</code> | <code>* **Authority.** Only the operator-designated classifier or curator can write shared classifications. Submit public bibliographic metadata only. Keep reading history, notes, reviews and personal tags private.</code><br><code>* **Consistency.** Request structured output against a versioned vocabulary. Reject unknown tags and invalid values. Record model, prompt and taxonomy versions. Reuse accepted results per work until explicit reclassification. A fixed vocabulary constrains outputs but does not guarantee identical model decisions.</code><br><code>* **Cost.** Deduplicate queued jobs by work and classification version, bound retries and cap spending. Leave unclassified books usable when enrichment is disabled or unavailable.</code><br><code>* **Personalization.** A reader or authorized agent can override individual facets privately. Analytics use those overrides where present and otherwise inherit global values. Recommendations run through the reader’s own agent.</code> |

### Zero-JS Multi-Tenant Authentication & Security

| Original | Later update |
| --- | --- |
| <code>Zero-JS eliminates SPA token-storage XSS and CORS complexity by using classic, hardened HTTP cookie auth:</code> | <code>### Trust boundary</code><br><code>Trust the host OS, operator and running process. Assume full host compromise exposes live application data. Defending against a hostile host is outside scope. Run as an unprivileged account with restricted files, use TLS, encrypt offsite backups and test restoration. CRC32 detects accidental corruption. It provides no authenticity guarantee.</code><br><code>Use Go’s standard library for cryptography, secure randomness, contextual HTML escaping and HTTP protections. Keep Go patched and rebuild deployed binaries. Treat catalog responses, model output, imports and agent arguments as untrusted. Render reviews as escaped text and generate spoiler markup in templates. Test cross-user access through both interfaces, fuzz parsers and recovery, and exercise crash recovery during snapshot rotation.</code> |
| <code>  * **Account-linking rule:** Never auto-merge OAuth into an existing account by email unless `email_verified == true` (or explicit user confirmation).</code> | <code>  * **Account-linking rule:** Require authenticated confirmation before linking a new provider to an existing account.</code> |

### Agent Interface

| Original | Later update |
| --- | --- |
| <code>Instead of embedding an AI chatbot in the web app, PageZero exposes a thin **JSON-RPC 2.0 MCP server** (~250 lines of Go stdlib over `net/http` + `encoding/json`) sitting on the exact same service layer as the HTML handlers:</code> | <code>Instead of embedding an AI chatbot in the web app, PageZero exposes a thin **JSON-RPC 2.0 MCP server** (Go stdlib over `net/http` + `encoding/json`) sitting on the exact same service layer as the HTML handlers:</code> |
| <code>  * V1: Per-user Personal Access Tokens (`Bearer pz_...`, hashed in WAL, managed via Zero-JS `/settings/tokens`).</code> | <code>  * V1: Revocable, scoped per-user Personal Access Tokens (`Bearer pz_...`, hashed in WAL, managed via Zero-JS `/settings/tokens`).</code> |
| <code>This allows any user&#x27;s preferred agent (Claude, Gemini, Codex, OpenClaw, `open_archive`) to log progress, draft/save reviews, and generate rich reading recommendations at **\$0 LLM cost** to the PageZero server.</code> | <code>A compatible agent can log progress, save reviews and generate recommendations using the reader’s model. Authenticate every call, enforce token scopes and keep shared classification writes outside the user tool set. Treat returned book descriptions as untrusted content.</code> |

### Hosting & Cost Profile

| Original | Later update |
| --- | --- |
| <code>Designed to run as a single static binary behind Caddy (or Cloudflare Free) with near-zero operational overhead:</code> | <code>### Capacity hypotheses</code> |
| <code>* **Compute:** OCI Always Free ARM64 (4 OCPUs, 24 GB RAM, 200 GB block, 10 TB egress = **\$0/mo**) or a ~**\$5/mo** VPS (4 GB RAM, NVMe).</code><br><code>* **Covers:** Local NVMe (~1.2 GB per 50,000 resized covers) with immutable browser caching.</code><br><code>* **Backups:** Nightly compressed snapshot + WAL sync to S3-compatible / OCI Object Storage (**pennies/mo**).</code><br><code>* **Email:** **\$0/mo** when launching OAuth-only (no SMTP/deliverability infrastructure required).</code><br><code>* **Domain:** ~\$12/yr.</code> | <code>Target a single static binary on a commodity VM. No capacity results have been measured.</code> |
| <code>### Public Hosted Instance Guardrails (Minimal Code)</code> | <code>&#124; Experiment &#124; Proposed deployment &#124; Monthly target &#124;</code><br><code>&#124;---&#124;---&#124;---&#124;</code><br><code>&#124; 10,000 registered readers &#124; 2 vCPU, 4 GB RAM, one node &#124; $5 VM compute &#124;</code><br><code>&#124; 50,000 registered readers &#124; Five application nodes plus shared services &#124; $100 hosting budget &#124;</code><br><code>The second experiment must include routing, catalog capacity, storage, traffic and backups. Report classification spend separately. Five nodes do not establish five times the capacity.</code><br><code>Start with a synthetic 10,000-account workload averaging 500 library entries per reader, 500,000 shared works, 750,000 editions and 20 million progress logs. Vary overlap, library size, daily activity and concurrent imports. At 25 KB per cover, 750,000 covers alone use about 19 GB. Budget space for snapshots, compaction and WAL growth.</code><br><code>Report resident memory, disk use, peak throughput, p50/p95/p99 latency for HTML and MCP, cold hydration time and restart time. Include thumbnail processing, imports, durable writes and compaction under load. Test restoring a consistent snapshot and WAL backup on a fresh host.</code><br><code>### Public Hosted Instance Guardrails</code> |
| <code>* **Rate limiting &amp; quotas:** In-memory per-IP / per-user token buckets on auth, CSV import, and Open Library search (protects upstream rate limits), plus `http.MaxBytesReader` caps on uploads and `image.DecodeConfig` checks before decoding covers.</code> | <code>* **Rate limiting &amp; quotas:** In-memory per-IP / per-user token buckets on auth, CSV import, and Open Library search (protects upstream rate limits), plus `http.MaxBytesReader` caps on uploads and `image.DecodeConfig` checks before decoding covers. Bound decoded pixels, upstream response bytes and concurrent imports. Restrict outbound destinations and redirects to approved providers.</code> |

## domain-model

### Shared Global Catalog Entities

| Original | Later update |
| --- | --- |
| — | <code>  * `taxonomy_version`, `classified_at`, and for inferred results `model` and `prompt_version`</code> |

### Identity, Auth & Tenancy Entities

| Original | Later update |
| --- | --- |
| — | <code>* `user_key` (stable across nodes and independent of storage location)</code> |

### Per-User Reading Entities

| Original | Later update |
| --- | --- |
| <code>* `review_text` (plain text / Markdown; supports `&lt;details&gt;` spoiler blocks)</code> | <code>* `review_text` (plain text with template-rendered spoiler blocks)</code> |

### Key Invariants

| Original | Later update |
| --- | --- |
| <code>1. **Tenant Isolation:** Every read/write on `UserBook`, `ReadThrough`, `ProgressLog`, `ImportJob`, and `AccessToken` must assert `entity.user_id == session.user_id`.</code> | <code>1. **Tenant Isolation:** Resolve the library from the authenticated session or token. Restrict lookups to that library, including child records such as progress logs and import rows through their owning parents. Bind background jobs to the same owner.</code> |
| <code>5. **WAL Idempotency:** Every WAL frame is deterministic and self-contained so full replay from `snapshot + wal` reproduces bit-for-bit identical in-memory state.</code> | <code>5. **WAL Idempotency:** Record the last included sequence number in each snapshot. Replay only later committed events in order to recover the same logical records.</code><br><code>6. **Classification ownership:** Only the designated classifier or curator writes shared classifications. Personal overrides apply per facet through HTML or MCP. An absent override inherits the shared value. An explicit empty mood set clears inherited moods for that reader.</code> |
