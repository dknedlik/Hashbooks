# PageZero — Implementation Plan

Pure Go stdlib, zero external dependencies (`go.mod` has zero `require` lines), zero bytes of client JS (`CSP: script-src 'none'`, zero `<script>` tags). Every slice keeps code minimal and ships with `go test -race ./...` and `go vet ./...`.

---

## 1. Package Layout

```text
cmd/pagezero/        # main.go: flags/env, store open, HTTP server, graceful shutdown
internal/model/      # Domain types, enums, uint64 MoodMask, uint8 half-star ratings, validation
internal/store/      # Tier 1 engine: dense-slice Catalog/Accounts/UserLibraries, CRC32 WAL, snapshots
internal/service/    # Shared reading ops, analytics projections, export, strict tenant/ownership checks
internal/web/        # Zero-JS SSR handlers, embedded templates/CSS, CSP/CSRF/auth middleware, SVG charts
internal/catalog/    # Open Library cache-on-miss client, cover cache, Goodreads/StoryGraph CSV importers
internal/mcp/        # Thin stdlib JSON-RPC 2.0 MCP server + scoped Bearer token auth over internal/service
```

---

## 2. Core `Store` Contract (`internal/store`)

**Concurrency & GC layout:**
- Three lock domains: `Catalog` (`sync.RWMutex`), `Accounts` (`sync.RWMutex`), and one `UserLibrary` (`sync.RWMutex`) per user.
- Dense `uint32` IDs indexing flat value slices (`[]Work`, `[]Edition`, `[]UserBook`, `[]ReadThrough`, `[]ProgressLog`) plus secondary lookup maps; low-cardinality facets as `uint16` / `uint64` bitmasks.
- **No escaping live pointers:** reads return value copies or execute inside a read-locked `View` callback that produces request-local value projections (`PageData`, `StatsView`). Locks are never held across network I/O.
- **Durability:** Every mutation encodes a deterministic `Op`, appends a length-prefixed, LSN-numbered, CRC32-checksummed WAL frame (`fsync`), and applies it in memory. Recovery loads `snapshot.bin` (at `snapshot_lsn`), replays WAL frames with `lsn > snapshot_lsn` verifying CRC32, and cleanly truncates any torn tail frame. `Compact()` writes `snapshot.tmp` → `fsync` → atomic `os.Rename` → `fsync(dir)` → retires covered WAL frames.

```go
type Options struct {
	SyncWrites bool // true in production (fsync per commit); configurable in benchmarks/tests
}

type LibraryView struct {
	UserID       uint32
	Books        func(fn func(model.UserBook) bool)
	ReadThroughs func(userBookID uint32, fn func(model.ReadThrough) bool)
	ProgressLogs func(readThroughID uint32, fn func(model.ProgressLog) bool)
	GetBook      func(workID uint32) (model.UserBook, bool)
	GetBookByID  func(userBookID uint32) (model.UserBook, bool)
	ImportJobs   func(fn func(model.ImportJob) bool)
}

type Store interface {
	// Lifecycle
	Close() error
	Compact() error
	LSN() uint64

	// Shared Catalog (stable external keys persisted for durable cross-references)
	GetWork(id uint32) (model.Work, bool)
	FindWorkByKey(key string) (model.Work, bool)
	SearchWorks(query string, limit int) []model.Work
	GetEdition(id uint32) (model.Edition, bool)
	ListEditions(workID uint32) []model.Edition
	PutWork(w model.Work) (model.Work, error)
	PutEdition(e model.Edition) (model.Edition, error)
	PutClassification(workID uint32, c model.Classification) error

	// Accounts, Sessions & MCP Tokens
	CreateUser(u model.User) (model.User, error)
	GetUser(id uint32) (model.User, bool)
	FindUserByKey(userKey string) (model.User, bool)
	FindUserByEmail(email string) (model.User, bool)
	PutAuthIdentity(id model.AuthIdentity) error
	FindAuthIdentity(provider, subjectID string) (model.AuthIdentity, bool)
	PutSession(s model.Session) error
	GetSession(tokenHash [32]byte) (model.Session, bool)
	DeleteSession(tokenHash [32]byte) error
	PutAccessToken(t model.AccessToken) (model.AccessToken, error)
	GetAccessToken(tokenHash [32]byte) (model.AccessToken, bool)
	RevokeAccessToken(userID, tokenID uint32) error

	// Tenant-Scoped User Libraries (all mutations validate ownership against userID)
	ViewLibrary(userID uint32, fn func(LibraryView) error) error
	PutUserBook(userID uint32, ub model.UserBook) (model.UserBook, error)
	PutReadThrough(userID uint32, rt model.ReadThrough) (model.ReadThrough, error)
	AppendProgress(userID uint32, pl model.ProgressLog) (model.ProgressLog, error)
	PutImportJob(userID uint32, job model.ImportJob) (model.ImportJob, error)
	PutImportRow(userID uint32, row model.ImportRow) error
}
```

---

## 3. Five Vertical-Slice Milestones

| Slice | Scope & Deliverables | Done When |
|---|---|---|
| **1. Tier 1 Storage Engine** | `internal/model` + `internal/store`: dense-slice `Catalog`/`Accounts`/`UserLibrary`, binary CRC32+LSN WAL, atomic snapshot + `Compact()`, torn-tail recovery, tenant-isolation & `go.mod` zero-dep guard tests. | `Open`→mutate→crash/truncate tail→reopen recovers exact state; `Compact()` retires WAL; `go test -race ./...` passes. |
| **2. Zero-JS HTTP Shell, Shelf/Book & 1 SVG Chart** | `internal/service` + `internal/web` + `cmd/pagezero`: strict CSP middleware (`script-src 'none'`), embedded templates/CSS, clickable Shelf view (GET query filters), Book page (CSS half-star rating, popover quick-log progress, re-read PRG `303`), and 1 server-rendered clickable `<svg>` chart (Monthly Books/Pages). | Running binary serves Shelf, Book, and SVG chart with 0 JS; automated test asserts CSP header and zero `<script>` tags on all routes. |
| **3. Multi-Tenant Auth & Full Analytics** | PBKDF2 email/password + RFC 6238 TOTP (`<svg>` QR), OAuth2/OIDC redirects (Google, GitHub, Apple `form_post`), `__Host-sid` cookies, `Sec-Fetch-Site` + HMAC CSRF, full SVG analytics (streak heatmap, rating histogram, mood/pace/format charts, yearly goals), and JSON/CSV export. | Cross-user isolation tests pass; auth/CSRF negative tests pass; all charts render as bookmarkable zero-JS SVGs. |
| **4. Discovery, Covers & CSV Importers** | Cache-on-miss Open Library search/ISBN client (bounded reads, strict timeouts), local cover thumbnailing (`covers/<sha256>.jpg`), Goodreads/StoryGraph CSV importers with chunked HTML streaming progress & review queue, plus optional global Work classifier & per-user facet overrides. | Search materializes works locally; CSV import streams live progress without JS; overrides cleanly inherit/clear global moods. |
| **5. Stdlib MCP Server & Hardening** | `internal/mcp`: JSON-RPC 2.0 endpoint over `net/http`, scoped `Bearer pz_...` token management (`/settings/tokens`), all 9 read/write MCP tools via `internal/service`, cross-interface isolation tests, WAL/CSV fuzzing, and 10k-user synthetic benchmark. | Agent tools mutate/read identical state as HTML; fuzz & `-race` tests pass; benchmark reports memory, p50/p95/p99, and recovery times. |

---

## 4. Verification Gate (Every Slice)

1. `go vet ./...` and `go test -race ./...` pass cleanly.
2. Zero external deps: automated test verifies `go.mod` contains zero `require` directives.
3. Zero client JS: automated test verifies every HTML/HTTP response includes `script-src 'none'` in `Content-Security-Policy` and zero `<script` occurrences.
