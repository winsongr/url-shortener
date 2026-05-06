# url-shortener

A production-grade URL shortener built to handle traffic at scale. Designed around the same constraints you'd face at a FAANG-scale company: ~100M URLs stored, ~10K redirects/sec peak, sub-10ms p99 redirect latency, single-region PostgreSQL with a Redis cache layer in front.

```
POST /api/v1/shorten  →  { "short_url": "http://localhost:8080/4QZrdZe" }
GET  /{code}          →  301 redirect to original URL
GET  /api/v1/stats/{code}  →  click analytics
GET  /health          →  dependency health check
GET  /metrics         →  Prometheus metrics
```

## Running locally

```bash
git clone https://github.com/winsongr/url-shortener
cd url-shortener
cp .env.example .env
docker compose up
```

The stack comes up fully self-contained: Postgres, Redis, the app binary, and schema migrations all in one `docker compose up`. No external dependencies.

## Architecture

```
                        ┌────────────────────────────────────────────┐
                        │                 HTTP Layer                   │
                        │   chi router · rate limiter · zap logger    │
                        │   Prometheus middleware · graceful shutdown  │
                        └────────────────────┬───────────────────────┘
                                             │
                        ┌────────────────────▼───────────────────────┐
                        │               URL Service                    │
                        │  singleflight · bloom filter · dedup hash   │
                        │  SSRF guard · URL normaliser · IP HMAC      │
                        └──────┬──────────────────────┬──────────────┘
                               │                      │
              ┌────────────────▼──────┐   ┌───────────▼──────────────┐
              │     Two-tier Cache    │   │    Analytics Recorder     │
              │  L1: in-process LRU   │   │  buffered chan (cap 10K)  │
              │  L2: Redis (24h TTL)  │   │  batch INSERT via pgx     │
              └────────────────┬──────┘   └───────────┬──────────────┘
                               │                      │
                        ┌──────▼──────────────────────▼──────────────┐
                        │               PostgreSQL 16                  │
                        │   urls table · click_events (partitioned)   │
                        └────────────────────────────────────────────┘
```

### Write path (shorten)

1. Validate URL — RFC 3986, HTTPS/HTTP only, SSRF check (DNS resolve → CIDR blocklist)
2. Normalise — lowercase host, sort query params, strip fragment, SHA-256 hash
3. Dedup check — query by `long_url_hash`; return existing code if found
4. Generate Snowflake ID → Base62 encode → 7-char code
5. Write to Postgres
6. Write-through to L1 + L2 cache, add to Bloom filter

### Read path (redirect)

1. Bloom filter — probabilistic early exit for non-existent codes (~1% false-positive at 1M entries, prevents DB probing)
2. L1 LRU hit → 301 redirect (sub-microsecond)
3. L2 Redis hit → populate L1 → 301 redirect
4. singleflight coalesces concurrent DB reads for the same code (thundering herd prevention)
5. DB read → populate L2 + L1 → 301 redirect
6. Enqueue `ClickEvent` to buffered channel (never blocks the redirect path)

## Key design decisions

| Decision | Chosen | Alternative considered | Why |
|---|---|---|---|
| ID generation | Snowflake (41-bit ms + 10-bit worker + 12-bit seq) | UUID, hash of URL | Monotonic → B-tree friendly, zero coordination, sortable by creation time |
| Short code | Base62(last 7 chars of Snowflake ID) | Random Base58, MD5 prefix | Deterministic, no collision table needed, human-typeable alphabet |
| Cache strategy | Write-through L1 + L2 | Write-behind, read-through | Read-your-writes guarantee on immediate redirect after create |
| Thundering herd | `singleflight.Group` per code | Distributed lock, probabilistic cache | Zero extra infra, collapses N concurrent DB reads to 1 |
| Rate limiting | Sliding window (Redis Lua, 1 round-trip) | Token bucket, fixed window | Atomic — ZREMRANGEBYSCORE + ZCARD + ZADD in one script, no TOCTOU race |
| Bloom filter | Redis SETBIT (Kirsch-Mitzenmacher, 7 hashes, 10M bits) | RedisBloom module, in-memory | No extra modules, survives restart via Redis persistence, ~1.2MB RAM |
| Analytics | Async buffered channel + pgx.Batch | Sync INSERT, Kafka | Keeps redirect p99 flat; batch INSERT amortises I/O across 100 events |
| URL dedup | SHA-256(normalised URL) stored as `long_url_hash` | None, exact match | O(1) lookup; normalisation catches `HTTP://EXAMPLE.COM/?b=2&a=1` == same URL |
| SSRF protection | DNS resolve → CIDR blocklist | Regex on host | Prevents DNS rebinding; blocks 10/8, 172.16/12, 192.168/16, 127/8, 169.254/16 |
| Partitioning | `click_events` PARTITION BY RANGE(clicked_at) monthly | Single table, archival job | O(1) data archival via `DROP PARTITION`; no table scans on old data |

## Stack

| Component | Choice |
|---|---|
| Language | Go 1.26 |
| HTTP | chi v5 |
| Database | PostgreSQL 16 (pgx/v5, pgxpool, no ORM) |
| Cache | Redis 7 (go-redis/v9) |
| Migrations | golang-migrate v4 |
| Logging | zap (structured JSON) |
| Metrics | Prometheus + promauto |
| Container | Docker multi-stage (golang:1.26-alpine → scratch, ~15 MB image) |

## API

### POST /api/v1/shorten

```json
{
  "long_url": "https://example.com/very/long/path",
  "custom_code": "my-link",
  "ttl_seconds": 86400
}
```

Response `201 Created`:

```json
{
  "short_code": "4QZrdZe",
  "short_url": "http://localhost:8080/4QZrdZe",
  "long_url": "https://example.com/very/long/path",
  "expires_at": null
}
```

### GET /{code}

`301 Moved Permanently` → original URL. Returns `404` for unknown codes, `410 Gone` for expired or deactivated links.

### GET /api/v1/stats/{code}

```json
{
  "ShortCode": "4QZrdZe",
  "LongURL": "https://example.com/very/long/path",
  "TotalClicks": 1423,
  "CreatedAt": "2026-05-12T04:10:45Z",
  "ExpiresAt": null
}
```

## Scaling path

| Bottleneck | Solution |
|---|---|
| Redis single point | Redis Cluster or Sentinel; shard by `hash(code) % N` |
| Postgres write throughput | Horizontal sharding on `id % N` nodes; PgBouncer connection pooling |
| Hot keys (viral URLs) | L1 absorbs burst; add N random Redis shards per key (`url:{code}:{rand(0,N)}`) |
| Analytics write amplification | Route `ClickEvent` channel to Kafka; consumers batch-insert to columnar store (ClickHouse) |
| Multi-region | Postgres primary-replica with regional read replicas; consistent hashing across DCs |
| `click_events` table growth | Monthly partition drop; export to S3 Parquet before dropping |

## Environment variables

See `.env.example` for all variables with defaults. Required at runtime: `BASE_URL`, `POSTGRES_HOST`, `POSTGRES_DB`, `POSTGRES_USER`, `POSTGRES_PASSWORD`, `REDIS_ADDR`, `IP_HASH_SECRET`.
