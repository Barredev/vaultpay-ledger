package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const pgUniqueViolationCode = "23505"

// TopUpParams carries validated inputs for a system-to-user wallet top-up.
type TopUpParams struct {
	AccountID      uuid.UUID
	Amount         int64
	Currency       string
	IdempotencyKey string
	Metadata       map[string]any
}

// TransferParams carries validated inputs for a peer-to-peer wallet transfer.
type TransferParams struct {
	FromAccountID  uuid.UUID
	ToAccountID    uuid.UUID
	Amount         int64
	Currency       string
	IdempotencyKey string
	Metadata       map[string]any
}

// LedgerRepository persists accounts and double-entry ledger movements in PostgreSQL
// using explicit raw SQL and row-level locking via pgx/v5.
type LedgerRepository struct {
	pool *pgxpool.Pool
}

// NewLedgerRepository constructs a PostgreSQL-backed LedgerRepository.
func NewLedgerRepository(pool *pgxpool.Pool) *LedgerRepository {
	return &LedgerRepository{pool: pool}
}

// CreateAccount inserts a new ACTIVE USER account with an initial balance of 0.
func (r *LedgerRepository) CreateAccount(ctx context.Context, ownerName, currency string) (domain.Account, error) {
	id := uuid.New()

	var acc domain.Account
	err := r.pool.QueryRow(ctx, `
		INSERT INTO accounts (id, owner_name, account_type, currency, balance, status)
		VALUES ($1, $2, 'USER', $3, 0, 'ACTIVE')
		RETURNING id, owner_name, account_type, TRIM(currency), balance, status, created_at, updated_at
	`, id, ownerName, currency).Scan(
		&acc.ID,
		&acc.OwnerName,
		&acc.AccountType,
		&acc.Currency,
		&acc.Balance,
		&acc.Status,
		&acc.CreatedAt,
		&acc.UpdatedAt,
	)
	if err != nil {
		return domain.Account{}, fmt.Errorf("insert account: %w", err)
	}
	return acc, nil
}

// GetAccountByID fetches a single account by UUID.
func (r *LedgerRepository) GetAccountByID(ctx context.Context, id uuid.UUID) (domain.Account, error) {
	var acc domain.Account
	err := r.pool.QueryRow(ctx, `
		SELECT id, owner_name, account_type, TRIM(currency), balance, status, created_at, updated_at
		FROM accounts
		WHERE id = $1
	`, id).Scan(
		&acc.ID,
		&acc.OwnerName,
		&acc.AccountType,
		&acc.Currency,
		&acc.Balance,
		&acc.Status,
		&acc.CreatedAt,
		&acc.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.Account{}, domain.ErrAccountNotFound
		}
		return domain.Account{}, fmt.Errorf("select account %s: %w", id, err)
	}
	return acc, nil
}

// TopUp debits SYSTEM_TREASURY_IDR and credits the destination user account atomically.
func (r *LedgerRepository) TopUp(ctx context.Context, params TopUpParams) (domain.TransactionResult, error) {
	return r.executeTwoLegMovement(ctx, movementParams{
		txType:                   domain.TxTypeTopUp,
		fromAccountID:            domain.SystemTreasuryIDIDR,
		toAccountID:              params.AccountID,
		amount:                   params.Amount,
		currency:                 params.Currency,
		idempotencyKey:           params.IdempotencyKey,
		metadata:                 params.Metadata,
		requireNonNegativeSender: false, // SYSTEM_TREASURY is allowed to go negative (liability offset).
	})
}

// Transfer moves funds atomically from one user wallet to another with consistent
// lock ordering so concurrent opposite-direction transfers (A->B & B->A) never deadlock.
func (r *LedgerRepository) Transfer(ctx context.Context, params TransferParams) (domain.TransactionResult, error) {
	return r.executeTwoLegMovement(ctx, movementParams{
		txType:                   domain.TxTypeTransfer,
		fromAccountID:            params.FromAccountID,
		toAccountID:              params.ToAccountID,
		amount:                   params.Amount,
		currency:                 params.Currency,
		idempotencyKey:           params.IdempotencyKey,
		metadata:                 params.Metadata,
		requireNonNegativeSender: true,
	})
}

type movementParams struct {
	txType                   domain.TxType
	fromAccountID            uuid.UUID
	toAccountID              uuid.UUID
	amount                   int64
	currency                 string
	idempotencyKey           string
	referenceTxID            *uuid.UUID
	metadata                 map[string]any
	requireNonNegativeSender bool
}

func (r *LedgerRepository) executeTwoLegMovement(ctx context.Context, p movementParams) (domain.TransactionResult, error) {
	if p.fromAccountID == p.toAccountID {
		return domain.TransactionResult{}, domain.ErrSameAccountTransfer
	}
	if p.amount <= 0 {
		return domain.TransactionResult{}, domain.ErrInvalidAmount
	}

	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return domain.TransactionResult{}, fmt.Errorf("begin ledger tx: %w", err)
	}
	// Always defer rollback: after a successful tx.Commit(), Rollback is a safe no-op.
	defer func() { _ = tx.Rollback(ctx) }()

	// Step 1: Lock both account rows in deterministic ascending UUID order to prevent deadlocks.
	firstID, secondID := domain.SortAccountIDsForLock(p.fromAccountID, p.toAccountID)
	lockedAccounts, err := lockTwoAccounts(ctx, tx, firstID, secondID)
	if err != nil {
		return domain.TransactionResult{}, err
	}

	fromAcc, okFrom := lockedAccounts[p.fromAccountID]
	toAcc, okTo := lockedAccounts[p.toAccountID]
	if !okFrom || !okTo {
		return domain.TransactionResult{}, domain.ErrAccountNotFound
	}

	// Step 2: Validate account status, currency, and balance inside the row lock.
	if fromAcc.Status != domain.AccountStatusActive || toAcc.Status != domain.AccountStatusActive {
		return domain.TransactionResult{}, domain.ErrAccountFrozen
	}
	if strings.TrimSpace(fromAcc.Currency) != p.currency || strings.TrimSpace(toAcc.Currency) != p.currency {
		return domain.TransactionResult{}, domain.ErrCurrencyMismatch
	}
	if p.requireNonNegativeSender && fromAcc.AccountType != domain.AccountTypeSystem && fromAcc.Balance < p.amount {
		return domain.TransactionResult{}, domain.ErrInsufficientFunds
	}

	// Step 3: Insert transaction header (enforces unique idempotency_key at DB level).
	metaBytes := []byte("{}")
	if len(p.metadata) > 0 {
		metaBytes, err = json.Marshal(p.metadata)
		if err != nil {
			return domain.TransactionResult{}, fmt.Errorf("marshal metadata: %w", err)
		}
	}

	txID := uuid.New()
	var ledgerTx domain.LedgerTransaction
	err = tx.QueryRow(ctx, `
		INSERT INTO ledger_transactions (id, idempotency_key, tx_type, reference_tx_id, amount, currency, status, metadata)
		VALUES ($1, $2, $3, $4, $5, $6, 'COMPLETED', $7)
		RETURNING id, idempotency_key, tx_type, reference_tx_id, amount, TRIM(currency), status, created_at
	`, txID, p.idempotencyKey, p.txType, p.referenceTxID, p.amount, p.currency, metaBytes).Scan(
		&ledgerTx.ID,
		&ledgerTx.IdempotencyKey,
		&ledgerTx.TxType,
		&ledgerTx.ReferenceTxID,
		&ledgerTx.Amount,
		&ledgerTx.Currency,
		&ledgerTx.Status,
		&ledgerTx.CreatedAt,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolationCode {
			return domain.TransactionResult{}, domain.ErrDuplicateIdempotencyKey
		}
		return domain.TransactionResult{}, fmt.Errorf("insert ledger_transaction: %w", err)
	}
	ledgerTx.Metadata = p.metadata

	// Step 4: Update both account balances atomically.
	newFromBalance := fromAcc.Balance - p.amount
	newToBalance := toAcc.Balance + p.amount

	if _, err := tx.Exec(ctx, `
		UPDATE accounts SET balance = $1, updated_at = NOW() WHERE id = $2
	`, newFromBalance, fromAcc.ID); err != nil {
		return domain.TransactionResult{}, fmt.Errorf("debit source account: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE accounts SET balance = $1, updated_at = NOW() WHERE id = $2
	`, newToBalance, toAcc.ID); err != nil {
		return domain.TransactionResult{}, fmt.Errorf("credit destination account: %w", err)
	}

	// Step 5: Append two immutable double-entry ledger legs (DEBIT = -amount, CREDIT = +amount).
	debitEntry, err := insertLedgerEntry(ctx, tx, ledgerTx.ID, fromAcc.ID, domain.EntryDirectionDebit, p.amount, -p.amount, newFromBalance)
	if err != nil {
		return domain.TransactionResult{}, fmt.Errorf("insert debit entry: %w", err)
	}

	creditEntry, err := insertLedgerEntry(ctx, tx, ledgerTx.ID, toAcc.ID, domain.EntryDirectionCredit, p.amount, p.amount, newToBalance)
	if err != nil {
		return domain.TransactionResult{}, fmt.Errorf("insert credit entry: %w", err)
	}

	entries := []domain.LedgerEntry{debitEntry, creditEntry}
	if !domain.IsBalancedEntries(entries) {
		return domain.TransactionResult{}, errors.New("ledger invariant violation: entries do not sum to zero")
	}

	if err := tx.Commit(ctx); err != nil {
		return domain.TransactionResult{}, fmt.Errorf("commit ledger tx: %w", err)
	}

	return domain.TransactionResult{
		Transaction: ledgerTx,
		Entries:     entries,
	}, nil
}

func lockTwoAccounts(ctx context.Context, tx pgx.Tx, firstID, secondID uuid.UUID) (map[uuid.UUID]domain.Account, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, owner_name, account_type, TRIM(currency), balance, status, created_at, updated_at
		FROM accounts
		WHERE id IN ($1, $2)
		ORDER BY id ASC
		FOR UPDATE
	`, firstID, secondID)
	if err != nil {
		return nil, fmt.Errorf("lock accounts for update: %w", err)
	}
	defer rows.Close()

	accounts := make(map[uuid.UUID]domain.Account, 2)
	for rows.Next() {
		var acc domain.Account
		if err := rows.Scan(
			&acc.ID,
			&acc.OwnerName,
			&acc.AccountType,
			&acc.Currency,
			&acc.Balance,
			&acc.Status,
			&acc.CreatedAt,
			&acc.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan locked account: %w", err)
		}
		accounts[acc.ID] = acc
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate locked accounts: %w", err)
	}
	return accounts, nil
}

func insertLedgerEntry(
	ctx context.Context,
	tx pgx.Tx,
	txID, accountID uuid.UUID,
	direction domain.EntryDirection,
	amount, signedAmount, balanceAfter int64,
) (domain.LedgerEntry, error) {
	var entry domain.LedgerEntry
	err := tx.QueryRow(ctx, `
		INSERT INTO ledger_entries (id, transaction_id, account_id, direction, amount, signed_amount, balance_after)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id, transaction_id, account_id, direction, amount, signed_amount, balance_after, created_at
	`, uuid.New(), txID, accountID, direction, amount, signedAmount, balanceAfter).Scan(
		&entry.ID,
		&entry.TransactionID,
		&entry.AccountID,
		&entry.Direction,
		&entry.Amount,
		&entry.SignedAmount,
		&entry.BalanceAfter,
		&entry.CreatedAt,
	)
	if err != nil {
		return domain.LedgerEntry{}, err
	}
	return entry, nil
}

// VerifyGlobalInvariant computes the sum of all account balances and all signed ledger entries.
// Under strict double-entry accounting, both sums must ALWAYS equal 0.
func (r *LedgerRepository) VerifyGlobalInvariant(ctx context.Context) (int64, int64, error) {
	var accountSum int64
	if err := r.pool.QueryRow(ctx, `SELECT COALESCE(SUM(balance), 0) FROM accounts`).Scan(&accountSum); err != nil {
		return 0, 0, fmt.Errorf("sum account balances: %w", err)
	}

	var entrySum int64
	if err := r.pool.QueryRow(ctx, `SELECT COALESCE(SUM(signed_amount), 0) FROM ledger_entries`).Scan(&entrySum); err != nil {
		return 0, 0, fmt.Errorf("sum ledger entries: %w", err)
	}

	return accountSum, entrySum, nil
}
