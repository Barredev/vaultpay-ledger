package service

import (
	"context"
	"errors"
	"testing"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
	"github.com/Barredev/vaultpay-ledger/internal/repository/postgres"
	redisrepo "github.com/Barredev/vaultpay-ledger/internal/repository/redis"
	"github.com/google/uuid"
)

type fakeLedgerRepo struct {
	createFn   func(ctx context.Context, ownerName, currency string) (domain.Account, error)
	getFn      func(ctx context.Context, id uuid.UUID) (domain.Account, error)
	topUpFn    func(ctx context.Context, params postgres.TopUpParams) (domain.TransactionResult, bool, error)
	transferFn func(ctx context.Context, params postgres.TransferParams) (domain.TransactionResult, bool, error)
	refundFn   func(ctx context.Context, params postgres.RefundParams) (domain.TransactionResult, bool, error)
	listFn     func(ctx context.Context, accountID uuid.UUID, cursor *domain.LedgerCursor, limit int) (domain.LedgerPage, error)
}

func (f *fakeLedgerRepo) CreateAccount(ctx context.Context, ownerName, currency string) (domain.Account, error) {
	return f.createFn(ctx, ownerName, currency)
}

func (f *fakeLedgerRepo) GetAccountByID(ctx context.Context, id uuid.UUID) (domain.Account, error) {
	return f.getFn(ctx, id)
}

func (f *fakeLedgerRepo) TopUp(ctx context.Context, params postgres.TopUpParams) (domain.TransactionResult, bool, error) {
	return f.topUpFn(ctx, params)
}

func (f *fakeLedgerRepo) Transfer(ctx context.Context, params postgres.TransferParams) (domain.TransactionResult, bool, error) {
	return f.transferFn(ctx, params)
}

func (f *fakeLedgerRepo) Refund(ctx context.Context, params postgres.RefundParams) (domain.TransactionResult, bool, error) {
	return f.refundFn(ctx, params)
}

func (f *fakeLedgerRepo) ListAccountLedger(ctx context.Context, accountID uuid.UUID, cursor *domain.LedgerCursor, limit int) (domain.LedgerPage, error) {
	return f.listFn(ctx, accountID, cursor, limit)
}

type fakeIdempotencyCache struct {
	getFn func(ctx context.Context, key string) (redisrepo.CachedIdempotencyRecord, bool, error)
	setFn func(ctx context.Context, key string, rec redisrepo.CachedIdempotencyRecord) error
}

func (f *fakeIdempotencyCache) Get(ctx context.Context, key string) (redisrepo.CachedIdempotencyRecord, bool, error) {
	if f.getFn == nil {
		return redisrepo.CachedIdempotencyRecord{}, false, nil
	}
	return f.getFn(ctx, key)
}

func (f *fakeIdempotencyCache) Set(ctx context.Context, key string, rec redisrepo.CachedIdempotencyRecord) error {
	if f.setFn == nil {
		return nil
	}
	return f.setFn(ctx, key, rec)
}

func TestLedgerService_CreateAccount_Validation(t *testing.T) {
	var capturedOwner, capturedCurrency string
	svc := NewLedgerService(&fakeLedgerRepo{
		createFn: func(_ context.Context, ownerName, currency string) (domain.Account, error) {
			capturedOwner = ownerName
			capturedCurrency = currency
			return domain.Account{ID: uuid.New(), OwnerName: ownerName, Currency: currency}, nil
		},
	}, nil, nil)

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
	svc := NewLedgerService(&fakeLedgerRepo{}, nil, nil)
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
			_, _, err := svc.Transfer(context.Background(), tc.input)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestLedgerService_RedisFastPathAndFallback(t *testing.T) {
	accID := uuid.New()
	txID := uuid.New()

	t.Run("redis hit replays without touching postgres", func(t *testing.T) {
		store := map[string]redisrepo.CachedIdempotencyRecord{}
		pgCalls := 0

		repo := &fakeLedgerRepo{
			topUpFn: func(_ context.Context, p postgres.TopUpParams) (domain.TransactionResult, bool, error) {
				pgCalls++
				return domain.TransactionResult{
					Transaction: domain.LedgerTransaction{ID: txID, IdempotencyKey: p.IdempotencyKey, Amount: p.Amount},
				}, false, nil
			},
		}
		cache := &fakeIdempotencyCache{
			getFn: func(_ context.Context, key string) (redisrepo.CachedIdempotencyRecord, bool, error) {
				rec, ok := store[key]
				return rec, ok, nil
			},
			setFn: func(_ context.Context, key string, rec redisrepo.CachedIdempotencyRecord) error {
				store[key] = rec
				return nil
			},
		}
		svc := NewLedgerService(repo, cache, nil)

		// First call writes to Postgres and caches in Redis.
		res1, replayed1, err := svc.TopUp(context.Background(), TopUpInput{
			AccountID: accID, Amount: 10_000, IdempotencyKey: "k-fast-1",
		})
		if err != nil || replayed1 || pgCalls != 1 {
			t.Fatalf("first call unexpected: err=%v replayed=%v pgCalls=%d", err, replayed1, pgCalls)
		}

		// Second identical call hits Redis fast-path: pgCalls stays 1!
		res2, replayed2, err := svc.TopUp(context.Background(), TopUpInput{
			AccountID: accID, Amount: 10_000, IdempotencyKey: "k-fast-1",
		})
		if err != nil || !replayed2 || pgCalls != 1 || res2.Transaction.ID != res1.Transaction.ID {
			t.Fatalf("second call should hit redis fast-path: err=%v replayed=%v pgCalls=%d", err, replayed2, pgCalls)
		}

		// Same key with different amount rejected immediately at Redis layer!
		_, _, err = svc.TopUp(context.Background(), TopUpInput{
			AccountID: accID, Amount: 99_000, IdempotencyKey: "k-fast-1",
		})
		if !errors.Is(err, domain.ErrIdempotencyKeyConflict) || pgCalls != 1 {
			t.Fatalf("expected conflict at redis layer without DB hit, got err=%v pgCalls=%d", err, pgCalls)
		}
	})

	t.Run("redis failure gracefully falls back to postgres", func(t *testing.T) {
		pgCalls := 0
		repo := &fakeLedgerRepo{
			topUpFn: func(_ context.Context, p postgres.TopUpParams) (domain.TransactionResult, bool, error) {
				pgCalls++
				return domain.TransactionResult{
					Transaction: domain.LedgerTransaction{ID: txID, IdempotencyKey: p.IdempotencyKey},
				}, false, nil
			},
		}
		brokenCache := &fakeIdempotencyCache{
			getFn: func(context.Context, string) (redisrepo.CachedIdempotencyRecord, bool, error) {
				return redisrepo.CachedIdempotencyRecord{}, false, errors.New("redis connection reset")
			},
			setFn: func(context.Context, string, redisrepo.CachedIdempotencyRecord) error {
				return errors.New("redis connection reset")
			},
		}
		svc := NewLedgerService(repo, brokenCache, nil)

		res, replayed, err := svc.TopUp(context.Background(), TopUpInput{
			AccountID: accID, Amount: 20_000, IdempotencyKey: "k-fallback-1",
		})
		if err != nil || replayed || pgCalls != 1 || res.Transaction.ID != txID {
			t.Fatalf("expected graceful fallback to postgres, got err=%v replayed=%v pgCalls=%d", err, replayed, pgCalls)
		}
	})
}

func TestLedgerService_ListAccountLedger_Validation(t *testing.T) {
	var capturedLimit int
	svc := NewLedgerService(&fakeLedgerRepo{
		listFn: func(_ context.Context, accountID uuid.UUID, _ *domain.LedgerCursor, limit int) (domain.LedgerPage, error) {
			capturedLimit = limit
			return domain.LedgerPage{AccountID: accountID, Items: []domain.LedgerEntry{}}, nil
		},
	}, nil, nil)

	if _, err := svc.ListAccountLedger(context.Background(), uuid.New(), "", 0); err != nil {
		t.Fatalf("default limit unexpected error: %v", err)
	}
	if capturedLimit != 20 {
		t.Fatalf("default limit = %d, want 20", capturedLimit)
	}

	if _, err := svc.ListAccountLedger(context.Background(), uuid.New(), "", 101); !errors.Is(err, domain.ErrInvalidLimit) {
		t.Fatalf("limit=101 err = %v, want %v", err, domain.ErrInvalidLimit)
	}

	if _, err := svc.ListAccountLedger(context.Background(), uuid.New(), "not-a-cursor", 10); !errors.Is(err, domain.ErrInvalidCursor) {
		t.Fatalf("invalid cursor err = %v, want %v", err, domain.ErrInvalidCursor)
	}
}

type fakeMetricsRecorder struct {
	txOutcomes   map[string]int
	cacheResults map[string]int
}

func (f *fakeMetricsRecorder) ObserveLedgerTransaction(txType domain.TxType, outcome string) {
	if f.txOutcomes == nil {
		f.txOutcomes = map[string]int{}
	}
	f.txOutcomes[string(txType)+":"+outcome]++
}

func (f *fakeMetricsRecorder) ObserveIdempotencyCache(result string) {
	if f.cacheResults == nil {
		f.cacheResults = map[string]int{}
	}
	f.cacheResults[result]++
}

func TestLedgerService_RecordsTransactionAndCacheMetrics(t *testing.T) {
	accID := uuid.New()
	txID := uuid.New()
	store := map[string]redisrepo.CachedIdempotencyRecord{}
	recorder := &fakeMetricsRecorder{}

	repo := &fakeLedgerRepo{
		topUpFn: func(_ context.Context, p postgres.TopUpParams) (domain.TransactionResult, bool, error) {
			return domain.TransactionResult{
				Transaction: domain.LedgerTransaction{ID: txID, IdempotencyKey: p.IdempotencyKey, Amount: p.Amount},
			}, false, nil
		},
	}
	cache := &fakeIdempotencyCache{
		getFn: func(_ context.Context, key string) (redisrepo.CachedIdempotencyRecord, bool, error) {
			rec, ok := store[key]
			return rec, ok, nil
		},
		setFn: func(_ context.Context, key string, rec redisrepo.CachedIdempotencyRecord) error {
			store[key] = rec
			return nil
		},
	}

	svc := NewLedgerService(repo, cache, nil).WithMetrics(recorder)

	// 1. Committed transaction (cache miss -> DB commit).
	if _, _, err := svc.TopUp(context.Background(), TopUpInput{
		AccountID: accID, Amount: 10_000, IdempotencyKey: "k-m-1",
	}); err != nil {
		t.Fatalf("first TopUp failed: %v", err)
	}

	// 2. Replayed transaction (cache hit).
	if _, _, err := svc.TopUp(context.Background(), TopUpInput{
		AccountID: accID, Amount: 10_000, IdempotencyKey: "k-m-1",
	}); err != nil {
		t.Fatalf("replayed TopUp failed: %v", err)
	}

	// 3. Failed transaction (invalid amount).
	if _, _, err := svc.TopUp(context.Background(), TopUpInput{
		AccountID: accID, Amount: -100, IdempotencyKey: "k-m-2",
	}); !errors.Is(err, domain.ErrInvalidAmount) {
		t.Fatalf("expected ErrInvalidAmount, got %v", err)
	}

	if recorder.txOutcomes["TOPUP:committed"] != 1 ||
		recorder.txOutcomes["TOPUP:replayed"] != 1 ||
		recorder.txOutcomes["TOPUP:failed"] != 1 {
		t.Fatalf("unexpected txOutcomes: %+v", recorder.txOutcomes)
	}
	if recorder.cacheResults["miss"] != 1 || recorder.cacheResults["hit"] != 1 {
		t.Fatalf("unexpected cacheResults: %+v", recorder.cacheResults)
	}
}
