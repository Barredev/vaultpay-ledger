package service

import (
	"context"
	"log/slog"
	"strings"

	"github.com/Barredev/vaultpay-ledger/internal/domain"
	"github.com/Barredev/vaultpay-ledger/internal/repository/postgres"
	redisrepo "github.com/Barredev/vaultpay-ledger/internal/repository/redis"
	"github.com/google/uuid"
)

const (
	defaultLedgerPageLimit = 20
	maxLedgerPageLimit     = 100
)

// LedgerRepository defines the PostgreSQL persistence contract needed by LedgerService.
type LedgerRepository interface {
	CreateAccount(ctx context.Context, ownerName, currency string) (domain.Account, error)
	GetAccountByID(ctx context.Context, id uuid.UUID) (domain.Account, error)
	TopUp(ctx context.Context, params postgres.TopUpParams) (domain.TransactionResult, bool, error)
	Transfer(ctx context.Context, params postgres.TransferParams) (domain.TransactionResult, bool, error)
	Refund(ctx context.Context, params postgres.RefundParams) (domain.TransactionResult, bool, error)
	ListAccountLedger(ctx context.Context, accountID uuid.UUID, cursor *domain.LedgerCursor, limit int) (domain.LedgerPage, error)
}

// IdempotencyCache defines the optional Redis fast-path cache contract.
type IdempotencyCache interface {
	Get(ctx context.Context, key string) (redisrepo.CachedIdempotencyRecord, bool, error)
	Set(ctx context.Context, key string, rec redisrepo.CachedIdempotencyRecord) error
}

// MetricsRecorder defines the optional telemetry sink for financial mutations and cache lookups.
type MetricsRecorder interface {
	ObserveLedgerTransaction(txType domain.TxType, outcome string)
	ObserveIdempotencyCache(result string)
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

// RefundInput holds parameters for refunding an existing TRANSFER transaction.
type RefundInput struct {
	OriginalTransactionID uuid.UUID
	Reason                string
	IdempotencyKey        string
}

// LedgerService enforces domain validation rules and coordinates two-layer idempotency
// (Redis fast-path + PostgreSQL authoritative source of truth).
type LedgerService struct {
	repo    LedgerRepository
	cache   IdempotencyCache
	logger  *slog.Logger
	metrics MetricsRecorder
}

// NewLedgerService creates a new LedgerService. cache and logger may be nil.
func NewLedgerService(repo LedgerRepository, cache IdempotencyCache, logger *slog.Logger) *LedgerService {
	return &LedgerService{
		repo:   repo,
		cache:  cache,
		logger: logger,
	}
}

// WithMetrics attaches an optional MetricsRecorder to track transaction and cache telemetry.
func (s *LedgerService) WithMetrics(m MetricsRecorder) *LedgerService {
	s.metrics = m
	return s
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

func (s *LedgerService) TopUp(ctx context.Context, in TopUpInput) (res domain.TransactionResult, replayed bool, err error) {
	defer func() {
		s.observeTxOutcome(domain.TxTypeTopUp, replayed, err)
	}()

	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		return domain.TransactionResult{}, false, domain.ErrMissingIdempotencyKey
	}
	if in.Amount <= 0 {
		return domain.TransactionResult{}, false, domain.ErrInvalidAmount
	}

	currency, err := normalizeCurrency(in.Currency)
	if err != nil {
		return domain.TransactionResult{}, false, err
	}

	reqHash, err := HashRequest("TOPUP", struct {
		AccountID uuid.UUID      `json:"account_id"`
		Amount    int64          `json:"amount"`
		Currency  string         `json:"currency"`
		Metadata  map[string]any `json:"metadata,omitempty"`
	}{
		AccountID: in.AccountID,
		Amount:    in.Amount,
		Currency:  currency,
		Metadata:  in.Metadata,
	})
	if err != nil {
		return domain.TransactionResult{}, false, err
	}

	return s.runWithRedisFastPath(ctx, key, reqHash, func(ctx context.Context) (domain.TransactionResult, bool, error) {
		return s.repo.TopUp(ctx, postgres.TopUpParams{
			AccountID:      in.AccountID,
			Amount:         in.Amount,
			Currency:       currency,
			IdempotencyKey: key,
			RequestHash:    reqHash,
			Metadata:       in.Metadata,
		})
	})
}

func (s *LedgerService) Transfer(ctx context.Context, in TransferInput) (res domain.TransactionResult, replayed bool, err error) {
	defer func() {
		s.observeTxOutcome(domain.TxTypeTransfer, replayed, err)
	}()

	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		return domain.TransactionResult{}, false, domain.ErrMissingIdempotencyKey
	}
	if in.Amount <= 0 {
		return domain.TransactionResult{}, false, domain.ErrInvalidAmount
	}
	if in.FromAccountID == in.ToAccountID {
		return domain.TransactionResult{}, false, domain.ErrSameAccountTransfer
	}

	currency, err := normalizeCurrency(in.Currency)
	if err != nil {
		return domain.TransactionResult{}, false, err
	}

	reqHash, err := HashRequest("TRANSFER", struct {
		FromAccountID uuid.UUID      `json:"from_account_id"`
		ToAccountID   uuid.UUID      `json:"to_account_id"`
		Amount        int64          `json:"amount"`
		Currency      string         `json:"currency"`
		Metadata      map[string]any `json:"metadata,omitempty"`
	}{
		FromAccountID: in.FromAccountID,
		ToAccountID:   in.ToAccountID,
		Amount:        in.Amount,
		Currency:      currency,
		Metadata:      in.Metadata,
	})
	if err != nil {
		return domain.TransactionResult{}, false, err
	}

	return s.runWithRedisFastPath(ctx, key, reqHash, func(ctx context.Context) (domain.TransactionResult, bool, error) {
		return s.repo.Transfer(ctx, postgres.TransferParams{
			FromAccountID:  in.FromAccountID,
			ToAccountID:    in.ToAccountID,
			Amount:         in.Amount,
			Currency:       currency,
			IdempotencyKey: key,
			RequestHash:    reqHash,
			Metadata:       in.Metadata,
		})
	})
}

func (s *LedgerService) Refund(ctx context.Context, in RefundInput) (res domain.TransactionResult, replayed bool, err error) {
	defer func() {
		s.observeTxOutcome(domain.TxTypeRefund, replayed, err)
	}()

	key := strings.TrimSpace(in.IdempotencyKey)
	if key == "" {
		return domain.TransactionResult{}, false, domain.ErrMissingIdempotencyKey
	}
	if in.OriginalTransactionID == uuid.Nil {
		return domain.TransactionResult{}, false, domain.ErrInvalidUUID
	}

	reason := strings.TrimSpace(in.Reason)
	reqHash, err := HashRequest("REFUND", struct {
		OriginalTransactionID uuid.UUID `json:"original_transaction_id"`
		Reason                string    `json:"reason,omitempty"`
	}{
		OriginalTransactionID: in.OriginalTransactionID,
		Reason:                reason,
	})
	if err != nil {
		return domain.TransactionResult{}, false, err
	}

	return s.runWithRedisFastPath(ctx, key, reqHash, func(ctx context.Context) (domain.TransactionResult, bool, error) {
		return s.repo.Refund(ctx, postgres.RefundParams{
			OriginalTransactionID: in.OriginalTransactionID,
			Reason:                reason,
			IdempotencyKey:        key,
			RequestHash:           reqHash,
		})
	})
}

func (s *LedgerService) ListAccountLedger(ctx context.Context, accountID uuid.UUID, cursorToken string, limit int) (domain.LedgerPage, error) {
	if limit == 0 {
		limit = defaultLedgerPageLimit
	}
	if limit < 1 || limit > maxLedgerPageLimit {
		return domain.LedgerPage{}, domain.ErrInvalidLimit
	}

	var cursor *domain.LedgerCursor
	if trimmed := strings.TrimSpace(cursorToken); trimmed != "" {
		decoded, err := domain.DecodeLedgerCursor(trimmed)
		if err != nil {
			return domain.LedgerPage{}, err
		}
		cursor = &decoded
	}

	return s.repo.ListAccountLedger(ctx, accountID, cursor, limit)
}

func (s *LedgerService) runWithRedisFastPath(
	ctx context.Context,
	key, reqHash string,
	exec func(ctx context.Context) (domain.TransactionResult, bool, error),
) (domain.TransactionResult, bool, error) {
	// Layer 1: Redis fast-path (best-effort — degrades gracefully to Postgres on Redis errors).
	if s.cache != nil {
		cached, hit, err := s.cache.Get(ctx, key)
		if err != nil {
			s.observeCache("error")
			if s.logger != nil {
				s.logger.Warn("redis idempotency lookup failed, falling back to postgres", slog.Any("error", err))
			}
		} else if hit {
			s.observeCache("hit")
			if cached.RequestHash != reqHash {
				return domain.TransactionResult{}, false, domain.ErrIdempotencyKeyConflict
			}
			return cached.Result, true, nil
		} else {
			s.observeCache("miss")
		}
	}

	// Layer 2: PostgreSQL authoritative ACID transaction + idempotency_records.
	res, replayed, err := exec(ctx)
	if err != nil {
		return domain.TransactionResult{}, false, err
	}

	// Warm Redis cache for future retries (best-effort; never fail an already committed transaction).
	if s.cache != nil {
		if cacheErr := s.cache.Set(ctx, key, redisrepo.CachedIdempotencyRecord{
			RequestHash: reqHash,
			Result:      res,
		}); cacheErr != nil && s.logger != nil {
			s.logger.Warn("redis idempotency cache write failed", slog.Any("error", cacheErr))
		}
	}

	return res, replayed, nil
}

func (s *LedgerService) observeTxOutcome(txType domain.TxType, replayed bool, err error) {
	if s.metrics == nil {
		return
	}
	outcome := "committed"
	if err != nil {
		outcome = "failed"
	} else if replayed {
		outcome = "replayed"
	}
	s.metrics.ObserveLedgerTransaction(txType, outcome)
}

func (s *LedgerService) observeCache(result string) {
	if s.metrics == nil {
		return
	}
	s.metrics.ObserveIdempotencyCache(result)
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
