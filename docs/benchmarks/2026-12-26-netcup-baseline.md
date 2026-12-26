# HashBooks — Netcup Physical-Limits Baseline (`c3b6f6f`, 2026-12-26)

> **Hardware Under Test (SUT):** Netcup Manassas US VPS (`62.83.234.75`) — 8 AMD64 vCPUs · 16 GiB RAM · 251 GiB NVMe · Debian 13.8 · Caddy v2.11.9 (TLS 1.3 + HTTP/2 + HTTP/3).
> **External Generator:** OCI `A1.Flex` (`132.226.121.63`, `aarch64`, 1 OCPU, 5.5 GiB RAM, `ulimit -n 65535`).
> **WAN Link (Phoenix → Manassas):** `65.36 ms` RTT · `0.038 ms` jitter · `0%` packet loss.
> **Seed:** 1,000,000 L1 works + 977,058 editions + 7.1 GiB L2 `ol-archive.bin` + full 5-bucket Zipf active libraries (whales up to `9,959` books).
> **Total Stress Requests Executed:** **~1.62M+ requests across S0, S3, S4** — **`0` `5xx`s · `0` transport errors · `0` background errors.**

---

## 1. Major Production Bug Caught & Fixed (`c3b6f6f`)

During **S0 v2**, telemetry caught `37` 200-row CSV imports triggering **`~22,700` of `23,171` physical NVMe `fsync`s** (`avg 378.9/s`, peak **`1,005/s`** — pegging Netcup's `~913/s` single-writer NVMe floor!).
After Astra review & implementing chunked `opBatch` (`maxBatchOps = 256`, `PutImportRows`, `CommitImportBatch`, `CommitImportedChunk`):

| Metric (Exact Apples-to-Apples S0 v2 vs S0 v3) | Before (`c6083bd`) | After (`c3b6f6f`) | Delta |
|---|---:|---:|---:|
| **`wal_syncs_total`** | `23,171` | **`1,512`** | **15.3× fewer `fsync`s (−93.5%)** |
| **`Δlsn` (WAL frames)** | `24,805` | **`1,521`** | **16.3× fewer frames** |
| **Peak `syncs/s`** | `1,005.0/s` | **`361.8/s`** | **−64%** |
| **Peak `active_import_users`** | `2–3` | **`0`** (sub-second drain) | **Instant drain** |
| **`p50` / `p95` / `p99` WAN** | `67.6 / 85.5 / 132.6 ms` | **`65.8 / 78.1 / 111.7 ms`** | **`p50` = ~0.44 ms server** |
| **`p999` / `max` WAN** | `312.5 / 462.8 ms` | **`133.7 / 143.5 ms`** | **−57% / −69%** |

*(Also fixed during S0: two `hb-load` generator bugs in `297ca92` — MCP `get_book` owned-work + 512 KiB read cap, and bucket-aware shelf slots — taking `app_errors` from `25` → **`0`**.)*

---

## 2. S0 — Smoke, Canary & 429 Gate (OCI + Netcup Caddy)

- **Canary handshake:** **PASS** (real TLS 1.3 + HTTP/2 + `__Host-sid` + `-base-url https://bench.hashbooks.org:18443`).
- **`-gate-429` (loopback through Caddy):** **PASS** (`first_429_at=61`, `phase1_429=39`, `phase2_429=0`, `0` 5xx/errors in `53 ms`).
  - *(Note: over Phoenix→Manassas WAN, `65.4 ms` RTT caps sequential calls at `~15.3 req/s < 20 req/s` refill.)*
- **S0 v3 mixed (`2,698` reqs):** `0` `5xx`, `0` `4xx`, `0` `429`, `0` `app_errors`, `0` transport errors, `max` GC pause `1.31 ms`, `host_steal=0.13%`.

---

## 3. S2 — WAL `fsync` & `opBatch` Ceiling (Direct NVMe)

| Scenario | W | Ops/s | Syncs | PhysAvgSync ms | Ops/Sync | Op p50 ms | Op p99 ms | Errs |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `floor` (1-writer `fsync`) | 1 | `913` | `3,652` | **`1.073`** | `1.00` | `0.95` | `3.20` | `0` |
| `disjoint` | 8 | `4,290` | `3,804` | `1.010` | `4.51` | `1.76` | `5.60` | `0` |
| `disjoint` | 32 | `11,056` | `2,671` | `1.427` | `16.56` | `2.25` | `8.36` | `0` |
| `disjoint` | 64 | `19,196` | `2,345` | `1.589` | `32.76` | `2.90` | `9.11` | `0` |
| `disjoint` | 128 | `33,105` | `2,025` | `1.798` | `65.42` | `3.20` | `18.48` | `0` |
| `disjoint` | 256 | `51,532` | `1,499` | `2.297` | `137.57` | `3.92` | `32.11` | `0` |
| `disjoint` | 512 | **`87,009`** | `1,361` | `2.301` | **`255.81`** | `5.08` | `26.35` | `0` |
| `same-user` | 512 | **`94,306`** | `1,475` | `2.229` | `255.83` | `4.56` | `26.08` | `0` |
| `batch` (`CommitUserProgress`) | 512 | **`45,205`** | `710` | `3.400` | `255.64` | `9.77` | `53.74` | `0` |
| `compact` (3 live `Compact()`s, −191 MiB WAL) | 64 | `6,322` | `773` | `3.241` | `32.74` | `4.49` | `193.99` | `0` |
| `flush` (`1,059` dirty ev + `1,045` hyd) | 64 | `6,855` | `835` | `3.685` | `33.37` | `6.72` | `106.43` | `0` |

---

## 4. S4 — 2-Topology Saturation (Loopback H1.1 vs Caddy H2)

| Profile | Loopback H1.1 RPS (`p50 / p99`) | Loopback Caddy H2 RPS (`p50 / p99`) | 5xx / Err | T4 Peak Headroom (Caddy H2) |
|---|---:|---:|:---:|---:|
| **`anon`** (`/`, `/static/*`, `/404`) | **`44,943`** (`1.09 / 6.78 ms`) | **`12,031`** (`4.49 / 16.91 ms`) | `0 / 0` | **`>1.2×` 10k surge** |
| **`writes`** (CSRF + NVMe `fsync`) | **`10,734`** (`4.56 / 31.59 ms`) | **`6,375`** (`7.37 / 55.84 ms`) | `0 / 0` | **`>2,000×` T4 peak writes (`3.1/s`)** |
| **`ro`** (1M L1 + 7.1G L2 search) | **`2,581`** (`8.23 / 58.46 ms`) | **`2,006`** (`13.17 / 54.26 ms`) | `0 / 0` | **`77×` T4 peak (`26/s`)** |
| **`mcp`** (JSON-RPC Bearer) | **`2,505`** (`9.50 / 50.59 ms`) | — | `0 / 0` | Bypasses `genLimit`, `0` `429`/`app_err` |
| **`mixed`** (full §1.4 mix + CSV imports) | **`2,491`** (`8.45 / 60.56 ms`) | **`1,944`** (`12.26 / 68.68 ms`) | `0 / 0` | **`75×` T4 peak / `2.5×` 30× spike (`780/s`)** |
| **`login`** (210k PBKDF2-SHA256) | **`161/s`** (`98.0 / 147.9 ms`) | — | `0 / 0` | Cleanly saturates 8 vCPUs |

*(All 5,001 full-Zipf users resident in RAM during `mixed`: `gc_heap_live = 826 MiB`, `RssAnon = 1.71 GiB`, `goroutines = 12`, `fd_count = 13`.)*

---

## 5. S3 — Eviction Thrash Matrix (`MaxResidentUsers=2,000`, Uniform `1.0× → 2.5×`)

**10/10 `VALID`**, `0` `5xx`, `0` `429`, `0` `app_errors`, `0` transport errors across `313,598` requests:
- **Clean (`ro`, `1.0× → 2.5×`):** `2,221 → 2,112 RPS` (**−4.9%**), `p99` flat at `33.4 → 33.8 ms`, peak resident `2,000–2,024` (**≤1.2% overshoot**), `RssAnon` flat at `1.16–1.18 GiB`, peaking at **`1,293` hydrations/s + `1,359` clean evictions/s**.
- **Dirty (`rw`, `20%` writes, `1.0× → 2.5×`):** `2,124 → 1,911 RPS` (**−10%**), `p99` flat at `39.1 → 37.5 ms`, `r_await / w_await = 1.0 / 2.4 ms`, peaking at **`439` dirty evictions/s**.
  - **Overshoot:** `resident_users` temporarily climbed to **`2,746` (`2.0×`) → `3,217` (`2.5×`)** while flushes drained (`22,062` gen files / `455 MiB` before `Compact()`).
  - **Contention blip:** `Δmutex_wait` spiked once to `26.9 s` during `rw ws=2000` transition (worth profiling only if dirty eviction rate ever climbs in prod).

---

## 6. S1 — Account Scaling, `Compact()`, `Backup()` & `verify`

| Accounts | Live Heap | `RssAnon` | Heap Objects | Disk | Inodes | Cold Boot | GC p99 |
|---:|---:|---:|---:|---:|---:|---:|---:|
| **`0`** (1M L1 + 7.1G L2) | `343 MB` | — | `813,527` | `232 MB` (+7.1G L2) | `~75k` (`0.5%`) | `<2 s` | `0.089 ms` |
| **`50,001`** (`5k` Zipf + `45k` stubs) | `469.2 MB` | `758.6 MiB` | `548,943` | `730 MB` | `124,892` (`1%`) | `6.31 s` | `0.209 ms` |
| **`100,001`** (`1k` Zipf + `99k` stubs) | `437.0 MB` | `778.8 MiB` | `1,285,113` | `867 MB` | `~175k` (`1%`) | `5.89 s` | `0.087 ms` |
| **`250,001`** (`5k` Zipf + `245k` stubs) | `787.2 MB` | `1,059.8 MiB` | `2,180,270` | `1.6 GB` | `324,892` (`2%`) | `7.50 s` | `0.339 ms` |

- **Marginal cost per cold account (`50k → 250k`):** **`1.59 KB` live heap**, **`1.54 KiB` `RssAnon`**, **`8.16` heap objects**, **`4.35 KB` disk**, **1 inode**.
- **1M cold account projection:** **`~2.0 GB` live heap**, **`~2.2 GiB` `RssAnon`**, **`~1.07M / 16.6M` inodes (`6.5%`)**, **`~4.9 GB` disk (`2%`)**, **`~12 s` cold boot**.
- **`100k` ops timings (`867 MB`, `LSN 2,753,655`):**
  - First `Compact()` (warms `PZU1` stamp cache): **`6.63 s`**
  - Repeat `Compact()` (warm stamp cache): **`3.42 s`** (~2× faster!)
  - Hot online `Backup()`: **`6.37 s`**
  - Full `hashbooks verify`: **`10.45 s`** (`Verified OK`)

---

## 7. Recommended Production Tuning

- **`hashbooks.service`** (deploy **`c3b6f6f`**):
  - `-max-resident-users 50000` (holds `~5.3k` T4 peak with **~9.4× headroom**), `-user-idle-ttl 30m`, `-mem-limit 12GiB`, `-compact-wal-bytes 64MiB`, `-compact-interval 6h`
  - `LimitNOFILE=65536`, `MemoryMax=13G`, `OOMScoreAdjust=-500`
- **`Caddyfile`:** `keepalive 45s` (< Go's `150s` `IdleTimeout`), `keepalive_idle_conns_per_host 1024`
- **`/etc/sysctl.d/99-hashbooks.conf`:** `somaxconn=4096`, `tcp_max_syn_backlog=4096`, `ip_local_port_range=10240 65535`, `rmem_max/wmem_max=7500000`, `vm.swappiness=1`

---

## 8. Regression Reproduction Commands

Always run against a **fresh disposable marked directory** (never `/var/lib/hashbooks/data/`):

```bash
# Build
GOOS=linux GOARCH=amd64 go build -pgo=auto -o /tmp/hashbooks-amd64 ./cmd/hashbooks
GOOS=linux GOARCH=amd64 go build -o /tmp/hb-load-amd64 ./cmd/hb-load
GOOS=linux GOARCH=arm64 go build -o /tmp/hb-load-arm64 ./cmd/hb-load

# Seed S0 golden corpus (5k full-Zipf, real 1M L1 + read-only 7.1G L2, __Host-sid cookies)
mkdir -p /var/lib/hashbooks/stress-test/golden
touch /var/lib/hashbooks/stress-test/golden/.stress-test-marker
hb-load seed -data /var/lib/hashbooks/stress-test/golden \
  -base-snapshot /var/lib/hashbooks/seed-pristine/snapshot.bin \
  -ol-archive /var/lib/hashbooks/data/ol-archive.bin \
  -active 5000 -stubs 0 -cookie-secure \
  -corpus /var/lib/hashbooks/stress-test/load-corpus.bin

# S0 429 gate (loopback via Caddy) & 2m WAN smoke (from OCI)
hb-load run -url https://bench.hashbooks.org:18443 -ca-file root.crt -corpus load-corpus.bin -gate-429
hb-load run -url https://bench.hashbooks.org:18443 -ca-file root.crt -corpus load-corpus.bin \
  -profile mixed -mode session -session-rate 3.0 -reqs-per-session 10 -duration 2m -out s0-results.jsonl

# S2 direct NVMe WAL ceiling
hb-load bench-wal -data /var/lib/hashbooks/stress-test/wal-bench \
  -writers 1,2,4,8,16,32,64,128,256,512 -scenarios floor,disjoint,same-user,batch,compact,flush \
  -duration 4s -warmup 1s -compact -flush -out s2-wal-bench.json

# S4 loopback H1.1 (set server -base-url http://127.0.0.1:18080)
hb-load run -url http://127.0.0.1:18080 -corpus load-corpus.bin \
  -profile mixed -mode closed -workers 32 -duration 20s -ip-pool 20000 -disable-h2 -out s4-mixed.jsonl

# S3 eviction thrash (set server -max-resident-users 2000)
hb-load run -url http://127.0.0.1:18080 -corpus load-corpus.bin \
  -profile rw -mode closed -workers 16 -duration 15s -working-set 5000 -zipf-s 0.0001 -ip-pool 20000 -disable-h2
```

*(Note: `c3b6f6f` raises `maxBatchOps` from `8` to `256`; new readers accept old WALs seamlessly, while older binaries/salvage utilities reject `>8`-op frames until compacted.)*
