package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Barredev/vaultpay-ledger/internal/config"
	"github.com/Barredev/vaultpay-ledger/internal/observability"
	"github.com/Barredev/vaultpay-ledger/internal/repository/postgres"
	redisrepo "github.com/Barredev/vaultpay-ledger/internal/repository/redis"
	"github.com/Barredev/vaultpay-ledger/internal/service"
	httptransport "github.com/Barredev/vaultpay-ledger/internal/transport/http"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// redisPinger adapts *redis.Client (whose Ping returns *redis.StatusCmd)
// to our simple httptransport.Pinger interface (Ping(ctx) error).
type redisPinger struct {
	client *redis.Client
}

func (p redisPinger) Ping(ctx context.Context) error {
	return p.client.Ping(ctx).Err()
}

// redisRateLimiter adapts *redisrepo.SlidingWindowRateLimiter to httptransport.RateLimiter
// so the HTTP transport package stays decoupled from Redis implementation details.
type redisRateLimiter struct {
	limiter *redisrepo.SlidingWindowRateLimiter
}

func (r redisRateLimiter) Allow(ctx context.Context, key string) (httptransport.RateLimitDecision, error) {
	res, err := r.limiter.Allow(ctx, key)
	if err != nil {
		return httptransport.RateLimitDecision{}, err
	}
	return httptransport.RateLimitDecision{
		Allowed:    res.Allowed,
		Limit:      res.Limit,
		Remaining:  res.Remaining,
		RetryAfter: res.RetryAfter,
	}, nil
}

func main() {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("failed to load config", slog.Any("error", err))
		os.Exit(1)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: cfg.LogLevel,
	}))

	// Root context canceled automatically on Ctrl+C (SIGINT) or container stop (SIGTERM).
	rootCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Initialize PostgreSQL connection pool.
	pgPool, err := pgxpool.New(rootCtx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("failed to create postgres pool", slog.Any("error", err))
		os.Exit(1)
	}
	defer pgPool.Close()

	// Run embedded SQL migrations idempotently on startup.
	startupCtx, cancelStartup := context.WithTimeout(rootCtx, 10*time.Second)
	defer cancelStartup()
	if err := pgPool.Ping(startupCtx); err != nil {
		logger.Error("failed to connect to postgres", slog.Any("error", err))
		os.Exit(1)
	}
	logger.Info("connected to postgres")

	if err := postgres.RunMigrations(startupCtx, pgPool); err != nil {
		logger.Error("failed to run database migrations", slog.Any("error", err))
		os.Exit(1)
	}
	logger.Info("database migrations up to date")

	// Initialize Redis client.
	redisClient := redis.NewClient(&redis.Options{
		Addr:     cfg.RedisAddr,
		Password: cfg.RedisPassword,
		DB:       cfg.RedisDB,
	})
	defer func() {
		if err := redisClient.Close(); err != nil {
			logger.Warn("failed to close redis client", slog.Any("error", err))
		}
	}()

	if err := redisClient.Ping(startupCtx).Err(); err != nil {
		logger.Warn("redis not ready at startup", slog.Any("error", err))
	} else {
		logger.Info("connected to redis")
	}

	// Dependency injection: Observability + Repositories (Postgres + Redis) -> Service -> HTTP Handlers -> Router.
	metrics := observability.NewMetrics()
	ledgerRepo := postgres.NewLedgerRepository(pgPool)
	idempotencyCache := redisrepo.NewIdempotencyCache(redisClient, 24*time.Hour)
	ledgerSvc := service.NewLedgerService(ledgerRepo, idempotencyCache, logger).WithMetrics(metrics)
	ledgerHandler := httptransport.NewLedgerHandler(ledgerSvc, logger)
	healthHandler := httptransport.NewHealthHandler(pgPool, redisPinger{client: redisClient}, 2*time.Second)

	routerOpts := []httptransport.RouterOption{
		httptransport.WithMetrics(metrics),
	}
	if cfg.RateLimitEnabled {
		limiter := redisrepo.NewSlidingWindowRateLimiter(redisClient, cfg.RateLimitRequests, cfg.RateLimitWindow)
		routerOpts = append(routerOpts, httptransport.WithRateLimiter(redisRateLimiter{limiter: limiter}))
		logger.Info("sliding-window rate limiter enabled",
			slog.Int("requests", cfg.RateLimitRequests),
			slog.Duration("window", cfg.RateLimitWindow),
		)
	} else {
		logger.Warn("rate limiter disabled via configuration")
	}

	router := httptransport.NewRouter(logger, healthHandler, ledgerHandler, routerOpts...)

	srv := &http.Server{
		Addr:         cfg.HTTPAddr,
		Handler:      router,
		ReadTimeout:  cfg.ReadTimeout,
		WriteTimeout: cfg.WriteTimeout,
		IdleTimeout:  cfg.IdleTimeout,
	}

	// Start HTTP server in a separate goroutine so main can listen for shutdown signals.
	errCh := make(chan error, 1)
	go func() {
		logger.Info("vaultpay-ledger server starting", slog.String("addr", cfg.HTTPAddr))
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	// Block until either an OS termination signal arrives or the server crashes.
	select {
	case <-rootCtx.Done():
		logger.Info("shutdown signal received, draining in-flight requests")
	case srvErr := <-errCh:
		if srvErr != nil {
			logger.Error("http server exited unexpectedly", slog.Any("error", srvErr))
			os.Exit(1)
		}
		return
	}

	// Graceful shutdown: wait up to ShutdownTimeout for active requests to finish.
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancelShutdown()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", slog.Any("error", err))
		os.Exit(1)
	}
	logger.Info("server stopped cleanly")
}
