# HashBooks — Physical-Limits Load Testing & Capacity Planning Plan (v3)

> **Status:** Ready for `cmd/hb-load` implementation in a fresh session — synced to `HEAD` (`b42346c`).
> **Completed Prerequisites:**
> - **`e366cba`:** L2 local `/add` search fallback (ISBN miss + `<8` L1 hits on both live `X-HB-Live: 1` and normal search), lock-free `TouchSession`/`TouchAccessToken`, WAL group-commit leader handoff, verified `PZU1` stamp cache, and `150s` HTTP `IdleTimeout` (> Caddy's 120s default).
> - **`0e46cec`:** Non-blocking `Compact()` outside `walMu`, async background search index repack outside `walMu`/`searchMu`, single-fsync crash-atomic `opBatch` WAL commits + 512-stripe service user locks, and lock-free `admin.sock` telemetry (`GET /metrics`, GET-only `/debug/pprof/*`, `GET /debug/flight`).
> - **`b42346c`:** Cumulative lock-free `StoreStats` rate counters (`hydrations_total`, `clean_evictions_total`, `dirty_evictions_total`, `wal_syncs_total`, `wal_sync_ns_total`), `gc_heap_objects`, `gc_cycles_total`, and opt-in `-mutex-profile-fraction` / `-block-profile-rate` flags.
>
> **Hardware Under Test (SUT):** Netcup Manassas US VPS (`prod.hashbooks.org` / `62.83.234.75`) — **8 AMD64 vCPUs · 16 GiB RAM · 256 GiB NVMe · Debian 13.8 minimal · Caddy v2.11.9 (HTTP/2 + HTTP/3)**.
> **Seed & Prod Flags:** 7.78 GB real Open Library seed (1M L1 works + 42.1M L2 `ol-archive.bin`), `-user-idle-ttl 30m`, `-max-resident-users 50000`, `-mem-limit 12GiB`, `-compact-wal-bytes 64MiB`, `-compact-interval 6h`.
> **Execution Mode:** Because `prod.hashbooks.org` currently has zero live user traffic, stop `hashbooks.service` during stress runs and start the **exact same `hashbooks` binary** against a disposable `/var/lib/hashbooks/stress-test` directory directly on native NVMe ext4 (with read-only `-ol-archive /var/lib/hashbooks/ol-archive.bin`). This gives **100% unthrottled Netcup iron** (all 8 vCPUs, full 16 GiB RAM / true `-mem-limit 12GiB` cliff, bare NVMe `fsync`) while keeping `/var/lib/hashbooks` and prod's Caddyfile untouched (`rm -rf /var/lib/hashbooks/stress-test` restores everything afterward).
> **External Load Generator:** Your **OCI VM** drives all HTTP/TLS/Caddy stages (`S0`, `S4`, `S5`, `S6`) into a firewalled `:18443` Caddy test vhost on Netcup; pure storage/NVMe stages (`S1`, `S2`, `S3`) and `hb-load watch` run locally on Netcup.
> **Hard Constraints:** Zero external Go dependencies (`go.mod` stays empty). `cmd/hb-load` compiles as a completely separate standalone binary (never imported by or shipped inside `/opt/hashbooks/bin/hashbooks`).

---

## 1. Realistic, Grounded User & Traffic Models

Consumer reading trackers (Goodreads, StoryGraph, Hardcover) are **short-session, bursty, read-heavy** utilities: ~1.5 sessions/day, ~4 min mean duration, ~10 app requests/session, ~3× evening diurnal peak, and occasional 10×–30× viral/seasonal spikes (New Year's Reading Challenge, annual wraps, Hacker News front page).

### 1.1 Funnel-Consistent Capacity Tiers

Derived strictly from the engagement funnel — **MAU = 25% of Registered**, **DAU = 20% of MAU (5% of Registered)**, **1.5 sessions/DAU/day**, **10 app requests/session**, **3× diurnal peak**, **4 min active session + 30 min idle eviction TTL**:

- Peak-hour app RPS: $\text{RPS}_{\text{peak}} = \text{DAU} \times \frac{1.5 \times 10}{86{,}400} \times 3.0 \approx 0.000521 \times \text{DAU}$
- Peak concurrent in-session users (4 min window): $N_{\text{conc}} = \text{DAU} \times \frac{1.5 \times 240}{86{,}400} \times 3.0 \approx 0.0125 \times \text{DAU}$
- Peak resident user window (4 min active + 30 min idle TTL): $N_{\text{res}} = \text{DAU} \times \frac{1.5 \times 2040}{86{,}400} \times 3.0 \approx 0.106 \times \text{DAU}$

| Capacity Tier | Registered ($N_{\text{reg}}$) | DAU (5%) | Concurrent In-Session (4m) | Peak Resident Set (34m) | Funnel Peak App RPS | Funnel Peak Writes/s (12%) | Peak Total RPS (+1× Covers +20% Anon) | 10× Spike App RPS | 30× Ceiling Stress App RPS |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| **T1 — Indie** | 25,000 | 1,250 | 16 | 133 | 0.65 | 0.08 | 1.6 | 6.5 | 20 |
| **T2 — Growing** | 100,000 | 5,000 | 63 | 530 | 2.6 | 0.31 | 6.5 | 26 | 78 |
| **T3 — Mid-Size** | 500,000 | 25,000 | 313 | 2,650 | 13.0 | 1.6 | 32.5 | 130 | 390 |
| **T4 — 1M Scale** | 1,000,000 | 50,000 | 625 | 5,300 | 26.0 | 3.1 | 65.0 | 260 | 780 (+10k anon `/`) |

### 1.2 Session-Based Arrivals & Calibrated Zipf Skew

- **Session-level open-loop arrivals:** New sessions arrive as a cumulative Poisson process (`t += Exp(λ)` from a fixed epoch — never re-based on `now`).
- **Closed-loop within each session:** **At most 1 request in flight per user**, separated by lognormal think time (`median ~6s`, range `3–20s`, capped at ≤1 req / 2s per user).
- **Calibrated activity skew:** Zipf **$s = 0.8$** over the active DAU cohort (~56–59% of sessions from the top 10% of active users). *(Avoid $s = 1.15$, which puts ~17% of all traffic on a single user and artificially triggers same-user WAL splits and IP rate limits.)*
- **Cold-vs-hot hydration ratio is an emergent output:** With 1.5 sessions/day and `-user-idle-ttl 30m`, almost every session start hydrates a cold user (~10% of requests at 10 req/session).
- **Same-user concurrency** is run as its own explicitly labeled adversarial micro-scenario rather than mixed into realistic profiles.

### 1.3 Power-Law Library Size Distribution

| User Bucket | Account Share | Books/User | ReadThroughs & Logs | Reviews / Shelves | Est. `PZU1` Disk | Est. Hot RAM |
|---|---:|---:|---:|---|---:|---:|
| Dormant / Empty | 25.0% | 0–3 | 0–2 | Rare | 0–1 KiB | ~1 KiB |
| Casual Reader | 50.0% | 10–80 | 5–60 | ~15% books | 3–18 KiB | 15–45 KiB |
| Avid Reader | 20.0% | 100–500 | 80–600 | ~30% books, 2–4 shelves | 25–140 KiB | 80–350 KiB |
| Power Reader | 4.5% | 500–2,000 | 500–2,500 | ~40% books, smart shelves | 150–600 KiB | 0.4–1.5 MiB |
| Whale / Importer | 0.5% | 2,000–10,000 | 2,000–12,000 | Heavy reviews + logs | 0.6–3.0 MiB | 1.5–6.0 MiB |

*Seeding split:* Full 5-bucket Zipf libraries (referencing real L1 works/editions) are seeded for the **50k–100k active test cohort**. For the **250k–1M cold-account ladder (Stage S1)**, remaining cold accounts get **1-book stub libraries** — producing authentic `opUser`, `opIdentity`, `opSession`, `opUserGen` manifest entries, `PZU1` files, and ext4 inodes in minutes.

### 1.4 Code-Accurate Route, Search, Mutation, Import, MCP & Cover Mix

Anonymous edge traffic (`GET /`, `/static/*`, `404` scans) is benchmarked standalone (10k+ RPS surge) and overlaid at 20% in combined runs. Within **authenticated app sessions**:

| Category | Share | Exact Routes & Code-Accurate Request Details (`b42346c`) |
|---|---:|---|
| **Shelf browsing & live filter** | 34% | `GET /shelf` (48/page default, `status=reading`, `sort=title_asc`, `sort=rating_desc`, `page=2`) + live `GET /shelf?q=...` with `X-HB-Live: 1` |
| **Book detail** | 18% | `GET /book/{workID}` (`ViewLibrary` + `SimilarWorks` `SearchWorkIDs` + `book.html`) |
| **Catalog search (`/add`)** | 16% | Per `e366cba`, both live (`X-HB-Live: 1`) and normal `GET /add?q=...` search L1 first and **automatically fall back to local L2 `ol-archive.bin`** on ISBN miss or `<8` L1 hits (zero network; `-disable-remote` ON). Mix: **60%** popular L1 queries (`≥8` L1 hits), **25%** obscure L2-only title queries (`<8` L1 hits → triggers `archiveColdSearch`), **15%** L2-only ISBN-13 lookups (`Bloom` + `ol-archive.bin`). Sample real L2-only titles/ISBNs during `hb-load seed`! |
| **Analytics (`/stats`)** | 6% | `GET /stats`, `GET /stats?year=2026` (full library scan + 9 SVGs + 365-day heatmap) |
| **Settings & export** | 2% | `GET /settings`, periodic `/settings/export.{json,csv}` |
| **Authenticated writes (WAL)** | 12% | `POST /book/{workID}/progress` (45%), `/status` (20%), `/add` (15%, split L1 vs L2 promotion), `/finish` (8%), `/review` (6%), `/shelves` & `/shelf/smart` (6%). Uses **`service.SignCSRF(sess.CSRFSecret, "book:<workID>:<action>")`** (`workID`, NOT `UserBook.ID`!), exact `Origin` matching `BaseURL`, manual `Cookie` header (`sid` vs `__Host-sid`), and `CheckRedirect = http.ErrUseLastResponse` so 303s are measured separately from GETs |
| **Auth / Login churn** | 2% | `POST /login` (paired with `POST /logout` in steady-state soak; distributed across `≥ rate/2` distinct RFC 2544 IPs so `authLimit` 2/s doesn't false-trip). Also isolated in a dedicated PBKDF2 (`210k` iterations, `hashSem = NumCPU`) CPU saturation test |
| **MCP JSON-RPC (`POST /mcp`)** | 4% | Bearer `hb_...` tokens: `list_books`, `search_books`, `get_stats` (75%), `log_progress`/`add_book` (25%). Explicitly tests burst behavior since `/mcp` bypasses `genLimit` |
| **CSV Imports (`POST /import`)** | 1% (bursty) | Distinct users (enforcing 1 active import/user, `errUserImportActive`, queue cap 64); 200-row & 2,000-row Goodreads/StoryGraph CSVs (`defaultImportWorkers=2`, staged CSVs under `<data>/imports`) |
| **Covers (`/covers/*`)** | ~1.0× HTML RPS multiplier | `GET /covers/{sha256}.jpg` (85% local disk cache / Linux page cache hit, 15% SVG fallback; `-disable-remote` ON) |

---

## 2. Five Physical Subsystems to Characterize on Real Netcup Hardware

Now that `e366cba` and `0e46cec` eliminated the major lock/compaction/repack bottlenecks, this suite verifies those fixes hold under physical limits and locates the **true remaining hardware cliffs**:

### 2.1 Subsystem A — Account & Cold-Storage Scaling (RAM, Manifest, `Compact`, `Backup`, Boot, ext4)
- **0-User Baseline + Cold Account Ladder (`0 → 50k → 250k → 500k → 1M` accounts):**
  - Measure exact `RssAnon`, `gc_heap_live_bytes`, `gc_heap_objects`, and `smaps_rollup` on top of the 7.78 GB OL seed (`~421 MiB` base), with realistic auth records (1 OAuth identity + 0.4 active sessions + 0.05 MCP tokens/account).
  - Track `CreateUser` slice-doubling stalls near 1M users (`s.users` / `s.libs` realloc under `walMu` + `accountsMu.Lock`).
- **Resident RAM Curve (`1k → 5k → 10k → 25k → 50k` full-Zipf resident users):**
  - Find the exact resident count where `GOMEMLIMIT=12GiB` drives `gc_cycles_total` / GC CPU sharply upward (since `MaxResidentUsers` is count-based, not byte-based).
- **Non-Blocking `Compact()` & Hot `Backup()` Verification under Live Load:**
  - Verify `e366cba` verified-`PZU1` stamp cache (near-zero `PZU1` re-reads on repeat `Compact()`), `0e46cec` non-blocking `Compact()` (concurrent user writes & authenticated reads continue with low p99 while `store.compacting == true`!), `snapshot.bin` size, and hot `Backup()` + `VerifyBackupStructural` duration at 50k → 1M accounts.
- **Cold Boot & ext4 Scaling:** Measure `store.Open` + `olarchive.Open` with empty WAL vs 64 MiB dirty WAL, `GenGC` 256-shard `os.ReadDir` sweep duration, and `df -i` inode consumption.

### 2.2 Subsystem B — WAL `fsync` Group-Commit Ceiling & Atomic `opBatch` Throughput
- **Hardware floor (`hb-load bench-wal`):** Direct `internal/store` 1-writer `fsync` latency (p50/p95/p99/max) and concurrency sweep (`1..512` disjoint writers vs same-user/same-book conflict splits), measuring `wal_syncs_total` and avg `wal_sync_ns_total / wal_syncs_total`.
- **HTTP write ceiling (512 stripes + single-fsync `opBatch`):** Sweep HTTP `POST /book/{workID}/progress` & `/finish` across disjoint stripes vs forced same-stripe to confirm single-fsync scaling and verify `e366cba` WAL leader handoff eliminates multi-second p99.9 outliers.
- **Interference matrix:** Sustained WAL writes during concurrent dirty eviction flushes (`MaxConcurrentFlushes = 4`), 64 MiB auto-compaction (`compacting == true`), and background async search repack (`search_repacking == true`, verifying zero `walMu` stall!).

### 2.3 Subsystem C — Eviction Thrash Boundary (`Working Set > MaxResidentUsers`)
- Test at `MaxResidentUsers = 2,000` with working sets of `1.0×, 1.25×, 1.5×, 2.0×, 4.0×` across two regimes:
  1. **Clean-eviction thrash (read-only):** Pure `PZU1` decode CPU, NVMe/page-cache read IOPS, `hydrations_total/s` & `clean_evictions_total/s`, `lruMu`/`stateMu` contention (`mutex_wait_total_seconds`), and GC churn.
  2. **Dirty-eviction thrash (20% writes):** Peak `resident_users` overshoot above `MaxResidentUsers`, `dirty_evictions_total/s`, `users/` un-GC'd generation file growth before `Compact()`, NVMe `w_await`/`wMB/s`, and p99 latency.

### 2.4 Subsystem D — 3-Topology HTTP / TLS / Caddy Saturation & Connection Ceiling
Run **three cleanly separated topologies** so Go, Caddy, and WAN costs are isolated:
1. **Netcup Loopback HTTP/1.1 (`127.0.0.1:18080`):** Pure Go CPU, allocator, `ipLimiter.mu` (1k vs 20k distinct RFC 2544 `198.18.0.0/15` IPs), real HashBooks `LimitNOFILE` & per-connection goroutine/bufio RAM (`2k..10k` open conns), and slow-client behavior (`ReadHeaderTimeout: 5s`, `IdleTimeout: 150s`, no `ReadTimeout`/`WriteTimeout`).
2. **Netcup Loopback via `caddy-stress` (`127.0.0.1:18443`):** Isolates Caddy v2.11.9 TLS 1.3 + HTTP/2 reverse-proxy CPU/RAM tax with zero WAN RTT.
3. **External OCI VM → Netcup `caddy-stress` (`https://bench.hashbooks.org:18443`):** True WAN TCP + TLS 1.3 + HTTP/2 (zero generator contention on Netcup).
   - **Go `http.Transport` rules:** Use **1 `http.Transport` per virtual user** (sharing `tls.NewLRUClientSessionCache`) for multi-conn H2 think-time tests (`--conns 2000..10000`, requires ≥2 GB RAM on OCI — use `A1.Flex` `GOARCH=arm64`, not `E2.1.Micro`), set `MaxIdleConnsPerHost = workers` for H1.1, and verify zero idle-reuse `POST 502`s (now covered by `IdleTimeout: 150s` + Caddy `keepalive 45s`).
   - **OCI Preflight (30s before S4):** Measure OCI→Netcup RTT, `iperf3` throughput, and OCI CPU while driving static `/` at max rate. *(Local Mac is strictly for dev and S0 smoke — macOS `ulimit -n 256`, 16k ephemeral ports, home NAT, and ISP jitter disqualify it for saturation/soak.)*
   - **HTTP/3 (QUIC):** Pure-Go stdlib `hb-load` drives HTTP/1.1 + HTTP/2; optional `curl --http3-only` / `h2load` check from OCI verifies Caddy QUIC & UDP buffers (`rmem_max`/`wmem_max`).

### 2.5 Subsystem E — Failure Curves & Concrete Tuning Outputs
Push deliberately past the knee of each curve to derive exact production values for:
- `hashbooks.service`: `-max-resident-users`, `-user-idle-ttl`, `-mem-limit`, `-compact-wal-bytes`, `-compact-interval`, `LimitNOFILE`, `OOMScoreAdjust`.
- Live prod `Caddyfile`: `keepalive 45s`, `keepalive_idle_conns_per_host`, H3/TLS tuning.
- `/etc/sysctl.d/99-hashbooks.conf`: `net.core.somaxconn`, `net.ipv4.tcp_max_syn_backlog`, `net.ipv4.ip_local_port_range`, `net.core.rmem_max`/`wmem_max`, `vm.swappiness`.

---

## 3. Isolated Netcup + OCI Setup & Safety Guardrails

1. **Disposable Stress Directory on Native NVMe (`/var/lib/hashbooks/stress-test`):**
   - Runs directly on Netcup's native NVMe ext4 (no loop-device I/O overhead).
   - Pass `-ol-archive /var/lib/hashbooks/ol-archive.bin` (`O_RDONLY` + `PROT_READ` mmap — zero extra disk space; never modify `ol-archive.bin` in place).
   - Keep a clean golden seed at `/var/lib/hashbooks/stress-test/golden/` to reset between stages cleanly (no L1 promotion drift). Cleanup afterward is `rm -rf /var/lib/hashbooks/stress-test`.
   - `hb-load watch` auto-aborts if host disk `/` drops below 15% free (auto-detecting the NVMe block device via `findmnt -no SOURCE -T`).
2. **Full-Iron Execution Window:**
   - Stop `hashbooks.service` during `S1–S6` so the stress server gets all 8 vCPUs, 16 GiB RAM (true `-mem-limit 12GiB`), and uncontended NVMe.
   - Seed once with `hb-load seed -cookie-secure ...` (`__Host-sid` / `__Host-csrf`, matching production cookies; `hb-load` sends manual `Cookie:` headers so it works over plain loopback HTTP too).
   - Launch stress `hashbooks serve` via a transient systemd service (survives SSH disconnects) under `env -i` with explicit flags (no `-insecure-http`):
     `-disable-remote -trust-proxy -base-url https://bench.hashbooks.org:18443 -data /var/lib/hashbooks/stress-test/run -ol-archive /var/lib/hashbooks/ol-archive.bin -addr 127.0.0.1:18080 -admin-sock /var/lib/hashbooks/stress-test/run/admin.sock -mem-limit 12GiB`
     (use `-base-url http://127.0.0.1:18080` for the S4 direct-loopback pass; add `-mutex-profile-fraction 10 -block-profile-rate 10000` during profiling passes).
3. **Completely Isolated `caddy-stress.service`:**
   ```caddyfile
   {
       admin unix//run/caddy-stress/admin.sock
       storage file_system /var/lib/caddy-stress
       auto_https disable_redirects
       http_port 18081
       servers :18443 {
           protocols h1 h2 h3
       }
   }
   https://bench.hashbooks.org:18443 {
       tls internal
       log {
           output discard
       }
       reverse_proxy 127.0.0.1:18080 {
           header_up X-Forwarded-For {http.request.header.X-Forwarded-For}
           transport http {
               keepalive 45s
               keepalive_idle_conns_per_host 1024
           }
       }
   }
   ```
   - Never shares prod's `localhost:2019` admin API, `:80`, `:443`, or `$XDG_DATA_HOME/caddy`.
   - Firewall TCP/UDP `:18443` strictly to `<OCI_PUBLIC_IP>/32`.
   - `hb-load` trusts only the exported `tls internal` root CA (`--ca-file`), never `InsecureSkipVerify`.
4. **Hard Client-Side Safety & Validity Gates:**
   - **Canary handshake:** `hb-load` refuses port `443` and checks `GET /settings` with the corpus canary session returns `200` containing the canary handle before starting any run.
   - **S0 429-sanity gate:** 100 requests from 1 RFC 2544 IP (`198.18.0.0/15`) must hit `429` around request #61; 100 requests from 100 distinct RFC 2544 IPs must return `0` `429`s.
   - **Run validity gates:** Mark run **INVALID** if unexpected `429`s > 0.5% OR open-loop dispatch-lag p99 > 1 ms.

---

## 4. Implemented Production Telemetry Contract (`admin.sock` at `b42346c`)

All server-side telemetry is **already implemented and verified** on the `0600` local `admin.sock` ([cmd/hashbooks/admin.go](file:///Users/david/src/hashbooks/cmd/hashbooks/admin.go), [internal/store/stats.go](file:///Users/david/src/hashbooks/internal/store/stats.go), [cmd/hashbooks/main.go](file:///Users/david/src/hashbooks/cmd/hashbooks/main.go)):

### 4.1 `GET /metrics` Exact JSON Schema (Lock-Free, Zero STW)
```json
{
  "goroutines": 42,
  "gc_heap_live_bytes": 441450496,
  "gc_heap_objects": 185420,
  "gc_cycles_total": 19,
  "mutex_wait_total_seconds": 0.0012,
  "gc_pauses_total": { "count": 38, "p50_seconds": 0.0001, "p95_seconds": 0.0004, "p99_seconds": 0.0008, "max_seconds": 0.0012 },
  "sched_latency":   { "count": 9000, "p50_seconds": 0.00001, "p95_seconds": 0.00005, "p99_seconds": 0.0002, "max_seconds": 0.002 },
  "store": {
    "lsn": 1004200,
    "wal_bytes": 1245184,
    "works": 1000000,
    "editions": 1520000,
    "users": 250000,
    "resident_users": 4120,
    "dirty_users": 84,
    "active_import_users": 1,
    "background_errors": 0,
    "compacting": false,
    "search_repacking": false,
    "hydrations_total": 18230,
    "clean_evictions_total": 12910,
    "dirty_evictions_total": 1200,
    "wal_syncs_total": 9412,
    "wal_sync_ns_total": 14820000000
  }
}
```
*Notes for `hb-load watch`:*
- Compute per-second rates by diffing consecutive samples: `hydrations/s`, `clean_evictions/s`, `dirty_evictions/s`, `wal_syncs/s`, `avg_wal_sync_ms = Δwal_sync_ns_total / Δwal_syncs_total / 1e6`, `gc_cycles/min`, and `Δmutex_wait_total_seconds`.
- `gc_pauses_total` and `sched_latency` are cumulative lifetime summaries from `runtime/metrics`; also record `poll_duration_ms` on every 1s `GET /metrics` call to confirm zero admin-socket stalls.

### 4.2 Profiling & FlightRecorder Endpoints (Already Mounted on `admin.sock`)
- **`GET /debug/pprof/`**, `/debug/pprof/profile?seconds=30`, `/debug/pprof/heap`, `/debug/pprof/mutex`, `/debug/pprof/block`, `/debug/pprof/goroutine`, `/debug/pprof/trace?seconds=5` (strictly GET-only, bounded `≤30s`).
- **`GET /debug/flight`**: Downloads the active Go `runtime/trace.FlightRecorder` ring buffer (`MinAge: 10s`, `MaxBytes: 4 MiB`, max 2 concurrent requests). `hb-load watch` / `run` can call `GET /debug/flight` automatically whenever p99 latency crosses a stall threshold and save `flight-<timestamp>.trace`!
- **Opt-in contention profiling flags on `hashbooks serve`:** `-mutex-profile-fraction` (`HB_MUTEX_PROFILE_FRACTION`, e.g. `10`) and `-block-profile-rate` (`HB_BLOCK_PROFILE_RATE`, e.g. `10000`), both defaulting to `0`.

---

## 5. Staged Test Matrix (`S0 → S6`)

| Stage | Name | Generator Location | Duration | Corpus & Profile | Key Metrics & Goals |
|---|---|---|---:|---|---|
| **S0** | **Smoke, Preflight & 429 Gate** | OCI → `:18443` (+ 30s net preflight) | 2 min | 5k Zipf users, 30 RPS mixed | Zero `5xx`, canary passes, 429 gate passes (`1 IP → ~#61`, `100 IPs → 0`), valid CSRF/L2/MCP/import, clean `GET /metrics` + `/proc` CSV |
| **S1** | **Account & Cold-Storage Ladder** | Local Netcup | ~20 min | **0 → 50k → 250k → 500k → 1M** (50k full Zipf + remainder 1-book stubs) + 7.78 GB OL seed | Exact `RssAnon`, `gc_heap_live_bytes`, `gc_heap_objects`/cold user; resident RAM curve (`1k..50k` Zipf); 0-user vs 1M non-blocking `Compact()` duration + concurrent read/write p99; hot `Backup` + `VerifyBackupStructural`; cold boot (empty + 64 MiB WAL); `df -i` |
| **S2** | **WAL `fsync` & `opBatch` Ceiling** | Local Netcup | 15 min | `bench-wal` (`1..512` writers) + loopback HTTP writes (disjoint vs forced same-stripe) | Hardware `fsync` floor (`avg_wal_sync_ms`), group-commit batching curve, leader handoff tail p99.9, 512-stripe single-fsync HTTP ceiling, interference during `compacting`, `search_repacking`, and dirty flushes |
| **S3** | **Eviction Thrash Matrix** | Local Netcup | 15 min | 100k corpus, `MaxResidentUsers=2,000`, working set `1× → 4×` (RO & 20% RW) | Clean vs dirty eviction cliff (`hydrations/s`, `clean_evictions/s`, `dirty_evictions/s`), peak `resident_users` overshoot, NVMe `w_await`/`r_await`, `users/` gen file growth, GC pause impact |
| **S4** | **3-Topology HTTP / Caddy Saturation** | (1) Loopback H1.1, (2) Loopback Caddy H2, (3) OCI → Caddy H2 (+ H3 check) | 25 min | 100k Zipf + 150k stubs; session-based open-loop ramp (`1× → 30×` T4) + `2k..10k` open-conn think-time + anon `/` & `404` surge + PBKDF2 login burst + same-user adversarial micro-test | Isolates Go vs Caddy vs WAN costs; measures `ipLimiter.mu` (1k vs 20k IPs), `LimitNOFILE`, slow-client behavior, `/mcp` burst ceiling, dispatch-lag gate (<1 ms) |
| **S5** | **Combined Stress + Ops Chaos** | OCI → `:18443` + local admin ops | 30 min | 500k corpus (50k Zipf + 450k stubs), 10× T3/T4 mixed sessions + periodic `POST /import` + concurrent hot `backup` + `compact` + L2 promotions | End-to-end SLA & auto-captured `GET /debug/flight` traces on p99 breach; ends with full `hashbooks verify` |
| **S6** | **Overnight Steady-State Soak** | OCI → `:18443` | 8–12 hr | 250k corpus (50k Zipf + 200k stubs), 60% of S4 knee RPS, diurnal wave + hourly `backup` + auto-`compact`. **Steady-state mix:** paired login/logout, bounded progress updates, paired add/remove | Flat `RssAnon` & heap normalized per record, zero FD/goroutine/orphan-gen leaks, `%steal` log, overnight GC pause max, clean `hashbooks verify` |

---

## 6. Standalone Pure-Go Harness Architecture (`cmd/hb-load`)

Zero external dependencies (`go.mod` stays empty); compiled separately (`go build ./cmd/hb-load` for `linux/amd64` and `linux/arm64`), never imported by `cmd/hashbooks`.

```text
cmd/hb-load/
├── main.go          # Subcommands: seed, bench-wal, run, watch, report
├── corpus.go        # Compact binary load-corpus.bin + Zipf (s=0.8) & lognormal samplers
├── seed.go          # Public-API parallel seeder (store.Open DisableSync + periodic Compact + Verify)
├── wal_bench.go     # Direct internal/store fsync & group-commit ceiling micro-bench
├── http_driver.go   # Session-based open-loop Poisson scheduler, per-VU Transports, canary + 429 gates
├── workload.go      # Code-accurate route/CSRF/L2/MCP/CSV-import/cover generators
├── histogram.go     # Lock-free per-worker HDR log-linear histograms (service, session-CO, dispatch lag)
└── watch_linux.go   # 1s sampler: admin.sock GET /metrics + GET /debug/flight + RssAnon/smaps_rollup + auto-diskstats + %steal + <15% disk abort
```

### 6.1 Concrete Implementation Requirements for Fresh Session
1. **`hb-load seed` (Public-API Option A — zero private store internals):**
   - Copies the base L1 catalog `snapshot.bin` into target dir (refusing dirs without `.stress-test-marker`), opens via `store.Open(dir, store.Options{DisableSync: true, MaxResidentUsers: 5000})`.
   - Samples real L1 `WorkID` + matching `EditionID` pairs from the catalog, plus real L2-only titles & ISBNs from `-ol-archive` (if provided) for authentic L2 fallback queries.
   - Runs 128 goroutines calling public `CreateUser`, `PutAuthIdentity`, `PutSession` (raw token → SHA-256 + `CSRFSecret`), `PutAccessToken` (`hb_...`), `PutUserBook`, `PutReadThrough`, `AppendProgress`, `PutUserShelf` (full 5-bucket Zipf for active cohort, 1-book stubs for cold tail).
   - Calls `Compact()` every ~1 GiB of WAL + final `Compact()` (generating canonical `PZS1` v2 + `PZU1` + fresh `search.idx`), verifies via `store.VerifyBackup`, and writes compact `load-corpus.bin` (including canary account credentials) for `scp` to OCI.
2. **`hb-load run`:**
   - Session-based open-loop Poisson arrivals (`t += Exp(λ)` from fixed epoch) with closed-loop per-user sessions (≤1 in-flight req/user, lognormal think time) + closed-loop saturation mode (`--workers`).
   - Per-VU `http.Transport` with shared `tls.NewLRUClientSessionCache` for multi-conn H2; `MaxIdleConnsPerHost = workers` for H1.1; `CheckRedirect = http.ErrUseLastResponse`; manual `Cookie` header (`sid` vs `__Host-sid`); `--ca-file` pinning; authentic `service.SignCSRF(sess.CSRFSecret, action)` (`book:<workID>:<action>`); RFC 2544 `198.18.0.0/15` `X-Forwarded-For` IPs.
   - Enforces canary handshake, refuses `:443`, implements `--gate-429` (S0 check), caps `--max-inflight`, tracks dispatch-lag histogram (`INVALID` if p99 > 1 ms or unexpected 429s > 0.5%), and uses `30s` client timeout.
3. **`hb-load watch` (Linux `/proc` + `admin.sock`):**
   - Polls `GET /metrics` over `--admin-sock` every 1s (recording `poll_duration_ms` and computing per-second counter deltas).
   - Reads `/proc/<pid>/status` (`RssAnon`, `Threads`), `/proc/<pid>/smaps_rollup`, `/proc/<pid>/stat` (CPU user/sys), `/proc/stat` (`%steal`), `/proc/<pid>/io`, `/proc/<pid>/fd` count, and `/proc/diskstats` (auto-detected block device via `findmnt -no SOURCE -T`).
   - Auto-aborts if host filesystem free space `< 15%`.
   - On configurable stall trigger (e.g. `sched_latency` or external signal / p99 breach), calls `GET /debug/flight` and writes `flight-<utc>.trace`.
4. **`hb-load report`:** Merges `results.jsonl` (from OCI) and `telemetry.jsonl` (from Netcup) by UTC timestamp into a Markdown capacity report with per-route latency tables, subsystem ceilings, and recommended `hashbooks.service` / `Caddyfile` / `sysctl` values.
5. **Verification Gate before deploying to Netcup/OCI:**
   - Unit tests for `histogram`, `Zipf (s=0.8)`, `corpus` round-trip, and an end-to-end `httptest` smoke test against a real `web.New` + `store.Open` server verifying zero `5xx`, valid CSRF mutations, L1/L2 search, MCP, CSV import, canary check, and S0 429 gate.
   - Full repo gate: `gofmt -l .`, `go build ./...`, `GOOS=linux GOARCH=amd64 go build ./cmd/hb-load`, `GOOS=linux GOARCH=arm64 go build ./cmd/hb-load`, `go vet ./...`, `staticcheck ./...`, `golangci-lint run ./...`, `go test -race ./...`, and verify `go.mod` has zero `require` lines.
