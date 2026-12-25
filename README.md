# HashBooks

**A fast, quiet, zero-JavaScript, zero-dependency Goodreads / StoryGraph alternative written in pure Go.**

> *"I hate code, and I want as little of it as possible in my applications."*

**HashBooks** (`hashbooks.org`) is a single-binary reading tracker designed to serve an individual reader, a self-hosted group, or a multi-tenant service on a \$5/month VPS. Track physical books, ebooks, and audiobooks with first-class re-reads, StoryGraph-style analytics, smart shelves, Goodreads/StoryGraph CSV imports, and a native MCP server for your own AI agents.

---

## Non-Negotiable Constraints

1. **0 bytes of JavaScript** — Every HTTP response enforces strict `Content-Security-Policy: ... script-src 'none'`. Zero `<script>` tags, zero `on*=` attributes, zero `javascript:` URLs (enforced by automated tests).
2. **0 external Go dependencies** — `go.mod` contains zero `require` lines (enforced by `internal/model/zerodeps_test.go`). Pure Go standard library only.
3. **100% clean build & static analysis** — Zero `gofmt` diffs, zero compiler warnings, zero `go vet`, `staticcheck`, or `golangci-lint` issues, full `-race` test pass.
4. **No social media bloat** — No algorithmic feeds, likes, follower counts, or engagement traps.

---

## What Is Built & Verified

* **Custom Pure-Go Storage Engine (`internal/store`)** — Pointer-free dense slices, arena-backed text, delta-varint postings, 2-level Eytzinger vocabulary router, selectively materialized Top-64 high-DF cache, leader-follower group-commit TLV+CRC32 WAL, atomic compacted snapshots, online `backup` / `verify` / `inspect` / `salvage`, 50k-step shadow-model oracle, `SIGKILL` crash loop, fault injection, golden v1 wire-compatibility tests, and fuzzers.
* **Domain & Reading Service (`internal/model`, `internal/service`)** — Canonical `Work` vs `Edition` separation, quarter-star ratings (`0.25–5.0`), signed `int16` BCE publication years, `Status` (`TBR`, `Reading`, `Paused`, `Finished`, `DNF`), multiple `ReadThrough`s, `ProgressLog`s (auto-moving `TBR` → `Reading` and auto-finishing at `100%` / `PageCount` / `AudioSeconds`), private facet overrides, **Smart Shelves**, clickable Author & Series collections, single-pass analytics, streaming JSON/CSV export, PBKDF2 + RFC 6238 TOTP MFA + per-render XOR-masked CSRF tokens.
* **Catalog, Covers & Smart Importers (`internal/catalog`)** — L1-first local search with Open Library L2 cache-on-miss, batch ISBN prefetch (`/api/books?jscmd=details`), bounded author/work caches, 8-worker deterministic Goodreads & StoryGraph CSV importers with cross-import merge deduplication (enriching start dates, upgrading quarter-star ratings, preserving non-downgrading status), zero-JS live streaming progress, Open Library candidate & remote edition pickers, and content-addressed local cover cache (`covers/<sha256>.jpg`) with pixel-bomb guards and SVG fallbacks.
* **MCP Server (`internal/mcp`)** — Stdlib JSON-RPC 2.0 MCP server with scoped `hb_...` Bearer tokens and 9 read/write tools.
* **Zero-JS Web App & CLI (`internal/web`, `cmd/hashbooks`)** — Sub-millisecond zero-reflection `/shelf` renderer with 48/page pagination, auto-apply `<details>` filter menus, pooled `gzip` middleware, 6 clickable server-rendered SVG charts + 365-day heatmap, OAuth2 (Google, GitHub, Apple), pure-Go Reed-Solomon QR SVG for TOTP setup, PGO profile (`cmd/hashbooks/default.pgo`), automatic WAL compaction, live Unix-socket admin operations, and CLI subcommands (`serve`, `backup`, `compact`, `verify`, `inspect`, `salvage`).

---

## Measured Performance (Apple M1 Max, Pure Go Stdlib)

| Workload | Measured Result |
|---|---|
| **2M works / 17M postings index** | `383–455 MiB` heap · `1.98–2.73 s` cold open · `GetWork` **83 ns** |
| **2M-work full-text search** | Exact title **6.67 µs** · Title+author **7.83 µs** · Stopword `"the"` (provably exact) **15.42 µs** |
| **10k users / 5M books / 20M logs** | `1.60 GiB` heap (`~150 KB/user`) · `ViewLibrary` **459 ns–1.83 µs** · `Compact()` **2.19 s** |
| **Durable group-commit WAL (`fsync`)** | **4,933 writes/s** (p99 `11.1 ms`) |
| **500-book SSR `/shelf?show=all`** | **`0.82 ms`** (`~0.9 µs/book`) · **`16.2 KiB`** gzipped (`1.07 ms`) |
| **Default 48-book SSR `/shelf`** | **`0.54 ms`** (`537 µs`) |
| **Book detail & `/stats` (6 SVGs)** | `/book/{id}` **`0.46 ms`** · `/stats` **`1.58 ms`** |

---

## Quick Start

```bash
# Run locally (HTTP loopback dev mode)
go run ./cmd/hashbooks serve -addr :8080 -data ./data -insecure-http

# Build PGO-optimized static binary
go build -pgo=auto ./cmd/hashbooks

# Backup (works live against a running server via admin.sock, or offline), compact, verify, inspect, or salvage
go run ./cmd/hashbooks backup  -data ./data -out ./backup-dir
go run ./cmd/hashbooks compact -data ./data
go run ./cmd/hashbooks verify  -data ./backup-dir
go run ./cmd/hashbooks inspect -data ./data
go run ./cmd/hashbooks salvage -data ./data -out ./salvaged-dir

# Full verification gate
gofmt -l . && go build ./... && go vet ./... && staticcheck ./... && golangci-lint run ./... && go test -race ./...
```

---

## Documentation

* [docs/plan.md](docs/plan.md) — Implementation plan, completed module status, and mandatory 100%-clean verification gate.
* [docs/product-roadmap.md](docs/product-roadmap.md) — HashBooks positioning and post-MVP roadmap (Reading Journal & Monthly/Annual Wraps, Opt-In Public Share Cards, Longitudinal Book Records, Reading Goals).
* [docs/architecture.md](docs/architecture.md) — System design, zero-JS UI toolkit, pure-Go WAL/snapshot storage engine, zero-JS multi-tenant OAuth, MCP surface, and hosting profile.
* [docs/domain-model.md](docs/domain-model.md) — Canonical data model (`Work`, `Edition`, `UserBook`, `ReadThrough`, `ProgressLog`, `ImportJob`, `SmartShelf`, auth/tokens) and GC-friendly in-memory representation.
