package httptransport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// pingFunc adapts a plain function to the Pinger interface (a classic Go testing idiom).
type pingFunc func(ctx context.Context) error

func (f pingFunc) Ping(ctx context.Context) error {
	return f(ctx)
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

func TestLivenessEndpoint(t *testing.T) {
	health := NewHealthHandler(nil, nil, time.Second)
	router := NewRouter(discardLogger(), health, nil)

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()

	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}

	var body map[string]string
	if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if body["status"] != "ok" || body["service"] != "vaultpay-ledger" {
		t.Errorf("unexpected response body: %+v", body)
	}
}

func TestReadinessEndpoint(t *testing.T) {
	okPinger := pingFunc(func(context.Context) error { return nil })
	failPinger := pingFunc(func(context.Context) error { return errors.New("connection refused") })

	tests := []struct {
		name           string
		postgres       Pinger
		redis          Pinger
		wantStatusCode int
		wantStatus     string
		wantPostgres   string
		wantRedis      string
	}{
		{
			name:           "all dependencies healthy",
			postgres:       okPinger,
			redis:          okPinger,
			wantStatusCode: http.StatusOK,
			wantStatus:     "ready",
			wantPostgres:   "ok",
			wantRedis:      "ok",
		},
		{
			name:           "postgres down",
			postgres:       failPinger,
			redis:          okPinger,
			wantStatusCode: http.StatusServiceUnavailable,
			wantStatus:     "degraded",
			wantPostgres:   "down",
			wantRedis:      "ok",
		},
		{
			name:           "redis down",
			postgres:       okPinger,
			redis:          failPinger,
			wantStatusCode: http.StatusServiceUnavailable,
			wantStatus:     "degraded",
			wantPostgres:   "ok",
			wantRedis:      "down",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			health := NewHealthHandler(tc.postgres, tc.redis, time.Second)
			router := NewRouter(discardLogger(), health, nil)

			req := httptest.NewRequest(http.MethodGet, "/ready", nil)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatusCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatusCode)
			}

			var body struct {
				Status string            `json:"status"`
				Checks map[string]string `json:"checks"`
			}
			if err := json.NewDecoder(rec.Body).Decode(&body); err != nil {
				t.Fatalf("decode response: %v", err)
			}

			if body.Status != tc.wantStatus {
				t.Errorf("status = %q, want %q", body.Status, tc.wantStatus)
			}
			if body.Checks["postgres"] != tc.wantPostgres {
				t.Errorf("checks.postgres = %q, want %q", body.Checks["postgres"], tc.wantPostgres)
			}
			if body.Checks["redis"] != tc.wantRedis {
				t.Errorf("checks.redis = %q, want %q", body.Checks["redis"], tc.wantRedis)
			}
		})
	}
}
