package httptransport

import (
	"context"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// RateLimitDecision represents the outcome of evaluating a client's rate limit quota.
type RateLimitDecision struct {
	Allowed    bool
	Limit      int
	Remaining  int
	RetryAfter time.Duration
}

// RateLimiter is the consumer-side interface for evaluating per-client request quotas.
type RateLimiter interface {
	Allow(ctx context.Context, key string) (RateLimitDecision, error)
}

// RateLimitObserver records telemetry when requests are rejected by the rate limiter.
type RateLimitObserver interface {
	IncRateLimitRejected()
}

// RateLimit returns HTTP middleware that enforces per-client sliding-window rate limits.
// On downstream limiter errors (e.g., transient Redis outage), it fails open with a warning
// log so legitimate payment traffic is not halted while PostgreSQL remains healthy.
func RateLimit(limiter RateLimiter, observer RateLimitObserver, logger *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if limiter == nil {
			return next
		}

		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			clientKey := extractRateLimitKey(r)
			decision, err := limiter.Allow(r.Context(), clientKey)
			if err != nil {
				if logger != nil {
					logger.Warn("rate limiter error, failing open",
						slog.String("client_key", clientKey),
						slog.Any("error", err),
					)
				}
				next.ServeHTTP(w, r)
				return
			}

			if decision.Limit > 0 {
				w.Header().Set("X-RateLimit-Limit", strconv.Itoa(decision.Limit))
				w.Header().Set("X-RateLimit-Remaining", strconv.Itoa(decision.Remaining))
			}

			if !decision.Allowed {
				retrySeconds := int(math.Ceil(decision.RetryAfter.Seconds()))
				if retrySeconds < 1 {
					retrySeconds = 1
				}
				w.Header().Set("Retry-After", strconv.Itoa(retrySeconds))
				if observer != nil {
					observer.IncRateLimitRejected()
				}
				WriteError(w, r, http.StatusTooManyRequests, "RATE_LIMIT_EXCEEDED", "rate limit exceeded; retry later")
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

func extractRateLimitKey(r *http.Request) string {
	if apiKey := strings.TrimSpace(r.Header.Get("X-API-Key")); apiKey != "" {
		return "apikey:" + apiKey
	}

	remote := strings.TrimSpace(r.RemoteAddr)
	if host, _, err := net.SplitHostPort(remote); err == nil && host != "" {
		return "ip:" + host
	}
	if remote == "" {
		return "ip:unknown"
	}
	return "ip:" + remote
}
