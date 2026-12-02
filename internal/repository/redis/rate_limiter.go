package redisrepo

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

const rateLimitKeyPrefix = "vaultpay:ratelimit:"

// slidingWindowScript atomically enforces a sliding-window log rate limit inside
// Redis's single-threaded Lua execution engine, preventing both boundary-burst spikes
// (fixed-window flaw) and check-then-act race conditions (multi-command flaw).
//
// KEYS[1] = sorted set key for the client bucket
// ARGV[1] = current unix timestamp in milliseconds
// ARGV[2] = sliding window duration in milliseconds
// ARGV[3] = maximum requests allowed in the window
// ARGV[4] = unique member token ("<now_ms>:<uuid>") so concurrent same-ms requests never overwrite each other
//
// Returns {allowed (1|0), remaining, retry_after_ms}.
var slidingWindowScript = redis.NewScript(`
local key = KEYS[1]
local now_ms = tonumber(ARGV[1])
local window_ms = tonumber(ARGV[2])
local limit = tonumber(ARGV[3])
local member = ARGV[4]

local window_start = now_ms - window_ms

-- 1. Drop entries that have fallen outside the sliding window.
redis.call("ZREMRANGEBYSCORE", key, "-inf", window_start)

-- 2. Count active requests remaining in the window.
local current = redis.call("ZCARD", key)

if current < limit then
	redis.call("ZADD", key, now_ms, member)
	redis.call("PEXPIRE", key, window_ms)
	local remaining = limit - current - 1
	return {1, remaining, 0}
end

-- 3. Rejected: calculate exact milliseconds until the oldest entry exits the window.
local oldest = redis.call("ZRANGE", key, 0, 0, "WITHSCORES")
local retry_after_ms = window_ms
if oldest[2] ~= nil then
	local oldest_ts = tonumber(oldest[2])
	local wait_ms = (oldest_ts + window_ms) - now_ms
	if wait_ms < 1 then
		wait_ms = 1
	end
	retry_after_ms = wait_ms
end

redis.call("PEXPIRE", key, window_ms)
return {0, 0, retry_after_ms}
`)

// RateLimitResult captures the outcome of a single sliding-window rate limit check.
type RateLimitResult struct {
	Allowed    bool
	Limit      int
	Remaining  int
	RetryAfter time.Duration
	ResetAt    time.Time
}

// SlidingWindowRateLimiter enforces per-key request limits using an atomic Redis Lua script.
type SlidingWindowRateLimiter struct {
	client *redis.Client
	limit  int
	window time.Duration
	now    func() time.Time
}

// NewSlidingWindowRateLimiter creates a Redis-backed atomic sliding-window rate limiter.
func NewSlidingWindowRateLimiter(client *redis.Client, limit int, window time.Duration) *SlidingWindowRateLimiter {
	return &SlidingWindowRateLimiter{
		client: client,
		limit:  limit,
		window: window,
		now:    time.Now,
	}
}

// Allow checks and consumes one request slot for clientKey within the sliding window.
func (l *SlidingWindowRateLimiter) Allow(ctx context.Context, clientKey string) (RateLimitResult, error) {
	if l == nil || l.client == nil || l.limit <= 0 || l.window <= 0 {
		return RateLimitResult{
			Allowed:   true,
			Limit:     0,
			Remaining: 0,
		}, nil
	}

	normalizedKey := strings.TrimSpace(clientKey)
	if normalizedKey == "" {
		normalizedKey = "anonymous"
	}

	now := l.now().UTC()
	nowMs := now.UnixMilli()
	windowMs := l.window.Milliseconds()
	if windowMs <= 0 {
		windowMs = 1
	}

	// Unique member avoids ZSET member collisions when multiple requests land in the same millisecond.
	member := fmt.Sprintf("%d:%s", nowMs, uuid.NewString())
	redisKey := rateLimitKeyPrefix + normalizedKey

	vals, err := slidingWindowScript.Run(ctx, l.client, []string{redisKey}, nowMs, windowMs, l.limit, member).Int64Slice()
	if err != nil {
		return RateLimitResult{}, fmt.Errorf("run sliding window rate limit lua script: %w", err)
	}
	if len(vals) != 3 {
		return RateLimitResult{}, fmt.Errorf("unexpected lua rate limit result length: %d", len(vals))
	}

	allowed := vals[0] == 1
	remaining := int(vals[1])
	retryAfter := time.Duration(vals[2]) * time.Millisecond

	resetAt := now.Add(l.window)
	if !allowed {
		resetAt = now.Add(retryAfter)
	}

	return RateLimitResult{
		Allowed:    allowed,
		Limit:      l.limit,
		Remaining:  remaining,
		RetryAfter: retryAfter,
		ResetAt:    resetAt,
	}, nil
}
