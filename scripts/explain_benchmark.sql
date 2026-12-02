-- Reproducible SQL Query Tuning & Pagination Benchmark (200,000 ledger_entries)
--
-- Runs directly against PostgreSQL to measure REAL EXPLAIN (ANALYZE, BUFFERS) plans:
--   1. Deep naive OFFSET pagination (OFFSET 45000 LIMIT 21) WITH composite index
--   2. Keyset / cursor pagination at the exact same depth (row 45,000) WITH composite index
--   3. Keyset pagination WITHOUT idx_ledger_entries_account_cursor (dropped inside rolled-back tx)
--
-- All synthetic benchmark rows are deleted at the end so the database remains clean.

\set ON_ERROR_STOP on
\timing off

-- Deterministic UUIDs isolated for benchmark seeding & cleanup.
\set alice_id '11111111-1111-1111-1111-111111111111'
\set bob_id   '22222222-2222-2222-2222-222222222222'
\set noise_a  '33333333-3333-3333-3333-333333333333'
\set noise_b  '44444444-4444-4444-4444-444444444444'

\echo '=== [0] Cleaning up any previous benchmark data ==='
DELETE FROM ledger_entries WHERE account_id IN (:'alice_id', :'bob_id', :'noise_a', :'noise_b');
DELETE FROM ledger_transactions WHERE idempotency_key LIKE 'bench-explain-%';
DELETE FROM accounts WHERE id IN (:'alice_id', :'bob_id', :'noise_a', :'noise_b');

\echo '=== [1] Seeding 100,000 balanced transactions (200,000 ledger_entries) ==='
INSERT INTO accounts (id, owner_name, account_type, currency, balance, status) VALUES
    (:'alice_id', 'Benchmark Alice', 'USER', 'IDR', 50000000, 'ACTIVE'),
    (:'bob_id',   'Benchmark Bob',   'USER', 'IDR', 50000000, 'ACTIVE'),
    (:'noise_a',  'Benchmark NoiseA','USER', 'IDR', 50000000, 'ACTIVE'),
    (:'noise_b',  'Benchmark NoiseB','USER', 'IDR', 50000000, 'ACTIVE');

-- 50,000 transactions between Alice & Bob (100,000 entries: 50,000 for Alice, 50,000 for Bob)
-- + 50,000 background transactions between NoiseA & NoiseB (100,000 entries) = 200,000 total entries.
WITH seq AS (
    SELECT
        g,
        (md5('bench-tx-' || g::text))::uuid AS tx_id,
        (md5('bench-deb-' || g::text))::uuid AS deb_id,
        (md5('bench-crd-' || g::text))::uuid AS crd_id,
        TIMESTAMPTZ '2026-01-01 00:00:00+00' + (g * INTERVAL '1 second') AS ts,
        CASE WHEN g <= 50000 THEN :'alice_id'::uuid ELSE :'noise_a'::uuid END AS from_acc,
        CASE WHEN g <= 50000 THEN :'bob_id'::uuid   ELSE :'noise_b'::uuid END AS to_acc
    FROM generate_series(1, 100000) AS g
),
ins_tx AS (
    INSERT INTO ledger_transactions (id, idempotency_key, tx_type, amount, currency, status, metadata, created_at)
    SELECT tx_id, 'bench-explain-' || g::text, 'TRANSFER', 1000, 'IDR', 'COMPLETED', '{}'::jsonb, ts
    FROM seq
    RETURNING id
)
INSERT INTO ledger_entries (id, transaction_id, account_id, direction, amount, signed_amount, balance_after, created_at)
SELECT deb_id, tx_id, from_acc, 'DEBIT', 1000, -1000, 50000000, ts FROM seq
UNION ALL
SELECT crd_id, tx_id, to_acc, 'CREDIT', 1000, 1000, 50000000, ts FROM seq;

VACUUM ANALYZE ledger_entries;

SELECT
    COUNT(*) AS total_ledger_entries,
    COUNT(*) FILTER (WHERE account_id = :'alice_id') AS alice_entries
FROM ledger_entries;

-- Capture the exact (created_at, id) keyset boundary at depth 45,000 for Alice.
SELECT created_at AS cursor_ts, id AS cursor_id
FROM ledger_entries
WHERE account_id = :'alice_id'
ORDER BY created_at DESC, id DESC
OFFSET 44999 LIMIT 1
\gset

\echo ''
\echo '=== [2] EXPERIMENT A: Deep OFFSET Pagination (OFFSET 45000 LIMIT 21, WITH composite index) ==='
EXPLAIN (ANALYZE, BUFFERS)
SELECT id, transaction_id, account_id, direction, amount, signed_amount, balance_after, created_at
FROM ledger_entries
WHERE account_id = :'alice_id'
ORDER BY created_at DESC, id DESC
OFFSET 45000 LIMIT 21;

\echo ''
\echo '=== [3] EXPERIMENT B: Keyset / Cursor Pagination at exact depth 45,000 (WITH composite index) ==='
EXPLAIN (ANALYZE, BUFFERS)
SELECT id, transaction_id, account_id, direction, amount, signed_amount, balance_after, created_at
FROM ledger_entries
WHERE account_id = :'alice_id'
  AND (created_at, id) < (:'cursor_ts'::timestamptz, :'cursor_id'::uuid)
ORDER BY created_at DESC, id DESC
LIMIT 21;

\echo ''
\echo '=== [4] EXPERIMENT C: Same Keyset Query WITHOUT idx_ledger_entries_account_cursor (rolled-back DDL tx) ==='
BEGIN;
DROP INDEX idx_ledger_entries_account_cursor;
EXPLAIN (ANALYZE, BUFFERS)
SELECT id, transaction_id, account_id, direction, amount, signed_amount, balance_after, created_at
FROM ledger_entries
WHERE account_id = :'alice_id'
  AND (created_at, id) < (:'cursor_ts'::timestamptz, :'cursor_id'::uuid)
ORDER BY created_at DESC, id DESC
LIMIT 21;
ROLLBACK;

\echo ''
\echo '=== [5] Cleaning up synthetic benchmark rows & verifying global double-entry invariant ==='
DELETE FROM ledger_entries WHERE account_id IN (:'alice_id', :'bob_id', :'noise_a', :'noise_b');
DELETE FROM ledger_transactions WHERE idempotency_key LIKE 'bench-explain-%';
DELETE FROM accounts WHERE id IN (:'alice_id', :'bob_id', :'noise_a', :'noise_b');
VACUUM ANALYZE ledger_entries;

SELECT
    COALESCE((SELECT SUM(balance) FROM accounts), 0) AS global_account_balance_sum,
    COALESCE((SELECT SUM(signed_amount) FROM ledger_entries), 0) AS global_ledger_entry_sum;
