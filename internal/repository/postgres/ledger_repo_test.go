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

func TestLedgerRepository_TopUpTransferIdempotencyAndGlobalInvariant(t *testing.T) {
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

	// 3. Unknown account returns ErrAccountNotFound.
	if _, err := repo.GetAccountByID(ctx, uuid.New()); !errors.Is(err, domain.ErrAccountNotFound) {
		t.Fatalf("GetAccountByID(unknown) err = %v, want %v", err, domain.ErrAccountNotFound)
	}

	// 4. Top-up Alice with 250,000 IDR.
	topUpKey := "test-topup-" + uuid.NewString()
	topUpRes, replayed, err := repo.TopUp(ctx, TopUpParams{
		AccountID:      alice.ID,
		Amount:         250_000,
		Currency:       "IDR",
		IdempotencyKey: topUpKey,
		RequestHash:    "hash-topup-250k",
		Metadata:       map[string]any{"channel": "va_bca"},
	})
	if err != nil {
		t.Fatalf("TopUp(Alice): %v", err)
	}
	if replayed {
		t.Fatalf("first TopUp should not be replayed")
	}
	if !domain.IsBalancedEntries(topUpRes.Entries) {
		t.Fatalf("TopUp entries are not balanced: %+v", topUpRes.Entries)
	}

	// 4b. Retry same Idempotency-Key with SAME hash -> clean replay, zero double credit!
	replayRes, replayed, err := repo.TopUp(ctx, TopUpParams{
		AccountID:      alice.ID,
		Amount:         250_000,
		Currency:       "IDR",
		IdempotencyKey: topUpKey,
		RequestHash:    "hash-topup-250k",
	})
	if err != nil {
		t.Fatalf("replayed TopUp unexpected error: %v", err)
	}
	if !replayed {
		t.Fatalf("expected replayed=true on identical retry")
	}
	if replayRes.Transaction.ID != topUpRes.Transaction.ID {
		t.Fatalf("replayed tx ID = %s, want %s", replayRes.Transaction.ID, topUpRes.Transaction.ID)
	}

	// 4c. Reuse same Idempotency-Key with DIFFERENT payload hash -> ErrIdempotencyKeyConflict!
	if _, _, err := repo.TopUp(ctx, TopUpParams{
		AccountID:      alice.ID,
		Amount:         999_000,
		Currency:       "IDR",
		IdempotencyKey: topUpKey,
		RequestHash:    "hash-different-payload",
	}); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("conflicting idempotency key err = %v, want %v", err, domain.ErrIdempotencyKeyConflict)
	}

	// 5. Transfer 75,000 IDR from Alice to Bob.
	transferRes, replayed, err := repo.Transfer(ctx, TransferParams{
		FromAccountID:  alice.ID,
		ToAccountID:    bob.ID,
		Amount:         75_000,
		Currency:       "IDR",
		IdempotencyKey: "test-transfer-" + uuid.NewString(),
		RequestHash:    "hash-tf-75k",
		Metadata:       map[string]any{"note": "grabfood split bill"},
	})
	if err != nil || replayed {
		t.Fatalf("Transfer(Alice->Bob) err=%v replayed=%v", err, replayed)
	}
	if !domain.IsBalancedEntries(transferRes.Entries) {
		t.Fatalf("Transfer entries are not balanced: %+v", transferRes.Entries)
	}

	// 6. Attempt overdraw: Alice has 175,000 left, transferring 200,000 must fail cleanly.
	if _, _, err := repo.Transfer(ctx, TransferParams{
		FromAccountID:  alice.ID,
		ToAccountID:    bob.ID,
		Amount:         200_000,
		Currency:       "IDR",
		IdempotencyKey: "test-overdraw-" + uuid.NewString(),
		RequestHash:    "hash-overdraw",
	}); !errors.Is(err, domain.ErrInsufficientFunds) {
		t.Fatalf("overdraw err = %v, want %v", err, domain.ErrInsufficientFunds)
	}

	// 7. Verify exact final balances (confirming replayed top-up did NOT double-credit Alice!).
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

func TestLedgerRepository_RefundAndAntiDoubleRefund(t *testing.T) {
	pool := setupTestPool(t)
	repo := NewLedgerRepository(pool)
	ctx := context.Background()

	customer, err := repo.CreateAccount(ctx, "Customer Refund", "IDR")
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	merchant, err := repo.CreateAccount(ctx, "Merchant Refund", "IDR")
	if err != nil {
		t.Fatalf("create merchant: %v", err)
	}

	topUpRes, _, err := repo.TopUp(ctx, TopUpParams{
		AccountID:      customer.ID,
		Amount:         100_000,
		Currency:       "IDR",
		IdempotencyKey: "refund-setup-topup-" + uuid.NewString(),
		RequestHash:    "hash-r-topup",
	})
	if err != nil {
		t.Fatalf("topup customer: %v", err)
	}

	// Attempting to refund a TOPUP must be rejected.
	if _, _, err := repo.Refund(ctx, RefundParams{
		OriginalTransactionID: topUpRes.Transaction.ID,
		Reason:                "invalid topup refund",
		IdempotencyKey:        "refund-topup-invalid-" + uuid.NewString(),
		RequestHash:           "hash-r-invalid",
	}); !errors.Is(err, domain.ErrTransactionNotRefundable) {
		t.Fatalf("refund TOPUP err = %v, want %v", err, domain.ErrTransactionNotRefundable)
	}

	// Transfer 40,000 from customer to merchant.
	transferRes, _, err := repo.Transfer(ctx, TransferParams{
		FromAccountID:  customer.ID,
		ToAccountID:    merchant.ID,
		Amount:         40_000,
		Currency:       "IDR",
		IdempotencyKey: "refund-setup-tf-" + uuid.NewString(),
		RequestHash:    "hash-r-tf",
	})
	if err != nil {
		t.Fatalf("transfer customer->merchant: %v", err)
	}

	// First refund succeeds.
	refundKey := "refund-tx-" + uuid.NewString()
	refundRes, replayed, err := repo.Refund(ctx, RefundParams{
		OriginalTransactionID: transferRes.Transaction.ID,
		Reason:                "merchant out of stock",
		IdempotencyKey:        refundKey,
		RequestHash:           "hash-r-ok",
	})
	if err != nil || replayed {
		t.Fatalf("first Refund err=%v replayed=%v", err, replayed)
	}
	if refundRes.Transaction.TxType != domain.TxTypeRefund {
		t.Fatalf("TxType = %s, want %s", refundRes.Transaction.TxType, domain.TxTypeRefund)
	}
	if refundRes.Transaction.ReferenceTxID == nil || *refundRes.Transaction.ReferenceTxID != transferRes.Transaction.ID {
		t.Fatalf("ReferenceTxID mismatch: got %v, want %s", refundRes.Transaction.ReferenceTxID, transferRes.Transaction.ID)
	}

	// Retrying the exact same refund Idempotency-Key replays cleanly.
	replayedRefund, replayed, err := repo.Refund(ctx, RefundParams{
		OriginalTransactionID: transferRes.Transaction.ID,
		Reason:                "merchant out of stock",
		IdempotencyKey:        refundKey,
		RequestHash:           "hash-r-ok",
	})
	if err != nil || !replayed || replayedRefund.Transaction.ID != refundRes.Transaction.ID {
		t.Fatalf("expected clean refund replay, got err=%v replayed=%v id=%s", err, replayed, replayedRefund.Transaction.ID)
	}

	// Second refund attempt with a BRAND NEW Idempotency-Key must be blocked by anti-double-refund!
	if _, _, err := repo.Refund(ctx, RefundParams{
		OriginalTransactionID: transferRes.Transaction.ID,
		Reason:                "duplicate refund attempt",
		IdempotencyKey:        "refund-second-key-" + uuid.NewString(),
		RequestHash:           "hash-r-second",
	}); !errors.Is(err, domain.ErrAlreadyRefunded) {
		t.Fatalf("second refund err = %v, want %v", err, domain.ErrAlreadyRefunded)
	}

	// Balances restored: customer=100,000, merchant=0.
	cAfter, _ := repo.GetAccountByID(ctx, customer.ID)
	mAfter, _ := repo.GetAccountByID(ctx, merchant.ID)
	if cAfter.Balance != 100_000 || mAfter.Balance != 0 {
		t.Fatalf("post-refund balances = (customer=%d, merchant=%d), want (100000, 0)", cAfter.Balance, mAfter.Balance)
	}

	accountSum, entrySum, err := repo.VerifyGlobalInvariant(ctx)
	if err != nil || accountSum != 0 || entrySum != 0 {
		t.Fatalf("invariant broken after refund: err=%v accountSum=%d entrySum=%d", err, accountSum, entrySum)
	}
}

func TestLedgerRepository_ListAccountLedger_CursorPagination(t *testing.T) {
	pool := setupTestPool(t)
	repo := NewLedgerRepository(pool)
	ctx := context.Background()

	// Unknown account returns ErrAccountNotFound.
	if _, err := repo.ListAccountLedger(ctx, uuid.New(), nil, 10); !errors.Is(err, domain.ErrAccountNotFound) {
		t.Fatalf("unknown account ledger err = %v, want %v", err, domain.ErrAccountNotFound)
	}

	acc, err := repo.CreateAccount(ctx, "Pagination User", "IDR")
	if err != nil {
		t.Fatalf("create account: %v", err)
	}

	// Create 5 distinct ledger entries for this account.
	for i := 1; i <= 5; i++ {
		_, _, err := repo.TopUp(ctx, TopUpParams{
			AccountID:      acc.ID,
			Amount:         int64(i * 1000),
			Currency:       "IDR",
			IdempotencyKey: "page-topup-" + uuid.NewString(),
			RequestHash:    "hash-page-" + uuid.NewString(),
		})
		if err != nil {
			t.Fatalf("topup %d: %v", i, err)
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Walk all pages with limit=2 (expect 2 + 2 + 1 = 5 unique entries, newest first).
	var collected []domain.LedgerEntry
	var cursor *domain.LedgerCursor
	pageCount := 0

	for {
		pageCount++
		page, err := repo.ListAccountLedger(ctx, acc.ID, cursor, 2)
		if err != nil {
			t.Fatalf("page %d error: %v", pageCount, err)
		}
		collected = append(collected, page.Items...)

		if !page.HasMore {
			if page.NextCursor != "" {
				t.Fatalf("expected empty NextCursor when HasMore=false, got %q", page.NextCursor)
			}
			break
		}
		decoded, err := domain.DecodeLedgerCursor(page.NextCursor)
		if err != nil {
			t.Fatalf("decode NextCursor on page %d: %v", pageCount, err)
		}
		cursor = &decoded
		if pageCount > 10 {
			t.Fatalf("pagination loop exceeded expected page count")
		}
	}

	if pageCount != 3 {
		t.Fatalf("pageCount = %d, want 3", pageCount)
	}
	if len(collected) != 5 {
		t.Fatalf("total collected entries = %d, want 5", len(collected))
	}

	// Verify zero duplicates and strict newest-first order (amounts: 5000, 4000, 3000, 2000, 1000).
	seen := make(map[uuid.UUID]bool, len(collected))
	expectedAmounts := []int64{5000, 4000, 3000, 2000, 1000}
	for i, e := range collected {
		if seen[e.ID] {
			t.Fatalf("duplicate ledger entry %s across cursor pages", e.ID)
		}
		seen[e.ID] = true
		if e.Amount != expectedAmounts[i] {
			t.Errorf("entry[%d].Amount = %d, want %d", i, e.Amount, expectedAmounts[i])
		}
	}
}
