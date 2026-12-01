package domain

import "errors"

// Sentinel domain errors allow callers (like HTTP handlers) to map business errors
// cleanly using errors.Is() without leaking database or infrastructure details.
var (
	ErrAccountNotFound          = errors.New("account not found")
	ErrAccountFrozen            = errors.New("account is frozen")
	ErrInsufficientFunds        = errors.New("insufficient funds")
	ErrInvalidAmount            = errors.New("amount must be greater than zero")
	ErrInvalidOwnerName         = errors.New("owner_name must not be empty")
	ErrInvalidCurrency          = errors.New("unsupported currency (currently only IDR is supported)")
	ErrCurrencyMismatch         = errors.New("currency mismatch between accounts or request")
	ErrSameAccountTransfer      = errors.New("source and destination accounts must be different")
	ErrMissingIdempotencyKey    = errors.New("Idempotency-Key header is required")
	ErrDuplicateIdempotencyKey  = errors.New("idempotency key already used")
	ErrIdempotencyKeyConflict   = errors.New("idempotency key reused with a different request payload")
	ErrIdempotencyInProgress    = errors.New("request with this idempotency key is currently in progress")
	ErrTransactionNotFound      = errors.New("transaction not found")
	ErrTransactionNotRefundable = errors.New("only TRANSFER transactions can be refunded")
	ErrAlreadyRefunded          = errors.New("transaction has already been refunded")
	ErrInvalidCursor            = errors.New("invalid pagination cursor")
	ErrInvalidLimit             = errors.New("limit must be between 1 and 100")
	ErrInvalidUUID              = errors.New("invalid UUID format")
)
