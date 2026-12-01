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
	RequestHash    string
	Metadata       map[string]any
}

// TransferParams carries validated inputs for a peer-to-peer wallet transfer.
type TransferParams struct {
	FromAccountID  uuid.UUID
	ToAccountID    uuid.UUID
	Amount         int64
	Currency       string
	IdempotencyKey string
	RequestHash    string
	Metadata       map[string]any
}

// RefundParams carries validated inputs for refunding a previous TRANSFER transaction.
type RefundParams struct {
	OriginalTransactionID uuid.UUID
	Reason                string
	IdempotencyKey        string
	RequestHash           string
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
// Returns (result, replayed, error) where replayed=true indicates an idempotent replay.
func (r *LedgerRepository) TopUp(ctx context.Context, params TopUpParams) (domain.TransactionResult, bool, error) {
	return r.executeIdempotent(ctx, params.IdempotencyKey, params.RequestHash, func(ctx context.Context, tx pgx.Tx) (domain.TransactionResult, error) {
		return executeTwoLegMovementInTx(ctx, tx, movementParams{
			txType:                   domain.TxTypeTopUp,
			fromAccountID:            domain.SystemTreasuryIDIDR,
			toAccountID:              params.AccountID,
			amount:                   params.Amount,
			currency:                 params.Currency,
			idempotencyKey:           params.IdempotencyKey,
			metadata:                 params.Metadata,
			requireNonNegativeSender: false, // SYSTEM_TREASURY is allowed to go negative (liability offset).
		})
	})
}

// Transfer moves funds atomically from one user wallet to another with consistent
// lock ordering so concurrent opposite-direction transfers (A->B & B->A) never deadlock.
func (r *LedgerRepository) Transfer(ctx context.Context, params TransferParams) (domain.TransactionResult, bool, error) {
	return r.executeIdempotent(ctx, params.IdempotencyKey, params.RequestHash, func(ctx context.Context, tx pgx.Tx) (domain.TransactionResult, error) {
		return executeTwoLegMovementInTx(ctx, tx, movementParams{
			txType:                   domain.TxTypeTransfer,
			fromAccountID:            params.FromAccountID,
			toAccountID:              params.ToAccountID,
			amount:                   params.Amount,
			currency:                 params.Currency,
			idempotencyKey:           params.IdempotencyKey,
			metadata:                 params.Metadata,
			requireNonNegativeSender: true,
		})
	})
}

// Refund reverses an existing TRANSFER transaction atomically by debiting the original recipient
// and crediting the original sender. Protected against double-refund by a UNIQUE constraint on
// ledger_transactions.reference_tx_id.
func (r *LedgerRepository) Refund(ctx context.Context, params RefundParams) (domain.TransactionResult, bool, error) {
	return r.executeIdempotent(ctx, params.IdempotencyKey, params.RequestHash, func(ctx context.Context, tx pgx.Tx) (domain.TransactionResult, error) {
		var origTx struct {
			ID       uuid.UUID
			TxType   domain.TxType
			Amount   int64
			Currency string
			Status   domain.TxStatus
		}

		err := tx.QueryRow(ctx, `
			SELECT id, tx_type, amount, TRIM(currency), status
			FROM ledger_transactions
			WHERE id = $1
			FOR UPDATE
		`, params.OriginalTransactionID).Scan(
			&origTx.ID,
			&origTx.TxType,
			&origTx.Amount,
			&origTx.Currency,
			&origTx.Status,
		)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.TransactionResult{}, domain.ErrTransactionNotFound
			}
			return domain.TransactionResult{}, fmt.Errorf("select original transaction: %w", err)
		}

		if origTx.TxType != domain.TxTypeTransfer {
			return domain.TransactionResult{}, domain.ErrTransactionNotRefundable
		}

		// Fast pre-check before acquiring account locks (DB UNIQUE index on reference_tx_id still enforces strictness under concurrency).
		var alreadyRefunded bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM ledger_transactions WHERE reference_tx_id = $1)`,
			origTx.ID,
		).Scan(&alreadyRefunded); err != nil {
			return domain.TransactionResult{}, fmt.Errorf("check existing refund: %w", err)
		}
		if alreadyRefunded {
			return domain.TransactionResult{}, domain.ErrAlreadyRefunded
		}

		// Resolve original sender (DEBIT leg) and original recipient (CREDIT leg).
		rows, err := tx.Query(ctx, `
			SELECT account_id, direction
			FROM ledger_entries
			WHERE transaction_id = $1
		`, origTx.ID)
		if err != nil {
			return domain.TransactionResult{}, fmt.Errorf("query original ledger entries: %w", err)
		}
		defer rows.Close()

		var originalSenderID, originalRecipientID uuid.UUID
		for rows.Next() {
			var accID uuid.UUID
			var dir domain.EntryDirection
			if err := rows.Scan(&accID, &dir); err != nil {
				return domain.TransactionResult{}, fmt.Errorf("scan original entry: %w", err)
			}
			switch dir {
			case domain.EntryDirectionDebit:
				originalSenderID = accID
			case domain.EntryDirectionCredit:
				originalRecipientID = accID
			}
		}
		if err := rows.Err(); err != nil {
			return domain.TransactionResult{}, fmt.Errorf("iterate original entries: %w", err)
		}
		if originalSenderID == uuid.Nil || originalRecipientID == uuid.Nil {
			return domain.TransactionResult{}, fmt.Errorf("corrupt original transaction %s: missing debit/credit legs", origTx.ID)
		}

		meta := map[string]any{
			"original_transaction_id": origTx.ID.String(),
		}
		if strings.TrimSpace(params.Reason) != "" {
			meta["reason"] = strings.TrimSpace(params.Reason)
		}

		return executeTwoLegMovementInTx(ctx, tx, movementParams{
			txType:                   domain.TxTypeRefund,
			fromAccountID:            originalRecipientID, // Money returns FROM original recipient
			toAccountID:              originalSenderID,    // Money returns TO original sender
			amount:                   origTx.Amount,
			currency:                 origTx.Currency,
			idempotencyKey:           params.IdempotencyKey,
			referenceTxID:            &origTx.ID,
			metadata:                 meta,
			requireNonNegativeSender: true,
		})
	})
}

// ListAccountLedger returns immutable ledger entries for an account ordered newest-first
// using keyset/cursor pagination backed by idx_ledger_entries_account_cursor.
func (r *LedgerRepository) ListAccountLedger(
	ctx context.Context,
	accountID uuid.UUID,
	cursor *domain.LedgerCursor,
	limit int,
) (domain.LedgerPage, error) {
	var exists bool
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM accounts WHERE id = $1)`, accountID).Scan(&exists); err != nil {
		return domain.LedgerPage{}, fmt.Errorf("check account exists: %w", err)
	}
	if !exists {
		return domain.LedgerPage{}, domain.ErrAccountNotFound
	}

	// Fetch limit+1 rows so we know whether a next page exists without running COUNT(*).
	fetchLimit := limit + 1

	var (
		rows pgx.Rows
		err  error
	)
	if cursor == nil {
		rows, err = r.pool.Query(ctx, `
			SELECT id, transaction_id, account_id, direction, amount, signed_amount, balance_after, created_at
			FROM ledger_entries
			WHERE account_id = $1
			ORDER BY created_at DESC, id DESC
			LIMIT $2
		`, accountID, fetchLimit)
	} else {
		rows, err = r.pool.Query(ctx, `
			SELECT id, transaction_id, account_id, direction, amount, signed_amount, balance_after, created_at
			FROM ledger_entries
			WHERE account_id = $1
			  AND (created_at, id) < ($2, $3)
			ORDER BY created_at DESC, id DESC
			LIMIT $4
		`, accountID, cursor.CreatedAt, cursor.ID, fetchLimit)
	}
	if err != nil {
		return domain.LedgerPage{}, fmt.Errorf("query account ledger: %w", err)
	}
	defer rows.Close()

	items := make([]domain.LedgerEntry, 0, limit)
	for rows.Next() {
		var e domain.LedgerEntry
		if err := rows.Scan(
			&e.ID,
			&e.TransactionID,
			&e.AccountID,
			&e.Direction,
			&e.Amount,
			&e.SignedAmount,
			&e.BalanceAfter,
			&e.CreatedAt,
		); err != nil {
			return domain.LedgerPage{}, fmt.Errorf("scan ledger entry: %w", err)
		}
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return domain.LedgerPage{}, fmt.Errorf("iterate ledger entries: %w", err)
	}

	hasMore := false
	nextCursor := ""
	if len(items) > limit {
		hasMore = true
		items = items[:limit]
		last := items[len(items)-1]
		nextCursor = domain.LedgerCursor{
			CreatedAt: last.CreatedAt,
			ID:        last.ID,
		}.Encode()
	}

	return domain.LedgerPage{
		AccountID:  accountID,
		Items:      items,
		NextCursor: nextCursor,
		HasMore:    hasMore,
	}, nil
}

// executeIdempotent wraps a financial mutation in a single PostgreSQL ACID transaction together with
// idempotency_records. Because INSERT ... ON CONFLICT DO NOTHING serializes concurrent retries on the
// primary key index, identical concurrent retries wait for Tx1 to commit and then cleanly replay Tx1's
// response without ever double-charging or leaving orphaned PROCESSING locks on crashes.
func (r *LedgerRepository) executeIdempotent(
	ctx context.Context,
	idempotencyKey string,
	requestHash string,
	fn func(ctx context.Context, tx pgx.Tx) (domain.TransactionResult, error),
) (domain.TransactionResult, bool, error) {
	if strings.TrimSpace(requestHash) == "" {
		requestHash = idempotencyKey
	}

	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return domain.TransactionResult{}, false, fmt.Errorf("begin idempotent tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	cmdTag, err := tx.Exec(ctx, `
		INSERT INTO idempotency_records (idempotency_key, request_hash, status, expires_at)
		VALUES ($1, $2, 'PROCESSING', NOW() + INTERVAL '24 hours')
		ON CONFLICT (idempotency_key) DO NOTHING
	`, idempotencyKey, requestHash)
	if err != nil {
		return domain.TransactionResult{}, false, fmt.Errorf("claim idempotency key: %w", err)
	}

	// Key already exists (either previously completed, or just committed by a concurrent identical retry).
	if cmdTag.RowsAffected() == 0 {
		var (
			storedHash string
			status     string
			respBody   []byte
		)
		err := tx.QueryRow(ctx, `
			SELECT request_hash, status, response_body
			FROM idempotency_records
			WHERE idempotency_key = $1
		`, idempotencyKey).Scan(&storedHash, &status, &respBody)
		if err != nil {
			return domain.TransactionResult{}, false, fmt.Errorf("load existing idempotency record: %w", err)
		}

		if storedHash != requestHash {
			return domain.TransactionResult{}, false, domain.ErrIdempotencyKeyConflict
		}
		if status != "COMPLETED" || len(respBody) == 0 {
			return domain.TransactionResult{}, false, domain.ErrIdempotencyInProgress
		}

		var replayed domain.TransactionResult
		if err := json.Unmarshal(respBody, &replayed); err != nil {
			return domain.TransactionResult{}, false, fmt.Errorf("unmarshal replayed response: %w", err)
		}
		return replayed, true, nil
	}

	// We own the key: execute the financial mutation inside the exact same ACID transaction.
	result, err := fn(ctx, tx)
	if err != nil {
		return domain.TransactionResult{}, false, err
	}

	respBytes, err := json.Marshal(result)
	if err != nil {
		return domain.TransactionResult{}, false, fmt.Errorf("marshal transaction result: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE idempotency_records
		SET status = 'COMPLETED', response_code = 201, response_body = $2
		WHERE idempotency_key = $1
	`, idempotencyKey, respBytes); err != nil {
		return domain.TransactionResult{}, false, fmt.Errorf("complete idempotency record: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return domain.TransactionResult{}, false, fmt.Errorf("commit idempotent tx: %w", err)
	}

	return result, false, nil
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

func executeTwoLegMovementInTx(ctx context.Context, tx pgx.Tx, p movementParams) (domain.TransactionResult, error) {
	if p.fromAccountID == p.toAccountID {
		return domain.TransactionResult{}, domain.ErrSameAccountTransfer
	}
	if p.amount <= 0 {
		return domain.TransactionResult{}, domain.ErrInvalidAmount
	}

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

	// Step 3: Insert transaction header (enforces unique idempotency_key & unique reference_tx_id).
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
			if strings.Contains(pgErr.ConstraintName, "reference_tx_id") {
				return domain.TransactionResult{}, domain.ErrAlreadyRefunded
			}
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
