# PageZero — Architecture & Design Notes

This document captures the architectural decisions, constraints, and technical patterns for **PageZero** prior to detailed project planning.

---

## 1. Guiding Principles & Iron Rules

> **Later update · 1** — [Compare with the original](planning-update-1.md#guiding-principles-iron-rules)

1. **Minimal Code Surface:** Prefer boring Go stdlib primitives and clean data layouts over abstractions, frameworks, and layers.
2. **Strict Zero-JS Enforcement:**
   ```http
   Content-Security-Policy: default-src 'self'; script-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'
   ```
   Enforced in HTTP middleware on every response and asserted in automated tests (including checking rendered HTML contains zero `<script>` tags).
3. **Zero Third-Party Dependencies:** `go.mod` must have zero `require` lines (asserted in CI/tests). Everything runs on Go's standard library (`net/http`, `html/template`, `embed`, `encoding/csv`, `encoding/json`, `compress/gzip`, `hash/crc32`, `crypto/*`, `image/*`, `log/slog`).
4. **Measured performance.** Aim for sub-millisecond server-side rendering of typical library and analytics pages. Measure cold loads, external calls and durable writes separately.
5. **Two first-class interfaces.** HTML and MCP call the same reading operations with the same ownership checks. A reader can log progress in the browser, add a note through an agent and see both in the same history.

---

## 2. Storage Engine (Pure Go Stdlib)

> **Later update · 1** — [Compare with the original](planning-update-1.md#storage-engine)

### Tier 1 — Resident catalog and user libraries

Start with one process, a shared catalog and independent user libraries. Open Library handles discovery misses. Only materialize selected or imported books. A second reader adding an existing edition adds a personal record and reuses its metadata and classification.

* **Catalog.** Keep works, editions, identifiers and classifications in memory behind a catalog lock. Use stable external keys for persistent references if dense indexes can change during compaction.
* **User libraries.** Each library owns its reading records, shelves, imports and indexes under its own lock. Derive the library from the authenticated principal. Shared disk, catalog access and the WAL writer can still introduce contention.
* **Accounts.** Keep authentication and routing independent of reading data so a library can later move without changing account identity.

* **Durability (Write Path):**
  * Mutations serialize through a single WAL writer (or separate `catalog.wal` + `users.wal` streams), append a length-prefixed, **CRC32-checksummed, LSN-numbered event frame**, call `fsync`, and apply to the target in-memory store.
  * On startup: load latest `snapshot.bin`, replay WAL frames verifying CRC32 on every frame, and cleanly truncate any partial/torn tail frame from a mid-write crash.
  * Periodic compaction writes `snapshot.tmp` → `fsync` → atomic `os.Rename` → `fsync` parent directory → retire only WAL frames covered by that snapshot.
* **Covers & Cold Blobs:**
  * Resized book cover thumbnails (~15–35 KB JPEG/PNG) live on disk as content-addressed files (`covers/<sha256>.jpg`) with `Cache-Control: public, max-age=31536000, immutable`. Keep cover bytes out of the resident catalog.
  * Optional: keep long synopses/reviews out of hot structs if heap ever grows large.
* **GC-Friendly & Race-Free In-Memory Layout:**
  * Dense `uint32` internal IDs indexing flat value slices (`[]Work`, `[]UserBook`) instead of pointer-heavy `map[string]*T` structures — slashes live pointer count for Go's concurrent GC and keeps analytics scans cache-friendly.
  * Low-cardinality facets (moods, pacing, formats, shelves) stored as interned `uint16` IDs or `uint64` bitmasks (zero pointers).
  * **No escaping live pointers:** `Store.View` never returns mutable internal pointers or backing slices past the read-lock boundary; callers build immutable request-local value projections (`PageData` / `StatsView`) inside `View` and render HTML/JSON after releasing the lock (never holding locks across network I/O). Check for races with `go test -race ./...`.
  * Tune `GOMEMLIMIT` / `GOGC` appropriately for a mostly-stable in-memory working set.

### Scale only when measurements justify it

1. **Tier 1.5 — Lazy user libraries.** If personal histories dominate memory, keep the catalog resident and give each user an independent snapshot and WAL. On first authenticated browser or MCP access, load the snapshot and replay the WAL once. Pin active workspaces through requests and background jobs. Evict idle ones under a memory budget. Make catalog references durable before committing dependent user records.
2. **Tier 2 — Disk-backed catalog.** If the shared catalog itself outgrows memory, explore a pure-Go copy-on-write B+Tree with a bounded cache of 4 KB pages. This is independent of lazy user loading.
3. **Optional sharding.** Route both interfaces by stable user ID to one writable home node. Share a canonical catalog service with node-local caches. A move must fence the old writer, transfer and verify the snapshot and WAL, then switch routing. Sharding need not wait for Tier 2.

---

## 3. Catalog Discovery & Optional Enrichment

> **Later update · 1** — [Compare with the original](planning-update-1.md#catalog-discovery-optional-enrichment)

### Cache-on-Miss Open Library Backing
Avoid bulk-ingesting 40 GB of raw Open Library dumps:
* **My Library search:** Always 100% local in RAM (< 0.5 ms, never touches the network).
* **Add-a-Book search:** Queries local cached `Works` and merges/dedupes live results from Open Library Search/ISBN APIs (with a short in-memory query cache and strict ~2s timeout).
* **Materialization:** Adding a book (manually or via CSV import) saves its normalized `Work`, `Edition`, and locally resized cover permanently into the local store so subsequent reads never touch external APIs.

### CSV Importers (Goodreads & StoryGraph)
* Pure stdlib `encoding/csv` parser handling Goodreads quirks (Excel-escaped ISBNs like `="0123456789"`, missing ISBNs, custom shelves, dates).
* Preserves raw import rows; matches local cache first, then throttles true misses politely against Open Library (~3–5 req/sec) in a background worker.
* Surfaces unmatched or ambiguous rows in a clean Zero-JS resolution queue.

### Optional One-Time Global Classification (Moods / Pacing / Themes)
Open Library lacks StoryGraph's subjective tags (moods, pacing, plot-vs-character, themes, content warnings).
* **Authority.** Only the operator-designated classifier or curator can write shared classifications. Submit public bibliographic metadata only. Keep reading history, notes, reviews and personal tags private.
* **Consistency.** Request structured output against a versioned vocabulary. Reject unknown tags and invalid values. Record model, prompt and taxonomy versions. Reuse accepted results per work until explicit reclassification. A fixed vocabulary constrains outputs but does not guarantee identical model decisions.
* **Cost.** Deduplicate queued jobs by work and classification version, bound retries and cap spending. Leave unclassified books usable when enrichment is disabled or unavailable.
* **Personalization.** A reader or authorized agent can override individual facets privately. Analytics use those overrides where present and otherwise inherit global values. Recommendations run through the reader’s own agent.

---

## 4. Zero-JS 2026 UI Toolkit

All interactive ergonomics are achieved using native browser primitives + handcrafted external CSS (`style-src 'self'`):

| UX Need | Zero-JS Mechanism |
|---|---|
| SPA-smooth navigation | `@view-transition { navigation: auto; }` (iOS Safari 18.2+, Chrome) + sub-ms SSR |
| Half-star ratings (`0.5`–`5.0`) | 10 radio inputs + CSS `:has()` hover/selection fill (iOS 15.4+) |
| Modals & quick-log drawers | Popover API (`popover` + `popovertarget` + `::backdrop`, iOS 17+ / universal) — preferred over newer `commandfor` for Safari compatibility |
| Spoiler-safe reviews & mobile filters | Native `<details>` / `<summary>` (`<details name="...">` for exclusive groups, iOS 17.2+) |
| Mobile / iPhone Home Screen | Responsive CSS Grid + `@container` + `env(safe-area-inset-*)` + static `/manifest.webmanifest` (`display: standalone`) + `apple-touch-icon` (0 JS required) |
| Faceted shelf & stats filtering | `<form method="get">` with URL query params (`?year=2026&mood=dark&format=audiobook`) — bookmarkable & Back-button safe |
| StoryGraph-style charts & heatmaps | Server-rendered `<svg>` with `<a href="...">` tap-to-filter links (touch-friendly on iPhone) + pure CSS hover tooltips on desktop + summary tables |
| Live CSV import progress | Chunked HTTP HTML streaming (`http.Flusher`) into a streaming frame / Declarative Shadow DOM |
| Form validation | Native HTML constraints (`required`, `type="email"`, `minlength`, `inputmode="numeric"`) + `:user-invalid` + authoritative server-side re-render |
| Mutations & Back-button safety | Post/Redirect/Get (`303 See Other`) + `Cache-Control: no-store` on authenticated views |

---

## 5. Zero-JS Multi-Tenant Authentication & Security

> **Later update · 1** — [Compare with the original](planning-update-1.md#zero-js-multi-tenant-authentication-security)

### Trust boundary

Trust the host OS, operator and running process. Assume full host compromise exposes live application data. Defending against a hostile host is outside scope. Run as an unprivileged account with restricted files, use TLS, encrypt offsite backups and test restoration. CRC32 detects accidental corruption. It provides no authenticity guarantee.

Use Go’s standard library for cryptography, secure randomness, contextual HTML escaping and HTTP protections. Keep Go patched and rebuild deployed binaries. Treat catalog responses, model output, imports and agent arguments as untrusted. Render reviews as escaped text and generate spoiler markup in templates. Test cross-user access through both interfaces, fuzz parsers and recovery, and exercise crash recovery during snapshot rotation.

### Supported Auth Flows (All 0 Bytes of JS)
* **OAuth 2.0 / OIDC Redirects (Google, Apple, GitHub, Facebook, etc.):**
  * Same flow handles both **Sign In** and **Sign Up** (keyed on immutable `(provider, sub)`).
  * User clicks `<form method="post" action="/auth/<provider>">` → server sets short-lived `HttpOnly` state + PKCE verifier cookie → `302` to provider → callback exchanges code server-to-server via `net/http`.
  * **Google / GitHub / Facebook:** Fetch profile over TLS from `/userinfo` (no JWT library required). Skip Google One Tap popup (requires JS).
  * **Apple quirks (still 0 JS / 0 deps):** Callback uses cross-site `POST` (`response_mode=form_post`, requiring `SameSite=None; Secure` on the short-lived state cookie); `client_secret` is an ES256 JWT (`crypto/ecdsa`) and identity comes from an RS256 `id_token` verified against Apple's JWKS (`crypto/rsa`). Capture user name on first login.
  * **Account-linking rule:** Require authenticated confirmation before linking a new provider to an existing account.
* **Optional Local Email + Password + TOTP:**
  * Password hashing via stdlib `crypto/pbkdf2` (HMAC-SHA256).
  * RFC 6238 TOTP in ~35 lines of `crypto/hmac` + `crypto/sha1`, with server-rendered `<svg>` QR code setup.
  * Optional magic-link login using a 1-button POST confirmation page so email link-scanners cannot auto-consume links on `GET`.
* *(Note: Only WebAuthn/Passkeys require JS and are intentionally out of scope.)*

### Sessions, Tenancy & CSRF
* **Sessions:** 32-byte `crypto/rand` opaque token (hashed server-side), bound to `(user_id, tenant_id, role, expires_at)`:
  ```http
  Set-Cookie: __Host-sid=<token>; Path=/; HttpOnly; Secure; SameSite=Lax
  ```
* **Tenancy:** Consumer multi-user mode binds each user to their own isolated library (`user_id` scoping). If workspace multi-tenancy is ever added, resolve via subdomain (`r.Host`), path prefix, or a 2-step email/workspace picker form, rotating the session ID on workspace switch.
* **CSRF:** Enforce `Sec-Fetch-Site: same-origin` on state-changing requests (exempting only Apple's `form_post` OAuth callback which validates its signed state) **plus** session-bound HMAC hidden `csrf` form inputs.

---

## 6. Agent Interface (Stdlib MCP Server)

> **Later update · 1** — [Compare with the original](planning-update-1.md#agent-interface)

Instead of embedding an AI chatbot in the web app, PageZero exposes a thin **JSON-RPC 2.0 MCP server** (Go stdlib over `net/http` + `encoding/json`) sitting on the exact same service layer as the HTML handlers:

* **Read tools:** `get_reading_profile`, `list_books`, `get_book`
* **Write tools:** `add_book`, `log_progress`, `finish_book`, `mark_dnf`, `rate_and_review`, `manage_shelves`
* **Auth:**
  * V1: Revocable, scoped per-user Personal Access Tokens (`Bearer pz_...`, hashed in WAL, managed via Zero-JS `/settings/tokens`).
  * V2 (optional): Remote Streamable HTTP + OAuth 2.1 with S256 PKCE for web/mobile AI clients.

A compatible agent can log progress, save reviews and generate recommendations using the reader’s model. Authenticate every call, enforce token scopes and keep shared classification writes outside the user tool set. Treat returned book descriptions as untrusted content.

---

## 7. Hosting & Cost Profile

> **Later update · 1** — [Compare with the original](planning-update-1.md#hosting-cost-profile)

### Capacity hypotheses

Target a single static binary on a commodity VM. No capacity results have been measured.

| Experiment | Proposed deployment | Monthly target |
|---|---|---|
| 10,000 registered readers | 2 vCPU, 4 GB RAM, one node | $5 VM compute |
| 50,000 registered readers | Five application nodes plus shared services | $100 hosting budget |

The second experiment must include routing, catalog capacity, storage, traffic and backups. Report classification spend separately. Five nodes do not establish five times the capacity.

Start with a synthetic 10,000-account workload averaging 500 library entries per reader, 500,000 shared works, 750,000 editions and 20 million progress logs. Vary overlap, library size, daily activity and concurrent imports. At 25 KB per cover, 750,000 covers alone use about 19 GB. Budget space for snapshots, compaction and WAL growth.

Report resident memory, disk use, peak throughput, p50/p95/p99 latency for HTML and MCP, cold hydration time and restart time. Include thumbnail processing, imports, durable writes and compaction under load. Test restoring a consistent snapshot and WAL backup on a fresh host.

### Public Hosted Instance Guardrails
To safely run a free public multi-user instance alongside self-hosting:
* **Rate limiting & quotas:** In-memory per-IP / per-user token buckets on auth, CSV import, and Open Library search (protects upstream rate limits), plus `http.MaxBytesReader` caps on uploads and `image.DecodeConfig` checks before decoding covers. Bound decoded pixels, upstream response bytes and concurrent imports. Restrict outbound destinations and redirects to approved providers.
* **Zero lock-in export:** One-click `/settings/export` outputting a user's complete library, `read_throughs`, `progress_logs`, and reviews as clean JSON / CSV so anyone can move seamlessly between the hosted instance and self-hosting.
