package observability

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
)

func TestMetrics_IsolatedRegistriesAndExposition(t *testing.T) {
	// Creating multiple Metrics instances must never panic on duplicate collector registration.
	_ = NewMetrics()
	m := NewMetrics()

	m.ObserveHTTPRequest(http.MethodPost, "/v1/transactions/transfer", http.StatusCreated, 25*time.Millisecond)
	m.ObserveLedgerTransaction(domain.TxTypeTransfer, "committed")
	m.ObserveLedgerTransaction(domain.TxTypeTransfer, "replayed")
	m.ObserveIdempotencyCache("hit")
	m.ObserveIdempotencyCache("miss")
	m.IncRateLimitRejected()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	m.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}

	body := rec.Body.String()
	expectedSnippets := []string{
		`vaultpay_http_requests_total{method="POST",route="/v1/transactions/transfer",status="201"} 1`,
		`vaultpay_http_request_duration_seconds_count{method="POST",route="/v1/transactions/transfer"} 1`,
		`vaultpay_ledger_transactions_total{outcome="committed",type="TRANSFER"} 1`,
		`vaultpay_ledger_transactions_total{outcome="replayed",type="TRANSFER"} 1`,
		`vaultpay_idempotency_cache_total{result="hit"} 1`,
		`vaultpay_idempotency_cache_total{result="miss"} 1`,
		`vaultpay_rate_limit_rejected_total 1`,
		`go_goroutines`,
	}

	for _, snippet := range expectedSnippets {
		if !strings.Contains(body, snippet) {
			t.Errorf("metrics output missing expected line %q", snippet)
		}
	}
}
