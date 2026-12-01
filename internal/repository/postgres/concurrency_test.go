package postgres

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func setupStressPool(t *testing.T, maxConns int32) *pgxpool.Pool {
	t.Helper()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://vaultpay:vaultpay_secret@localhost:5433/vaultpay?sslmode=disable"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse postgres config: %v", err)
	}
	cfg.MaxConns = maxConns

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		if os.Getenv("REQUIRE_INTEGRATION_TESTS") == "true" {
			t.Fatalf("create stress pool: %v", err)
		}
		t.Skipf("skipping concurrency test: %v", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		if os.Getenv("REQUIRE_INTEGRATION_TESTS") == "true" {
			t.Fatalf("ping postgres: %v", err)
		}
		t.Skipf("skipping concurrency test (db unreachable): %v", err)
	}

	if err := RunMigrations(ctx, pool); err != nil {
		pool.Close()
		t.Fatalf("run migrations: %v", err)
	}

	t.Cleanup(func() {
		pool.Close()
	})
	return pool
}

// TestConcurrency_PreventDoubleSpend fires 50 concurrent 10,000 IDR transfers from an account
// holding 100,000 IDR. Proves SELECT ... FOR UPDATE prevents double-spend: exactly 10 succeed,
// 40 fail with ErrInsufficientFunds, final balance is 0, and global double-entry sum stays 0.
func TestConcurrency_PreventDoubleSpend(t *testing.T) {
	pool := setupStressPool(t, 32)
	repo := NewLedgerRepository(pool)
	ctx := context.Background()

	alice, err := repo.CreateAccount(ctx, "Stress DoubleSpend Alice", "IDR")
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := repo.CreateAccount(ctx, "Stress DoubleSpend Bob", "IDR")
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}

	if _, _, err := repo.TopUp(ctx, TopUpParams{
		AccountID:      alice.ID,
		Amount:         100_000,
		Currency:       "IDR",
		IdempotencyKey: "stress-ds-topup-" + uuid.NewString(),
		RequestHash:    "hash-ds-topup",
	}); err != nil {
		t.Fatalf("topup alice: %v", err)
	}

	const (
		totalAttempts = 50
		transferAmt   = 10_000
	)

	start := make(chan struct{})
	errCh := make(chan error, totalAttempts)
	var wg sync.WaitGroup

	for i := 0; i < totalAttempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start // Release all goroutines simultaneously for maximum contention.

			key := "stress-ds-tf-" + uuid.NewString()
			_, _, err := repo.Transfer(ctx, TransferParams{
				FromAccountID:  alice.ID,
				ToAccountID:    bob.ID,
				Amount:         transferAmt,
				Currency:       "IDR",
				IdempotencyKey: key,
				RequestHash:    key,
			})
			errCh <- err
		}()
	}

	close(start)
	wg.Wait()
	close(errCh)

	var succeeded, insufficient, unexpected int
	for err := range errCh {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, domain.ErrInsufficientFunds):
			insufficient++
		default:
			unexpected++
			t.Errorf("unexpected transfer error: %v", err)
		}
	}

	if succeeded != 10 || insufficient != 40 || unexpected != 0 {
		t.Fatalf("counts = (succeeded=%d, insufficient=%d, unexpected=%d), want (10, 40, 0)",
			succeeded, insufficient, unexpected)
	}

	aliceAfter, err := repo.GetAccountByID(ctx, alice.ID)
	if err != nil {
		t.Fatalf("get alice: %v", err)
	}
	bobAfter, err := repo.GetAccountByID(ctx, bob.ID)
	if err != nil {
		t.Fatalf("get bob: %v", err)
	}
	if aliceAfter.Balance != 0 || bobAfter.Balance != 100_000 {
		t.Fatalf("final balances = (alice=%d, bob=%d), want (0, 100000)", aliceAfter.Balance, bobAfter.Balance)
	}

	accountSum, entrySum, err := repo.VerifyGlobalInvariant(ctx)
	if err != nil || accountSum != 0 || entrySum != 0 {
		t.Fatalf("global invariant broken: err=%v accountSum=%d entrySum=%d", err, accountSum, entrySum)
	}
}

// TestConcurrency_DeadlockFreeOppositeTransfers fires 100 simultaneous goroutines:
// 50 transferring A->B and 50 transferring B->A for the same amount.
// Proves consistent lock ordering (ORDER BY id ASC FOR UPDATE) eliminates PostgreSQL deadlocks (40P01).
func TestConcurrency_DeadlockFreeOppositeTransfers(t *testing.T) {
	pool := setupStressPool(t, 32)
	repo := NewLedgerRepository(pool)
	ctx := context.Background()

	alice, err := repo.CreateAccount(ctx, "Deadlock Test Alice", "IDR")
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := repo.CreateAccount(ctx, "Deadlock Test Bob", "IDR")
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}

	const initialBalance = 500_000
	for _, acc := range []domain.Account{alice, bob} {
		if _, _, err := repo.TopUp(ctx, TopUpParams{
			AccountID:      acc.ID,
			Amount:         initialBalance,
			Currency:       "IDR",
			IdempotencyKey: "stress-dl-topup-" + uuid.NewString(),
			RequestHash:    "hash-dl-" + acc.ID.String(),
		}); err != nil {
			t.Fatalf("topup %s: %v", acc.OwnerName, err)
		}
	}

	const pairs = 50 // 50 A->B + 50 B->A = 100 concurrent colliding transfers
	const amount = 1_000

	start := make(chan struct{})
	errCh := make(chan error, pairs*2)
	var wg sync.WaitGroup

	for i := 0; i < pairs; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			key := "stress-dl-ab-" + uuid.NewString()
			_, _, err := repo.Transfer(ctx, TransferParams{
				FromAccountID:  alice.ID,
				ToAccountID:    bob.ID,
				Amount:         amount,
				Currency:       "IDR",
				IdempotencyKey: key,
				RequestHash:    key,
			})
			errCh <- err
		}()
		go func() {
			defer wg.Done()
			<-start
			key := "stress-dl-ba-" + uuid.NewString()
			_, _, err := repo.Transfer(ctx, TransferParams{
				FromAccountID:  bob.ID,
				ToAccountID:    alice.ID,
				Amount:         amount,
				Currency:       "IDR",
				IdempotencyKey: key,
				RequestHash:    key,
			})
			errCh <- err
		}()
	}

	close(start)
	wg.Wait()
	close(errCh)

	var failed int
	for err := range errCh {
		if err != nil {
			failed++
			t.Errorf("opposite transfer failed (deadlock/error): %v", err)
		}
	}
	if failed != 0 {
		t.Fatalf("expected 0 deadlocks/failures across 100 opposite transfers, got %d", failed)
	}

	aliceAfter, _ := repo.GetAccountByID(ctx, alice.ID)
	bobAfter, _ := repo.GetAccountByID(ctx, bob.ID)
	if aliceAfter.Balance != initialBalance || bobAfter.Balance != initialBalance {
		t.Fatalf("balances drifted! alice=%d bob=%d, want (%d, %d)",
			aliceAfter.Balance, bobAfter.Balance, initialBalance, initialBalance)
	}

	accountSum, entrySum, err := repo.VerifyGlobalInvariant(ctx)
	if err != nil || accountSum != 0 || entrySum != 0 {
		t.Fatalf("global invariant broken: err=%v accountSum=%d entrySum=%d", err, accountSum, entrySum)
	}
}

// TestConcurrency_IdenticalIdempotencyKeyStorm launches 30 concurrent transfers carrying the EXACT
// same Idempotency-Key & payload. Proves PostgreSQL PK serialization executes the transfer strictly
// once (replayed=false) and cleanly replays the identical Transaction.ID for the other 29 callers.
func TestConcurrency_IdenticalIdempotencyKeyStorm(t *testing.T) {
	pool := setupStressPool(t, 32)
	repo := NewLedgerRepository(pool)
	ctx := context.Background()

	alice, err := repo.CreateAccount(ctx, "Idem Storm Alice", "IDR")
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := repo.CreateAccount(ctx, "Idem Storm Bob", "IDR")
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}

	if _, _, err := repo.TopUp(ctx, TopUpParams{
		AccountID:      alice.ID,
		Amount:         100_000,
		Currency:       "IDR",
		IdempotencyKey: "storm-idem-topup-" + uuid.NewString(),
		RequestHash:    "hash-storm-topup",
	}); err != nil {
		t.Fatalf("topup alice: %v", err)
	}

	const stormSize = 30
	sharedKey := "storm-shared-key-" + uuid.NewString()
	sharedHash := "storm-shared-hash-" + uuid.NewString()

	type outcome struct {
		txID     uuid.UUID
		replayed bool
		err      error
	}

	start := make(chan struct{})
	outCh := make(chan outcome, stormSize)
	var wg sync.WaitGroup

	for i := 0; i < stormSize; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res, replayed, err := repo.Transfer(ctx, TransferParams{
				FromAccountID:  alice.ID,
				ToAccountID:    bob.ID,
				Amount:         25_000,
				Currency:       "IDR",
				IdempotencyKey: sharedKey,
				RequestHash:    sharedHash,
			})
			outCh <- outcome{txID: res.Transaction.ID, replayed: replayed, err: err}
		}()
	}

	close(start)
	wg.Wait()
	close(outCh)

	var freshCount, replayedCount int
	txIDs := make(map[uuid.UUID]int)
	for o := range outCh {
		if o.err != nil {
			t.Fatalf("unexpected error in idempotency storm: %v", o.err)
		}
		if o.replayed {
			replayedCount++
		} else {
			freshCount++
		}
		txIDs[o.txID]++
	}

	if freshCount != 1 || replayedCount != stormSize-1 {
		t.Fatalf("counts = (fresh=%d, replayed=%d), want (1, %d)", freshCount, replayedCount, stormSize-1)
	}
	if len(txIDs) != 1 {
		t.Fatalf("expected all 30 callers to observe 1 unique transaction ID, got %d distinct IDs", len(txIDs))
	}

	aliceAfter, _ := repo.GetAccountByID(ctx, alice.ID)
	bobAfter, _ := repo.GetAccountByID(ctx, bob.ID)
	if aliceAfter.Balance != 75_000 || bobAfter.Balance != 25_000 {
		t.Fatalf("balances = (alice=%d, bob=%d), want (75000, 25000)", aliceAfter.Balance, bobAfter.Balance)
	}
}

// TestConcurrency_ConcurrentDoubleRefundStorm fires 20 simultaneous refund requests against the
// SAME transfer using 20 DIFFERENT Idempotency-Keys. Proves locking the original transaction row
// + UNIQUE(reference_tx_id) allows strictly 1 refund and rejects all 19 others with ErrAlreadyRefunded.
func TestConcurrency_ConcurrentDoubleRefundStorm(t *testing.T) {
	pool := setupStressPool(t, 32)
	repo := NewLedgerRepository(pool)
	ctx := context.Background()

	customer, err := repo.CreateAccount(ctx, "Refund Storm Customer", "IDR")
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	merchant, err := repo.CreateAccount(ctx, "Refund Storm Merchant", "IDR")
	if err != nil {
		t.Fatalf("create merchant: %v", err)
	}

	if _, _, err := repo.TopUp(ctx, TopUpParams{
		AccountID:      customer.ID,
		Amount:         100_000,
		Currency:       "IDR",
		IdempotencyKey: "refund-storm-topup-" + uuid.NewString(),
		RequestHash:    "hash-refstorm-topup",
	}); err != nil {
		t.Fatalf("topup customer: %v", err)
	}

	tfRes, _, err := repo.Transfer(ctx, TransferParams{
		FromAccountID:  customer.ID,
		ToAccountID:    merchant.ID,
		Amount:         30_000,
		Currency:       "IDR",
		IdempotencyKey: "refund-storm-tf-" + uuid.NewString(),
		RequestHash:    "hash-refstorm-tf",
	})
	if err != nil {
		t.Fatalf("transfer: %v", err)
	}

	const refundAttempts = 20
	start := make(chan struct{})
	errCh := make(chan error, refundAttempts)
	var wg sync.WaitGroup

	for i := 0; i < refundAttempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			key := "refund-storm-attempt-" + uuid.NewString()
			_, _, err := repo.Refund(ctx, RefundParams{
				OriginalTransactionID: tfRes.Transaction.ID,
				Reason:                "concurrent refund storm",
				IdempotencyKey:        key,
				RequestHash:           key,
			})
			errCh <- err
		}()
	}

	close(start)
	wg.Wait()
	close(errCh)

	var succeeded, alreadyRefunded, unexpected int
	for err := range errCh {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, domain.ErrAlreadyRefunded):
			alreadyRefunded++
		default:
			unexpected++
			t.Errorf("unexpected refund error: %v", err)
		}
	}

	if succeeded != 1 || alreadyRefunded != refundAttempts-1 || unexpected != 0 {
		t.Fatalf("counts = (succeeded=%d, alreadyRefunded=%d, unexpected=%d), want (1, %d, 0)",
			succeeded, alreadyRefunded, unexpected, refundAttempts-1)
	}

	cAfter, _ := repo.GetAccountByID(ctx, customer.ID)
	mAfter, _ := repo.GetAccountByID(ctx, merchant.ID)
	if cAfter.Balance != 100_000 || mAfter.Balance != 0 {
		t.Fatalf("balances = (customer=%d, merchant=%d), want (100000, 0)", cAfter.Balance, mAfter.Balance)
	}

	accountSum, entrySum, err := repo.VerifyGlobalInvariant(ctx)
	if err != nil || accountSum != 0 || entrySum != 0 {
		t.Fatalf("global invariant broken: err=%v accountSum=%d entrySum=%d", err, accountSum, entrySum)
	}
}
