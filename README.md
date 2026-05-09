# url-shortener

A URL shortener designed around the constraints you'd actually face at scale: high read-to-write ratio (~100:1), hot key skew (top 1% of URLs get 80% of traffic), and the need to never slow down a redirect even when the DB is under write pressure.

The interesting engineering is in the read path - a two-tier cache (in-process LRU → Redis), a Bloom filter to reject non-existent codes before they reach the database, and `singleflight` to coalesce concurrent cache misses for the same key into one DB round-trip. Writes use a Snowflake ID generator so short codes are globally unique without a coordination service.

```bash
git clone https://github.com/winsongr/url-shortener
cd url-shortener
cp .env.example .env
docker compose up
```

Postgres, Redis, schema migrations, and the app all start from that one command.

---

## Architecture

```mermaid
flowchart TD
    HTTP["HTTP layer\nchi · zap · Prometheus\nrate limiter — Redis Lua sliding window"]
    SVC["URL Service\nShorten · Resolve · Delete"]
    L1["L1 cache — in-process LRU\n10K entries · 30s TTL · ~200ns"]
    L2["L2 cache — Redis\nallkeys-lru · 24h TTL"]
    BLOOM["Bloom filter\n10M bits · 7 hashes · ~1% FP"]
    ANALYTICS["Analytics recorder\nbuffered chan 10K\npgx.Batch flush at 100 events or 1s"]
    DB[("PostgreSQL 16\nurls · click_events")]

    HTTP --> SVC
    SVC -- "Resolve: check" --> BLOOM
    BLOOM -- "might exist" --> L1
    L1 -- "miss" --> L2
    L2 -- "miss / singleflight" --> DB
    SVC -- "Shorten: write-through\nDelete: evict" --> L1
    SVC -- "Shorten: write-through\nDelete: evict" --> L2
    SVC -. "async — never blocks" .-> ANALYTICS
    SVC --> DB
    ANALYTICS --> DB
```

---

## Benchmarks

Apple M-series · Docker Desktop · 3 containers with hard resource limits · rate limiter disabled. Reproducible: `node scripts/stress.mjs` and `scripts/loadtest.sh` are in the repo.

### Saturation curve - redirect (L1 LRU cache hit)

Node.js keep-alive stress tester ramped from 50 to 2000 virtual users. Zero errors at every level.

```
VUs     req/s     p50 ms   p95 ms   p99 ms   errors
──────  ────────  ───────  ───────  ───────  ──────
    50   24,079     1.9      3.6      4.8       0
   100   28,093     3.4      5.4      7.1       0   ← peak
   200   21,682     9.1     13.2     16.2       0
   500   22,445    21.2     31.4     41.4       0
  1000   19,124    47.0     91.9    138.6       0
  2000   22,574    81.7    143.0    221.9       0
```

Peak: **28,093 req/s · p99 7.1 ms.** At 2000 VUs latency climbs to 222 ms p99 but zero requests are dropped - the goroutine scheduler queues them, not the OS. Postgres received zero queries at peak - the L1 cache absorbed everything.

### Shorten - write path (Postgres INSERT + cache write-through)

```
hey -z 30s -c 50  →  3,499 req/s   p50: 13.9 ms   p99: 27.5 ms   all 201
```

Every request is a real INSERT: dedup hash check + write + Redis SET + Bloom SETBIT ×7. The 14 ms median is the Postgres round-trip through Docker's virtual network.

### Mixed - 80% redirects / 20% shortens

```
reads   8,852 req/s   p50:  8.5 ms   p99: 20.1 ms
writes  1,690 req/s   p50: 11.1 ms   p99: 25.1 ms
```

`docker stats` at peak:

```
app        34 MB / 256 MB   CPU: goroutine scheduling
postgres  158 MB / 384 MB   CPU 1.24% - write path bottleneck
redis      13 MB / 384 MB   CPU 1.46% - Lua rate limiter + Bloom ops
```

---

## Capacity math

```
Short code space
  Base62, 7 chars → 62^7 = 3.52 trillion unique codes
  At 1,000 new URLs/day → exhausted in ~9.6 million years

Storage (urls table)
  ~200 bytes/row × 100M URLs = ~20 GB
  Fits on a single Postgres instance with room to spare

click_events at peak throughput
  28,000 redirects/sec × 86,400 sec/day = ~2.4 billion rows/day
  Monthly partition: ~72 billion rows, ~7.2 TB uncompressed
  → archive by dropping the partition (O(1), zero table scan)
  → realistic production rate (1K–10K RPS): 86M–860M rows/day

Bloom filter
  10M bits (1.2 MB in Redis), 7 hash functions
  False-positive rate: ~1% at 1M entries, ~3% at 2M entries
  A false positive costs one Redis GET + one Postgres SELECT - not an incorrect redirect
```

---

## Security

**SSRF protection** - every URL is DNS-resolved before shortening. If any resolved IP falls in `10/8`, `172.16/12`, `192.168/16`, `127/8`, or `169.254/16`, the request is rejected with a 422. This blocks the AWS IMDS (`169.254.169.254`) and all private-network targets. DNS rebinding is mitigated because the check happens at shorten time, not redirect time.

**Rate limiting** - sliding window per source IP, implemented as an atomic Lua script on Redis (`ZREMRANGEBYSCORE` + `ZCARD` + `ZADD` in one round-trip). No TOCTOU race. Fails open if Redis is unavailable - the redirect path is never blocked by a cache failure.

**IP anonymisation** - `click_events` stores `HMAC-SHA256(ip, secret)`, not the raw IP. The secret is in `.env` and never logged. Raw IPs are never persisted anywhere.

**Input validation** - URLs are capped at 2048 chars, scheme must be `http` or `https`, custom aliases are validated against `^[0-9a-zA-Z_-]{3,12}$`. No SQL parameters are interpolated - pgx uses `$1` placeholders throughout.

---

## How it works

### Write path

```
POST /api/v1/shorten
  │
  ├─ validate: scheme http/https, length ≤ 2048
  ├─ SSRF:     DNS resolve → reject if IP in private CIDR
  ├─ normalise: lowercase host · sort query params · strip fragment
  ├─ SHA-256(normalised_url) → lookup long_url_hash in Postgres
  │     found → return existing code   (dedup, no new row inserted)
  │
  ├─ Snowflake.NextID() → Base62 encode → 7-char short_code
  ├─ INSERT INTO urls
  ├─ write-through: Redis SET (L2) + LRU set (L1)
  └─ Redis SETBIT × 7  (Bloom filter, Kirsch-Mitzenmacher double-hashing)
```

Write-through (not write-behind): the data is in cache before the `201` is returned, so an immediate `GET /{code}` after shorten is always a cache hit.

### Read path

```
GET /{code}
  │
  ├─ Bloom filter - 7 × GETBIT in one pipeline call
  │     definitely absent → 404, zero DB or cache touch
  │
  ├─ L1 LRU - in-process, mutex-protected, ~200 ns
  │     hit → 301
  │
  ├─ singleflight.Do(code, ...)
  │     collapses N concurrent goroutines for the same code
  │     into one actual lookup - prevents cache stampede on cold miss
  │
  │     └─ Redis GET (L2, ~0.5 ms inside Docker network)
  │           hit  → populate L1 → 301
  │           miss → SELECT FROM urls (Postgres, ~2–5 ms)
  │                   → populate L2 + L1 → 301
  │
  └─ async (never blocks above):
       ClickEvent{url_id, ip_hash, referer, user_agent, ts}
         → buffered channel (cap 10K)
           → drain goroutine: flush at 100 events OR every 1s
             → pgx.Batch INSERT into click_events
```

---

## Design decisions

**Snowflake IDs over random codes** - Snowflake IDs are monotonically increasing. Postgres B-tree indexes on monotonic keys stay hot: new inserts append to the rightmost leaf, no page splits. A random 7-char code scatters inserts across the index and causes ~3× more page reads at scale. Trade-off: the code encodes a millisecond timestamp, making creation time inferable - acceptable for a link shortener, not for a secret-sharing service.

**`singleflight` over a distributed lock** - A distributed lock requires acquire + release, each a Redis round-trip. `singleflight` is in-process: it coalesces duplicate in-flight goroutines into one wait group at zero network cost. Limitation: only coalesces within a single process. On a multi-instance deployment, add short per-key jitter before the DB call to spread thundering herds across instances instead.

**Write-through over write-behind** - Write-behind populates the cache asynchronously, creating a window where a just-shortened URL returns `404` on immediate redirect. That's a user-visible bug. Write-through adds ~0.5 ms to the shorten response to close that window.

**Bloom filter over cache-only** - Without it, every request for a non-existent code misses L1, misses L2, and hits Postgres. An enumerator at 28K RPS generates 28K Postgres queries per second. The Bloom filter rejects ~99% of non-existent codes before the cache. False positives (1% at 1M entries) cause a Redis GET + Postgres SELECT - not an incorrect redirect.

**`SETBIT/GETBIT` over RedisBloom module** - RedisBloom requires a Redis module absent from `redis:7-alpine`. The SETBIT approach uses core Redis, survives any Redis deployment, and persists with the instance. Seven hash functions via Kirsch-Mitzenmacher double-hashing achieves the same false-positive rate as the module.

**Range-partitioned `click_events`** - `DELETE WHERE clicked_at < N` on a 72-billion-row table is O(n), locks pages, and generates a full WAL flush. `DROP TABLE click_events_2026_04` is O(1): it removes a file. The query planner in Postgres 16 handles cross-partition aggregates without full scans.

---

## Container specs

```
Service     CPUs   Memory   Why
─────────   ────   ──────   ────────────────────────────────────────────────
app          2.0   256 MB   binary ≈15 MB; L1 cache 10K entries ≈2 MB;
                            2 CPUs drives enough load to saturate Redis
postgres     1.0   384 MB   shared_buffers=96 MB; max_connections=50;
                            pool=15 (2×CPUs + 1, SSD-optimised)
redis        1.0   384 MB   maxmemory=256 MB; 1 CPU is its hard ceiling
                            (single-threaded); 128 MB headroom for buffers
─────────   ────   ──────
Total        4.0   1.0 GB
```

Postgres flags: `random_page_cost=1.1` (SSD), `effective_io_concurrency=200`, `work_mem=4 MB`. Pool size 15 is the inflection point - above 20 connections, connection overhead outpaces throughput gain on a single-CPU instance.

---

## API

### `POST /api/v1/shorten`

```json
{ "long_url": "https://example.com/path", "custom_code": "my-link", "ttl_seconds": 86400 }
```

`custom_code` - optional, 3–12 chars `[0-9a-zA-Z_-]`. `ttl_seconds` - optional; omit for permanent.

**`201 Created`:**
```json
{ "short_code": "msdbwBi", "short_url": "http://localhost:8080/msdbwBi", "long_url": "...", "expires_at": null }
```

Submitting the same URL twice (including normalised equivalents - uppercase host, unsorted query params, fragment) returns the same `short_code`.

### `GET /{code}`

`301 Moved Permanently` → original URL · `404` not found · `410 Gone` expired or deactivated

### `GET /api/v1/stats/{code}`

```json
{ "short_code": "msdbwBi", "long_url": "...", "total_clicks": 1423, "created_at": "2026-05-12T04:10:45Z", "expires_at": null }
```

### `DELETE /api/v1/urls/{code}`

`204 No Content` on success · `404` not found. Marks the URL inactive and evicts it from both cache tiers. A subsequent redirect returns `410 Gone`.

### `GET /health` · `GET /metrics`

`/health` pings Postgres and Redis; returns `"ok"` or `"degraded"` per dependency with uptime.
`/metrics` exposes `http_requests_total` and `http_request_duration_seconds` in Prometheus text format.

---

## Stack

| | Version | Notes |
|---|---|---|
| Go | 1.26 | |
| chi | v5.2.5 | HTTP router, stdlib-compatible middleware |
| pgx | v5.9.2 | Postgres driver - raw SQL, pgxpool, no ORM |
| go-redis | v9.19.0 | |
| golang-migrate | v4.19.1 | SQL migrations, run at container start |
| zap | v1.28.0 | structured JSON logging |
| prometheus/client_golang | v1.23.2 | |
| golang.org/x/sync | v0.20.0 | `singleflight` |
| Docker image | golang:1.26-alpine → scratch | ≈15 MB final image |

---

## Scaling path

| What breaks first | Fix |
|---|---|
| Postgres write throughput | Shard `urls` on `id % N`; Snowflake IDs need no cross-shard coordination |
| Redis memory | Redis Cluster - automatic hash slot partitioning |
| Hot key (viral URL) | `url:{code}:{rand(0,N)}` shards per key; redirect reads any shard |
| `click_events` volume | Drain analytics channel into Kafka; consumers write to ClickHouse/Redshift |
| Multi-region reads | Postgres primary + regional read replicas; redirects read local replica |
| Cold instance startup | `WarmCache` pre-fetches top-1000 URLs by 7-day click count before joining LB |

---

## Running locally

```bash
# Full stack
docker compose up

# API test suite (Bruno)
npm install -g @usebruno/cli
cd bruno && bru run --env local

# Saturation stress test
node scripts/stress.mjs http://localhost:8080

# Phased load test with resource reporting
DURATION=60s CONCURRENCY=100 ./scripts/loadtest.sh
```

Environment reference: `.env.example`. `IP_HASH_SECRET` is required - it's the HMAC key for anonymising client IPs before storing them in `click_events`.
