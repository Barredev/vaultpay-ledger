package httptransport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
	"github.com/Barredev/vaultpay-ledger/internal/observability"
	"github.com/google/uuid"
)

func TestMetricsMiddleware_RouteCardinalityAndExposition(t *testing.T) {
	logger := discardLogger()
	metrics := observability.NewMetrics()
	health := NewHealthHandler(nil, nil, time.Second)

	accID := uuid.New()
	svc := &stubLedgerService{
		getFn: func(_ context.Context, id uuid.UUID) (domain.Account, error) {
			return domain.Account{ID: id, OwnerName: "Akbar", Currency: "IDR"}, nil
		},
	}

	alwaysBlock := rateLimiterFunc(func(context.Context, string) (RateLimitDecision, error) {
		return RateLimitDecision{Allowed: false, Limit: 5, Remaining: 0, RetryAfter: time.Second}, nil
	})

	// Router 1: verify matched route pattern & unmatched 404 normalization.
	router := NewRouter(logger, health, NewLedgerHandler(svc, logger), WithMetrics(metrics))

	// Hit parameterized account route with concrete UUID.
	rec1 := httptest.NewRecorder()
	router.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/v1/accounts/"+accID.String(), nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("GET /v1/accounts/{id} status = %d, want 200", rec1.Code)
	}

	// Hit an arbitrary non-existent path -> must collapse to route="unmatched".
	rec404 := httptest.NewRecorder()
	router.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/v1/random-probe-path-xyz", nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("GET unknown path status = %d, want 404", rec404.Code)
	}

	// Router 2 sharing same metrics instance: verify 429 rejection increments rate_limit_rejected_total.
	limitedRouter := NewRouter(logger, health, NewLedgerHandler(svc, logger),
		WithMetrics(metrics),
		WithRateLimiter(alwaysBlock),
	)
	rec429 := httptest.NewRecorder()
	limitedRouter.ServeHTTP(rec429, httptest.NewRequest(http.MethodGet, "/v1/accounts/"+accID.String(), nil))
	if rec429.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited request status = %d, want 429", rec429.Code)
	}

	// Scrape GET /metrics and verify labels.
	scrapeRec := httptest.NewRecorder()
	router.ServeHTTP(scrapeRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if scrapeRec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", scrapeRec.Code)
	}

	body := scrapeRec.Body.String()
	if strings.Contains(body, accID.String()) {
		t.Fatalf("metrics output leaked raw UUID %s into labels (high-cardinality bug!)", accID.String())
	}
	if strings.Contains(body, "random-probe-path-xyz") {
		t.Fatalf("metrics output leaked raw 404 path into labels (high-cardinality bug!)")
	}

	expected := []string{
		`vaultpay_http_requests_total{method="GET",route="/v1/accounts/{id}",status="200"} 1`,
		`vaultpay_http_requests_total{method="GET",route="unmatched",status="404"} 1`,
		`vaultpay_http_requests_total{method="GET",route="/v1/*",status="429"} 1`,
		`vaultpay_http_request_duration_seconds_count{method="GET",route="/v1/accounts/{id}"} 1`,
		`vaultpay_rate_limit_rejected_total 1`,
	}
	for _, want := range expected {
		if !strings.Contains(body, want) {
			t.Errorf("GET /metrics missing %q\nfull output:\n%s", want, body)
		}
	}
}
