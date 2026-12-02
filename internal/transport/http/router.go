package httptransport

import (
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

type routerOptions struct {
	rateLimiter RateLimiter
	metrics     HTTPMetrics
}

// RouterOption configures optional cross-cutting capabilities on the HTTP router
// using Go's functional options pattern.
type RouterOption func(*routerOptions)

// WithRateLimiter enables per-client sliding-window rate limiting on /v1 API endpoints.
// Operational endpoints (/health, /ready, /metrics) are intentionally exempted.
func WithRateLimiter(limiter RateLimiter) RouterOption {
	return func(o *routerOptions) {
		o.rateLimiter = limiter
	}
}

// WithMetrics enables HTTP request instrumentation and mounts the Prometheus GET /metrics endpoint.
func WithMetrics(m HTTPMetrics) RouterOption {
	return func(o *routerOptions) {
		o.metrics = m
	}
}

// NewRouter builds the root HTTP handler with core operational middlewares and routes.
func NewRouter(logger *slog.Logger, health *HealthHandler, ledger *LedgerHandler, opts ...RouterOption) http.Handler {
	var cfg routerOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(RequestLogger(logger))
	if cfg.metrics != nil {
		r.Use(MetricsMiddleware(cfg.metrics))
	}
	r.Use(middleware.Recoverer)

	r.Get("/health", health.Liveness)
	r.Get("/ready", health.Readiness)
	if cfg.metrics != nil {
		r.Handle("/metrics", cfg.metrics.Handler())
	}

	if ledger != nil {
		r.Route("/v1", func(r chi.Router) {
			if cfg.rateLimiter != nil {
				r.Use(RateLimit(cfg.rateLimiter, cfg.metrics, logger))
			}
			r.Post("/accounts", ledger.CreateAccount)
			r.Get("/accounts/{id}", ledger.GetAccount)
			r.Get("/accounts/{id}/ledger", ledger.ListAccountLedger)

			r.Post("/transactions/topup", ledger.TopUp)
			r.Post("/transactions/transfer", ledger.Transfer)
			r.Post("/transactions/refund", ledger.Refund)
		})
	}

	return r
}
