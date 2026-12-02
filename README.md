# VaultPay Ledger

[![CI](https://github.com/Barredev/vaultpay-ledger/actions/workflows/ci.yml/badge.svg)](https://github.com/Barredev/vaultpay-ledger/actions/workflows/ci.yml)
![Go](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)
![PostgreSQL](https://img.shields.io/badge/PostgreSQL-16-4169E1?logo=postgresql&logoColor=white)
![Redis](https://img.shields.io/badge/Redis-7-DC382D?logo=redis&logoColor=white)
![Docker](https://img.shields.io/badge/Docker-39.4MB%20Alpine-2496ED?logo=docker&logoColor=white)

> **High-concurrency, idempotent digital wallet & double-entry payment ledger service in Go** — engineered for strict ACID correctness, zero PostgreSQL deadlocks under bidirectional contention, two-layer idempotency, atomic Redis Lua rate limiting, Prometheus observability, and `O(log N)` keyset pagination.

---

## Why VaultPay Ledger Exists

Naive wallet backends run `UPDATE accounts SET balance = balance - 100`. Under real-world fintech concurrency (e.g., high-volume ride-hailing/wallet platforms), that approach breaks in four well-known failure modes:

| Failure Mode | Naive Wallet Bug | VaultPay Ledger Solution |
| :--- | :--- | :--- |
| **Double-Spend Race** | Concurrent withdrawals read the same balance and overdraw below zero | Pessimistic row locks (`SELECT ... FOR UPDATE`) + `CHECK (account_type = 'SYSTEM' OR balance >= 0)` |
| **Bidirectional Deadlock (`40P01`)** | `A → B` and `B → A` lock rows in opposite orders and collide | Deterministic lock ordering (`ORDER BY id ASC FOR UPDATE`) + acyclic lock hierarchy (`ledger_transactions` → `accounts`) |
| **Network Retry Double-Charge** | Client timeout triggers retry, charging the user twice | Two-layer idempotency (Redis fast-path + PostgreSQL `idempotency_records`) with SHA-256 request payload validation (`409` on mismatch) |
| **Audit Gaps & Slow History** | Mutable balances lose history; `OFFSET` slows linearly at scale | Append-only double-entry ledger (`SUM(signed_amount) = 0`) + composite-indexed keyset cursor pagination (`0.259 ms` at depth `45,000`) |

---

## System Architecture

```mermaid
flowchart LR
    Client["Client / k6 / loadgen"] --> MW["HTTP Middleware (RequestID, RealIP, slog JSON, Metrics)"]
    MW --> Router["chi v5 Router (/v1/*, /health, /ready, /metrics)"]
    Router --> RL["Redis Lua Sliding-Window Rate Limiter (/v1/* only)"]
    RL --> Handler["HTTP Handlers (Strict JSON, Error Mapping)"]
    Handler --> Service["Ledger Service (Validation, SHA-256 Hashing, Telemetry)"]
    Service --> Redis["Redis 7 (Lua Rate Limit + Idempotency Fast-Path)"]
    Service --> PG["PostgreSQL 16 (ACID Tx, Lock Ordering, Double-Entry Ledger)"]
    Router --> Prom["Prometheus Scraper (/metrics -> :9090)"]
```

### Deadlock-Free Transfer & Two-Layer Idempotency Flow

```mermaid
sequenceDiagram
    participant C as Client
    participant API as VaultPay API
    participant R as Redis 7
    participant PG as PostgreSQL 16

    C->>API: POST /v1/transactions/transfer (Idempotency-Key: K)
    API->>R: Lua ZSET Sliding-Window Check (atomic)
    alt Quota exceeded
        API-->>C: 429 Too Many Requests (Retry-After, X-RateLimit-*)
    else Allowed
        API->>R: GET vaultpay:idempotency:K
        alt Cache Hit (SHA-256 payload matches)
            API-->>C: 201 Created (Idempotency-Replayed: true, 0 DB writes)
        else Cache Miss (or Redis degraded)
            API->>PG: BEGIN TRANSACTION
            API->>PG: INSERT idempotency_records (K, hash, PROCESSING) ON CONFLICT DO NOTHING
            alt Key already committed in PG
                API->>PG: Compare hash -> replay 201 or reject 409 Conflict
            else Fresh execution
                API->>PG: SELECT ... FROM accounts WHERE id IN (minID, maxID) ORDER BY id ASC FOR UPDATE
                API->>PG: Validate ACTIVE & balance >= amount
                API->>PG: UPDATE balances + INSERT ledger_transactions + 2x ledger_entries (DEBIT & CREDIT)
                API->>PG: UPDATE idempotency_records SET status = COMPLETED, response_body = ...
                API->>PG: COMMIT
                API->>R: SET vaultpay:idempotency:K (TTL 24h, best-effort)
                API-->>C: 201 Created
            end
        end
    end
```

---

## Engineering Highlights & Design Trade-Offs

1. **Zero-Sum Double-Entry Accounting (`BIGINT` Minor Units):**
   - Monetary values are always signed 64-bit integers (`int64` / `BIGINT`), never floating-point types.
   - Every mutation writes balanced immutable legs (`DEBIT = -amount`, `CREDIT = +amount`). Top-ups debit a deterministic `SYSTEM_TREASURY_IDR` account (`00000000-0000-0000-0000-000000000001`), preserving both `SUM(accounts.balance) == 0` and `SUM(ledger_entries.signed_amount) == 0` globally.
2. **Strict Acyclic Lock Hierarchy (0 Deadlocks):**
   - **Transfers:** Sort participating UUIDs (`SortAccountIDsForLock`) and lock both rows in a single `WHERE id IN ($1, $2) ORDER BY id ASC FOR UPDATE` statement.
   - **Refunds:** Lock the original `ledger_transactions` row with `FOR UPDATE` *before* locking `accounts` in ascending order, paired with `UNIQUE (reference_tx_id)`. This prevents concurrent refund storms with distinct `Idempotency-Key`s from ever double-refunding or returning misleading `422 Insufficient Funds` errors instead of `409 Already Refunded`.
3. **Atomic Redis Lua Sliding-Window Rate Limiter & Fail-Open Policy:**
   - Implemented via a single atomic Lua script (`ZREMRANGEBYSCORE` → `ZCARD` → `ZADD` → `PEXPIRE`) using unique `<now_ms>:<uuid>` ZSET members so concurrent requests in the same millisecond never overwrite one another.
   - Computes exact `Retry-After` from the oldest active entry in the window.
   - **Trade-off:** Defaults to **fail-open** (with structured `slog.Warn` alert) if Redis experiences a transient outage, prioritizing payment availability while PostgreSQL remains healthy. Operational probes (`/health`, `/ready`, `/metrics`) bypass rate limiting.
4. **Low-Cardinality Prometheus Observability:**
   - Uses a dedicated `prometheus.NewRegistry()` (never polluting global state) and normalizes HTTP route labels via `chi.RouteContext(r.Context()).RoutePattern()` (`/v1/accounts/{id}`, `unmatched`, `/v1/*`) so raw UUID path parameters never cause time-series cardinality explosions.
   - Tracks `vaultpay_http_requests_total`, `vaultpay_http_request_duration_seconds`, `vaultpay_ledger_transactions_total{type,outcome}`, `vaultpay_idempotency_cache_total{result}`, and `vaultpay_rate_limit_rejected_total`.

---

## Verified Benchmarks & Concurrency Proof

Full reproducible scripts and verbatim PostgreSQL query plans are documented in [`docs/BENCHMARKS.md`](docs/BENCHMARKS.md).

### 1. SQL Query Tuning: Keyset Cursor vs `OFFSET` vs Unindexed (`200,984` Ledger Rows)

Measured on PostgreSQL 16 (`50,000` entries for the target account, page size `21` at depth `45,000`, `VACUUM ANALYZE`) via [`scripts/explain_benchmark.sql`](scripts/explain_benchmark.sql):

| Strategy (Depth 45,000, `LIMIT 21`) | PostgreSQL Plan | Rows Inspected | Shared Buffer Hits | Execution Time | Speedup |
| :--- | :--- | ---: | ---: | ---: | :--- |
| **Without Composite Index** *(rolled-back DDL tx)* | `Parallel Seq Scan` + `Sort (top-N heapsort)` | ~200,984 | **2,911** (~23.3 MB) | **48.038 ms** | Baseline (`1.0x`) |
| **Naive `OFFSET 45000`** *(with composite index)* | `Index Scan` (scans & discards 45,000 rows) | **45,021** | **1,217** (~9.7 MB) | **24.569 ms** | `2.0x` |
| **Keyset Cursor `(created_at, id) < ($2, $3)`** *(production)* | Direct B-tree `Index Scan` seek | **21** | **4** (~32 KB) | **0.259 ms** | **`185.5x` vs unindexed / `94.9x` vs `OFFSET`** |

### 2. High-Contention Concurrency & Race-Detector Proof (`go test -race`)

| Stress Test / Benchmark | Workload | Verified Result |
| :--- | :--- | :--- |
| **`TestConcurrency_PreventDoubleSpend`** | 50 concurrent `10,000` IDR transfers on `100,000` balance | Exactly **10 pass**, **40 `ErrInsufficientFunds`**, final balance `0`, global sum `0` |
| **`TestConcurrency_DeadlockFreeOppositeTransfers`** | 100 concurrent transfers (`50 A→B` + `50 B→A`) | **100/100 pass**, **0 deadlocks (`40P01`)**, exact conservation |
| **`TestConcurrency_IdenticalIdempotencyKeyStorm`** | 30 concurrent retries with 1 `Idempotency-Key` | **1 fresh commit**, **29 replayed**, **1 unique Transaction ID** |
| **`TestConcurrency_ConcurrentDoubleRefundStorm`** | 20 concurrent refunds (20 keys) on 1 transfer | **1 refund committed**, **19 `ErrAlreadyRefunded` (`409`)** |
| **`TestSlidingWindowRateLimiter_AtomicUnderConcurrency`** | 25 goroutines against Redis Lua limit `7` | Exactly **7 allowed**, **18 rejected** (0 TOCTOU races) |
| **`cmd/loadgen` (Worst-Case Hot Pair)** | 32 workers × 200 colliding `A↔B` HTTP transfers | **`200/200` HTTP 201**, **0 errors/deadlocks**, `50.02 req/s`, `p50=547.87ms`, `p95=804.82ms`, **100% balance conservation** |

---

## Quickstart (1 Command)

### Run the Full Stack with Docker Compose
Starts **PostgreSQL 16** (`:5433`), **Redis 7** (`:6379`), **VaultPay API** (`:8080`, `39.4 MB` non-root Alpine image), and **Prometheus** (`:9090`, auto-scraping `/metrics`):

```bash
docker compose up --build -d
```

Verify readiness & live Prometheus scraping:
```bash
curl -s http://localhost:8080/ready
# {"checks":{"postgres":"ok","redis":"ok"},"status":"ready"}

# Open Prometheus UI at http://localhost:9090 (query: vaultpay_http_requests_total)
```

### API Walkthrough (`curl`)

Full OpenAPI 3.0.3 contract: [`docs/openapi.yaml`](docs/openapi.yaml).

| Method | Endpoint | Required Header | Description |
| :--- | :--- | :--- | :--- |
| `POST` | `/v1/accounts` | — | Create a new user wallet (`IDR`) |
| `GET` | `/v1/accounts/{id}` | — | Retrieve wallet details & current balance |
| `GET` | `/v1/accounts/{id}/ledger` | — | Keyset cursor-paginated immutable ledger (`?cursor=&limit=20`) |
| `POST` | `/v1/transactions/topup` | `Idempotency-Key` | Credit wallet from `SYSTEM_TREASURY_IDR` |
| `POST` | `/v1/transactions/transfer` | `Idempotency-Key` | Deadlock-free P2P transfer (`DEBIT` + `CREDIT`) |
| `POST` | `/v1/transactions/refund` | `Idempotency-Key` | Atomic compensating refund of a completed `TRANSFER` |
| `GET` | `/health` / `/ready` / `/metrics` | — | Liveness probe, DB+Redis readiness, Prometheus metrics |

```bash
# 1. Create two wallets (Alice & Bob)
ALICE_ID=$(curl -s -X POST http://localhost:8080/v1/accounts \
  -H "Content-Type: application/json" \
  -d '{"owner_name":"Alice","currency":"IDR"}' | jq -r '.id')

BOB_ID=$(curl -s -X POST http://localhost:8080/v1/accounts \
  -H "Content-Type: application/json" \
  -d '{"owner_name":"Bob","currency":"IDR"}' | jq -r '.id')

# 2. Top up Alice with 250,000 IDR
curl -s -X POST http://localhost:8080/v1/transactions/topup \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: topup-alice-001" \
  -d "{\"account_id\":\"$ALICE_ID\",\"amount\":250000,\"currency\":\"IDR\"}" | jq .

# 3. Transfer 50,000 IDR from Alice -> Bob
TX_ID=$(curl -s -X POST http://localhost:8080/v1/transactions/transfer \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: transfer-order-001" \
  -d "{\"from_account_id\":\"$ALICE_ID\",\"to_account_id\":\"$BOB_ID\",\"amount\":50000,\"currency\":\"IDR\"}" | jq -r '.transaction.id')

# 4. Retry the exact same request -> served from Redis fast-path with Idempotency-Replayed: true
curl -i -s -X POST http://localhost:8080/v1/transactions/transfer \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: transfer-order-001" \
  -d "{\"from_account_id\":\"$ALICE_ID\",\"to_account_id\":\"$BOB_ID\",\"amount\":50000,\"currency\":\"IDR\"}"

# 5. Refund the transfer atomically
curl -s -X POST http://localhost:8080/v1/transactions/refund \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: refund-order-001" \
  -d "{\"original_transaction_id\":\"$TX_ID\",\"reason\":\"merchant_cancelled\"}" | jq .

# 6. Inspect cursor-paginated ledger entries & Prometheus metrics
curl -s "http://localhost:8080/v1/accounts/$ALICE_ID/ledger?limit=20" | jq .
curl -s http://localhost:8080/metrics | grep "^vaultpay_"
```

---

## Development, Testing & Benchmarks

```bash
# Start only PostgreSQL & Redis for local Go development
docker compose up -d --wait postgres redis

# Run static analysis + full unit, concurrency, and integration test suite
go vet ./...
REQUIRE_INTEGRATION_TESTS=true go test -race -v -count=1 ./...

# Run the built-in Go goroutine bidirectional contention stress generator
go run ./cmd/loadgen -target http://localhost:8080 -workers 32 -pairs 100 -amount 1000

# Run k6 load tests (recommended with RATE_LIMIT_ENABLED=false for raw throughput)
k6 run -e BASE_URL=http://localhost:8080 loadtest/transfer_benchmark.js

# Reproduce the 200,000-row PostgreSQL EXPLAIN (ANALYZE, BUFFERS) benchmark
docker exec -i vaultpay-postgres psql -U vaultpay -d vaultpay < scripts/explain_benchmark.sql
```

---

## Project Layout

```text
vaultpay-ledger/
├── .github/workflows/
│   └── ci.yml                       # GitHub Actions CI (go vet, go test -race w/ PG+Redis, Docker build)
├── cmd/
│   ├── api/                         # HTTP server entrypoint, DI wiring, graceful shutdown
│   └── loadgen/                     # Built-in Go goroutine worker-pool concurrency stress CLI
├── deploy/
│   └── prometheus.yml               # Prometheus scrape config targeting api:8080/metrics
├── docs/
│   ├── BENCHMARKS.md                # Verbatim PostgreSQL EXPLAIN (ANALYZE, BUFFERS) & concurrency benchmarks
│   └── openapi.yaml                 # Complete OpenAPI 3.0.3 API specification (9 endpoints)
├── internal/
│   ├── config/                      # Typed environment configuration loader & validation
│   ├── domain/                      # Core entities, sentinel errors, cursor codec, lock-order helpers
│   ├── observability/               # Isolated Prometheus registry & VaultPay metric collectors
│   ├── repository/
│   │   ├── postgres/                # pgx/v5 raw SQL repository, advisory-locked migrations, stress tests
│   │   └── redis/                   # go-redis idempotency cache & atomic Lua sliding-window rate limiter
│   ├── service/                     # Domain validation, SHA-256 request hashing, two-layer idempotency
│   └── transport/http/              # chi v5 router, handlers, rate-limit & metrics middlewares, E2E tests
├── loadtest/
│   └── transfer_benchmark.js        # k6 bidirectional transfer & idempotency retry storm benchmark
├── migrations/                      # Embedded raw SQL migrations (//go:embed)
├── scripts/
│   └── explain_benchmark.sql        # Reproducible 200k-row PostgreSQL EXPLAIN (ANALYZE, BUFFERS) script
├── DESIGN.md                        # Original system design & 7-milestone learning blueprint
├── Dockerfile                       # Multi-stage static Go build -> 39.4 MB non-root Alpine image
└── docker-compose.yml               # Full local stack: api + postgres + redis + prometheus
```

---

## Author

Built by **Akbar Syakir** ([@Barredev](https://github.com/Barredev)) — designed and documented end-to-end as a Core Backend Systems Engineering showcase in Go, PostgreSQL, and Redis.
