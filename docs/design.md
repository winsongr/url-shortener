# URL Shortener — System Design

## 1. Requirements

### Functional
- Shorten a long URL → return a unique short code (7 chars)
- Redirect short code → original URL with 302
- Custom aliases (optional, user-supplied code)
- URL expiration (optional TTL)
- Soft delete a short URL
- Click analytics: total clicks, last clicked, referrer breakdown

### Non-Functional (capacity at bit.ly scale)
```
Writes  : 100M URLs/day       → 1,160 writes/sec avg, 5K writes/sec peak
Reads   : 10B redirects/day   → 115K reads/sec avg, 500K reads/sec peak
Read:Write ratio              → 100:1
Storage : 500 bytes/record × 100M/day × 365 × 5yr = ~90TB (URLs alone)
Latency : p50 redirect <2ms, p99 <10ms
Uptime  : 99.99% (52 min/yr downtime budget)
```

---

## 2. HLD — High Level Design

```
                          ┌─────────────────┐
                          │   Cloudflare    │  ← Edge cache for hot redirects
                          │   (CDN / DDoS)  │    TLS termination, anycast routing
                          └────────┬────────┘
                                   │
                          ┌────────▼────────┐
                          │  Load Balancer  │  ← Nginx / AWS ALB
                          │  (L7, sticky=N) │    Health-check aware
                          └──┬──────────┬───┘
                             │          │
               ┌─────────────▼──┐  ┌───▼─────────────┐
               │  Write Service  │  │   Read Service  │  ← Separate scaling
               │  (shorten API)  │  │  (redirect API) │    Read: 10x more instances
               └────────┬────────┘  └───────┬─────────┘
                        │                   │
            ┌───────────▼───────────────────▼──────────┐
            │              Cache Layer                  │
            │  L1: In-process LRU (ristretto, per-node) │  ← ~0ms, 10K hot URLs
            │  L2: Redis Cluster (shared, allkeys-lru)  │  ← <1ms, millions of URLs
            └───────────┬───────────────────┬───────────┘
                        │ miss              │ miss
            ┌───────────▼──────┐  ┌────────▼────────────┐
            │  Bloom Filter    │  │  PostgreSQL          │
            │  (Redis module)  │  │  Primary (writes)    │
            │  non-exist check │  │  Replica × N (reads) │
            └──────────────────┘  └────────┬────────────┘
                                           │ async CDC
                        ┌──────────────────▼──────────────┐
                        │         Analytics Pipeline       │
                        │  Click events → Kafka topic      │
                        │  → Analytics Worker              │
                        │  → TimescaleDB (time-series)     │
                        └──────────────────────────────────┘
```

### Component responsibilities

| Component | Responsibility | Scales by |
|-----------|---------------|-----------|
| Cloudflare CDN | Edge cache, DDoS, TLS | Automatic (their infra) |
| Load Balancer | Route, health-check, SSL offload | Vertical + active-passive |
| Write Service | Validate, generate ID, persist, warm cache | Horizontal (stateless) |
| Read Service | Cache-first redirect, async analytics | Horizontal (stateless) |
| Redis Cluster | L2 cache, rate limit counters, bloom filter | Redis Cluster (sharding) |
| In-process LRU | L1 cache, absorbs hottest traffic | Per-instance, no coordination |
| PostgreSQL Primary | Writes, source of truth | Vertical + connection pool |
| PostgreSQL Replicas | Read queries on cache miss | Horizontal read replicas |
| Kafka | Analytics event buffer, decouples redirect from analytics write | Partition by short_code |
| Analytics Worker | Consume Kafka, batch write to TimescaleDB | Horizontal consumers |
| TimescaleDB | Time-series click data, pre-aggregated rollups | Retention policies |

---

## 3. Write Path (POST /api/v1/shorten)

```
Client
  │
  ▼
Rate Limiter (Redis sliding window — 60 req/min per IP)
  │ reject → 429
  ▼
Validate URL (scheme check, max length 2048, no localhost)
  │ invalid → 400
  ▼
Custom alias? → check uniqueness in Redis + Postgres
  │ conflict → 409
  ▼
Generate Snowflake ID → Base62 encode → short_code (7 chars)
  │
  ▼
INSERT into PostgreSQL (primary) with RETURNING id
  │
  ▼
SET Redis cache: short_code → long_url (TTL = expiry or 24h)
  │
  ▼
Return: { short_url, short_code, expires_at }
```

**Idempotency**: same long_url + same user IP → return existing short_code (checked via hash index on long_url). Prevents spam.

---

## 4. Read Path (GET /:code) — The Hot Path

```
Client
  │
  ▼
[OPTIONAL: Cloudflare edge cache — returns cached redirect header, 0 DB calls]
  │ miss
  ▼
L1: In-process LRU (ristretto, per app instance)
  │ hit → 302 redirect, fire-and-forget analytics
  │ miss
  ▼
L2: Redis GET short_code
  │ hit → populate L1, 302 redirect, fire-and-forget analytics
  │ miss
  ▼
Bloom Filter: EXISTS short_code?
  │ definitely NOT exists → 404 (no DB call, prevents cache pollution attacks)
  │ maybe exists
  ▼
PostgreSQL read replica: SELECT long_url WHERE short_code = $1 AND is_active = TRUE
  │ not found → 404, add to bloom filter negative set
  │ found
  ▼
Populate L2 (Redis) + L1 (LRU)
  │
  ▼
Check expiry: expires_at < NOW() → 410 Gone
  │
  ▼
Push ClickEvent to buffered channel (non-blocking, capacity=10K)
  │
  ▼
302 Redirect → Location: long_url
```

**Cache hit rate targets:**
- L1: ~60% of traffic (hottest URLs)
- L2: ~35% of remaining traffic
- DB: ~5% of total (only cold misses)

---

## 5. Analytics Path (async, non-blocking)

```
Redirect handler fires: ch <- ClickEvent{code, time, ipHash, ua, referrer}
                                │
            (buffered channel, capacity 10K — never blocks redirect)
                                │
              Analytics Recorder goroutine drains every:
                - 100 events  OR
                - 1 second (whichever first)
                                │
              Batch INSERT into click_events (partitioned table)
                                │
              [At scale: replace channel with Kafka producer]
              [Kafka → Analytics Worker → TimescaleDB]
              [Pre-aggregate: hourly/daily rollups via continuous aggregates]
```

**Interface is Kafka-ready from day one:**
```go
type AnalyticsRecorder interface {
    Record(ctx context.Context, event ClickEvent)
}
// Day 1: channelRecorder (buffered chan)
// Day 2: kafkaRecorder   (same interface, zero service-layer change)
```

---

## 6. Short Code Generation — Snowflake ID → Base62

### Why not hash?
MD5/SHA of URL → take first 7 chars → collision probability at 100M URLs ≈ 1.7% (birthday problem). Unacceptable.

### Why not random?
Need collision check on every insert. At high write QPS → DB contention.

### Snowflake ID (chosen)
```
64-bit integer layout:
┌──────┬──────────────────────────┬────────────┬──────────────┐
│1 bit │       41 bits            │  10 bits   │   12 bits    │
│ sign │  timestamp (ms since     │ worker ID  │  sequence    │
│  0   │  custom epoch 2024-01-01)│ (0-1023)   │  (0-4095)    │
└──────┴──────────────────────────┴────────────┴──────────────┘

Capacity: 4,096 IDs/ms × 1,024 workers = 4B IDs/sec globally
Timeline: 41-bit ms timestamp → valid until year 2093
```

### Base62 encoding
```
Alphabet: 0-9 a-z A-Z (62 chars)
Snowflake max ≈ 2^63 → Base62 encoding ≈ 10-11 chars
First 7 chars used for short codes → 62^7 = 3.5 trillion unique codes

encode(snowflakeID) → "xK3mZ9p"
```

**Worker ID** in Docker Compose: read from env var `WORKER_ID=1`. At k8s scale: derived from pod ordinal via downward API.

---

## 7. LLD — Data Models

### PostgreSQL Schema

```sql
-- URLs — core table
CREATE TABLE urls (
    id          BIGINT PRIMARY KEY,           -- Snowflake ID
    short_code  VARCHAR(12) NOT NULL,
    long_url    TEXT NOT NULL,
    long_url_hash VARCHAR(64) NOT NULL,       -- SHA-256 for dedup lookup
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at  TIMESTAMPTZ,
    is_active   BOOLEAN NOT NULL DEFAULT TRUE
);

CREATE UNIQUE INDEX idx_urls_short_code  ON urls(short_code);
CREATE        INDEX idx_urls_long_hash   ON urls(long_url_hash);  -- dedup
CREATE        INDEX idx_urls_expires_at  ON urls(expires_at) WHERE expires_at IS NOT NULL;

-- Click events — partitioned by month for archival
CREATE TABLE click_events (
    id          BIGSERIAL,
    url_id      BIGINT NOT NULL,
    short_code  VARCHAR(12) NOT NULL,
    clicked_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ip_hash     VARCHAR(64),    -- SHA-256(ip + salt), never raw IP
    user_agent  TEXT,
    referrer    TEXT
) PARTITION BY RANGE (clicked_at);

CREATE INDEX idx_clicks_short_code ON click_events(short_code, clicked_at DESC);

-- Monthly partition (created by migration, cron adds future ones)
CREATE TABLE click_events_y2026m05
    PARTITION OF click_events
    FOR VALUES FROM ('2026-05-01') TO ('2026-06-01');
```

### Go Domain Model

```go
// internal/domain/url.go
type URL struct {
    ID          int64
    ShortCode   string
    LongURL     string
    LongURLHash string
    CreatedAt   time.Time
    ExpiresAt   *time.Time
    IsActive    bool
}

type ClickEvent struct {
    URLID     int64
    ShortCode string
    ClickedAt time.Time
    IPHash    string
    UserAgent string
    Referrer  string
}

type Stats struct {
    ShortCode   string
    LongURL     string
    TotalClicks int64
    CreatedAt   time.Time
    ExpiresAt   *time.Time
    LastClicked *time.Time
}
```

### Core Interfaces

```go
type URLRepository interface {
    Create(ctx context.Context, u *URL) error
    GetByShortCode(ctx context.Context, code string) (*URL, error)
    GetByLongURLHash(ctx context.Context, hash string) (*URL, error)
    SoftDelete(ctx context.Context, code string) error
    GetStats(ctx context.Context, code string) (*Stats, error)
}

type URLCache interface {
    Get(ctx context.Context, code string) (string, bool, error)
    Set(ctx context.Context, code, longURL string, ttl time.Duration) error
    Delete(ctx context.Context, code string) error
}

type BloomFilter interface {
    Add(ctx context.Context, item string) error
    MightExist(ctx context.Context, item string) (bool, error)
}

type AnalyticsRecorder interface {
    Record(event ClickEvent)  // non-blocking, fire-and-forget
    Shutdown(ctx context.Context) error
}

type IDGenerator interface {
    NextID() int64
}
```

---

## 8. API Design

```
POST   /api/v1/shorten
       Body:    { "url": "https://...", "alias": "mylink", "ttl_seconds": 86400 }
       Returns: { "short_url": "http://host/xK3mZ9p", "short_code": "xK3mZ9p", "expires_at": "..." }
       Errors:  400 invalid URL | 409 alias taken | 429 rate limited

GET    /:code
       Returns: 302 Location: <long_url>
       Errors:  404 not found | 410 expired

GET    /api/v1/urls/:code
       Returns: { "short_code", "long_url", "created_at", "expires_at", "is_active" }
       Errors:  404

GET    /api/v1/urls/:code/stats
       Returns: { "short_code", "total_clicks", "created_at", "last_clicked" }
       Errors:  404

DELETE /api/v1/urls/:code
       Returns: 204 No Content
       Errors:  404

GET    /health
       Returns: { "status": "ok", "postgres": "ok", "redis": "ok" }
       Deep check: actual DB ping + Redis PING

GET    /metrics
       Returns: Prometheus text format
       Tracks: redirect_latency_ms, shorten_total, cache_hit_ratio,
               active_urls_total, clicks_per_second
```

---

## 9. Two-Tier Cache Design

```
                Request (GET /:code)
                        │
            ┌───────────▼──────────────┐
            │    L1: In-process LRU    │
            │    ristretto (Go)        │
            │    capacity: 10K entries  │
            │    TTL: 30 seconds       │
            │    size: ~5MB RAM        │
            └───────────┬──────────────┘
                   miss │
            ┌───────────▼──────────────┐
            │    L2: Redis Cluster     │
            │    allkeys-lru eviction  │
            │    TTL: 24h default      │
            │    maxmemory: 256MB      │
            └───────────┬──────────────┘
                   miss │
            ┌───────────▼──────────────┐
            │    Bloom Filter          │
            │    (Redis SETBIT)        │
            │    false positive: 1%    │
            └───────────┬──────────────┘
             false(DNE) │  true(maybe)
              404 ──────┘      │
                    ┌──────────▼──────┐
                    │  PostgreSQL     │
                    │  read replica   │
                    └─────────────────┘
```

**Why two tiers?**
At 500K req/sec with 60% L1 hit rate: L1 absorbs 300K req/sec. Redis sees only 200K. At 1μs per Redis round-trip (local network), that's 200K × 0.001ms = 200ms of Redis time per second — perfectly handled by a single Redis node. L1 buys 3x headroom.

**Cache invalidation:**
- Write new URL → SET in Redis immediately (write-through)
- Delete URL → DEL from Redis + L1 eviction via short-code broadcast (at scale: pub/sub)
- Expiry → Redis TTL handles eviction automatically

---

## 10. Rate Limiting — Redis Sliding Window (Atomic Lua)

```
For each request to POST /api/v1/shorten from IP X at time T:

Key:   "rl:{ip_hash}"
Window: 60 seconds
Limit:  60 requests

Algorithm — single atomic Lua script (1 round-trip, not 4):

local key   = KEYS[1]
local now   = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local limit  = tonumber(ARGV[3])
redis.call('ZREMRANGEBYSCORE', key, 0, now - window)
local count = redis.call('ZCARD', key)
if count >= limit then return 0 end
redis.call('ZADD', key, now, now)
redis.call('EXPIRE', key, window / 1000)
return 1

Why Lua not pipeline?
  Pipeline sends 4 commands but they are NOT atomic — a crash between ZCARD and ZADD
  allows two goroutines to both read count=59 and both proceed → 61st request slips through.
  Lua executes atomically inside Redis. No race. One network round-trip.

Why sliding window over fixed window?
  Fixed: allows 120 req in 2 seconds at window boundary. Sliding: true rate limiting.
Why sliding window over token bucket?
  Token bucket needs persistent float state (tokens remaining) — harder to reason about.
  Sliding window state is just timestamps. Simpler, same correctness.
```

---

## 11. Directory Structure

```
url-shortener/
├── cmd/
│   └── server/
│       └── main.go                  # wire everything, start server, graceful shutdown
├── internal/
│   ├── config/
│   │   └── config.go                # env vars via os.Getenv, validated at startup
│   ├── domain/
│   │   └── url.go                   # URL, ClickEvent, Stats structs + all interfaces
│   ├── repository/
│   │   └── postgres/
│   │       └── url_repo.go          # pgx/v5 implementation of URLRepository
│   ├── cache/
│   │   ├── redis/
│   │   │   └── cache.go             # Redis implementation of URLCache
│   │   └── local/
│   │       └── lru.go               # in-process sync.Map LRU (L1)
│   ├── bloom/
│   │   └── filter.go                # Redis SETBIT bloom filter
│   ├── service/
│   │   └── url_service.go           # business logic + singleflight group + cache warming
│   ├── handler/
│   │   ├── shorten.go               # POST /api/v1/shorten
│   │   ├── redirect.go              # GET /:code  (hot path)
│   │   ├── stats.go                 # GET /api/v1/urls/:code/stats
│   │   └── health.go                # GET /health (deep: DB ping + Redis ping)
│   ├── middleware/
│   │   ├── ratelimit.go             # Redis sliding window via atomic Lua script
│   │   ├── logger.go                # zap request logging
│   │   └── metrics.go               # Prometheus instrumentation
│   ├── analytics/
│   │   └── recorder.go              # buffered channel → batch INSERT (Kafka-ready interface)
│   ├── validate/
│   │   └── url.go                   # URL normalization + SSRF protection
│   └── shortcode/
│       ├── snowflake.go             # Snowflake ID generator (worker ID from env)
│       └── base62.go                # Base62 encode/decode
├── migrations/
│   ├── 000001_init.up.sql
│   └── 000001_init.down.sql
├── docker-compose.yml
├── Dockerfile                       # multi-stage, scratch base, ~15MB image
├── Makefile                         # run, migrate, test, build, lint
├── .env.example
├── go.mod
└── README.md
```

---

## 12. Scaling Path (Docker Compose → FAANG Scale)

### Stage 1: Docker Compose (this app)
- 1 Go instance, 1 Postgres, 1 Redis
- Handles: ~5K req/sec with L1 + L2 cache
- Zero code changes to scale further

### Stage 2: Small production (k8s)
```yaml
# No code changes. Only infra:
app: replicas: 3              # horizontal scale, stateless
redis: → Redis Sentinel       # HA, no failover downtime
postgres: → RDS + 1 replica   # read scaling
```
Handles: ~50K req/sec

### Stage 3: Mid-scale
```
analytics channel → Kafka producer  (1 interface swap in recorder.go)
postgres reads   → connection pooler (PgBouncer, 0 code change)
redis            → Redis Cluster     (client config only)
```
Handles: ~200K req/sec

### Stage 4: FAANG scale
```
split write/read services → independent deployments
CDN (Cloudflare)          → edge cache returns 302, 0 origin hits for hot URLs
postgres                  → hash-sharded by short_code prefix
analytics                 → Kafka → Flink → ClickHouse
bloom filter              → dedicated RedisBloom cluster
```
Handles: 500K+ req/sec

### The constant: zero application logic changes between Stage 1 and Stage 4.
Every scale-out is an infra swap behind an interface.

---

## 13. Thundering Herd — singleflight Pattern

**Problem:** A viral URL is not in cache (just expired or first-time traffic spike).
10,000 concurrent requests all miss L1 and L2 simultaneously.
All 10,000 hit Postgres. DB melts. This is cache stampede / thundering herd.

**Solution:** `golang.org/x/sync/singleflight`

```go
// In url_service.go — wraps the DB lookup
var group singleflight.Group

func (s *URLService) resolve(ctx context.Context, code string) (*domain.URL, error) {
    result, err, _ := s.group.Do(code, func() (any, error) {
        // Only ONE goroutine executes this per unique code.
        // All other concurrent calls for the same code WAIT and get the same result.
        url, err := s.repo.GetByShortCode(ctx, code)
        if err != nil { return nil, err }
        s.cache.Set(ctx, code, url.LongURL, cacheTTL)
        return url, nil
    })
    if err != nil { return nil, err }
    return result.(*domain.URL), nil
}
```

**Effect:** 10,000 concurrent misses → 1 DB query. All 9,999 others wait <5ms and get the same result.
This is production-critical. PickMe Engineering, VictoriaMetrics, groupcache all use this pattern.

---

## 14. Hot Key Problem

**Problem:** A single viral URL (top tweet, Black Friday campaign) receives 200K req/sec.
Redis is single-threaded per key. One key can serve ~100K ops/sec max.
Result: Redis CPU-bound on one key → latency degrades for ALL keys.

**Solution A — L1 absorbs it (primary fix):**
In-process LRU already absorbs ~60% of hot traffic. For a single viral URL it absorbs ~99%.
L1 hit = 0 Redis calls. Problem solved for most cases.

**Solution B — Key replication (for extreme cases):**
```go
// On write: replicate to N shards
for i := 0; i < hotKeyShards; i++ {
    redis.Set(fmt.Sprintf("%s:%d", code, i), longURL, ttl)
}

// On read: pick shard randomly
shardKey := fmt.Sprintf("%s:%d", code, rand.Intn(hotKeyShards))
val := redis.Get(shardKey)
```
N=10 shards → 10x Redis throughput for that key. Zero coordination overhead.

**Solution C — CDN cache (for truly viral):**
For URLs with >10K req/sec, Cloudflare caches the 302 response at edge.
Set `Cache-Control: public, max-age=300` on non-expiring redirects.
Cloudflare absorbs all traffic. Zero origin hits. Infinite scale.
For expiring URLs: omit Cache-Control or set `max-age=0`.

---

## 15. Graceful Degradation — Circuit Breaker

**Redis down:**
```
Read path:  skip L2, go straight to Postgres.  Service degrades gracefully.
Write path: skip cache warm, proceed with DB write.  Short URL created, cache cold.
Rate limit: fail open (allow requests through) — DDoS risk acceptable vs full outage.
```

**Postgres down (read replicas):**
```
Read path:  serve from L1 + L2 cache only.  Hot URLs still work.  Cold URLs return 503.
Write path: return 503.  Cannot create new short URLs.
```

**Both down:**
```
Return 503 for all non-cached requests.
L1 in-process cache continues serving hot URLs for up to 30 seconds.
This is the last line of defense.
```

**Implementation:** `go-redis` and `pgx` both expose error types. Wrap in a thin circuit breaker:
```go
// On 3 consecutive errors → open circuit for 10s → half-open probe → close on success
// Use sony/gobreaker or implement manually with atomic state + time.
```

---

## 16. URL Normalization (Dedup Correctness)

Before hashing for dedup, normalize the URL:
```
http://Example.COM/path?b=2&a=1#fragment
→ https://example.com/path?a=1&b=2         (lowercase host, sort query params, strip fragment)
```

Without normalization: same URL submitted 1000 ways → 1000 different short codes. Storage waste + user confusion.

```go
func normalize(raw string) (string, error) {
    u, err := url.Parse(raw)
    if err != nil { return "", err }
    u.Host = strings.ToLower(u.Host)
    u.Scheme = strings.ToLower(u.Scheme)
    params := u.Query()
    // sort query params for canonical form
    u.RawQuery = params.Encode()
    u.Fragment = ""   // strip fragment — server never sees it anyway
    return u.String(), nil
}
```

---

## 17. Read-Your-Writes Consistency

**Problem:** After `POST /shorten` returns, the client immediately `GET /:code`.
If using a Postgres read replica with 50-100ms replication lag, the GET might return 404.

**Solutions (pick one):**
```
Option A — Write-through cache (our design):
  On create, SET Redis immediately. First redirect hits Redis, not Postgres.
  Replica lag irrelevant. This is why write-through cache is chosen over write-behind.

Option B — Route first N reads to primary:
  Pass a session token in the create response. Read service routes to primary if token present.
  More complex. Unnecessary given Option A.
```

**This is the core reason write-through beats write-behind for a URL shortener.**
Write-behind (async cache population) would cause 404s on immediate redirect after create.

---

## 18. Cache Warming on Startup

When a new app instance starts, L1 is empty. If it immediately receives traffic, all requests fall through to Redis or Postgres, causing a cold-start spike.

```go
// On startup, before accepting traffic:
func (s *URLService) WarmCache(ctx context.Context) error {
    // Fetch top-1000 most-clicked URLs from Postgres (last 24h by click count)
    hotURLs, err := s.repo.GetTopURLs(ctx, 1000)
    if err != nil { return err }
    for _, u := range hotURLs {
        s.localCache.Set(u.ShortCode, u.LongURL, 30*time.Second)
    }
    return nil
}
// Call in main.go before router starts accepting connections.
```

---

## 19. SSRF Protection (URL Validation)

A malicious user submits: `http://169.254.169.254/latest/meta-data/` (AWS metadata endpoint).
Server resolves it → leaks cloud credentials. This is SSRF (Server-Side Request Forgery).

```go
var blockedRanges = []*net.IPNet{
    mustParseCIDR("10.0.0.0/8"),       // private
    mustParseCIDR("172.16.0.0/12"),    // private
    mustParseCIDR("192.168.0.0/16"),   // private
    mustParseCIDR("127.0.0.0/8"),      // loopback
    mustParseCIDR("169.254.0.0/16"),   // link-local (cloud metadata)
    mustParseCIDR("::1/128"),          // IPv6 loopback
}

func validateURL(raw string) error {
    u, err := url.Parse(raw)
    if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
        return ErrInvalidURL
    }
    ips, err := net.LookupHost(u.Hostname())
    if err != nil { return ErrUnresolvableHost }
    for _, ipStr := range ips {
        ip := net.ParseIP(ipStr)
        for _, blocked := range blockedRanges {
            if blocked.Contains(ip) { return ErrSSRFBlocked }
        }
    }
    return nil
}
```

---

## 20. Connection Pool Sizing

```
pgx pool max connections formula:
  max_conns = (num_cpu_cores × 2) + num_effective_spindles

For Docker Compose (2 CPU, SSD = 1 spindle):
  max_conns = (2 × 2) + 1 = 5   (conservative, correct for local)

For production (16 CPU, NVMe):
  max_conns = (16 × 2) + 1 = 33

Why not more?
  Postgres has overhead per connection (~10MB RAM each).
  Beyond the formula, connections queue-wait instead of executing — throughput drops.
  PgBouncer at Stage 3 lets app think it has 1000 connections while Postgres sees 33.
```

---

## 21. Expiry Sweep

Expired URLs are soft-deleted in DB (is_active=false set by TTL in Redis), but the row persists.
A background goroutine runs every hour to hard-delete rows past their expiry:

```go
// In main.go goroutine:
ticker := time.NewTicker(1 * time.Hour)
for range ticker.C {
    _, err := db.Exec(ctx,
        `DELETE FROM urls WHERE expires_at < NOW() - INTERVAL '24 hours'`)
    // 24h grace period: allows analytics queries on recently expired URLs
}
```

At scale: pg_partman handles this automatically via partition drop.

---

## 22. Key Design Decisions & Trade-offs

| Decision | Chosen | Rejected | Why |
|----------|--------|----------|-----|
| Short code generation | Snowflake → Base62 | Hash, random | No collisions, no retry, distributed-safe |
| Redirect type | 302 Found | 301 Moved Permanently | 301 cached in browser forever → kills analytics |
| Analytics write | Buffered channel | Sync DB write | Sync write adds 5-10ms to redirect path |
| Cache eviction | allkeys-lru | volatile-lru | allkeys handles keys without TTL set |
| Non-existent codes | Bloom filter | DB lookup | Prevents cache pollution from enumeration attacks |
| ID epoch | 2024-01-01 | Unix epoch (1970) | Saves 54 years of bits → longer lifespan |
| DB partitioning | Range (click_events by month) | No partition | Enables fast archival: drop old partition in O(1) |
| Rate limit algorithm | Sliding window (Lua) | Fixed window, pipeline | Atomic 1 round-trip; no race between ZCARD and ZADD |
| In-process cache | sync.Map LRU | None | Absorbs hot-URL traffic without Redis round-trip |
| Cache consistency | Write-through | Write-behind | Write-behind causes 404 on immediate redirect after create |
| Cache stampede | singleflight | None, mutex | 10K concurrent misses → 1 DB query, zero coordination overhead |
| Hot key | L1 absorbs + key sharding | None | L1 absorbs 99% of single viral URL; sharding for remainder |
| URL dedup | Normalize then SHA-256 hash | Raw URL hash | http://A.com/?b=1&a=2 == http://a.com/?a=2&b=1 after normalize |
| SSRF | Resolve hostname + check private ranges | Regex only | Regex misses DNS rebinding; resolution catches all cases |
| Read-your-writes | Write-through cache | Route to primary | Simpler; Redis always has the new URL before response returns |
| Graceful degradation | Fail-open on Redis, 503 on DB | Hard fail | Redis down → serve from DB; DB down → serve hot URLs from L1+L2 |

---

## 14. Observability

### Metrics (Prometheus)
```
url_shortener_redirect_duration_seconds{quantile="0.5|0.99|0.999"}
url_shortener_shorten_total{status="success|error"}
url_shortener_cache_hits_total{tier="l1|l2"}
url_shortener_cache_misses_total
url_shortener_active_urls_total
url_shortener_clicks_total
url_shortener_ratelimit_rejected_total
```

### Structured Logging (zap)
Every request: method, path, status, latency_ms, short_code (on redirect), cache_tier (l1/l2/db/miss).

### Health Check
`GET /health` performs:
- `db.PingContext(ctx)` with 2s timeout
- `redis.Ping(ctx)`
Returns degraded (200 with status fields) vs down (503).

---

## 23. Security

- IP is **never stored raw** — SHA-256(ip + server_secret) before storage
- Long URL validated: scheme check (http/https only), max 2048 chars, SSRF check (§19)
- Short code validated on redirect: `[a-zA-Z0-9]{1,12}` regex before any lookup — prevents injection
- Rate limiting on write path: 60 req/min per IP (Lua atomic, §10)
- No open redirect: `javascript:`, `data:`, `vbscript:` schemes rejected at parse time
- Custom alias validated: alphanumeric + hyphen only, 3-20 chars, reserved words blocked (`api`, `health`, `metrics`, `admin`)
- Secrets never in code: all via env vars, validated non-empty at startup
