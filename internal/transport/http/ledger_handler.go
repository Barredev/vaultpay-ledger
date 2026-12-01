package httptransport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
	"github.com/Barredev/vaultpay-ledger/internal/service"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

const maxRequestBodyBytes int64 = 1 << 20 // 1 MiB

// LedgerService abstracts the business operations exposed over HTTP.
type LedgerService interface {
	CreateAccount(ctx context.Context, in service.CreateAccountInput) (domain.Account, error)
	GetAccount(ctx context.Context, id uuid.UUID) (domain.Account, error)
	TopUp(ctx context.Context, in service.TopUpInput) (domain.TransactionResult, bool, error)
	Transfer(ctx context.Context, in service.TransferInput) (domain.TransactionResult, bool, error)
	Refund(ctx context.Context, in service.RefundInput) (domain.TransactionResult, bool, error)
	ListAccountLedger(ctx context.Context, accountID uuid.UUID, cursorToken string, limit int) (domain.LedgerPage, error)
}

// LedgerHandler serves account and transaction endpoints under /v1.
type LedgerHandler struct {
	svc    LedgerService
	logger *slog.Logger
}

// NewLedgerHandler creates a new LedgerHandler.
func NewLedgerHandler(svc LedgerService, logger *slog.Logger) *LedgerHandler {
	return &LedgerHandler{
		svc:    svc,
		logger: logger,
	}
}

type createAccountRequest struct {
	OwnerName string `json:"owner_name"`
	Currency  string `json:"currency"`
}

type topUpRequest struct {
	AccountID string         `json:"account_id"`
	Amount    int64          `json:"amount"`
	Currency  string         `json:"currency"`
	Metadata  map[string]any `json:"metadata"`
}

type transferRequest struct {
	FromAccountID string         `json:"from_account_id"`
	ToAccountID   string         `json:"to_account_id"`
	Amount        int64          `json:"amount"`
	Currency      string         `json:"currency"`
	Metadata      map[string]any `json:"metadata"`
}

type refundRequest struct {
	OriginalTransactionID string `json:"original_transaction_id"`
	Reason                string `json:"reason"`
}

// CreateAccount handles POST /v1/accounts.
func (h *LedgerHandler) CreateAccount(w http.ResponseWriter, r *http.Request) {
	var req createAccountRequest
	if err := decodeStrictJSON(w, r, &req); err != nil {
		WriteError(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	acc, err := h.svc.CreateAccount(r.Context(), service.CreateAccountInput{
		OwnerName: req.OwnerName,
		Currency:  req.Currency,
	})
	if err != nil {
		h.handleDomainError(w, r, err)
		return
	}

	WriteJSON(w, http.StatusCreated, acc)
}

// GetAccount handles GET /v1/accounts/{id}.
func (h *LedgerHandler) GetAccount(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		h.handleDomainError(w, r, domain.ErrInvalidUUID)
		return
	}

	acc, err := h.svc.GetAccount(r.Context(), id)
	if err != nil {
		h.handleDomainError(w, r, err)
		return
	}

	WriteJSON(w, http.StatusOK, acc)
}

// ListAccountLedger handles GET /v1/accounts/{id}/ledger?cursor=...&limit=20.
func (h *LedgerHandler) ListAccountLedger(w http.ResponseWriter, r *http.Request) {
	accountID, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		h.handleDomainError(w, r, domain.ErrInvalidUUID)
		return
	}

	limit := 0
	if rawLimit := r.URL.Query().Get("limit"); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil {
			h.handleDomainError(w, r, domain.ErrInvalidLimit)
			return
		}
		limit = parsed
	}

	page, err := h.svc.ListAccountLedger(r.Context(), accountID, r.URL.Query().Get("cursor"), limit)
	if err != nil {
		h.handleDomainError(w, r, err)
		return
	}

	WriteJSON(w, http.StatusOK, page)
}

// TopUp handles POST /v1/transactions/topup.
func (h *LedgerHandler) TopUp(w http.ResponseWriter, r *http.Request) {
	idempotencyKey := r.Header.Get("Idempotency-Key")
	if idempotencyKey == "" {
		h.handleDomainError(w, r, domain.ErrMissingIdempotencyKey)
		return
	}

	var req topUpRequest
	if err := decodeStrictJSON(w, r, &req); err != nil {
		WriteError(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	accountID, err := uuid.Parse(req.AccountID)
	if err != nil {
		h.handleDomainError(w, r, domain.ErrInvalidUUID)
		return
	}

	res, replayed, err := h.svc.TopUp(r.Context(), service.TopUpInput{
		AccountID:      accountID,
		Amount:         req.Amount,
		Currency:       req.Currency,
		IdempotencyKey: idempotencyKey,
		Metadata:       req.Metadata,
	})
	if err != nil {
		h.handleDomainError(w, r, err)
		return
	}

	if replayed {
		w.Header().Set("Idempotency-Replayed", "true")
	}
	WriteJSON(w, http.StatusCreated, res)
}

// Transfer handles POST /v1/transactions/transfer.
func (h *LedgerHandler) Transfer(w http.ResponseWriter, r *http.Request) {
	idempotencyKey := r.Header.Get("Idempotency-Key")
	if idempotencyKey == "" {
		h.handleDomainError(w, r, domain.ErrMissingIdempotencyKey)
		return
	}

	var req transferRequest
	if err := decodeStrictJSON(w, r, &req); err != nil {
		WriteError(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	fromID, err := uuid.Parse(req.FromAccountID)
	if err != nil {
		h.handleDomainError(w, r, domain.ErrInvalidUUID)
		return
	}
	toID, err := uuid.Parse(req.ToAccountID)
	if err != nil {
		h.handleDomainError(w, r, domain.ErrInvalidUUID)
		return
	}

	res, replayed, err := h.svc.Transfer(r.Context(), service.TransferInput{
		FromAccountID:  fromID,
		ToAccountID:    toID,
		Amount:         req.Amount,
		Currency:       req.Currency,
		IdempotencyKey: idempotencyKey,
		Metadata:       req.Metadata,
	})
	if err != nil {
		h.handleDomainError(w, r, err)
		return
	}

	if replayed {
		w.Header().Set("Idempotency-Replayed", "true")
	}
	WriteJSON(w, http.StatusCreated, res)
}

// Refund handles POST /v1/transactions/refund.
func (h *LedgerHandler) Refund(w http.ResponseWriter, r *http.Request) {
	idempotencyKey := r.Header.Get("Idempotency-Key")
	if idempotencyKey == "" {
		h.handleDomainError(w, r, domain.ErrMissingIdempotencyKey)
		return
	}

	var req refundRequest
	if err := decodeStrictJSON(w, r, &req); err != nil {
		WriteError(w, r, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	origTxID, err := uuid.Parse(req.OriginalTransactionID)
	if err != nil {
		h.handleDomainError(w, r, domain.ErrInvalidUUID)
		return
	}

	res, replayed, err := h.svc.Refund(r.Context(), service.RefundInput{
		OriginalTransactionID: origTxID,
		Reason:                req.Reason,
		IdempotencyKey:        idempotencyKey,
	})
	if err != nil {
		h.handleDomainError(w, r, err)
		return
	}

	if replayed {
		w.Header().Set("Idempotency-Replayed", "true")
	}
	WriteJSON(w, http.StatusCreated, res)
}

func (h *LedgerHandler) handleDomainError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidOwnerName),
		errors.Is(err, domain.ErrInvalidAmount),
		errors.Is(err, domain.ErrInvalidCurrency),
		errors.Is(err, domain.ErrCurrencyMismatch),
		errors.Is(err, domain.ErrSameAccountTransfer),
		errors.Is(err, domain.ErrMissingIdempotencyKey),
		errors.Is(err, domain.ErrInvalidCursor),
		errors.Is(err, domain.ErrInvalidLimit),
		errors.Is(err, domain.ErrInvalidUUID):
		WriteError(w, r, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())

	case errors.Is(err, domain.ErrAccountNotFound):
		WriteError(w, r, http.StatusNotFound, "ACCOUNT_NOT_FOUND", err.Error())

	case errors.Is(err, domain.ErrTransactionNotFound):
		WriteError(w, r, http.StatusNotFound, "TRANSACTION_NOT_FOUND", err.Error())

	case errors.Is(err, domain.ErrInsufficientFunds):
		WriteError(w, r, http.StatusUnprocessableEntity, "INSUFFICIENT_FUNDS", err.Error())

	case errors.Is(err, domain.ErrAccountFrozen):
		WriteError(w, r, http.StatusUnprocessableEntity, "ACCOUNT_FROZEN", err.Error())

	case errors.Is(err, domain.ErrTransactionNotRefundable):
		WriteError(w, r, http.StatusUnprocessableEntity, "TRANSACTION_NOT_REFUNDABLE", err.Error())

	case errors.Is(err, domain.ErrIdempotencyKeyConflict):
		WriteError(w, r, http.StatusConflict, "IDEMPOTENCY_KEY_CONFLICT", err.Error())

	case errors.Is(err, domain.ErrIdempotencyInProgress):
		WriteError(w, r, http.StatusConflict, "IDEMPOTENCY_IN_PROGRESS", err.Error())

	case errors.Is(err, domain.ErrAlreadyRefunded):
		WriteError(w, r, http.StatusConflict, "ALREADY_REFUNDED", err.Error())

	case errors.Is(err, domain.ErrDuplicateIdempotencyKey):
		WriteError(w, r, http.StatusConflict, "DUPLICATE_IDEMPOTENCY_KEY", err.Error())

	default:
		if h.logger != nil {
			h.logger.Error("unhandled internal error", slog.Any("error", err))
		}
		WriteError(w, r, http.StatusInternalServerError, "INTERNAL_ERROR", "an unexpected error occurred")
	}
}

func decodeStrictJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		return errors.New("malformed JSON body or unknown fields")
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}
