package httptransport

import (
	"context"
	"net/http"
	"time"
)

// Pinger abstracts any downstream dependency (PostgreSQL, Redis) that can be health-checked.
// Defining this small interface on the consumer side makes /ready trivial to unit-test.
type Pinger interface {
	Ping(ctx context.Context) error
}

// HealthHandler serves Kubernetes-style liveness (/health) and readiness (/ready) probes.
type HealthHandler struct {
	postgres Pinger
	redis    Pinger
	timeout  time.Duration
}

// NewHealthHandler constructs a HealthHandler with a per-check timeout.
func NewHealthHandler(postgres, redis Pinger, timeout time.Duration) *HealthHandler {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return &HealthHandler{
		postgres: postgres,
		redis:    redis,
		timeout:  timeout,
	}
}

// Liveness handles GET /health. It verifies that the Go process and HTTP loop are alive.
func (h *HealthHandler) Liveness(w http.ResponseWriter, _ *http.Request) {
	WriteJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"service": "vaultpay-ledger",
	})
}

// Readiness handles GET /ready. It pings PostgreSQL and Redis within a bounded timeout
// so load balancers or orchestrators stop routing traffic when dependencies are down.
func (h *HealthHandler) Readiness(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	checks := map[string]string{
		"postgres": "ok",
		"redis":    "ok",
	}
	healthy := true

	if h.postgres == nil {
		checks["postgres"] = "unconfigured"
		healthy = false
	} else if err := h.postgres.Ping(ctx); err != nil {
		checks["postgres"] = "down"
		healthy = false
	}

	if h.redis == nil {
		checks["redis"] = "unconfigured"
		healthy = false
	} else if err := h.redis.Ping(ctx); err != nil {
		checks["redis"] = "down"
		healthy = false
	}

	if !healthy {
		WriteJSON(w, http.StatusServiceUnavailable, map[string]any{
			"status": "degraded",
			"checks": checks,
		})
		return
	}

	WriteJSON(w, http.StatusOK, map[string]any{
		"status": "ready",
		"checks": checks,
	})
}
