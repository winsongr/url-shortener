#!/usr/bin/env bash
set -euo pipefail

BASE_URL="${BASE_URL:-http://localhost:8080}"
DURATION="${DURATION:-30s}"
CONCURRENCY="${CONCURRENCY:-50}"
RPS_CAP="${RPS_CAP:-500}"

# ── prerequisite check ────────────────────────────────────────────────────────
if ! command -v hey &>/dev/null; then
  echo "hey is not installed. Install with: brew install hey"
  exit 1
fi

if ! command -v docker &>/dev/null; then
  echo "docker is not installed."
  exit 1
fi

# ── print rig spec ────────────────────────────────────────────────────────────
print_separator() { printf '%0.s─' {1..70}; echo; }

print_separator
echo "  URL SHORTENER — LOAD TEST"
print_separator
echo "  Date       : $(date '+%Y-%m-%d %H:%M:%S')"
echo "  Target     : $BASE_URL"
echo "  Duration   : $DURATION"
echo "  Concurrency: $CONCURRENCY virtual users"
echo "  RPS cap    : $RPS_CAP req/s"
print_separator

# Container specs from running compose stack
echo "  CONTAINER SPECS"
echo ""
for svc in url-shortner-app-1 url-shortner-postgres-1 url-shortner-redis-1; do
  if docker inspect "$svc" &>/dev/null; then
    cpu=$(docker inspect --format='{{.HostConfig.NanoCpus}}' "$svc")
    mem=$(docker inspect --format='{{.HostConfig.Memory}}' "$svc")
    img=$(docker inspect --format='{{.Config.Image}}' "$svc")
    cpu_str="unlimited"
    mem_str="unlimited"
    [ "$cpu" != "0" ] && cpu_str="$(echo "scale=2; $cpu/1000000000" | bc) cores"
    [ "$mem" != "0" ] && mem_str="$(numfmt --to=iec "$mem" 2>/dev/null || echo "${mem}B")"
    printf "  %-35s image=%-30s cpu=%-12s mem=%s\n" "$svc" "$img" "$cpu_str" "$mem_str"
  fi
done

# Redis config from running container
echo ""
echo "  Redis config:"
docker exec url-shortner-redis-1 redis-cli config get maxmemory 2>/dev/null \
  | awk 'NR==2 { printf "    maxmemory = %s bytes (%s MB)\n", $0, $0/1024/1024 }' || true
docker exec url-shortner-redis-1 redis-cli config get maxmemory-policy 2>/dev/null \
  | awk 'NR==2 { printf "    maxmemory-policy = %s\n", $0 }' || true

# Postgres config
echo ""
echo "  Postgres config:"
docker exec url-shortner-postgres-1 psql -U urlshortener -d urlshortener -tAc \
  "SELECT 'max_connections = ' || setting FROM pg_settings WHERE name = 'max_connections';" 2>/dev/null || true
docker exec url-shortner-postgres-1 psql -U urlshortener -d urlshortener -tAc \
  "SELECT 'shared_buffers = ' || setting || unit FROM pg_settings WHERE name = 'shared_buffers';" 2>/dev/null || true

print_separator

# ── create a test URL to redirect ─────────────────────────────────────────────
echo "  Creating seed URL..."
SEED_URL="https://github.com/winsongr/url-shortener?loadtest=$(date +%s)"
RESPONSE=$(curl -s -X POST "$BASE_URL/api/v1/shorten" \
  -H "Content-Type: application/json" \
  -d "{\"long_url\":\"$SEED_URL\"}")
SHORT_CODE=$(echo "$RESPONSE" | grep -o '"short_code":"[^"]*"' | cut -d'"' -f4)

if [ -z "$SHORT_CODE" ]; then
  echo "  ERROR: failed to create seed URL. Is the server running?"
  echo "  Response: $RESPONSE"
  exit 1
fi

REDIRECT_URL="$BASE_URL/$SHORT_CODE"
echo "  Seed short_code : $SHORT_CODE"
echo "  Redirect target : $REDIRECT_URL"
print_separator

# ── warm the cache with 5 hits ────────────────────────────────────────────────
echo "  Warming L1 cache (5 sequential hits)..."
for i in {1..5}; do
  curl -so /dev/null -w "    hit $i: %{http_code} %{time_total}s\n" \
    -L "$REDIRECT_URL" 2>/dev/null || true
done
print_separator

# ── phase 1: redirect throughput (hot path — L1 cache) ───────────────────────
echo "  PHASE 1 — Redirect (GET /{code})  ←  exercises L1 LRU + Redis cache"
echo ""
hey -z "$DURATION" \
    -c "$CONCURRENCY" \
    -q "$RPS_CAP" \
    -disable-redirects \
    -t 5 \
    "$REDIRECT_URL"

print_separator

# ── phase 2: shorten throughput (write path — DB + cache write) ──────────────
echo "  PHASE 2 — Shorten (POST /api/v1/shorten)  ←  exercises Postgres + Redis write"
echo ""
hey -z "$DURATION" \
    -c "$CONCURRENCY" \
    -q "$RPS_CAP" \
    -m POST \
    -H "Content-Type: application/json" \
    -d "{\"long_url\":\"https://example.com/loadtest/{{uid}}?t=$(date +%s)\"}" \
    -t 5 \
    "$BASE_URL/api/v1/shorten"

print_separator

# ── phase 3: mixed workload (80/20 read/write) ────────────────────────────────
echo "  PHASE 3 — Mixed workload (80% redirects, 20% shortens)"
echo "  Running 80% redirects in background..."
echo ""

hey -z "$DURATION" \
    -c $((CONCURRENCY * 4 / 5)) \
    -q $((RPS_CAP * 4 / 5)) \
    -disable-redirects \
    -t 5 \
    "$REDIRECT_URL" &
HEY_READ_PID=$!

hey -z "$DURATION" \
    -c $((CONCURRENCY / 5)) \
    -q $((RPS_CAP / 5)) \
    -m POST \
    -H "Content-Type: application/json" \
    -d "{\"long_url\":\"https://example.com/mixed/$(date +%s)\"}" \
    -t 5 \
    "$BASE_URL/api/v1/shorten"

wait $HEY_READ_PID

print_separator

# ── final metrics snapshot ────────────────────────────────────────────────────
echo "  PROMETHEUS COUNTERS (after load test)"
echo ""
curl -s "$BASE_URL/metrics" | grep -E '^http_requests_total|^http_request_duration_seconds_bucket.*le="0\.' \
  | sort | head -30 || true

print_separator
echo "  Load test complete."
print_separator
