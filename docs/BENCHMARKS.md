# VaultPay Ledger — Performance & SQL Query Tuning Benchmarks

This document records **real, reproducible measurements** executed against live PostgreSQL 16, Redis 7, and the Go `vaultpay-ledger` HTTP service.

---

## 1. PostgreSQL Query Tuning: Keyset/Cursor Pagination vs `OFFSET` vs Unindexed Scan

### Workload & Schema
- **Dataset:** `200,984` rows in `ledger_entries` (`50,000` entries belonging to target account `11111111-1111-1111-1111-111111111111`, balanced double-entry legs across `100,000` seeded transactions + `VACUUM ANALYZE`).
- **Composite Index:**
  ```sql
  CREATE INDEX idx_ledger_entries_account_cursor
      ON ledger_entries (account_id, created_at DESC, id DESC);
  ```
- **Reproduce locally:**
  ```bash
  docker exec -i vaultpay-postgres psql -U vaultpay -d vaultpay < scripts/explain_benchmark.sql
  ```

### Summary Comparison (Page Size = `21` at Depth `45,000`)

| Strategy | PostgreSQL Plan | Rows Inspected | Shared Buffer Hits (8 KB pages) | Execution Time | Improvement |
| :--- | :--- | ---: | ---: | ---: | :--- |
| **C. Unindexed** *(composite index dropped in rolled-back tx)* | `Parallel Seq Scan` + `Sort (top-N heapsort)` + `Gather Merge` | ~200,984 | **2,911** (~23.3 MB) | **48.038 ms** | Baseline (`1.0x`) |
| **A. Naive `OFFSET 45000`** *(with composite index)* | `Index Scan` (reads & discards 45,000 rows) | **45,021** | **1,217** (~9.7 MB) | **24.569 ms** | `2.0x` faster |
| **B. Keyset / Cursor `(created_at, id) < ($2, $3)`** *(production query)* | Direct B-tree `Index Scan` seek | **21** | **4** (~32 KB) | **0.259 ms** | **`185.5x` faster vs unindexed / `94.9x` faster vs `OFFSET` (`304x` fewer page hits)** |

### Key Takeaways
1. **Why `OFFSET` degrades linearly ($O(N)$):** Even *with* the composite index present, `OFFSET 45000 LIMIT 21` must traverse and discard all 45,000 preceding index entries (`rows=45021`, `1,217` buffer hits, `24.569 ms`). On a 10M-row wallet ledger, deep `OFFSET` queries saturate shared buffers and CPU.
2. **Why Keyset/Cursor pagination stays $O(\log N)$:** The row-value predicate `WHERE account_id = $1 AND (created_at, id) < ($2, $3)` lets PostgreSQL descend the B-tree directly to row 45,001 in **4 buffer hits** and **0.259 ms** — constant work regardless of page depth, with zero duplicate/skipped rows when new transactions arrive mid-scroll.
3. **Why composite column order matters:** `(account_id, created_at DESC, id DESC)` satisfies equality filtering on `account_id`, keyset comparison on `(created_at, id)`, and final `ORDER BY created_at DESC, id DESC` without any in-memory sort step.

### Verbatim `EXPLAIN (ANALYZE, BUFFERS)` Plans

#### Experiment A — Deep `OFFSET 45000 LIMIT 21` (With Composite Index)
```text
 Limit  (cost=10102.64..10107.35 rows=21 width=86) (actual time=24.436..24.447 rows=21 loops=1)
   Buffers: shared hit=1217
   ->  Index Scan using idx_ledger_entries_account_cursor on ledger_entries  (cost=0.42..11182.67 rows=49811 width=86) (actual time=0.073..20.065 rows=45021 loops=1)
         Index Cond: (account_id = '11111111-1111-1111-1111-111111111111'::uuid)
         Buffers: shared hit=1217
 Planning:
   Buffers: shared hit=19
 Planning Time: 0.871 ms
 Execution Time: 24.569 ms
```

#### Experiment B — Keyset Cursor `(created_at, id) < ($2, $3) LIMIT 21` (With Composite Index)
```text
 Limit  (cost=0.42..40.08 rows=21 width=86) (actual time=0.055..0.067 rows=21 loops=1)
   Buffers: shared hit=4
   ->  Index Scan using idx_ledger_entries_account_cursor on ledger_entries  (cost=0.42..4731.73 rows=2505 width=86) (actual time=0.054..0.061 rows=21 loops=1)
         Index Cond: ((account_id = '11111111-1111-1111-1111-111111111111'::uuid) AND (ROW(created_at, id) < ROW('2026-01-01 01:23:21+00'::timestamp with time zone, '7ecf6440-b23f-e0f1-a68b-fcbb2da9292a'::uuid)))
         Buffers: shared hit=4
 Planning Time: 0.161 ms
 Execution Time: 0.259 ms
```

#### Experiment C — Same Keyset Query Without Composite Index (Rolled-Back DDL Transaction)
```text
 Limit  (cost=6003.70..6006.12 rows=21 width=86) (actual time=33.565..47.893 rows=21 loops=1)
   Buffers: shared hit=2911
   ->  Gather Merge  (cost=6003.70..6173.21 rows=1474 width=86) (actual time=33.563..47.884 rows=21 loops=1)
         Workers Planned: 1
         Workers Launched: 1
         Buffers: shared hit=2911
         ->  Sort  (cost=5003.69..5007.38 rows=1474 width=86) (actual time=24.621..24.625 rows=10 loops=2)
               Sort Key: created_at DESC, id DESC
               Sort Method: top-N heapsort  Memory: 30kB
               Buffers: shared hit=2911
               Worker 0:  Sort Method: quicksort  Memory: 25kB
               ->  Parallel Seq Scan on ledger_entries  (cost=0.00..4963.95 rows=1474 width=86) (actual time=8.377..23.012 rows=2500 loops=2)
                     Filter: ((account_id = '11111111-1111-1111-1111-111111111111'::uuid) AND (ROW(created_at, id) < ROW('2026-01-01 01:23:21+00'::timestamp with time zone, '7ecf6440-b23f-e0f1-a68b-fcbb2da9292a'::uuid)))
                     Rows Removed by Filter: 97992
                     Buffers: shared hit=2895
 Planning:
   Buffers: shared hit=4
 Planning Time: 0.502 ms
 Execution Time: 48.038 ms
```

---

## 2. High-Contention Bidirectional Transfer & Deadlock Stress Benchmark

### Go Worker-Pool Stress Generator (`cmd/loadgen`)
Worst-case hot-account contention: **32 concurrent workers** firing **200 bidirectional transfers** (`100 A→B` + `100 B→A`) simultaneously against the **same two accounts**.

```bash
go run ./cmd/loadgen -target http://localhost:8080 -workers 32 -pairs 100 -amount 1000
```

| Metric | Measured Result | Notes |
| :--- | :--- | :--- |
| **Total Requests** | `200` (`100 A→B` + `100 B→A`) | Worst-case single hot-pair row-lock serialization |
| **HTTP 201 Succeeded** | `200 / 200` (**100%**) | `0` HTTP 5xx, `0` PostgreSQL deadlocks (`40P01`) |
| **Throughput (Single Hot Pair)** | `50.02 req/s` | Serialized safely by `ORDER BY id ASC FOR UPDATE` |
| **Latency (`min` / `p50` / `p95` / `p99` / `max`)** | `61.98 ms` / `547.87 ms` / `804.82 ms` / `899.33 ms` / `917.85 ms` | Queueing delay under 32-way contention on 1 pair |
| **Balance Conservation** | **PASS** (`Alice == initial`, `Bob == initial`) | Zero drift; `SUM(accounts.balance) == 0` globally |

### Automated Concurrency & Correctness Suite (`go test -race`)

| Test Case | Concurrency | Verified Guarantee |
| :--- | :--- | :--- |
| `TestConcurrency_PreventDoubleSpend` | 50 goroutines (`10,000` IDR each on `100,000` balance) | Exactly **10 pass**, **40 `ErrInsufficientFunds`**, final balance `0`, global sum `0` |
| `TestConcurrency_DeadlockFreeOppositeTransfers` | 100 goroutines (`50 A→B` + `50 B→A`) | **100/100 pass**, **0 deadlocks (`40P01`)**, exact balance conservation |
| `TestConcurrency_IdenticalIdempotencyKeyStorm` | 30 goroutines sharing 1 `Idempotency-Key` | **1 fresh commit**, **29 replayed**, **1 unique Transaction ID** |
| `TestConcurrency_ConcurrentDoubleRefundStorm` | 20 goroutines with 20 distinct keys on 1 transfer | **1 refund committed**, **19 `ErrAlreadyRefunded`** (`FOR UPDATE` + `UNIQUE(reference_tx_id)`) |
| `TestSlidingWindowRateLimiter_AtomicUnderConcurrency` | 25 goroutines against Redis Lua limit `7` | Exactly **7 allowed**, **18 rejected** (0 TOCTOU races) |

### Running `k6` Load Tests
For multi-scenario HTTP load testing (bidirectional transfers + idempotency retry storm + conservation check):
```bash
# Start full stack with rate limit relaxed for raw throughput testing:
RATE_LIMIT_ENABLED=false docker compose up --build -d

# Run k6 benchmark:
k6 run -e BASE_URL=http://localhost:8080 -e VUS=16 -e DURATION=20s loadtest/transfer_benchmark.js
```

---

## 3. Container & Observability Footprint
- **Multi-stage Docker Image (`vaultpay-ledger-api`):** **`39.4 MB`** (`golang:1.27-alpine` builder → `alpine:3.21` non-root runtime running static binary with `-trimpath -ldflags="-s -w"`).
- **Live Prometheus Scrape:** Verified via `docker compose up --build -d --wait` (`api` container healthy on `:8080`, Prometheus container on `:9090` actively scraping `http://api:8080/metrics` with `up{job="vaultpay-api"} == 1`).
