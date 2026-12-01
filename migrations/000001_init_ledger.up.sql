-- Core Double-Entry Ledger Schema for VaultPay Ledger

CREATE TABLE IF NOT EXISTS accounts (
    id           UUID PRIMARY KEY,
    owner_name   TEXT NOT NULL,
    account_type TEXT NOT NULL CHECK (account_type IN ('USER', 'SYSTEM')),
    currency     CHAR(3) NOT NULL DEFAULT 'IDR',
    balance      BIGINT NOT NULL DEFAULT 0,
    status       TEXT NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE', 'FROZEN')),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_user_balance_non_negative CHECK (account_type = 'SYSTEM' OR balance >= 0)
);

CREATE TABLE IF NOT EXISTS ledger_transactions (
    id              UUID PRIMARY KEY,
    idempotency_key TEXT NOT NULL UNIQUE,
    tx_type         TEXT NOT NULL CHECK (tx_type IN ('TOPUP', 'TRANSFER', 'REFUND')),
    reference_tx_id UUID UNIQUE REFERENCES ledger_transactions(id),
    amount          BIGINT NOT NULL CHECK (amount > 0),
    currency        CHAR(3) NOT NULL DEFAULT 'IDR',
    status          TEXT NOT NULL CHECK (status IN ('COMPLETED', 'FAILED')),
    metadata        JSONB NOT NULL DEFAULT '{}'::jsonb,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS ledger_entries (
    id             UUID PRIMARY KEY,
    transaction_id UUID NOT NULL REFERENCES ledger_transactions(id),
    account_id     UUID NOT NULL REFERENCES accounts(id),
    direction      TEXT NOT NULL CHECK (direction IN ('DEBIT', 'CREDIT')),
    amount         BIGINT NOT NULL CHECK (amount > 0),
    signed_amount  BIGINT NOT NULL,
    balance_after  BIGINT NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_signed_amount_direction CHECK (
        (direction = 'DEBIT' AND signed_amount = -amount) OR
        (direction = 'CREDIT' AND signed_amount = amount)
    )
);

-- Composite index optimized for cursor/keyset pagination per account.
CREATE INDEX IF NOT EXISTS idx_ledger_entries_account_cursor
    ON ledger_entries (account_id, created_at DESC, id DESC);

CREATE INDEX IF NOT EXISTS idx_ledger_entries_tx_id
    ON ledger_entries (transaction_id);

CREATE TABLE IF NOT EXISTS idempotency_records (
    idempotency_key TEXT PRIMARY KEY,
    request_hash    TEXT NOT NULL,
    status          TEXT NOT NULL CHECK (status IN ('PROCESSING', 'COMPLETED')),
    response_code   INT,
    response_body   JSONB,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    expires_at      TIMESTAMPTZ NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_idempotency_records_expires_at
    ON idempotency_records (expires_at);

-- Deterministic SYSTEM_TREASURY account for IDR so TOPUP stays 100% double-entry balanced.
INSERT INTO accounts (id, owner_name, account_type, currency, balance, status)
VALUES ('00000000-0000-0000-0000-000000000001', 'SYSTEM_TREASURY_IDR', 'SYSTEM', 'IDR', 0, 'ACTIVE')
ON CONFLICT (id) DO NOTHING;
