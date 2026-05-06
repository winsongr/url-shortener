package middleware

import (
	"context"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// slidingWindowLua implements a sliding-window rate limiter atomically in a single round-trip.
// Keys: KEYS[1] = sorted-set key for this IP window.
// Args: ARGV[1] = now (Unix ms), ARGV[2] = window size (ms), ARGV[3] = max requests, ARGV[4] = TTL (ms).
var slidingWindowLua = redis.NewScript(`
local key   = KEYS[1]
local now   = tonumber(ARGV[1])
local win   = tonumber(ARGV[2])
local limit = tonumber(ARGV[3])
local ttl   = tonumber(ARGV[4])

redis.call('ZREMRANGEBYSCORE', key, '-inf', now - win)
local count = redis.call('ZCARD', key)
if count >= limit then
  return 0
end
redis.call('ZADD', key, now, now)
redis.call('PEXPIRE', key, ttl)
return 1
`)

type RateLimiter struct {
	client     *redis.Client
	rps        int
	windowMS   int64
	log        *zap.Logger
}

func NewRateLimiter(client *redis.Client, rps int, windowSec int, log *zap.Logger) *RateLimiter {
	return &RateLimiter{
		client:   client,
		rps:      rps * windowSec,
		windowMS: int64(windowSec) * 1000,
		log:      log,
	}
}

func (rl *RateLimiter) Limit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := ExtractIP(r)
		key := "rl:" + ip
		now := time.Now().UnixMilli()

		result, err := slidingWindowLua.Run(
			context.Background(),
			rl.client,
			[]string{key},
			now, rl.windowMS, rl.rps, rl.windowMS+1000,
		).Int()
		if err != nil {
			rl.log.Warn("rate limiter redis error, failing open", zap.Error(err))
			next.ServeHTTP(w, r)
			return
		}

		if result == 0 {
			http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func ExtractIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if ip, _, err := net.SplitHostPort(strings.TrimSpace(strings.Split(xff, ",")[0])); err == nil {
			return ip
		}
		return strings.TrimSpace(strings.Split(xff, ",")[0])
	}
	if xri := r.Header.Get("X-Real-IP"); xri != "" {
		return strings.TrimSpace(xri)
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}
