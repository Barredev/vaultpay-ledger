package httptransport

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// HTTPMetrics abstracts HTTP telemetry collection and the /metrics exposition handler.
type HTTPMetrics interface {
	RateLimitObserver
	ObserveHTTPRequest(method, route string, status int, duration time.Duration)
	Handler() http.Handler
}

// MetricsMiddleware records Prometheus HTTP request count and latency histograms
// using chi's parameterized route pattern (e.g. "/v1/accounts/{id}") instead of
// raw URL paths so UUID path parameters never cause label cardinality explosion.
func MetricsMiddleware(m HTTPMetrics) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if m == nil {
			return next
		}

		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)

			next.ServeHTTP(ww, r)

			status := ww.Status()
			if status == 0 {
				status = http.StatusOK
			}

			route := resolveRoutePattern(r, status)
			m.ObserveHTTPRequest(r.Method, route, status, time.Since(start))
		})
	}
}

func resolveRoutePattern(r *http.Request, status int) string {
	if rctx := chi.RouteContext(r.Context()); rctx != nil {
		if pattern := rctx.RoutePattern(); pattern != "" {
			// When a mounted subrouter (e.g. "/v1/*") fails to match any leaf handler,
			// chi leaves the wildcard mount pattern on a 404; collapse it to "unmatched".
			if status == http.StatusNotFound && len(pattern) >= 2 && pattern[len(pattern)-2:] == "/*" {
				return "unmatched"
			}
			return pattern
		}
	}
	if status == http.StatusTooManyRequests {
		return "/v1/*"
	}
	return "unmatched"
}
