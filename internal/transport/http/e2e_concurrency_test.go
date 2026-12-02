package httptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
	"github.com/Barredev/vaultpay-ledger/internal/observability"
	"github.com/Barredev/vaultpay-ledger/internal/repository/postgres"
	redisrepo "github.com/Barredev/vaultpay-ledger/internal/repository/redis"
	"github.com/Barredev/vaultpay-ledger/internal/service"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

type testRedisRateLimiterAdapter struct {
	limiter *redisrepo.SlidingWindowRateLimiter
}

func (a testRedisRateLimiterAdapter) Allow(ctx context.Context, key string) (RateLimitDecision, error) {
	res, err := a.limiter.Allow(ctx, key)
	if err != nil {
		return RateLimitDecision{}, err
	}
	return RateLimitDecision{
		Allowed:    res.Allowed,
		Limit:      res.Limit,
		Remaining:  res.Remaining,
		RetryAfter: res.RetryAfter,
	}, nil
}

func setupLiveHTTPServer(t *testing.T) (*httptest.Server, *postgres.LedgerRepository) {
	t.Helper()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://vaultpay:vaultpay_secret@localhost:5433/vaultpay?sslmode=disable"
	}
	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse pg config: %v", err)
	}
	cfg.MaxConns = 24

	pgPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		if os.Getenv("REQUIRE_INTEGRATION_TESTS") == "true" {
			t.Fatalf("create pg pool: %v", err)
		}
		t.Skipf("skipping HTTP e2e concurrency test: %v", err)
	}
	if err := pgPool.Ping(ctx); err != nil {
		pgPool.Close()
		if os.Getenv("REQUIRE_INTEGRATION_TESTS") == "true" {
			t.Fatalf("ping postgres: %v", err)
		}
		t.Skipf("skipping HTTP e2e concurrency test (postgres unreachable): %v", err)
	}
	if err := postgres.RunMigrations(ctx, pgPool); err != nil {
		pgPool.Close()
		t.Fatalf("run migrations: %v", err)
	}

	redisClient := redis.NewClient(&redis.Options{Addr: redisAddr})
	if err := redisClient.Ping(ctx).Err(); err != nil {
		pgPool.Close()
		_ = redisClient.Close()
		if os.Getenv("REQUIRE_INTEGRATION_TESTS") == "true" {
			t.Fatalf("ping redis: %v", err)
		}
		t.Skipf("skipping HTTP e2e concurrency test (redis unreachable): %v", err)
	}

	logger := discardLogger()
	repo := postgres.NewLedgerRepository(pgPool)
	cache := redisrepo.NewIdempotencyCache(redisClient, 5*time.Minute)
	svc := service.NewLedgerService(repo, cache, logger)
	handler := NewLedgerHandler(svc, logger)
	health := NewHealthHandler(pgPool, pingFunc(func(ctx context.Context) error { return redisClient.Ping(ctx).Err() }), 2*time.Second)

	srv := httptest.NewServer(NewRouter(logger, health, handler))
	t.Cleanup(func() {
		srv.Close()
		_ = redisClient.Close()
		pgPool.Close()
	})
	return srv, repo
}

func TestE2E_HTTP_ConcurrentIdempotencyAndDoubleSpend(t *testing.T) {
	srv, repo := setupLiveHTTPServer(t)
	client := &http.Client{Timeout: 10 * time.Second}

	createAccount := func(name string) domain.Account {
		body, _ := json.Marshal(map[string]string{"owner_name": name, "currency": "IDR"})
		resp, err := client.Post(srv.URL+"/v1/accounts", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("POST /v1/accounts: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create account status = %d, want 201", resp.StatusCode)
		}
		var acc domain.Account
		if err := json.NewDecoder(resp.Body).Decode(&acc); err != nil {
			t.Fatalf("decode account: %v", err)
		}
		return acc
	}

	getAccount := func(id uuid.UUID) domain.Account {
		resp, err := client.Get(srv.URL + "/v1/accounts/" + id.String())
		if err != nil {
			t.Fatalf("GET /v1/accounts/%s: %v", id, err)
		}
		defer resp.Body.Close()
		var acc domain.Account
		if err := json.NewDecoder(resp.Body).Decode(&acc); err != nil {
			t.Fatalf("decode account: %v", err)
		}
		return acc
	}

	t.Run("20 concurrent identical HTTP retries charge strictly once", func(t *testing.T) {
		alice := createAccount("E2E Idem Alice")
		bob := createAccount("E2E Idem Bob")

		// TopUp Alice with 100,000.
		topBody, _ := json.Marshal(map[string]any{"account_id": alice.ID.String(), "amount": 100_000, "currency": "IDR"})
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/transactions/topup", bytes.NewReader(topBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "e2e-topup-"+uuid.NewString())
		resp, err := client.Do(req)
		if err != nil || resp.StatusCode != http.StatusCreated {
			t.Fatalf("topup failed: err=%v resp=%v", err, resp)
		}
		resp.Body.Close()

		const retries = 20
		sharedKey := "e2e-shared-tf-" + uuid.NewString()
		tfPayload, _ := json.Marshal(map[string]any{
			"from_account_id": alice.ID.String(),
			"to_account_id":   bob.ID.String(),
			"amount":          25_000,
			"currency":        "IDR",
		})

		type httpResult struct {
			status   int
			replayed string
			txID     uuid.UUID
			err      error
		}

		start := make(chan struct{})
		resCh := make(chan httpResult, retries)
		var wg sync.WaitGroup

		for i := 0; i < retries; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				r, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/transactions/transfer", bytes.NewReader(tfPayload))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Idempotency-Key", sharedKey)
				res, err := client.Do(r)
				if err != nil {
					resCh <- httpResult{err: err}
					return
				}
				defer res.Body.Close()
				var body domain.TransactionResult
				_ = json.NewDecoder(res.Body).Decode(&body)
				resCh <- httpResult{
					status:   res.StatusCode,
					replayed: res.Header.Get("Idempotency-Replayed"),
					txID:     body.Transaction.ID,
				}
			}()
		}

		close(start)
		wg.Wait()
		close(resCh)

		var freshCount, replayCount int
		txIDs := map[uuid.UUID]bool{}
		for r := range resCh {
			if r.err != nil {
				t.Fatalf("HTTP error: %v", r.err)
			}
			if r.status != http.StatusCreated {
				t.Fatalf("status = %d, want 201", r.status)
			}
			txIDs[r.txID] = true
			if r.replayed == "true" {
				replayCount++
			} else {
				freshCount++
			}
		}

		if freshCount != 1 || replayCount != retries-1 || len(txIDs) != 1 {
			t.Fatalf("fresh=%d replay=%d uniqueTxIDs=%d, want (1, %d, 1)", freshCount, replayCount, len(txIDs), retries-1)
		}

		if got := getAccount(alice.ID).Balance; got != 75_000 {
			t.Fatalf("alice balance = %d, want 75000", got)
		}
		if got := getAccount(bob.ID).Balance; got != 25_000 {
			t.Fatalf("bob balance = %d, want 25000", got)
		}
	})

	t.Run("30 concurrent HTTP overdraw attempts yield exact 201 vs 422 counts", func(t *testing.T) {
		alice := createAccount("E2E Overdraw Alice")
		bob := createAccount("E2E Overdraw Bob")

		topBody, _ := json.Marshal(map[string]any{"account_id": alice.ID.String(), "amount": 50_000, "currency": "IDR"})
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/transactions/topup", bytes.NewReader(topBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "e2e-od-topup-"+uuid.NewString())
		resp, err := client.Do(req)
		if err != nil || resp.StatusCode != http.StatusCreated {
			t.Fatalf("topup failed: err=%v resp=%v", err, resp)
		}
		resp.Body.Close()

		const total = 30
		tfPayload, _ := json.Marshal(map[string]any{
			"from_account_id": alice.ID.String(),
			"to_account_id":   bob.ID.String(),
			"amount":          10_000,
			"currency":        "IDR",
		})

		start := make(chan struct{})
		codes := make(chan int, total)
		var wg sync.WaitGroup

		for i := 0; i < total; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				r, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/transactions/transfer", bytes.NewReader(tfPayload))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Idempotency-Key", "e2e-od-tf-"+uuid.NewString())
				res, err := client.Do(r)
				if err != nil {
					t.Errorf("HTTP error: %v", err)
					return
				}
				res.Body.Close()
				codes <- res.StatusCode
			}()
		}

		close(start)
		wg.Wait()
		close(codes)

		var created, unprocessable, other int
		for c := range codes {
			switch c {
			case http.StatusCreated:
				created++
			case http.StatusUnprocessableEntity:
				unprocessable++
			default:
				other++
			}
		}

		if created != 5 || unprocessable != 25 || other != 0 {
			t.Fatalf("HTTP statuses = (201=%d, 422=%d, other=%d), want (5, 25, 0)", created, unprocessable, other)
		}

		if got := getAccount(alice.ID).Balance; got != 0 {
			t.Fatalf("alice balance = %d, want 0", got)
		}
		if got := getAccount(bob.ID).Balance; got != 50_000 {
			t.Fatalf("bob balance = %d, want 50000", got)
		}

		accountSum, entrySum, err := repo.VerifyGlobalInvariant(context.Background())
		if err != nil || accountSum != 0 || entrySum != 0 {
			t.Fatalf("global invariant broken: err=%v accountSum=%d entrySum=%d", err, accountSum, entrySum)
		}
	})
}

func TestE2E_HTTP_RateLimitAndMetrics(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://vaultpay:vaultpay_secret@localhost:5433/vaultpay?sslmode=disable"
	}
	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pgPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		if os.Getenv("REQUIRE_INTEGRATION_TESTS") == "true" {
			t.Fatalf("create pg pool: %v", err)
		}
		t.Skipf("skipping HTTP rate-limit e2e test: %v", err)
	}
	if err := pgPool.Ping(ctx); err != nil {
		pgPool.Close()
		if os.Getenv("REQUIRE_INTEGRATION_TESTS") == "true" {
			t.Fatalf("ping postgres: %v", err)
		}
		t.Skipf("skipping HTTP rate-limit e2e test (postgres unreachable): %v", err)
	}
	defer pgPool.Close()

	if err := postgres.RunMigrations(ctx, pgPool); err != nil {
		t.Fatalf("run migrations: %v", err)
	}

	redisClient := redis.NewClient(&redis.Options{Addr: redisAddr})
	if err := redisClient.Ping(ctx).Err(); err != nil {
		_ = redisClient.Close()
		if os.Getenv("REQUIRE_INTEGRATION_TESTS") == "true" {
			t.Fatalf("ping redis: %v", err)
		}
		t.Skipf("skipping HTTP rate-limit e2e test (redis unreachable): %v", err)
	}
	defer func() { _ = redisClient.Close() }()

	logger := discardLogger()
	metrics := observability.NewMetrics()
	repo := postgres.NewLedgerRepository(pgPool)
	cache := redisrepo.NewIdempotencyCache(redisClient, 5*time.Minute)
	svc := service.NewLedgerService(repo, cache, logger).WithMetrics(metrics)
	handler := NewLedgerHandler(svc, logger)
	health := NewHealthHandler(pgPool, pingFunc(func(ctx context.Context) error { return redisClient.Ping(ctx).Err() }), 2*time.Second)
	limiter := redisrepo.NewSlidingWindowRateLimiter(redisClient, 3, 2*time.Second)

	srv := httptest.NewServer(NewRouter(
		logger,
		health,
		handler,
		WithMetrics(metrics),
		WithRateLimiter(testRedisRateLimiterAdapter{limiter: limiter}),
	))
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	apiKey := "e2e-rl-key-" + uuid.NewString()

	// 3 requests must succeed, 4th must be rate-limited with 429 + Retry-After.
	for i := 0; i < 4; i++ {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/accounts", bytes.NewBufferString(`{"owner_name":"RL User","currency":"IDR"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-API-Key", apiKey)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request %d failed: %v", i+1, err)
		}
		_ = resp.Body.Close()

		if i < 3 {
			if resp.StatusCode != http.StatusCreated {
				t.Fatalf("request %d status = %d, want 201", i+1, resp.StatusCode)
			}
		} else {
			if resp.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("4th request status = %d, want 429", resp.StatusCode)
			}
			if resp.Header.Get("Retry-After") == "" {
				t.Fatalf("expected Retry-After header on 429 response")
			}
		}
	}

	// /metrics must bypass rate limiting and expose HTTP + rate limit rejection metrics.
	metricsResp, err := client.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer metricsResp.Body.Close()
	if metricsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", metricsResp.StatusCode)
	}
	raw, _ := io.ReadAll(metricsResp.Body)
	body := string(raw)

	for _, want := range []string{
		`vaultpay_http_requests_total{method="POST",route="/v1/accounts",status="201"} 3`,
		`vaultpay_rate_limit_rejected_total 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /metrics missing %q", want)
		}
	}
}
