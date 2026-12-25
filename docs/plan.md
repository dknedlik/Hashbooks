# PageZero — Implementation Plan

Pure Go stdlib, zero external dependencies (`go.mod` has zero `require` lines), zero bytes of client JS (`CSP: script-src 'none'`, zero `<script>` tags). **Storage-first, bottom-up complete modules:** prove the storage engine's integrity, recovery, latency, and memory footprint on a minimal core schema first, then layer full domain entities, business logic, catalog/importers, MCP, and Zero-JS UI on top.

---

## 1. Package Layout & Dependency DAG

```text
internal/model/      # 1. Core domain types, enums, bitmasks, keys, validation (zero I/O)
internal/store/      # 1. Tier 1 engine: Catalog/Accounts/UserLibraries, TLV+CRC32 WAL, snapshots
internal/service/    # 2. Shared reading/account/analytics/export ops + ownership checks
internal/catalog/    # 3. Open Library client, cover thumbnailer, CSV importers, classifier
internal/mcp/        # 4. Stdlib JSON-RPC 2.0 MCP server + scoped Bearer token auth
internal/web/        # 5. Zero-JS SSR UI, CSP/CSRF/auth middleware, SVG analytics charts
cmd/pagezero/        # 5. Binary entrypoint: config, store open, HTTP server, graceful shutdown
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

## 3. Bottom-Up Module Build Order

| # | Module | Complete Scope | Done When |
|---|---|---|---|
| **1** | `internal/model` (minimal) + `internal/store` | 6 hot entities (`Work`, `Edition`, `User`, `UserBook`, `ReadThrough`, `ProgressLog`), full Tier 1 WAL/snapshot/compaction engine, torn-tail & corruption recovery, tenant isolation, zero-dep `go.mod` guard, and configurable scale/memory/latency harness. | All integrity, torn-tail, compaction, tenant-isolation, and `-race` tests pass; scale harness measures heap/RSS, cold load, compaction, and p50/p95/p99 latencies. |
| **2** | Full `internal/model` + `internal/store` extensions | Add remaining schema (`AuthIdentity`, `Session`, `AccessToken`, `ImportJob`/`ImportRow`, `Classification`, `User.YearlyGoals`, reviews/notes/shelves) as new versioned TLV ops/fields on the proven engine. | Non-breaking WAL/snapshot compatibility verified; full auth/import/override store tests pass. |
| **3** | `internal/service` | Shared business operations (library CRUD, re-reads, progress normalization, ratings/reviews, shelves, facet overrides, yearly goals, full analytics projections, JSON/CSV export) + strict ownership checks. | All domain workflows, re-read stats, override inheritance, isolation, and export tests pass. |
| **4** | `internal/catalog` | Cache-on-miss Open Library search/ISBN client (strict timeouts, bounded reads), content-addressed cover thumbnailer (`covers/<sha256>.jpg`), Goodreads & StoryGraph CSV importers + match worker, optional Work classifier. | Mocked HTTP + real CSV fixture tests, cover size/pixel guards, and classification vocabulary validation pass. |
| **5** | `internal/mcp` | Stdlib JSON-RPC 2.0 MCP server over `net/http`, scoped `Bearer pz_...` token auth, all 9 read/write tools calling `internal/service`. | Protocol, scope, and cross-user isolation tests pass; mutations match `service` state identically. |
| **6** | `internal/web` + `cmd/pagezero` | Complete Zero-JS SSR app (strict CSP `script-src 'none'`, PBKDF2/TOTP/OAuth2 redirects, CSRF, Shelf/Book/Add/Import/Settings views, full clickable SVG analytics suite, chunked import streaming) + CLI binary. | Zero `<script>` & CSP guard tests pass on all routes; end-to-end flows + fuzz suites pass. |

---

## 4. Verification Gate (Every Module — 100% Clean Required)

Zero compiler warnings, formatting diffs, vet issues, or static-analysis findings are permitted before committing any module:

1. `gofmt -l .` produces zero output.
2. `go build ./...`, `go vet ./...`, `staticcheck ./...`, and `golangci-lint run ./...` pass with **0 warnings and 0 errors**.
3. `go test -race ./...` passes cleanly.
4. Zero external deps: `go.mod` contains zero `require` directives (enforced by test).
5. Zero client JS (Module 6): every HTTP response enforces `Content-Security-Policy: ... script-src 'none'` and zero `<script` tags.

---

## 5. Post-MVP Product Roadmap

See [product-roadmap.md](product-roadmap.md) for the HashBooks positioning and post-MVP roadmap covering the **Reading Journal & Monthly/Annual Wraps**, **Opt-In Public Share Cards (`og:image` 1200×630 JPEG)**, **Longitudinal Book Records**, **Reading Goals**, and launch milestones.
