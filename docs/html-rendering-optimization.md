# HashBooks — HTML Rendering & Web Layer Optimization Plan

> **Status:** Refined with **Claude Opus 5.5 (High)** empirical `pprof` + `go test -overlay` review (ready for implementation after eviction hardening completes).
> **Scope:** `internal/web/` (and optional cover-existence cache in `internal/catalog/`). Zero changes to `internal/store/`, `internal/model/`, `go.mod`, or `./data/` in this plan — dominant store/service costs are documented separately in §1.1.

---

## 1. Goals, Measured Reality & Safety Invariants

HashBooks already serves a 48-book `/shelf` in `0.50 ms`, a 500-book `/shelf?show=all` in `0.79 ms` (`1.05 ms` gzipped), `/book/{id}` in `0.47 ms`, live `/add` search in `160 µs`, and `/stats` (9 SVG charts + 365-day heatmap) in `1.45 ms` using pure Go stdlib.

Live CPU and heap profiling (`go test -bench` + `pprof`, Apple M1 Max, Go 1.27.5) shows where time and allocations **actually** go per route:

| Route (Benchmark) | Time/op | Allocs/op | B/op | Real Bottleneck (pprof) |
|---|---:|---:|---:|---|
| `/shelf` 48 (`BenchmarkSSRShelfPage`) | `0.50 ms` | `2,898` | `777 KB` | `ListBooks` ~55% (sort ~29%), `ViewLibrary` ~21%, **render ~17%** |
| `/shelf?show=all` 500 (`BenchmarkSSRShelf`) | `0.79 ms` | `5,796` | `1.39 MB` | Same breakdown (`getWork`/`getEdition` string copies ≈ 71% of handler allocs) |
| `/shelf?show=all` gzip (`BenchmarkSSRShelfGzip`) | `1.05 ms` | `5,811` | `1.41 MB` | `ListBooks` ~42%, **gzip ~22%**, render ~20% |
| `/book/{id}` (`BenchmarkSSRBook`) | `0.47 ms` | `3,401` | `205 KB` | **template ~55%** (reflect `evalCall` ~26%), `SimilarWorks` ~36% |
| `/stats` (`BenchmarkSSRStatsSVG`) | `1.45 ms` | `15,148` | `1.72 MB` | **SVG ~35–40% (heatmap alone = 5,566 allocs)**, template ~31%, `GetStats` ~23% |
| Live `/add` (`BenchmarkLiveSearchAdd`) | `160 µs` | `1,773` | `101 KB` | **`html/template` ~89%** (`reflect.FieldByNameFunc` ~29%) |
| Live `/shelf` (`BenchmarkLiveSearchShelf`) | `0.51 ms` | `4,375` | `577 KB` | Store/service (full `ListBooks` on every keystroke) |
| Logged-out `/` identity (probe) | `13 µs` | `117` | `18 KB` | Template + buffer growth (`bytes.growSlice` = 38% of bytes) |
| Logged-out `/` gzip (probe) | `32 µs` | `125` | `27 KB` | **gzip ~60%** (`sync.Pool` writer churn + dynamic Huffman setup) |
| `/static/app.js` pre-gzipped (probe) | `4.3 µs` | `38` | `8.8 KB` | Practical floor for a pre-gzipped static response |

**Key takeaway:** HTML/SVG/gzip rendering dominates live `/add` (**89%**), `/stats` (**~70%**), `/book` (**~55%**), and logged-out `/` (**~60%+**), while `/shelf` is dominated by `service.ListBooks` + `store.getWork` (only **~17–20%** is rendering).

### 1.1 Dominant Costs Explicitly Outside This Plan (Future Store/Service Plan)
To move `/shelf` and live `/shelf` dramatically further requires a separate `internal/service` + `internal/store` pass:
- Sort compact index entries in `service.ListBooks` instead of moving large `BookSummary` structs by value (~29% of `/shelf` CPU).
- Push pagination into `ListBooks` so a 48-book page does not materialize `Work`/`Edition` strings for all 500 books before slicing.
- Reduce `store.getWork` / `getEdition` per-card string/slice copies (~71% of `/shelf` handler allocations).
- Optimize `SimilarWorks` (~36% of `/book/{id}` CPU).

### 1.2 Hard Safety & Correctness Invariants
1. **100% Go memory safety:** Zero `unsafe`, zero pointer arithmetic, zero CGo. All buffers use bounds-checked Go slices and `bytes.Buffer`.
2. **Strict `sync.Pool` lifetime & cap discipline:**
   - Pooled buffers MUST NEVER escape past a synchronous `w.Write(buf)` call.
   - Any pooled `*bytes.Buffer` exceeding `256 KiB` (`maxPooledShelfBuf` already exists at `256 KiB`) MUST be dropped rather than returned to `sync.Pool`.
   - Any pooled `*[]byte` MUST write the grown slice header back (`*bp = buf[:0]`) before `Put` and drop if `cap > 256 KiB`.
   - Pooled `*gzip.Writer`s MUST call `Reset(io.Discard)` before returning to the free-list/pool.
3. **Strict XSS & escaping equivalence:**
   - Fast-path escapers (`writeEscapedHTML`, `writeQueryEscaped`) MUST be byte-for-byte identical to `html.EscapeString` and `url.QueryEscape` across all inputs (enforced by native Go fuzzers).
   - Note: `html/template` differs from `html.EscapeString` (`+` → `&#43;`, NUL → `\uFFFD`, URL attrs `%xx` lowercase, `#ZgotmplZ` scheme filter), so parity between a fast renderer and a template renderer is defined as **entity-decoded, whitespace-normalized equivalence** (`html.UnescapeString(normalizeWS(fast)) == html.UnescapeString(normalizeWS(tmpl))`).
   - Unescaped writes are permitted **only** for closed enums and numerics (`StatusKey`, `statusLabel`, ratings, numeric IDs). Every client-influenced string — **including cookie-derived values (flash messages, anonymous CSRF tokens)** — MUST be validated or escaped.
   - All `href=`, `src=`, and `action=` attributes emitted by fast paths MUST start with `/` (asserted by automated test) so losing `html/template`'s `#ZgotmplZ` filter cannot introduce `javascript:` URLs.
4. **Zero-JS parity & `≤ 1,024 B` JS budget:** Every route must keep passing the Zero-JS test suite (including **gunzipped** response assertions when testing pre-gzipped paths), strict Zero-JS cookie mode (`__Host-hb_nojs=1` → `CSP: script-src 'none'`), and `len(gzip(app.js)) <= 1024` (currently `842 B`).
5. **Zero external dependencies:** `go.mod` stays stdlib-only.

---

## 2. Verified Hotspots in `internal/web/`

| ID | File & Lines | Verified Behavior / Measured Cost |
|---|---|---|
| **H1** | `render_fast.go:116, 196–698` | 23 `html.EscapeString` + 1 `url.QueryEscape` calls. Stdlib already allocates 0 on clean ASCII strings, so gains only appear on titles/authors containing `' " & < >` or spaces (isolated 48-card `renderShelfFast`: `104` allocs clean vs `344` allocs hostile). |
| **H2** | `server.go:995–1009` | `Server.render()` allocates a fresh `var buf bytes.Buffer` per request (`bytes.growSlice` = **38% of logged-out `/` alloc bytes**). |
| **H3** | `handlers.go:1976, 1978, 2020–2068, 2100` | Live `/add` parses `r.URL.Query()` twice, calls `SignCSRF` + allocates `map[string]string{"add": ...}` + fresh `bytes.Buffer`, runs `html/template` (**89% of CPU**), and re-queries `ListEditions` at line `2100` for works with zero editions. |
| **H4** | `svg.go:28–627` | **9 SVG chart renderers** (goal, monthly, heatmap, rating, 4× facet, format) use `fmt.Fprintf` + `fmt.Sprintf` + `url.Values{...}.Encode()` per bar/day. Heatmap alone accounts for **5,566 of 15,148 allocs** on `/stats`. |
| **H5** | `handlers.go:514`, `server.go:772`, `landing.html:16` | Logged-out `/` currently embeds OAuth forms + a per-visitor `AnonCSRF` cookie token (`ensureAnonCSRF`), preventing static pre-gzipping and exposing cookie-derived token text to template rendering. Moving auth forms strictly to `/login` makes `/` a pure static marketing page with zero cookies or per-visitor bytes. |
| **H6** | `gzip.go:15–23, 209–222` | Real gzip cost (~60% of logged-out `/`, ~22% of `/shelf?show=all`) is `sync.Pool` evicting `*gzip.Writer`s on GC (triggering hundreds of KB of `flate.NewWriter` allocations) + dynamic Huffman setup (~19 µs on small 2.6 KB pages). Pooling the ~64 B `gzipResponseWriter` saves only 1 alloc. |
| **H7** | `templates/*.html` (`60,332 B` raw) | Template indentation adds 26–32% raw bytes on `/book` and `/add`, inflating both buffer writes and gzip CPU. |
| **H8** | `render_fast.go`, `svg.go` (`Rating.String()`) | `Rating.String()` uses `fmt.Sprintf` — 1 heap alloc per shelf card (48–500/req) and 20 per rating SVG. |
| **H9** | `handlers.go` (`coverURL` → `CoverFilePath`) | Performs `hex.EncodeToString`, string concat, and **2× `os.Lstat` syscalls per book cover per card** (up to 1,000 syscalls on 500-book `?show=all`; hidden in current benchmarks because bench fixtures lack covers). |
| **H10** | `handlers.go` (`addHitView`, `pageBase`) | Embedded structs (`addHitView{catalog.SearchHit}`, `pageBase`) trigger `reflect.FieldByNameFunc` inside `html/template` — **~29% of live `/add` CPU** and ~10% of `/` alloc bytes. |
| **H11** | `templates/book.html` | FuncMap calls inside loops: `{{if eq (printf "%d" …) (printf "%d" .Value)}}` × 20 `RatingSteps`, and 10× `index .CSRF (printf "book:%d:…")`. |
| **H12** | `handlers.go:2774` (`buildStatsHref`) | Builds ~40 `url.Values` maps per `/stats` render. |
| **H13** | `handlers.go` (404 / 429 paths) | Anonymous `404` (`28 µs` gzipped) and `429` rate-limit rejections run `currentSession` + `html/template` on every rejected flood request. |

---

## 3. Concrete Optimizations (Refined & Verified)

### Opt 1 — Surgical Escapers, Precomputed `ratingText`, Cover Path & 64 KiB Spill (`escape.go`, `render_fast.go`)
- Keep `bytes.Buffer` in `render_fast.go` (no 760-line `*[]byte` rewrite needed); raise initial `shelfBufPool` pre-size from `32 KiB` → **`48 KiB`** (48-card page is `28–31 KiB`, eliminating growth on typical requests; keep `maxPooledShelfBuf = 256 KiB`).
- Add ~30-line zero-alloc `writeEscapedHTML(b *bytes.Buffer, s string)` and `writeQueryEscaped(b *bytes.Buffer, s string)` byte-identical to `html.EscapeString` / `url.QueryEscape` (fuzzed with `FuzzWriteEscapedHTML`, `FuzzWriteQueryEscaped`).
- Add a **precomputed `ratingText [21]string`** table in `internal/web` initialized once from `model.Rating(i).String()` (zero `internal/model` changes; saves 48–500 allocs per `/shelf` and 20 per rating SVG).
- **Spill at 64 KiB** in `writeShelfResults`: once headers are committed, `if buf.Len() > 64<<10 { _, _ = w.Write(buf.Bytes()); buf.Reset() }` — keeps memory bounded on 2,000-card (`815 KB`) pages and lets gzip stream incrementally (safe because `renderShelfFast` has no error path after its first write).
- Write cover URLs directly via `hex.AppendEncode` / `writeUint` (eliminating `hex.EncodeToString` + concat), and remove the per-card `os.Lstat` syscalls (see Opt 8 below).
- Add a **hostile/apostrophe benchmark fixture** (`"Ender's Game"`, `"Harry Potter & the ..."`, `"O'Brien"`) so Opt 1's escaping gains are actually measured.

### Opt 2 — Pooled Render Buffers in `Server.render()` (`server.go`)
- Pool `*bytes.Buffer` pre-sized to **`32 KiB`** (covers `/book` at `22 KB` and `/add` at `19 KB`; drop on `Put` if `Cap() > 256 KiB`, so `/stats` at `128 KB` fits cleanly).
- Always return the buffer via `defer` (including on template errors) and write `buf.Bytes()` synchronously once before returning.

### Opt 3 — Live Search (`/add`) Two-Tier Cleanup (`handlers.go`, `templates/add.html`)
- **Tier 1 (do first, minimal diff, keeps 100% `html/template` safety):**
  - Replace embedded `catalog.SearchHit` inside `addHitView` with explicit named/flat fields to eliminate `reflect.FieldByNameFunc` (**~29% of live `/add` CPU**).
  - Parse `r.URL.Query()` once instead of twice (`:1976`, `:1978`).
  - Carry `hasEditions bool` from the first loop so `toAddHitViews` (`:2100`) never calls `s.st.ListEditions(work.ID)` a second time for works with zero editions.
- **Tier 2 (only if Tier 1 isn't fast enough):**
  - Add `renderAddResultsFast` covering all branches (remote, ISBN, in-library, `Edition.ID == 0` with OL key), hoisting `SignCSRF("add")` once per response, and tested with `html.UnescapeString(normalizeWS(fast)) == html.UnescapeString(normalizeWS(tmpl))` over a hostile fixture (`C++`, `O'Brien`, `<script>`, NUL).

### Opt 4 — Zero-Alloc SVG Builders & `buildStatsHref` (`svg.go`, `handlers.go`)
- **Quick win first (Phase A):** Hoist heatmap hrefs by distinct year (`hrefByYear` has ≤ 2 entries for a 365-day window!), immediately cutting the majority of the **5,566 heatmap allocations** on `/stats`.
- **Full builder pass (Phase B):** Replace `fmt.Fprintf` / `fmt.Sprintf` / `url.Values{...}.Encode()` across all **9** SVG renderers and `buildStatsHref` (`handlers.go:2774`) with pooled `*bytes.Buffer` + `writeEscapedHTML` + `writeQueryEscaped` + `strconv.AppendInt`/`AppendFloat(..., 'f', 1, 64)`.
- **Strict key-ordering parity:** Direct query formatters MUST emit keys in `url.Values.Encode()` sorted order (`status=...&amp;year=...`, `max_rating=...&amp;min_rating=...`, `format=...&amp;year=...`) with `&amp;` inside HTML/SVG attributes.
- **UTF-8 truncation parity:** Preserve `svgTruncate`'s rune-based behavior (and invalid UTF-8 → U+FFFD replacement on truncated strings, or document explicitly); keep `TestSVGChartsEmptyPartialLeapYearAndHostileLabels` and add a label fuzzer since `template.HTML` bypasses `html/template` escaping.
- **Realistic target:** `/stats` drops from `1.45 ms` → **`~0.8–1.0 ms` (−35–45%)**; going further requires a fast `stats.html` renderer and `GetStats` work.

### Opt 5 — Pure Static Pre-Gzipped `/` Marketing Page + Static `404`/`429` (Decided!)
- **Product & Security Decision:** `/` (`landing.html`) is a pure marketing page with a clean **"Sign In" / "Get Started"** link to `/login` — **all OAuth (`Google`/`GitHub`/`Apple`) and local auth forms live exclusively on `/login` (and `/register`)**.
- **Why this wins on every axis:**
  - Completely eliminates `ensureAnonCSRF`, `Set-Cookie`, per-visitor tokens, and the cookie-derived XSS surface on `GET /`.
  - At startup, pre-render AND pre-gzip (`gzip.BestCompression`, `~1.1 KB`) both `StrictZeroJS` variants (`false` / `true`) of `landing.html` into immutable byte slices in RAM (with strong representation-distinct ETags — safe because there is zero `Set-Cookie` or per-visitor state!).
  - On `GET /`:
    - Valid session cookie → `303 /shelf` (unchanged).
    - Non-empty flash cookie → fall back to dynamic `s.render` (unchanged).
    - Anonymous visitor (99.9% of `/` traffic) → serve pre-gzipped (if `acceptsGzip(r)`) or raw immutable bytes directly in **`~4–5 µs`**, bypassing `html/template` and `withGzip` completely! On `HEAD`, send identity `Content-Length` with no `Content-Encoding`.
  - Also safe to edge-cache on Caddy or Cloudflare (for anonymous visitors without a session cookie) if ever desired.
- **Static anonymous `404` & `429`:** Pre-render (and pre-gzip for `404`) static anonymous `404 Not Found` and `429 Too Many Requests` bodies so rate-limited floods never touch `currentSession` or `html/template`.
- **Bonus hardening on `/login`:** Still strictly validate any existing `AnonCSRF` cookie on `/login` against `^[A-Za-z0-9_-]{32,64}$` (re-minting if malformed) as defense-in-depth!

### Opt 6 — GC-Surviving `*gzip.Writer` Free-List (`gzip.go`)
- Replace pure `sync.Pool` eviction churn with a small **bounded channel free-list** (`chan *gzip.Writer`, capacity `2 * runtime.GOMAXPROCS(0)`, capped at a few MiB total) backed by `sync.Pool` / `gzip.NewWriterLevel(..., gzip.BestSpeed)` overflow. Always call `gz.Reset(io.Discard)` before returning to the free-list.
- Benchmark `gzipMinSize` at `512 B` vs `1,400 B` (~1 TCP MTU — below 1 packet, gzip spends ~15–19 µs CPU without saving a round trip).
- **Preserve all `gzipResponseWriter` semantics:** `Flush` before first write commits identity; `http.ResponseController` (`SetWriteDeadline`, `Flush`, `Hijack`) works via `Unwrap()`; pre-existing `Vary: Cookie` is preserved alongside `Accept-Encoding`. Do NOT bother pooling the 64-byte `gzipResponseWriter` struct unless benchmarks show measurable benefit.

### Opt 7 — Boot-Time `parse.TextNode` Dedent-Only Normalizer (`server.go`)
- **Decision:** Do NOT collapse `>\s*\n\s*<` → `><` (breaks space between inline siblings like `</a>\n<a>`) and do NOT hand-edit ~500 `{{- -}}` tags across templates.
- Instead, run a ~25-line stdlib `text/template/parse` walker once after `ParseFS` (before first `Execute`) that dedents leading spaces/tabs after newlines (`\n[ \t]+` → `\n`) **only inside `parse.TextNode`s** (never touching `{{...}}` actions).
- Preserves a single newline between elements (100% layout-neutral; `-26–32%` raw HTML on `/book` & `/add`, ~80% of max gzip savings).
- **Safety guards:** Boot-time panic if any `TextNode` contains `<pre` or `<textarea` with an embedded newline, plus an automated golden test asserting `collapseWS(minified) == collapseWS(original)` for every page and variant.

### Opt 8 — Eliminate Per-Card `os.Lstat` Cover Syscalls (`internal/catalog`, `internal/web`)
- `coverURL` → `CoverFilePath` currently issues **2× `os.Lstat` syscalls per card** with a cover (1,000 syscalls on 500-book `?show=all`).
- Fix via a tiny in-memory `sync.RWMutex`-guarded `coverExists map[[32]byte]struct{}` (or `uint64` hash set) populated on boot / cover save in `internal/catalog`, OR emit `/covers/<hex>.jpg` directly and let `handleCoverFile` serve the cached file or SVG fallback on miss (zero syscalls during HTML rendering!).
- Add a benchmark fixture with real `CoverSHA256` files on disk so the syscall win is measured directly.

### Opt 9 — `book.html` Template Loop Cleanup (`handlers.go`, `templates/book.html`)
- Precompute `Selected bool` on rating radio options and named CSRF fields on the `book.html` view struct, eliminating `{{if eq (printf "%d" …) (printf "%d" .Value)}}` × 20 and 10× `index .CSRF (printf "book:%d:…")` FuncMap calls per `/book/{id}` render.

---

## 4. Phased Implementation Order (Ranked by Measured ROI)

1. **Phase A (Trivial diffs, biggest immediate wins):**
   - `ratingText [21]string` table (Opt 1)
   - Heatmap per-year href hoist (Opt 4 quick win)
   - Pooled `32 KiB` render buffer in `Server.render()` (Opt 2)
   - De-embed `catalog.SearchHit` from `addHitView` + single `r.URL.Query()` + `hasEditions` (Opt 3 Tier 1)
   - `book.html` precomputed `Selected` / CSRF fields (Opt 9)
   - GC-surviving `*gzip.Writer` free-list + `gzipMinSize` 512 vs 1,400 B measurement (Opt 6)
2. **Phase B (High-ROI structural speedups):**
   - Full zero-alloc `svg.go` builders (all 9 renderers) + `buildStatsHref` (Opt 4)
   - Surgical `writeEscapedHTML`/`writeQueryEscaped` + `48 KiB` pool + 64 KiB spill + hostile bench fixture (Opt 1)
   - Cover existence syscall removal + cover bench fixture (Opt 8)
3. **Phase C (Traffic shield & polish):**
   - Pure static pre-gzipped `/` marketing page (moving OAuth buttons strictly to `/login`, zero `AnonCSRF`/`Set-Cookie` on `/`) + static anonymous `404`/`429` + strict `AnonCSRF` cookie format validation on `/login` (Opt 5)
   - Boot-time `parse.TextNode` dedent-only normalizer + whitespace-equivalence test (Opt 7)
   - Opt 3 Tier 2 (`renderAddResultsFast`) **only** if Tier 1 measurements still justify bypassing `html/template`

---

## 5. Mandatory Verification & Benchmark Gate

Before committing any phase:
1. **Benchmarks (`go test -run='^$' -bench=. -benchmem -count=10 ./internal/web`):** Compare before/after with `benchstat` across all real benchmarks:
   - Existing: `BenchmarkSSRShelfPage`, `BenchmarkSSRShelf`, `BenchmarkSSRShelfGzip`, `BenchmarkSSRBook`, `BenchmarkSSRStatsSVG`, `BenchmarkLiveSearchShelf`, `BenchmarkLiveSearchAdd`
   - New: `BenchmarkSSR*Gzip` for all routes, hostile-title `/shelf` seed, real-cover-file `/shelf` seed, `BenchmarkLanding{Identity,Gzip}{,Providers}`, `BenchmarkAnon404`, `BenchmarkAnon429`
2. **Fuzzing & Security:**
   - `FuzzWriteEscapedHTML` (`== html.EscapeString`) and `FuzzWriteQueryEscaped` (`== url.QueryEscape`)
   - Exported SVG label fuzzer + `TestSVGChartsEmptyPartialLeapYearAndHostileLabels`
   - Hostile `AnonCSRF` cookie injection test (`' < > &`) verifying re-mint & zero XSS
   - Fast-path relative-URL test asserting every `href=`/`src=`/`action=` starts with `/`
   - Zero-JS & strict Zero-JS (`script-src 'none'`) tests run on **gunzipped** responses, plus `app.js <= 1,024 B`
   - `HEAD` identity check + `ResponseController` / `Vary` / `gzip` edge-case tests
3. **PGO & Full 6-Step Repo Gate:**
   - Regenerate `cmd/hashbooks/default.pgo` after Phase B.
   - `gofmt -l .`, `go build -pgo=auto ./...`, `go vet ./...`, `staticcheck ./...`, `golangci-lint run ./...`, `go test -race ./...`.
