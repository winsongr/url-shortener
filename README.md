# url-shortener

A production-grade URL shortener written in Go. The interesting engineering is in the read path: a two-tier cache (in-process LRU + Redis), a Bloom filter to short-circuit lookups for codes that don't exist, and `singleflight` to prevent cache stampedes under burst traffic. Writes use a Snowflake ID generator so short codes are globally unique without a coordination service.

One command to run the full stack locally:

```bash
git clone https://github.com/winsongr/url-shortener
cd url-shortener
cp .env.example .env
docker compose up
```

---

## Benchmarks

Measured on Apple M-series, Docker Desktop, three containers with hard resource limits (see [Container specs](#container-specs)). Rate limiter disabled during benchmark runs. All responses are `301` or `201` — zero errors at every concurrency level.

### Saturation curve — redirect (L1 LRU cache hit)

Ramped from 50 to 2000 virtual users using a Node.js HTTP/keep-alive stress tester (`scripts/stress.mjs`):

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

Peak throughput: **28,093 req/s at 100 VUs, p99 7.1 ms.** At 2000 VUs latency climbs to 222 ms p99 but the service never shed a single request — no 5xx, no connection refused, no timeout. The goroutine scheduler absorbs the queue.

At peak load, Postgres received zero traffic — the in-process LRU absorbed everything. Redis served only the Bloom filter pipeline per request (rate limiter was disabled for this run).

### Shorten — write path (Postgres INSERT + cache write)

```
hey -z 30s -c 50 -m POST http://localhost:8080/api/v1/shorten

Requests/sec:   3,499
Latency p50:   13.9 ms
Latency p95:   20.8 ms
Latency p99:   27.5 ms
All responses: 201
```

Every request is a real INSERT — dedup hash check + write + write-through to Redis + Bloom filter add. The 14 ms median is dominated by the Postgres round-trip inside Docker's virtual network.

### Mixed workload — 80% redirects / 20% shortens

```
hey -z 30s -c 80 (reads) + -c 20 (writes) concurrently

Reads:   8,852 req/s   p50:  8.5 ms   p99: 20.1 ms
Writes:  1,690 req/s   p50: 11.1 ms   p99: 25.1 ms
```

Resource utilisation at peak (`docker stats`):

```
app       34 MB / 256 MB   — goroutine scheduling
postgres  158 MB / 384 MB  — 1.24% CPU, bottleneck on write path
redis     13 MB / 384 MB   — 1.46% CPU, Lua rate limiter + Bloom ops
```

---

## Container specs

```
Service     CPUs   Memory   Rationale
─────────   ────   ──────   ─────────────────────────────────────────────
app          2.0   256 MB   Go binary ≈15 MB; L1 cache 10K entries ≈2 MB;
                            2 CPUs drives enough goroutines to saturate Redis
postgres     1.0   384 MB   shared_buffers=96 MB; max_connections=50;
                            pool size 15 (2×CPU + 1 for SSD-backed storage)
redis        1.0   384 MB   maxmemory=256 MB (leaves 128 MB for internal
                            buffers); 1 CPU is Redis's hard ceiling
─────────   ────   ──────
Total        4.0   1.0 GB
```

Postgres is tuned for an SSD-backed container — `random_page_cost=1.1`, `effective_io_concurrency=200`. The pool size of 15 is the practical sweet spot: below that, connections queue; above 20, connection overhead exceeds the throughput gain on a single CPU.

---

## How it works

### Write path

```
POST /api/v1/shorten
  │
  ├─ validate URL: scheme must be http/https, length ≤ 2048
  ├─ SSRF check: DNS resolve hostname → reject if any IP falls in
  │              10/8, 172.16/12, 192.168/16, 127/8, 169.254/16
  ├─ normalise: lowercase host, sort query params, strip fragment
  ├─ SHA-256 hash → check long_url_hash in Postgres
  │   └─ exists? return existing short_code (dedup, no new row)
  ├─ Snowflake ID → Base62 encode → 7-char short_code
  ├─ INSERT INTO urls
  ├─ write-through: SET in Redis (L2) + set in local LRU (L1)
  └─ SETBIT × 7 in Redis Bloom filter
```

Write-through (not write-behind) matters here: the redirect path runs immediately after shorten in most clients, so the data must be in cache before the response is returned.

### Read path

```
GET /{code}
  │
  ├─ Bloom filter (7 × GETBIT in one pipeline call)
  │   └─ definitely absent? → 404, no DB touch
  ├─ L1 LRU lookup (in-process, ~200 ns, mutex-protected)
  │   └─ hit → 301
  ├─ singleflight.Do(code, ...)
  │   ├─ collapses N concurrent goroutines waiting on same code
  │   │   into one actual lookup — prevents cache stampede
  │   ├─ Redis GET (L2, ~0.5 ms inside Docker network)
  │   │   └─ hit → populate L1 → 301
  │   └─ SELECT FROM urls (Postgres, ~2–5 ms)
  │       └─ populate L2 + L1 → 301
  │
  └─ (async, never blocks above)
      ClickEvent → buffered channel (cap 10K)
          └─ drain goroutine: flush at 100 events OR 1 s via pgx.Batch
```

The analytics channel is capped at 10K. If it fills (server under extreme write pressure), events are dropped with a warning log — the redirect itself never slows down.

---

## Design decisions

**Why Snowflake IDs instead of random codes?**
Snowflake IDs are monotonically increasing, which keeps the Postgres B-tree index hot and avoids page splits. A random 7-char code would scatter inserts across the index and cause ~3× more index page reads at scale. The trade-off: Snowflake encodes a timestamp, so codes are roughly time-sortable — not a concern unless the service is public and the timestamp leaks business metrics.

**Why singleflight instead of a distributed lock?**
A distributed lock requires a round-trip to acquire and release. `singleflight` is in-process — it collapses duplicate in-flight goroutines into one wait group at zero network cost. The downside: it only coalesces within a single app instance. On a multi-node deployment you'd add a short probabilistic jitter before the DB call instead. For single-node, singleflight is strictly better.

**Why write-through instead of write-behind?**
Write-behind (async cache population) creates a window where a just-shortened URL returns 404 on immediate redirect. That's a visible bug to the user — they click their new short link and get a 404. Write-through adds ~0.5 ms to the shorten response to guarantee the cache is populated before the 201 is returned.

**Why a Bloom filter on top of Redis cache?**
Without the Bloom filter, a request for a non-existent code (`/aaaaaaaa`) would miss L1, miss L2, and hit Postgres. An attacker can enumerate codes at 21K RPS — that's 21K Postgres queries per second from one IP. The Bloom filter rejects ~99% of non-existent codes before they reach the cache, at the cost of a small false-positive rate (~1% at 1M entries). False positives result in a Redis GET + Postgres SELECT, not incorrect redirects.

**Why not use RedisBloom module?**
Requires a Redis module that isn't in the standard `redis:7-alpine` image. The SETBIT/GETBIT approach uses core Redis, works with any deployment, and is persistent by default. Seven hash functions via Kirsch-Mitzenmacher double-hashing gives identical false-positive rates to the module at no extra infrastructure cost.

**Why range-partition `click_events` by month?**
At 21K redirects/sec, `click_events` would accumulate ~54 billion rows/month. Archival via `DELETE WHERE clicked_at < N` on a single table is O(n) — it locks pages, generates WAL, and spikes I/O. Dropping a monthly partition is O(1): it removes a file. The trade-off is that cross-partition aggregates (total clicks all time) require a query planner that understands partitions — Postgres 16 handles this well.

---

## API

### `POST /api/v1/shorten`

```json
{
  "long_url": "https://example.com/very/long/path",
  "custom_code": "my-link",
  "ttl_seconds": 86400
}
```

`custom_code` is optional (3–12 alphanumeric/hyphen/underscore chars). `ttl_seconds` is optional; omit for a permanent link.

**Response `201 Created`:**

```json
{
  "short_code": "msdbwBi",
  "short_url":  "http://localhost:8080/msdbwBi",
  "long_url":   "https://example.com/very/long/path",
  "expires_at": null
}
```

Submitting the same URL twice returns the same `short_code` — the service deduplicates by `SHA-256(normalised_url)`.

### `GET /{code}`

`301 Moved Permanently` → original URL.

- `404` — code has never existed (Bloom filter confirmed absent)
- `410 Gone` — code existed but has expired or was deactivated

### `GET /api/v1/stats/{code}`

```json
{
  "ShortCode":   "msdbwBi",
  "LongURL":     "https://example.com/very/long/path",
  "TotalClicks": 1423,
  "CreatedAt":   "2026-05-12T04:10:45Z",
  "ExpiresAt":   null
}
```

### `GET /health`

Deep health check — pings Postgres and Redis, reports `"ok"` or `"degraded"` per dependency.

### `GET /metrics`

Prometheus text format. Exposes `http_requests_total` and `http_request_duration_seconds` histograms per method/path/status.

---

## Stack

| Component | Version | Notes |
|---|---|---|
| Go | 1.26 | |
| HTTP router | chi v5.2.5 | lightweight, stdlib-compatible |
| Postgres driver | pgx/v5.9.2 | raw SQL, no ORM, pgxpool for connection pooling |
| Redis client | go-redis/v9.19.0 | |
| Migrations | golang-migrate v4.19.1 | SQL files, run at container start |
| Logging | zap v1.28.0 | structured JSON |
| Metrics | prometheus/client_golang v1.23.2 | promauto for zero-boilerplate registration |
| Thundering herd | golang.org/x/sync/singleflight | |
| Container | golang:1.26-alpine → scratch | image ≈15 MB |

---

## Scaling path

| Constraint hits | Solution |
|---|---|
| Postgres write throughput | Shard `urls` table by `id % N` across N primaries; Snowflake IDs need no coordination across shards |
| Redis single-instance memory | Redis Cluster — hash slots partition the keyspace automatically |
| Redis hot keys (viral URL) | Write `url:{code}:{rand(0,N)}` across N shards per key; redirect reads from any shard |
| `click_events` volume | Route the analytics channel to Kafka; downstream consumers batch-insert into ClickHouse or Redshift |
| Multi-region latency | Postgres primary + regional read replicas; redirect reads from local replica, writes go to primary |
| Cold start (new app instance) | `WarmCache` fetches top-1000 URLs by 7-day click volume before the instance joins the load balancer |

---

## Running the test suite

```bash
# API tests (requires Bruno desktop or bruno CLI)
npm install -g @usebruno/cli
cd bruno && bru run --env local

# Load test (requires hey — brew install hey)
DURATION=60s CONCURRENCY=100 ./scripts/loadtest.sh
```

---

## Environment variables

Full reference in `.env.example`. Required at runtime: `BASE_URL`, `POSTGRES_HOST`, `POSTGRES_DB`, `POSTGRES_USER`, `POSTGRES_PASSWORD`, `REDIS_ADDR`, `IP_HASH_SECRET`.

`IP_HASH_SECRET` is used to HMAC-hash client IPs before storing them in `click_events` — raw IPs are never persisted.
