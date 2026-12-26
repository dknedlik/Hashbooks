# HashBooks — Repository Invariants

Universal constraints for every contributor and automated tool working in this repository.

## 1. Zero External Dependencies

- **Backend:** Pure Go standard library only. `go.mod` currently declares `go 1.27.5`. `TestZeroDependencies` rejects `require` directives (it does not enforce Go version or frontend rules).
- **Frontend:** Zero `npm`, `node_modules`, bundlers, transpilers, or third-party/vendored JS libraries.

## 2. Zero-JS Baseline, Progressive Enhancement & CSP

Keep three requirements distinct:

- **Mandatory functional fallback:** Every core route, search, filter, mutation, import, and SVG chart must work with JavaScript disabled. Preserve automated coverage. Prefer native HTML/CSS (`<details>`, `popover="auto"`, `@view-transition`, `:has()`).
- **Standard mode (permitted enhancements):** Dependency-free vanilla JS belongs exclusively in `internal/web/static/app.js`, limited to:
  - `data-live-search`: local-only, L1-first with optional L2 `OLA1` archive fallback; never contact remote Open Library HTTP on keystrokes.
  - `data-swap`: same PRG endpoints and server-rendered HTML as native forms.
  - `data-copy`: clipboard copy.
  - Preserve native form submission, PRG behavior, IME composition, and input focus.
- **Hard JS budget:** Both Go `gzip.BestSpeed` output and the HTTP-served gzipped `app.js` body must be `<= 1,024` bytes (enforced by `TestAppJSGzipBudgetAndSafety`; run with `-v` for current sizes).
- **Strict Zero-JS mode:** The cookie-backed setting (`hb_nojs` / `__Host-hb_nojs`) must omit all `<script>` tags and enforce `script-src 'none'` across HTML renderers.
- **HTML CSP (`internal/web/server.go`):** `default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self'; form-action 'self' <enabled OAuth origins>; frame-ancestors 'none'; base-uri 'none'` (strict mode replaces `script-src 'self'` with `script-src 'none'`). Enabled `/mcp` bypasses HTML CSP and serves `default-src 'none'; script-src 'none'; frame-ancestors 'none'` (`internal/mcp/mcp.go`).
- **Forbidden everywhere:** inline `<script>`, `on*=` attributes, `javascript:` URLs, `eval(`, `new Function`, `document.write`, `unsafe-inline`, `unsafe-eval`.

## 3. Repository Layout & Docs

- `cmd/hashbooks/` — Main binary (`serve`, `backup`, `compact`, `verify`, `inspect`, `salvage`, `default.pgo`)
- `cmd/hb-seed/` — Offline streaming Open Library dump seeder (L1 snapshot + L2 `OLA1` archive)
- `cmd/hb-load/` — Load/stress driver, corpus seeder, and WAL benchmark harness
- `internal/model/` — Domain types, enums, bitmasks, validation (zero I/O in production code; hosts `TestZeroDependencies`, which reads `go.mod`)
- `internal/store/` — Custom storage engine (`PZS1` v1/v2 snapshots, immutable `PZU1` per-user generations, lazy hydration/eviction, TLV+CRC32 WAL)
- `internal/olarchive/` — Read-only mmap `OLA1` L2 Open Library archive (with `pread` fallback, Bloom filter, and slab block cache)
- `internal/service/` — Reading/account/analytics/export logic and ownership checks
- `internal/catalog/` — L1/L2/L3 catalog search, cover cache, CSV importers
- `internal/mcp/` — Stdlib JSON-RPC 2.0 MCP server with scoped `hb_...` Bearer auth
- `internal/web/` — SSR handlers, fast renderer, templates, SVG charts, OAuth2, `static/app.js`
- Key docs: `README.md`, `docs/plan.md`, `docs/architecture.md`, `docs/domain-model.md`, `docs/lazy-user-eviction-plan.md`, `docs/catalog-scaling-plan.md`, `docs/html-rendering-optimization.md`, `docs/load-test-plan.md`

## 4. Mandatory Verification Gate

Run and pass cleanly before finishing non-trivial changes:

```bash
test -z "$(gofmt -l .)" && go build ./... && go vet ./... && staticcheck ./... && golangci-lint run ./... && go test -race ./...
```

- Zero `gofmt` diffs, compiler warnings, `go vet`, `staticcheck`, or `golangci-lint` findings.
- Key guardrail tests to confirm after relevant edits:
  - `go test ./internal/model -run TestZeroDependencies`
  - `go test ./internal/web -run '^(TestAppJSGzipBudgetAndSafety|TestZeroJSAndStrictCSPAllRoutes|TestZeroJSGunzippedAllRoutes|TestLiveSearchAndStrictZeroJSMode|TestAddL2Search|TestAddL2SearchL1FastPath|TestPrecompressedStaticAssetsAndETag)$'`

## 5. Storage, Concurrency & Wire Compatibility

- **Frozen golden fixtures — do not regenerate or overwrite in place:**
  - `internal/store/testdata/v1_golden/`
  - `internal/store/testdata/v2_golden/`
  - `internal/olarchive/testdata/v1_golden/`
- Keep `PZ_REGEN_GOLDEN`, `HASHBOOKS_REGEN_GOLDEN_V2`, and `UPDATE_GOLDEN` unset during normal verification. Never regenerate frozen fixtures to make a failing compatibility test pass.
- Keep TLV evolution backwards-compatible; read-only tools (`verify`, `inspect`) must never mutate target directories.
- **Lock ordering & callback lifetimes:** Never retain `LibraryView`, `CatalogView`, or borrowed arena-backed slices beyond their callbacks. `ViewLibrary` callbacks must not reenter `ViewLibrary` or acquire `walMu`. `ViewCatalog` callbacks must not acquire `slot.mu` or `searchMu`.
- **`opBatch` atomicity & compatibility (`internal/store/codec.go`):** `opBatch` is WAL-only (never valid in snapshots or `PZU1`). Preserve single-user ownership and all-or-nothing semantics across validation, WAL replay, salvage, rollback, and publication (no torn reads or partially applied batches). Current `maxBatchOps = 256` accepts older WALs with `<= 8` sub-ops, but older readers/salvage binaries built with `maxBatchOps == 8` reject `opBatch` frames containing `> 8` sub-ops.

## 6. Security, Auth & Tenant Isolation

- Enforce tenant ownership and token scopes at trust boundaries; never expose another user's private library or account records.
- Preserve origin checks, anonymous CSRF protection, and per-render masked, action-bound CSRF tokens for authenticated browser mutations.
- Preserve MCP's POST-only Bearer authentication, token scopes, `no-store` responses, and separate restrictive CSP.

## 7. Load & Stress Test Safety

- `hb-load seed` and `hb-load wal-bench` require a regular `.stress-test-marker` file in their target store data directory (`os.Stat` follows symlinks).
- Always use a fresh, disposable marked store directory. Keep corpus, report, and monitoring outputs in disposable locations as well.
- **Never** use `/var/lib/hashbooks/data/` as a writable store, benchmark target, or output directory. Never load-test production endpoints.
- Preserve the HTTP driver's port-443 refusal and authenticated canary preflight checks.

## 8. Repository Hygiene

- Never commit runtime stores, covers, WAL files (`wal.log`, `*.wal`), snapshots, `totp.key`, load-test corpora, local binaries (`/hashbooks`, `*.test`), temporary files (`*.tmp`), `.env`, or secrets/API keys outside existing frozen fixtures.
- `.gitignore` covers common artifacts, not all runtime files or credentials — review staged files before committing.
- Preserve existing `.gitignore` exceptions for the frozen golden fixtures listed in Section 5.
