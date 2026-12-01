package postgres

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func setupTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://vaultpay:vaultpay_secret@localhost:5433/vaultpay?sslmode=disable"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		if os.Getenv("REQUIRE_INTEGRATION_TESTS") == "true" {
			t.Fatalf("create test pool: %v", err)
		}
		t.Skipf("skipping postgres integration test: %v", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		if os.Getenv("REQUIRE_INTEGRATION_TESTS") == "true" {
			t.Fatalf("ping postgres: %v", err)
		}
		t.Skipf("skipping postgres integration test (db unreachable): %v", err)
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

func TestLedgerRepository_TopUpTransferAndGlobalInvariant(t *testing.T) {
	pool := setupTestPool(t)
	repo := NewLedgerRepository(pool)
	ctx := context.Background()

	// 1. Run migrations a second time to verify idempotency.
	if err := RunMigrations(ctx, pool); err != nil {
		t.Fatalf("second RunMigrations() failed: %v", err)
	}

	// 2. Create Alice and Bob accounts.
	alice, err := repo.CreateAccount(ctx, "Alice Test", "IDR")
	if err != nil {
		t.Fatalf("CreateAccount(Alice): %v", err)
	}
	bob, err := repo.CreateAccount(ctx, "Bob Test", "IDR")
	if err != nil {
		t.Fatalf("CreateAccount(Bob): %v", err)
	}

	if alice.Balance != 0 || bob.Balance != 0 {
		t.Fatalf("initial balances = (%d, %d), want (0, 0)", alice.Balance, bob.Balance)
	}

	// 3. Unknown account returns ErrAccountNotFound.
	if _, err := repo.GetAccountByID(ctx, uuid.New()); !errors.Is(err, domain.ErrAccountNotFound) {
		t.Fatalf("GetAccountByID(unknown) err = %v, want %v", err, domain.ErrAccountNotFound)
	}

	// 4. Top-up Alice with 250,000 IDR.
	topUpKey := "test-topup-" + uuid.NewString()
	topUpRes, err := repo.TopUp(ctx, TopUpParams{
		AccountID:      alice.ID,
		Amount:         250_000,
		Currency:       "IDR",
		IdempotencyKey: topUpKey,
		Metadata:       map[string]any{"channel": "va_bca"},
	})
	if err != nil {
		t.Fatalf("TopUp(Alice): %v", err)
	}
	if !domain.IsBalancedEntries(topUpRes.Entries) {
		t.Fatalf("TopUp entries are not balanced: %+v", topUpRes.Entries)
	}

	// Duplicate idempotency key on TopUp must be rejected at DB level.
	if _, err := repo.TopUp(ctx, TopUpParams{
		AccountID:      alice.ID,
		Amount:         250_000,
		Currency:       "IDR",
		IdempotencyKey: topUpKey,
	}); !errors.Is(err, domain.ErrDuplicateIdempotencyKey) {
		t.Fatalf("duplicate TopUp err = %v, want %v", err, domain.ErrDuplicateIdempotencyKey)
	}

	// 5. Transfer 75,000 IDR from Alice to Bob.
	transferRes, err := repo.Transfer(ctx, TransferParams{
		FromAccountID:  alice.ID,
		ToAccountID:    bob.ID,
		Amount:         75_000,
		Currency:       "IDR",
		IdempotencyKey: "test-transfer-" + uuid.NewString(),
		Metadata:       map[string]any{"note": "grabfood split bill"},
	})
	if err != nil {
		t.Fatalf("Transfer(Alice->Bob): %v", err)
	}
	if !domain.IsBalancedEntries(transferRes.Entries) {
		t.Fatalf("Transfer entries are not balanced: %+v", transferRes.Entries)
	}

	// 6. Attempt overdraw: Alice has 175,000 left, transferring 200,000 must fail cleanly.
	if _, err := repo.Transfer(ctx, TransferParams{
		FromAccountID:  alice.ID,
		ToAccountID:    bob.ID,
		Amount:         200_000,
		Currency:       "IDR",
		IdempotencyKey: "test-overdraw-" + uuid.NewString(),
	}); !errors.Is(err, domain.ErrInsufficientFunds) {
		t.Fatalf("overdraw err = %v, want %v", err, domain.ErrInsufficientFunds)
	}

	// 7. Verify exact final balances.
	aliceAfter, err := repo.GetAccountByID(ctx, alice.ID)
	if err != nil {
		t.Fatalf("GetAccountByID(Alice): %v", err)
	}
	bobAfter, err := repo.GetAccountByID(ctx, bob.ID)
	if err != nil {
		t.Fatalf("GetAccountByID(Bob): %v", err)
	}
	if aliceAfter.Balance != 175_000 || bobAfter.Balance != 75_000 {
		t.Fatalf("final balances = (Alice=%d, Bob=%d), want (175000, 75000)", aliceAfter.Balance, bobAfter.Balance)
	}

	// 8. Verify strict global double-entry accounting invariant across the whole DB!
	accountSum, entrySum, err := repo.VerifyGlobalInvariant(ctx)
	if err != nil {
		t.Fatalf("VerifyGlobalInvariant(): %v", err)
	}
	if accountSum != 0 || entrySum != 0 {
		t.Fatalf("global double-entry invariant broken! accountSum=%d, entrySum=%d (both must be 0)", accountSum, entrySum)
	}
}
