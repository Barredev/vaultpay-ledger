package observability

import (
	"net/http"
	"strconv"
	"time"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics holds an isolated Prometheus registry and all VaultPay application metrics.
// Using a dedicated registry (instead of prometheus.DefaultRegisterer) avoids global
// state collisions in parallel tests and keeps metric registration explicit.
type Metrics struct {
	registry                *prometheus.Registry
	httpRequestsTotal       *prometheus.CounterVec
	httpRequestDuration     *prometheus.HistogramVec
	ledgerTransactionsTotal *prometheus.CounterVec
	idempotencyCacheTotal   *prometheus.CounterVec
	rateLimitRejectedTotal  prometheus.Counter
}

// NewMetrics constructs and registers all VaultPay Prometheus metrics plus Go/process collectors.
func NewMetrics() *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	m := &Metrics{
		registry: reg,
		httpRequestsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "vaultpay",
				Name:      "http_requests_total",
				Help:      "Total number of HTTP requests handled by method, route pattern, and status code.",
			},
			[]string{"method", "route", "status"},
		),
		httpRequestDuration: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Namespace: "vaultpay",
				Name:      "http_request_duration_seconds",
				Help:      "HTTP request latency distribution in seconds by method and route pattern.",
				Buckets:   []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0},
			},
			[]string{"method", "route"},
		),
		ledgerTransactionsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "vaultpay",
				Name:      "ledger_transactions_total",
				Help:      "Total financial ledger transaction attempts by type and outcome (committed, replayed, failed).",
			},
			[]string{"type", "outcome"},
		),
		idempotencyCacheTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "vaultpay",
				Name:      "idempotency_cache_total",
				Help:      "Redis idempotency fast-path cache lookups by result (hit, miss, error).",
			},
			[]string{"result"},
		),
		rateLimitRejectedTotal: prometheus.NewCounter(
			prometheus.CounterOpts{
				Namespace: "vaultpay",
				Name:      "rate_limit_rejected_total",
				Help:      "Total number of HTTP requests rejected with 429 Too Many Requests by the sliding-window rate limiter.",
			},
		),
	}

	reg.MustRegister(
		m.httpRequestsTotal,
		m.httpRequestDuration,
		m.ledgerTransactionsTotal,
		m.idempotencyCacheTotal,
		m.rateLimitRejectedTotal,
	)

	return m
}

// Handler returns the Prometheus HTTP scrape handler bound to this Metrics registry.
func (m *Metrics) Handler() http.Handler {
	if m == nil {
		return http.NotFoundHandler()
	}
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// ObserveHTTPRequest records request count and duration using bounded low-cardinality labels.
func (m *Metrics) ObserveHTTPRequest(method, route string, status int, duration time.Duration) {
	if m == nil {
		return
	}
	m.httpRequestsTotal.WithLabelValues(method, route, strconv.Itoa(status)).Inc()
	m.httpRequestDuration.WithLabelValues(method, route).Observe(duration.Seconds())
}

// ObserveLedgerTransaction records a financial mutation outcome (committed, replayed, or failed).
func (m *Metrics) ObserveLedgerTransaction(txType domain.TxType, outcome string) {
	if m == nil {
		return
	}
	m.ledgerTransactionsTotal.WithLabelValues(string(txType), outcome).Inc()
}

// ObserveIdempotencyCache records Redis idempotency lookup outcomes (hit, miss, or error).
func (m *Metrics) ObserveIdempotencyCache(result string) {
	if m == nil {
		return
	}
	m.idempotencyCacheTotal.WithLabelValues(result).Inc()
}

// IncRateLimitRejected increments the counter for rate-limited (HTTP 429) requests.
func (m *Metrics) IncRateLimitRejected() {
	if m == nil {
		return
	}
	m.rateLimitRejectedTotal.Inc()
}
