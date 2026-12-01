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
	topUpFn    func(ctx context.Context, in service.TopUpInput) (domain.TransactionResult, bool, error)
	transferFn func(ctx context.Context, in service.TransferInput) (domain.TransactionResult, bool, error)
	refundFn   func(ctx context.Context, in service.RefundInput) (domain.TransactionResult, bool, error)
	listFn     func(ctx context.Context, accountID uuid.UUID, cursorToken string, limit int) (domain.LedgerPage, error)
}

func (s *stubLedgerService) CreateAccount(ctx context.Context, in service.CreateAccountInput) (domain.Account, error) {
	return s.createFn(ctx, in)
}

func (s *stubLedgerService) GetAccount(ctx context.Context, id uuid.UUID) (domain.Account, error) {
	return s.getFn(ctx, id)
}

func (s *stubLedgerService) TopUp(ctx context.Context, in service.TopUpInput) (domain.TransactionResult, bool, error) {
	return s.topUpFn(ctx, in)
}

func (s *stubLedgerService) Transfer(ctx context.Context, in service.TransferInput) (domain.TransactionResult, bool, error) {
	return s.transferFn(ctx, in)
}

func (s *stubLedgerService) Refund(ctx context.Context, in service.RefundInput) (domain.TransactionResult, bool, error) {
	return s.refundFn(ctx, in)
}

func (s *stubLedgerService) ListAccountLedger(ctx context.Context, accountID uuid.UUID, cursorToken string, limit int) (domain.LedgerPage, error) {
	return s.listFn(ctx, accountID, cursorToken, limit)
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
			transferFn: func(context.Context, service.TransferInput) (domain.TransactionResult, bool, error) {
				return domain.TransactionResult{}, false, domain.ErrInsufficientFunds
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

	t.Run("replayed topup sets Idempotency-Replayed header", func(t *testing.T) {
		svc := &stubLedgerService{
			topUpFn: func(context.Context, service.TopUpInput) (domain.TransactionResult, bool, error) {
				return domain.TransactionResult{
					Transaction: domain.LedgerTransaction{ID: uuid.New(), Amount: 50_000},
				}, true, nil
			},
		}
		router := NewRouter(logger, health, NewLedgerHandler(svc, logger))
		body := `{"account_id":"` + uuid.NewString() + `","amount":50000}`
		req := httptest.NewRequest(http.MethodPost, "/v1/transactions/topup", bytes.NewBufferString(body))
		req.Header.Set("Idempotency-Key", "tx-replay-1")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusCreated {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusCreated)
		}
		if rec.Header().Get("Idempotency-Replayed") != "true" {
			t.Fatalf("expected Idempotency-Replayed=true header, got %q", rec.Header().Get("Idempotency-Replayed"))
		}
	})

	t.Run("idempotency payload conflict maps to 409", func(t *testing.T) {
		svc := &stubLedgerService{
			topUpFn: func(context.Context, service.TopUpInput) (domain.TransactionResult, bool, error) {
				return domain.TransactionResult{}, false, domain.ErrIdempotencyKeyConflict
			},
		}
		router := NewRouter(logger, health, NewLedgerHandler(svc, logger))
		body := `{"account_id":"` + uuid.NewString() + `","amount":50000}`
		req := httptest.NewRequest(http.MethodPost, "/v1/transactions/topup", bytes.NewBufferString(body))
		req.Header.Set("Idempotency-Key", "tx-conflict-1")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusConflict)
		}
	})

	t.Run("already refunded maps to 409", func(t *testing.T) {
		svc := &stubLedgerService{
			refundFn: func(context.Context, service.RefundInput) (domain.TransactionResult, bool, error) {
				return domain.TransactionResult{}, false, domain.ErrAlreadyRefunded
			},
		}
		router := NewRouter(logger, health, NewLedgerHandler(svc, logger))
		body := `{"original_transaction_id":"` + uuid.NewString() + `","reason":"duplicate"}`
		req := httptest.NewRequest(http.MethodPost, "/v1/transactions/refund", bytes.NewBufferString(body))
		req.Header.Set("Idempotency-Key", "tx-refund-dup-1")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusConflict)
		}
	})

	t.Run("invalid ledger pagination limit maps to 400", func(t *testing.T) {
		router := NewRouter(logger, health, NewLedgerHandler(&stubLedgerService{}, logger))
		req := httptest.NewRequest(http.MethodGet, "/v1/accounts/"+uuid.NewString()+"/ledger?limit=abc", nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadRequest)
		}
	})
}
