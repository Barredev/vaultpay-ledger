package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
	"github.com/Barredev/vaultpay-ledger/internal/repository/postgres"
	"github.com/google/uuid"
)

type fakeLedgerRepo struct {
	createFn   func(ctx context.Context, ownerName, currency string) (domain.Account, error)
	getFn      func(ctx context.Context, id uuid.UUID) (domain.Account, error)
	topUpFn    func(ctx context.Context, params postgres.TopUpParams) (domain.TransactionResult, error)
	transferFn func(ctx context.Context, params postgres.TransferParams) (domain.TransactionResult, error)
}

func (f *fakeLedgerRepo) CreateAccount(ctx context.Context, ownerName, currency string) (domain.Account, error) {
	return f.createFn(ctx, ownerName, currency)
}

func (f *fakeLedgerRepo) GetAccountByID(ctx context.Context, id uuid.UUID) (domain.Account, error) {
	return f.getFn(ctx, id)
}

func (f *fakeLedgerRepo) TopUp(ctx context.Context, params postgres.TopUpParams) (domain.TransactionResult, error) {
	return f.topUpFn(ctx, params)
}

func (f *fakeLedgerRepo) Transfer(ctx context.Context, params postgres.TransferParams) (domain.TransactionResult, error) {
	return f.transferFn(ctx, params)
}

func TestLedgerService_CreateAccount_Validation(t *testing.T) {
	var capturedOwner, capturedCurrency string
	svc := NewLedgerService(&fakeLedgerRepo{
		createFn: func(_ context.Context, ownerName, currency string) (domain.Account, error) {
			capturedOwner = ownerName
			capturedCurrency = currency
			return domain.Account{ID: uuid.New(), OwnerName: ownerName, Currency: currency}, nil
		},
	})

	t.Run("defaults blank currency to IDR and trims owner", func(t *testing.T) {
		acc, err := svc.CreateAccount(context.Background(), CreateAccountInput{
			OwnerName: "  Akbar Syakir  ",
			Currency:  "",
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if capturedOwner != "Akbar Syakir" || capturedCurrency != "IDR" || acc.Currency != "IDR" {
			t.Errorf("got (%q, %q), want (%q, %q)", capturedOwner, capturedCurrency, "Akbar Syakir", "IDR")
		}
	})

	t.Run("rejects blank owner name", func(t *testing.T) {
		_, err := svc.CreateAccount(context.Background(), CreateAccountInput{OwnerName: "   "})
		if !errors.Is(err, domain.ErrInvalidOwnerName) {
			t.Fatalf("err = %v, want %v", err, domain.ErrInvalidOwnerName)
		}
	})

	t.Run("rejects unsupported currency", func(t *testing.T) {
		_, err := svc.CreateAccount(context.Background(), CreateAccountInput{OwnerName: "Akbar", Currency: "USD"})
		if !errors.Is(err, domain.ErrInvalidCurrency) {
			t.Fatalf("err = %v, want %v", err, domain.ErrInvalidCurrency)
		}
	})
}

func TestLedgerService_Transfer_Validation(t *testing.T) {
	svc := NewLedgerService(&fakeLedgerRepo{})
	idA := uuid.New()
	idB := uuid.New()

	tests := []struct {
		name    string
		input   TransferInput
		wantErr error
	}{
		{
			name:    "missing idempotency key",
			input:   TransferInput{FromAccountID: idA, ToAccountID: idB, Amount: 1000},
			wantErr: domain.ErrMissingIdempotencyKey,
		},
		{
			name:    "zero amount",
			input:   TransferInput{FromAccountID: idA, ToAccountID: idB, Amount: 0, IdempotencyKey: "k-1"},
			wantErr: domain.ErrInvalidAmount,
		},
		{
			name:    "negative amount",
			input:   TransferInput{FromAccountID: idA, ToAccountID: idB, Amount: -500, IdempotencyKey: "k-2"},
			wantErr: domain.ErrInvalidAmount,
		},
		{
			name:    "same source and destination account",
			input:   TransferInput{FromAccountID: idA, ToAccountID: idA, Amount: 1000, IdempotencyKey: "k-3"},
			wantErr: domain.ErrSameAccountTransfer,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.Transfer(context.Background(), tc.input)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
