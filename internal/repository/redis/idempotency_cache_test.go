package redisrepo

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func TestIdempotencyCache_SetAndGet(t *testing.T) {
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		addr = "localhost:6379"
	}

	client := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = client.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	if err := client.Ping(ctx).Err(); err != nil {
		if os.Getenv("REQUIRE_INTEGRATION_TESTS") == "true" {
			t.Fatalf("ping redis: %v", err)
		}
		t.Skipf("skipping redis integration test: %v", err)
	}

	cache := NewIdempotencyCache(client, 30*time.Second)
	key := "test-redis-idem-" + uuid.NewString()

	// Miss before Set.
	if _, hit, err := cache.Get(ctx, key); err != nil || hit {
		t.Fatalf("expected cache miss, got hit=%v err=%v", hit, err)
	}

	want := CachedIdempotencyRecord{
		RequestHash: "sha256-sample",
		Result: domain.TransactionResult{
			Transaction: domain.LedgerTransaction{
				ID:             uuid.New(),
				IdempotencyKey: key,
				TxType:         domain.TxTypeTopUp,
				Amount:         50_000,
				Currency:       "IDR",
				Status:         domain.TxStatusCompleted,
			},
		},
	}

	if err := cache.Set(ctx, key, want); err != nil {
		t.Fatalf("Set(): %v", err)
	}

	got, hit, err := cache.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get(): %v", err)
	}
	if !hit {
		t.Fatalf("expected cache hit after Set")
	}
	if got.RequestHash != want.RequestHash || got.Result.Transaction.ID != want.Result.Transaction.ID {
		t.Fatalf("cached mismatch: got %+v, want %+v", got, want)
	}
}
