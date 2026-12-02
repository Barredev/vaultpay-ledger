package httptransport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
	"github.com/Barredev/vaultpay-ledger/internal/observability"
	"github.com/Barredev/vaultpay-ledger/internal/service"
	"github.com/google/uuid"
)

type rateLimiterFunc func(ctx context.Context, key string) (RateLimitDecision, error)

func (f rateLimiterFunc) Allow(ctx context.Context, key string) (RateLimitDecision, error) {
	return f(ctx, key)
}

func TestRateLimitMiddleware(t *testing.T) {
	logger := discardLogger()
	health := NewHealthHandler(nil, nil, time.Second)

	t.Run("sets rate limit headers and allows request within quota", func(t *testing.T) {
		var capturedKey string
		limiter := rateLimiterFunc(func(_ context.Context, key string) (RateLimitDecision, error) {
			capturedKey = key
			return RateLimitDecision{Allowed: true, Limit: 100, Remaining: 99}, nil
		})
		svc := &stubLedgerService{
			createFn: func(context.Context, service.CreateAccountInput) (domain.Account, error) {
				return domain.Account{ID: uuid.New(), OwnerName: "Alice", Currency: "IDR"}, nil
			},
		}
		router := NewRouter(logger, health, NewLedgerHandler(svc, logger), WithRateLimiter(limiter))

		req := httptest.NewRequest(http.MethodPost, "/v1/accounts", bytes.NewBufferString(`{"owner_name":"Alice"}`))
		req.RemoteAddr = "203.0.113.10:54321"
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want 201", rec.Code)
		}
		if capturedKey != "ip:203.0.113.10" {
			t.Errorf("rate limit key = %q, want %q", capturedKey, "ip:203.0.113.10")
		}
		if got := rec.Header().Get("X-RateLimit-Limit"); got != "100" {
			t.Errorf("X-RateLimit-Limit = %q, want %q", got, "100")
		}
		if got := rec.Header().Get("X-RateLimit-Remaining"); got != "99" {
			t.Errorf("X-RateLimit-Remaining = %q, want %q", got, "99")
		}
	})

	t.Run("prefers X-API-Key header for rate limit bucket isolation", func(t *testing.T) {
		var capturedKey string
		limiter := rateLimiterFunc(func(_ context.Context, key string) (RateLimitDecision, error) {
			capturedKey = key
			return RateLimitDecision{Allowed: true, Limit: 50, Remaining: 49}, nil
		})
		svc := &stubLedgerService{
			getFn: func(context.Context, uuid.UUID) (domain.Account, error) {
				return domain.Account{ID: uuid.New()}, nil
			},
		}
		router := NewRouter(logger, health, NewLedgerHandler(svc, logger), WithRateLimiter(limiter))

		req := httptest.NewRequest(http.MethodGet, "/v1/accounts/"+uuid.NewString(), nil)
		req.Header.Set("X-API-Key", "partner-grab-01")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if capturedKey != "apikey:partner-grab-01" {
			t.Errorf("rate limit key = %q, want %q", capturedKey, "apikey:partner-grab-01")
		}
	})

	t.Run("returns 429 with Retry-After and does not invoke handler when exceeded", func(t *testing.T) {
		handlerCalled := false
		limiter := rateLimiterFunc(func(context.Context, string) (RateLimitDecision, error) {
			return RateLimitDecision{
				Allowed:    false,
				Limit:      10,
				Remaining:  0,
				RetryAfter: 1200 * time.Millisecond,
			}, nil
		})
		svc := &stubLedgerService{
			getFn: func(context.Context, uuid.UUID) (domain.Account, error) {
				handlerCalled = true
				return domain.Account{}, nil
			},
		}
		metrics := observability.NewMetrics()
		router := NewRouter(logger, health, NewLedgerHandler(svc, logger),
			WithMetrics(metrics),
			WithRateLimiter(limiter),
		)

		req := httptest.NewRequest(http.MethodGet, "/v1/accounts/"+uuid.NewString(), nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("status = %d, want 429", rec.Code)
		}
		if handlerCalled {
			t.Fatalf("downstream handler should not have been called when rate limited")
		}
		if got := rec.Header().Get("X-RateLimit-Limit"); got != "10" {
			t.Errorf("X-RateLimit-Limit = %q, want 10", got)
		}
		if got := rec.Header().Get("X-RateLimit-Remaining"); got != "0" {
			t.Errorf("X-RateLimit-Remaining = %q, want 0", got)
		}
		if got := rec.Header().Get("Retry-After"); got != "2" {
			t.Errorf("Retry-After = %q, want 2", got)
		}

		var errResp ErrorResponse
		if err := json.NewDecoder(rec.Body).Decode(&errResp); err != nil {
			t.Fatalf("decode error response: %v", err)
		}
		if errResp.Error.Code != "RATE_LIMIT_EXCEEDED" {
			t.Errorf("error.code = %q, want RATE_LIMIT_EXCEEDED", errResp.Error.Code)
		}
	})

	t.Run("fails open when limiter backend returns error", func(t *testing.T) {
		limiter := rateLimiterFunc(func(context.Context, string) (RateLimitDecision, error) {
			return RateLimitDecision{}, errors.New("redis timeout")
		})
		svc := &stubLedgerService{
			getFn: func(context.Context, uuid.UUID) (domain.Account, error) {
				return domain.Account{ID: uuid.New(), OwnerName: "Resilient"}, nil
			},
		}
		router := NewRouter(logger, health, NewLedgerHandler(svc, logger), WithRateLimiter(limiter))

		req := httptest.NewRequest(http.MethodGet, "/v1/accounts/"+uuid.NewString(), nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (fail-open)", rec.Code)
		}
	})

	t.Run("exempts /health, /ready, and /metrics from rate limiting", func(t *testing.T) {
		alwaysBlock := rateLimiterFunc(func(context.Context, string) (RateLimitDecision, error) {
			return RateLimitDecision{Allowed: false, Limit: 1, Remaining: 0, RetryAfter: time.Second}, nil
		})
		metrics := observability.NewMetrics()
		okPinger := pingFunc(func(context.Context) error { return nil })
		readyHealth := NewHealthHandler(okPinger, okPinger, time.Second)
		router := NewRouter(logger, readyHealth, NewLedgerHandler(&stubLedgerService{}, logger),
			WithMetrics(metrics),
			WithRateLimiter(alwaysBlock),
		)

		for _, path := range []string{"/health", "/ready", "/metrics"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("GET %s status = %d, want 200 (must bypass rate limiter)", path, rec.Code)
			}
		}
	})
}
