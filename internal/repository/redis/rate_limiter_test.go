package redisrepo

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func setupRedisForRateLimitTest(t *testing.T) *redis.Client {
	t.Helper()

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
		t.Skipf("skipping redis rate limiter integration test: %v", err)
	}
	return client
}

func TestSlidingWindowRateLimiter_EnforcesLimitAndSlides(t *testing.T) {
	client := setupRedisForRateLimitTest(t)

	const limit = 5
	const window = 400 * time.Millisecond
	limiter := NewSlidingWindowRateLimiter(client, limit, window)

	ctx := context.Background()
	clientA := "test-rl-a-" + uuid.NewString()
	clientB := "test-rl-b-" + uuid.NewString()

	// First 5 requests must pass with remaining decrementing 4 -> 0.
	for i := 0; i < limit; i++ {
		res, err := limiter.Allow(ctx, clientA)
		if err != nil {
			t.Fatalf("Allow() call %d error: %v", i+1, err)
		}
		if !res.Allowed {
			t.Fatalf("call %d should be allowed, got rejected", i+1)
		}
		wantRemaining := limit - i - 1
		if res.Remaining != wantRemaining {
			t.Errorf("call %d remaining = %d, want %d", i+1, res.Remaining, wantRemaining)
		}
		if res.Limit != limit {
			t.Errorf("call %d limit = %d, want %d", i+1, res.Limit, limit)
		}
	}

	// 6th request inside the window must be rejected with a positive RetryAfter.
	blocked, err := limiter.Allow(ctx, clientA)
	if err != nil {
		t.Fatalf("6th Allow() error: %v", err)
	}
	if blocked.Allowed {
		t.Fatalf("6th request should be rejected")
	}
	if blocked.Remaining != 0 {
		t.Errorf("blocked remaining = %d, want 0", blocked.Remaining)
	}
	if blocked.RetryAfter <= 0 || blocked.RetryAfter > window {
		t.Errorf("blocked retryAfter = %v, want (0, %v]", blocked.RetryAfter, window)
	}

	// Independent client bucket must remain unaffected.
	otherRes, err := limiter.Allow(ctx, clientB)
	if err != nil || !otherRes.Allowed || otherRes.Remaining != limit-1 {
		t.Fatalf("independent client should be allowed: res=%+v err=%v", otherRes, err)
	}

	// Wait for the sliding window to expire, then clientA must be allowed again.
	time.Sleep(blocked.RetryAfter + 50*time.Millisecond)

	afterSlide, err := limiter.Allow(ctx, clientA)
	if err != nil {
		t.Fatalf("Allow() after window slide error: %v", err)
	}
	if !afterSlide.Allowed {
		t.Fatalf("expected request to be allowed after sliding window elapsed")
	}
}

func TestSlidingWindowRateLimiter_AtomicUnderConcurrency(t *testing.T) {
	client := setupRedisForRateLimitTest(t)

	const (
		limit      = 7
		goroutines = 25
	)
	limiter := NewSlidingWindowRateLimiter(client, limit, 2*time.Second)
	clientKey := "test-rl-conc-" + uuid.NewString()

	start := make(chan struct{})
	results := make(chan bool, goroutines)
	errs := make(chan error, goroutines)

	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, err := limiter.Allow(context.Background(), clientKey)
			if err != nil {
				errs <- err
				return
			}
			results <- res.Allowed
		}()
	}

	close(start)
	wg.Wait()
	close(results)
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent Allow() error: %v", err)
	}

	var allowedCount, rejectedCount int
	for allowed := range results {
		if allowed {
			allowedCount++
		} else {
			rejectedCount++
		}
	}

	if allowedCount != limit || rejectedCount != goroutines-limit {
		t.Fatalf("concurrent rate limit counts = (allowed=%d, rejected=%d), want (%d, %d)",
			allowedCount, rejectedCount, limit, goroutines-limit)
	}
}
