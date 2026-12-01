package redisrepo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
	"github.com/redis/go-redis/v9"
)

const idempotencyKeyPrefix = "vaultpay:idempotency:"

// CachedIdempotencyRecord stores a completed transaction snapshot in Redis
// so network retries can be served in <1ms without hitting PostgreSQL.
type CachedIdempotencyRecord struct {
	RequestHash string                   `json:"request_hash"`
	Result      domain.TransactionResult `json:"result"`
}

// IdempotencyCache provides a best-effort Redis fast-path for completed idempotent responses.
// PostgreSQL idempotency_records remains the authoritative source of truth.
type IdempotencyCache struct {
	client *redis.Client
	ttl    time.Duration
}

// NewIdempotencyCache constructs a Redis-backed IdempotencyCache.
func NewIdempotencyCache(client *redis.Client, ttl time.Duration) *IdempotencyCache {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return &IdempotencyCache{
		client: client,
		ttl:    ttl,
	}
}

// Get retrieves a cached completed transaction by idempotency key.
// Returns (record, true, nil) on hit, or (zero, false, nil) on cache miss.
func (c *IdempotencyCache) Get(ctx context.Context, key string) (CachedIdempotencyRecord, bool, error) {
	if c == nil || c.client == nil {
		return CachedIdempotencyRecord{}, false, nil
	}

	raw, err := c.client.Get(ctx, idempotencyKeyPrefix+key).Bytes()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			return CachedIdempotencyRecord{}, false, nil
		}
		return CachedIdempotencyRecord{}, false, fmt.Errorf("redis get idempotency key: %w", err)
	}

	var rec CachedIdempotencyRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return CachedIdempotencyRecord{}, false, fmt.Errorf("unmarshal cached idempotency record: %w", err)
	}
	return rec, true, nil
}

// Set caches a completed transaction result in Redis with TTL.
func (c *IdempotencyCache) Set(ctx context.Context, key string, rec CachedIdempotencyRecord) error {
	if c == nil || c.client == nil {
		return nil
	}

	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal idempotency record: %w", err)
	}
	if err := c.client.Set(ctx, idempotencyKeyPrefix+key, raw, c.ttl).Err(); err != nil {
		return fmt.Errorf("redis set idempotency key: %w", err)
	}
	return nil
}
