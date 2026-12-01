package service

import (
	"context"
	"strings"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
	"github.com/Barredev/vaultpay-ledger/internal/repository/postgres"
	"github.com/google/uuid"
)

// LedgerRepository defines the persistence contract needed by LedgerService.
type LedgerRepository interface {
	CreateAccount(ctx context.Context, ownerName, currency string) (domain.Account, error)
	GetAccountByID(ctx context.Context, id uuid.UUID) (domain.Account, error)
	TopUp(ctx context.Context, params postgres.TopUpParams) (domain.TransactionResult, error)
	Transfer(ctx context.Context, params postgres.TransferParams) (domain.TransactionResult, error)
}

// CreateAccountInput holds parameters for opening a new user wallet.
type CreateAccountInput struct {
	OwnerName string
	Currency  string
}

// TopUpInput holds parameters for topping up a wallet.
type TopUpInput struct {
	AccountID      uuid.UUID
	Amount         int64
	Currency       string
	IdempotencyKey string
	Metadata       map[string]any
}

// TransferInput holds parameters for a P2P wallet transfer.
type TransferInput struct {
	FromAccountID  uuid.UUID
	ToAccountID    uuid.UUID
	Amount         int64
	Currency       string
	IdempotencyKey string
	Metadata       map[string]any
}

// LedgerService enforces domain validation rules before delegating to the repository.
type LedgerService struct {
	repo LedgerRepository
}

// NewLedgerService creates a new LedgerService.
func NewLedgerService(repo LedgerRepository) *LedgerService {
	return &LedgerService{repo: repo}
}

func (s *LedgerService) CreateAccount(ctx context.Context, in CreateAccountInput) (domain.Account, error) {
	owner := strings.TrimSpace(in.OwnerName)
	if owner == "" {
		return domain.Account{}, domain.ErrInvalidOwnerName
	}

	currency, err := normalizeCurrency(in.Currency)
	if err != nil {
		return domain.Account{}, err
	}

	return s.repo.CreateAccount(ctx, owner, currency)
}

func (s *LedgerService) GetAccount(ctx context.Context, id uuid.UUID) (domain.Account, error) {
	return s.repo.GetAccountByID(ctx, id)
}

func (s *LedgerService) TopUp(ctx context.Context, in TopUpInput) (domain.TransactionResult, error) {
	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		return domain.TransactionResult{}, domain.ErrMissingIdempotencyKey
	}
	if in.Amount <= 0 {
		return domain.TransactionResult{}, domain.ErrInvalidAmount
	}

	currency, err := normalizeCurrency(in.Currency)
	if err != nil {
		return domain.TransactionResult{}, err
	}

	return s.repo.TopUp(ctx, postgres.TopUpParams{
		AccountID:      in.AccountID,
		Amount:         in.Amount,
		Currency:       currency,
		IdempotencyKey: key,
		Metadata:       in.Metadata,
	})
}

func (s *LedgerService) Transfer(ctx context.Context, in TransferInput) (domain.TransactionResult, error) {
	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		return domain.TransactionResult{}, domain.ErrMissingIdempotencyKey
	}
	if in.Amount <= 0 {
		return domain.TransactionResult{}, domain.ErrInvalidAmount
	}
	if in.FromAccountID == in.ToAccountID {
		return domain.TransactionResult{}, domain.ErrSameAccountTransfer
	}

	currency, err := normalizeCurrency(in.Currency)
	if err != nil {
		return domain.TransactionResult{}, err
	}

	return s.repo.Transfer(ctx, postgres.TransferParams{
		FromAccountID:  in.FromAccountID,
		ToAccountID:    in.ToAccountID,
		Amount:         in.Amount,
		Currency:       currency,
		IdempotencyKey: key,
		Metadata:       in.Metadata,
	})
}

func normalizeCurrency(raw string) (string, error) {
	c := strings.ToUpper(strings.TrimSpace(raw))
	if c == "" {
		return "IDR", nil
	}
	if c != "IDR" {
		return "", domain.ErrInvalidCurrency
	}
	return c, nil
}
