package domain

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

type AccountType string

const (
	AccountTypeUser   AccountType = "USER"
	AccountTypeSystem AccountType = "SYSTEM"
)

type AccountStatus string

const (
	AccountStatusActive AccountStatus = "ACTIVE"
	AccountStatusFrozen AccountStatus = "FROZEN"
)

type TxType string

const (
	TxTypeTopUp    TxType = "TOPUP"
	TxTypeTransfer TxType = "TRANSFER"
	TxTypeRefund   TxType = "REFUND"
)

type TxStatus string

const (
	TxStatusCompleted TxStatus = "COMPLETED"
	TxStatusFailed    TxStatus = "FAILED"
)

type EntryDirection string

const (
	EntryDirectionDebit  EntryDirection = "DEBIT"
	EntryDirectionCredit EntryDirection = "CREDIT"
)

// SystemTreasuryIDIDR is the deterministic counterpart account for IDR top-ups
// so that SUM(balance) across all accounts always remains strictly zero.
var SystemTreasuryIDIDR = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// Account represents a user or system wallet with integer minor-unit balance (BIGINT).
type Account struct {
	ID          uuid.UUID     `json:"id"`
	OwnerName   string        `json:"owner_name"`
	AccountType AccountType   `json:"account_type"`
	Currency    string        `json:"currency"`
	Balance     int64         `json:"balance"`
	Status      AccountStatus `json:"status"`
	CreatedAt   time.Time     `json:"created_at"`
	UpdatedAt   time.Time     `json:"updated_at"`
}

// LedgerTransaction is the immutable header for a financial movement.
type LedgerTransaction struct {
	ID             uuid.UUID      `json:"id"`
	IdempotencyKey string         `json:"idempotency_key"`
	TxType         TxType         `json:"tx_type"`
	ReferenceTxID  *uuid.UUID     `json:"reference_tx_id,omitempty"`
	Amount         int64          `json:"amount"`
	Currency       string         `json:"currency"`
	Status         TxStatus       `json:"status"`
	Metadata       map[string]any `json:"metadata,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
}

// LedgerEntry is a single append-only DEBIT or CREDIT leg belonging to a LedgerTransaction.
type LedgerEntry struct {
	ID            uuid.UUID      `json:"id"`
	TransactionID uuid.UUID      `json:"transaction_id"`
	AccountID     uuid.UUID      `json:"account_id"`
	Direction     EntryDirection `json:"direction"`
	Amount        int64          `json:"amount"`
	SignedAmount  int64          `json:"signed_amount"`
	BalanceAfter  int64          `json:"balance_after"`
	CreatedAt     time.Time      `json:"created_at"`
}

// TransactionResult bundles a committed transaction with its balanced double-entry legs.
type TransactionResult struct {
	Transaction LedgerTransaction `json:"transaction"`
	Entries     []LedgerEntry     `json:"entries"`
}

// LedgerCursor encodes the (created_at, id) keyset boundary for stable O(log N) pagination.
type LedgerCursor struct {
	CreatedAt time.Time `json:"created_at"`
	ID        uuid.UUID `json:"id"`
}

// Encode serializes a LedgerCursor into an opaque URL-safe Base64 token.
func (c LedgerCursor) Encode() string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// DecodeLedgerCursor parses a Base64 cursor token back into a LedgerCursor.
func DecodeLedgerCursor(token string) (LedgerCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return LedgerCursor{}, ErrInvalidCursor
	}
	var c LedgerCursor
	if err := json.Unmarshal(raw, &c); err != nil {
		return LedgerCursor{}, ErrInvalidCursor
	}
	if c.CreatedAt.IsZero() || c.ID == uuid.Nil {
		return LedgerCursor{}, ErrInvalidCursor
	}
	return c, nil
}

// LedgerPage represents a cursor-paginated slice of immutable ledger entries for an account.
type LedgerPage struct {
	AccountID  uuid.UUID     `json:"account_id"`
	Items      []LedgerEntry `json:"items"`
	NextCursor string        `json:"next_cursor,omitempty"`
	HasMore    bool          `json:"has_more"`
}

// SortAccountIDsForLock returns two UUIDs in deterministic ascending byte order.
// Acquiring PostgreSQL row locks (SELECT ... FOR UPDATE) in a globally consistent
// order prevents circular wait deadlocks when A->B and B->A run concurrently.
func SortAccountIDsForLock(a, b uuid.UUID) (uuid.UUID, uuid.UUID) {
	if bytes.Compare(a[:], b[:]) <= 0 {
		return a, b
	}
	return b, a
}

// IsBalancedEntries verifies the fundamental double-entry invariant:
// there are at least 2 legs and the sum of signed amounts equals 0.
func IsBalancedEntries(entries []LedgerEntry) bool {
	if len(entries) < 2 {
		return false
	}
	var sum int64
	for _, e := range entries {
		sum += e.SignedAmount
	}
	return sum == 0
}
