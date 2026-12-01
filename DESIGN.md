# VaultPay Ledger — System Design & Learning Blueprint

> **High-Concurrency, Idempotent Wallet & Double-Entry Payment Ledger Service in Go**
>
> Dirancang sebagai proyek portofolio *Core Backend Systems Engineering* dengan fokus pada **ACID transactions**, **concurrency & deadlock prevention**, **idempotency**, **rate limiting**, **SQL query optimization**, **observability**, dan **CI/CD**.

---

## 1. Tujuan & Masalah Engineering yang Dipecahkan

Aplikasi wallet sederhana biasanya hanya menjalankan `UPDATE accounts SET balance = balance - 100`. Di skala produksi (seperti GrabPay / OVO / GoPay), pendekatan itu gagal pada 4 skenario kritis:

1. **Race Condition (Double-Spend):** Dua request transfer masuk di milidetik yang sama membaca saldo yang sama, lalu keduanya lolos sehingga saldo menjadi minus.
2. **Database Deadlock:** Transaksi 1 mentransfer `A → B` sementara Transaksi 2 mentransfer `B → A` secara bersamaan. Jika urutan *row lock* tidak konsisten, PostgreSQL mengalami *deadlock*.
3. **Network Retry (Double Charge):** Client tidak menerima respons karena *timeout* lalu mengirim ulang request yang sama — tanpa *idempotency key*, saldo terpotong dua kali.
4. **No Audit Trail & Slow History:** Mengubah kolom saldo secara langsung tanpa *immutable ledger* menghilangkan jejak audit; paginasi `OFFSET` melambat drastis saat baris transaksi mencapai jutaan.

**Solusi di `vaultpay-ledger`:**
- **Double-Entry Accounting Ledger** (setiap transaksi menghasilkan pasangan `DEBIT` & `CREDIT` *immutable* dengan invariant `SUM(signed_amount) = 0`).
- **Integer Minor Units (`BIGINT`)** — tidak pernah menggunakan `FLOAT`/`DOUBLE` untuk uang.
- **Pessimistic Row Locking + Consistent Lock Ordering** (`SELECT ... WHERE id IN ($1, $2) ORDER BY id ASC FOR UPDATE`) untuk mencegah *race condition* sekaligus **0 deadlock**.
- **Two-Layer Idempotency (Redis fast-path + PostgreSQL `UNIQUE` source of truth)** dengan validasi *SHA-256 request payload hash*.
- **Atomic Sliding-Window Rate Limiter** memakai **Redis Lua Script**.
- **Cursor/Keyset Pagination** + *composite index* PostgreSQL yang dibuktikan dengan `EXPLAIN ANALYZE`.

---

## 2. Arsitektur Sistem

```mermaid
flowchart LR
    Client["Client / k6 Load Generator"] --> MW["HTTP Middleware (RequestID, Structured Log, Metrics, Redis Rate Limiter)"]
    MW --> Router["chi HTTP Router (/v1/*, /health, /ready, /metrics)"]
    Router --> Handler["HTTP Handlers (JSON Validation & Error Mapping)"]
    Handler --> Service["Ledger Service (Idempotency, Lock Ordering, Double-Entry Rules)"]
    Service --> Redis["Redis 7 (Lua Rate Limit + Idempotency Fast-Path)"]
    Service --> PG["PostgreSQL 16/18 (ACID Tx, SELECT FOR UPDATE, Ledger Tables)"]
    Router --> Prom["Prometheus Metrics (/metrics)"]
```

### Struktur Folder Proyek (Idiomatic Go Layout)

```text
vaultpay-ledger/
├── cmd/
│   ├── api/                # Entrypoint HTTP server + graceful shutdown
│   └── loadgen/            # Built-in Go goroutine concurrency stress tool
├── internal/
│   ├── config/             # Env-based configuration struct
│   ├── domain/             # Entities, domain errors, ledger invariants
│   ├── repository/
│   │   ├── postgres/       # pgx/v5 pool, raw SQL queries, migrations runner
│   │   └── redis/          # go-redis client, Lua rate limiter, idempotency cache
│   ├── service/            # Business logic (accounts, topup, transfer, refund)
│   └── transport/
│       └── http/           # chi router, handlers, middlewares, response helpers
├── migrations/             # Numbered raw SQL migrations (up/down)
├── loadtest/               # k6 scripts (throughput & race condition scenarios)
├── docs/                   # openapi.yaml & EXPLAIN ANALYZE benchmark notes
├── .github/workflows/      # GitHub Actions CI (lint, go test -race, integration)
├── Dockerfile              # Multi-stage minimal Go image
├── docker-compose.yml      # api + postgres + redis + prometheus
├── DESIGN.md               # Dokumen ini
└── README.md               # Dokumentasi publik + hasil benchmark
```

---

## 3. Desain Database (PostgreSQL)

### 3.1 Skema 4 Tabel Inti

1. **`accounts`**
   - `id UUID PRIMARY KEY`
   - `owner_name TEXT NOT NULL`
   - `account_type TEXT NOT NULL CHECK (account_type IN ('USER', 'SYSTEM'))`
   - `currency CHAR(3) NOT NULL DEFAULT 'IDR'`
   - `balance BIGINT NOT NULL DEFAULT 0`
   - `status TEXT NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE', 'FROZEN'))`
   - `created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`
   - `updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`
   - *Constraint:* `CHECK (account_type = 'SYSTEM' OR balance >= 0)` — akun `USER` mustahil minus di level database sekalipun; akun `SYSTEM_TREASURY` berfungsi sebagai *counterpart* sumber dana untuk `TOPUP` agar invariant *double-entry* tetap 100% seimbang.

2. **`ledger_transactions`**
   - `id UUID PRIMARY KEY`
   - `idempotency_key TEXT NOT NULL UNIQUE`
   - `tx_type TEXT NOT NULL CHECK (tx_type IN ('TOPUP', 'TRANSFER', 'REFUND'))`
   - `reference_tx_id UUID UNIQUE REFERENCES ledger_transactions(id)` *(hanya terisi pada `REFUND` → `UNIQUE` menjamin 1 transaksi mustahil di-refund dua kali!)*
   - `amount BIGINT NOT NULL CHECK (amount > 0)`
   - `currency CHAR(3) NOT NULL DEFAULT 'IDR'`
   - `status TEXT NOT NULL CHECK (status IN ('COMPLETED', 'FAILED'))`
   - `metadata JSONB NOT NULL DEFAULT '{}'::jsonb`
   - `created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`

3. **`ledger_entries`** *(Append-Only / Immutable)*
   - `id UUID PRIMARY KEY`
   - `transaction_id UUID NOT NULL REFERENCES ledger_transactions(id)`
   - `account_id UUID NOT NULL REFERENCES accounts(id)`
   - `direction TEXT NOT NULL CHECK (direction IN ('DEBIT', 'CREDIT'))`
   - `amount BIGINT NOT NULL CHECK (amount > 0)`
   - `signed_amount BIGINT NOT NULL` *(`-amount` untuk `DEBIT`, `+amount` untuk `CREDIT`)*
   - `balance_after BIGINT NOT NULL`
   - `created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`
   - **Composite Index (Kunci Performa Cursor Pagination):**
     `CREATE INDEX idx_ledger_entries_account_cursor ON ledger_entries (account_id, created_at DESC, id DESC);`

4. **`idempotency_records`**
   - `idempotency_key TEXT PRIMARY KEY`
   - `request_hash TEXT NOT NULL` *(SHA-256 canonical payload + endpoint)*
   - `status TEXT NOT NULL CHECK (status IN ('PROCESSING', 'COMPLETED'))`
   - `response_code INT`
   - `response_body JSONB`
   - `created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()`
   - `expires_at TIMESTAMPTZ NOT NULL`

### 3.2 Alur Transfer Anti-Deadlock & Anti-Double-Spend

```mermaid
sequenceDiagram
    participant C as Client
    participant API as VaultPay API
    participant R as Redis
    participant PG as PostgreSQL

    C->>API: POST /v1/transactions/transfer (Idempotency-Key: K)
    API->>R: Check rate limit (Lua script)
    API->>R: Check cached idempotency response for K
    alt Cache Hit (hash matches)
        API-->>C: Return cached 201 response (no DB write)
    else Cache Miss
        API->>PG: BEGIN TRANSACTION
        API->>PG: INSERT idempotency_records (K, hash, PROCESSING) ON CONFLICT DO NOTHING
        alt Already exists in PG
            API->>PG: SELECT existing record (same hash -> replay, diff hash -> 409)
        else New key
            API->>PG: SELECT id, balance, status FROM accounts WHERE id IN (minID, maxID) ORDER BY id ASC FOR UPDATE
            API->>PG: Validate sender ACTIVE & balance >= amount
            API->>PG: UPDATE balances + INSERT ledger_transactions + 2x ledger_entries (DEBIT & CREDIT)
            API->>PG: UPDATE idempotency_records SET status=COMPLETED, response_body=...
            API->>PG: COMMIT
            API->>R: Cache completed response (TTL 24h)
            API-->>C: 201 Created
        end
    end
```

---

## 4. Kontrak API (v1)

| Method | Endpoint | Header Wajib | Fungsi |
| :--- | :--- | :--- | :--- |
| `POST` | `/v1/accounts` | — | Buat akun wallet baru (`owner_name`, `currency`) |
| `GET` | `/v1/accounts/{id}` | — | Ambil detail akun & saldo terkini |
| `POST` | `/v1/transactions/topup` | `Idempotency-Key` | Top-up dari `SYSTEM_TREASURY` ke wallet |
| `POST` | `/v1/transactions/transfer` | `Idempotency-Key` | Transfer P2P antar wallet (anti-deadlock) |
| `POST` | `/v1/transactions/refund` | `Idempotency-Key` | Refund transaksi `TRANSFER` (anti double-refund) |
| `GET` | `/v1/accounts/{id}/ledger` | — | Riwayat mutasi dengan `?cursor=<base64>&limit=20` |
| `GET` | `/health` | — | Liveness probe (server hidup) |
| `GET` | `/ready` | — | Readiness probe (ping PostgreSQL & Redis) |
| `GET` | `/metrics` | — | Prometheus metrics endpoint |

---

## 5. Peta 7 Milestone (Learning-by-Doing Go + Clean Git History)

Setiap milestone selesai = **test lulus (`go test -race ./...`)** + **bedah konsep Go & pertanyaan interview** + **commit Git bertahap (Conventional Commits)**.

| Milestone | Target Fitur | Konsep Go yang Dipelajari | Relevansi Interview Grab |
| :---: | :--- | :--- | :--- |
| **M1** | Init Go module, `docker-compose.yml` (PG + Redis), config, `chi` server, `slog`, `/health` & `/ready`, graceful shutdown | `go.mod`, packages, `struct`, `context.Context`, `signal.NotifyContext`, `log/slog`, error handling | Production server lifecycle & operational readiness |
| **M2** | SQL migrations, `pgxpool`, akun `SYSTEM_TREASURY`, `POST/GET /v1/accounts`, `TOPUP`, `TRANSFER` dengan `SELECT ... FOR UPDATE` + lock ordering | `pgx/v5`, `defer tx.Rollback(ctx)`, `errors.Is`/`%w`, pointer vs value, `UUID` & `int64` | ACID transactions, deadlock prevention, raw SQL |
| **M3** | Two-layer Idempotency (Redis + PG), `REFUND` anti double-refund, cursor pagination `/ledger` | `interface` & dependency injection, JSON marshaling, SHA-256 hashing, cursor encoding | Idempotent APIs, keyset pagination vs `OFFSET` |
| **M4** | Unit test, Integration test (PG + Redis nyata), **Concurrency & Deadlock Stress Test** (100 goroutines paralel `A↔B`) | `testing`, `t.Parallel`, `goroutines`, `sync.WaitGroup`, `channels`, `go test -race` | Concurrency primitives, proving 0 race conditions |
| **M5** | Redis Lua Sliding-Window Rate Limiter, Prometheus `/metrics`, OpenAPI spec (`docs/openapi.yaml`) | HTTP middleware pattern, Redis Lua scripting, Prometheus histograms & counters | Rate limiting, observability & API contracts |
| **M6** | Multi-stage `Dockerfile`, **GitHub Actions CI**, `k6` load test, SQL `EXPLAIN ANALYZE` before/after index | Multi-stage Docker build, CI service containers, query plan analysis | CI/CD, containerization & SQL performance tuning |
| **M7** | `README.md` standar industri (diagram, trade-offs, hasil benchmark nyata), push & pin di GitHub | Technical documentation & architectural storytelling | Project deep-dive presentation saat technical interview |
