package httptransport

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
	"github.com/Barredev/vaultpay-ledger/internal/service"
	"github.com/google/uuid"
)

type stubLedgerService struct {
	createFn   func(ctx context.Context, in service.CreateAccountInput) (domain.Account, error)
	getFn      func(ctx context.Context, id uuid.UUID) (domain.Account, error)
	topUpFn    func(ctx context.Context, in service.TopUpInput) (domain.TransactionResult, error)
	transferFn func(ctx context.Context, in service.TransferInput) (domain.TransactionResult, error)
}

func (s *stubLedgerService) CreateAccount(ctx context.Context, in service.CreateAccountInput) (domain.Account, error) {
	return s.createFn(ctx, in)
}

func (s *stubLedgerService) GetAccount(ctx context.Context, id uuid.UUID) (domain.Account, error) {
	return s.getFn(ctx, id)
}

func (s *stubLedgerService) TopUp(ctx context.Context, in service.TopUpInput) (domain.TransactionResult, error) {
	return s.topUpFn(ctx, in)
}

func (s *stubLedgerService) Transfer(ctx context.Context, in service.TransferInput) (domain.TransactionResult, error) {
	return s.transferFn(ctx, in)
}

func TestLedgerHandler_StatusMapping(t *testing.T) {
	logger := discardLogger()
	health := NewHealthHandler(nil, nil, time.Second)

	t.Run("rejects unknown JSON field with 400", func(t *testing.T) {
		router := NewRouter(logger, health, NewLedgerHandler(&stubLedgerService{}, logger))
		req := httptest.NewRequest(http.MethodPost, "/v1/accounts", bytes.NewBufferString(`{"owner_name":"Alice","extra":123}`))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
		}
	})

	t.Run("missing Idempotency-Key returns 400", func(t *testing.T) {
		router := NewRouter(logger, health, NewLedgerHandler(&stubLedgerService{}, logger))
		req := httptest.NewRequest(http.MethodPost, "/v1/transactions/topup", bytes.NewBufferString(`{"account_id":"`+uuid.NewString()+`","amount":1000}`))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
		}
	})

	t.Run("account not found maps to 404", func(t *testing.T) {
		svc := &stubLedgerService{
			getFn: func(context.Context, uuid.UUID) (domain.Account, error) {
				return domain.Account{}, domain.ErrAccountNotFound
			},
		}
		router := NewRouter(logger, health, NewLedgerHandler(svc, logger))
		req := httptest.NewRequest(http.MethodGet, "/v1/accounts/"+uuid.NewString(), nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
		}
	})

	t.Run("insufficient funds maps to 422", func(t *testing.T) {
		svc := &stubLedgerService{
			transferFn: func(context.Context, service.TransferInput) (domain.TransactionResult, error) {
				return domain.TransactionResult{}, domain.ErrInsufficientFunds
			},
		}
		router := NewRouter(logger, health, NewLedgerHandler(svc, logger))
		body := `{"from_account_id":"` + uuid.NewString() + `","to_account_id":"` + uuid.NewString() + `","amount":50000}`
		req := httptest.NewRequest(http.MethodPost, "/v1/transactions/transfer", bytes.NewBufferString(body))
		req.Header.Set("Idempotency-Key", "tx-insuff-1")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusUnprocessableEntity)
		}
	})

	t.Run("duplicate idempotency key maps to 409", func(t *testing.T) {
		svc := &stubLedgerService{
			topUpFn: func(context.Context, service.TopUpInput) (domain.TransactionResult, error) {
				return domain.TransactionResult{}, domain.ErrDuplicateIdempotencyKey
			},
		}
		router := NewRouter(logger, health, NewLedgerHandler(svc, logger))
		body := `{"account_id":"` + uuid.NewString() + `","amount":50000}`
		req := httptest.NewRequest(http.MethodPost, "/v1/transactions/topup", bytes.NewBufferString(body))
		req.Header.Set("Idempotency-Key", "tx-dup-1")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusConflict)
		}
	})
}
