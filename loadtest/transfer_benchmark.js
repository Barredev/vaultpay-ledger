import http from "k6/http";
import { check, fail } from "k6";
import { Counter, Trend } from "k6/metrics";

/**
 * VaultPay Ledger k6 Benchmark Script
 *
 * Scenarios:
 *   1. bidirectional_transfers — Concurrent A->B and B->A transfers verifying zero deadlocks (40P01)
 *      and low tail latency under lock ordering.
 *   2. idempotency_retry_storm — Concurrent retries sharing one Idempotency-Key verifying
 *      strictly-once execution and Redis/PostgreSQL replay headers.
 *
 * Usage (recommended with RATE_LIMIT_ENABLED=false or high RATE_LIMIT_REQUESTS for raw throughput):
 *   k6 run -e BASE_URL=http://localhost:8080 loadtest/transfer_benchmark.js
 */

const BASE_URL = __ENV.BASE_URL || "http://localhost:8080";
const TRANSFER_AMOUNT = 1000;
const INITIAL_BALANCE = 10000000;

const transferDuration = new Trend("vaultpay_transfer_duration_ms", true);
const idempotencyReplays = new Counter("vaultpay_idempotency_replays");
const serverOrDeadlockErrors = new Counter("vaultpay_server_or_deadlock_errors");

export const options = {
  scenarios: {
    bidirectional_transfers: {
      executor: "constant-vus",
      exec: "bidirectionalTransfer",
      vus: Number(__ENV.VUS || 16),
      duration: __ENV.DURATION || "20s",
    },
    idempotency_retry_storm: {
      executor: "per-vu-iterations",
      exec: "idempotencyRetryStorm",
      vus: 10,
      iterations: 5,
      startTime: "2s",
    },
  },
  thresholds: {
    http_req_failed: ["rate<0.01"],
    vaultpay_server_or_deadlock_errors: ["count==0"],
    "http_req_duration{scenario:bidirectional_transfers}": ["p(95)<500"],
    "http_req_duration{scenario:idempotency_retry_storm}": ["p(95)<150"],
  },
};

function createAccount(ownerName) {
  const res = http.post(
    `${BASE_URL}/v1/accounts`,
    JSON.stringify({ owner_name: ownerName, currency: "IDR" }),
    { headers: { "Content-Type": "application/json", "X-API-Key": "k6-setup" } }
  );
  if (res.status !== 201) {
    fail(`Failed to create account ${ownerName}: HTTP ${res.status} ${res.body}`);
  }
  return res.json();
}

function topUpAccount(accountId, amount, key) {
  const res = http.post(
    `${BASE_URL}/v1/transactions/topup`,
    JSON.stringify({ account_id: accountId, amount: amount, currency: "IDR" }),
    {
      headers: {
        "Content-Type": "application/json",
        "Idempotency-Key": key,
        "X-API-Key": "k6-setup",
      },
    }
  );
  if (res.status !== 201) {
    fail(`Failed to topup account ${accountId}: HTTP ${res.status} ${res.body}`);
  }
}

export function setup() {
  const runID = `${Date.now()}-${Math.floor(Math.random() * 1e6)}`;
  const alice = createAccount(`k6 Alice ${runID}`);
  const bob = createAccount(`k6 Bob ${runID}`);
  const retrySender = createAccount(`k6 Retry Sender ${runID}`);
  const retryReceiver = createAccount(`k6 Retry Receiver ${runID}`);

  topUpAccount(alice.id, INITIAL_BALANCE, `k6-topup-alice-${runID}`);
  topUpAccount(bob.id, INITIAL_BALANCE, `k6-topup-bob-${runID}`);
  topUpAccount(retrySender.id, 100000, `k6-topup-retry-${runID}`);

  return {
    runID,
    aliceId: alice.id,
    bobId: bob.id,
    initialTotal: INITIAL_BALANCE * 2,
    retrySenderId: retrySender.id,
    retryReceiverId: retryReceiver.id,
    sharedRetryKey: `k6-retry-storm-${runID}`,
  };
}

export function bidirectionalTransfer(data) {
  // Alternate transfer direction across VUs & iterations to maximize opposite-lock contention.
  const aToB = (__VU + __ITER) % 2 === 0;
  const payload = JSON.stringify({
    from_account_id: aToB ? data.aliceId : data.bobId,
    to_account_id: aToB ? data.bobId : data.aliceId,
    amount: TRANSFER_AMOUNT,
    currency: "IDR",
  });

  const res = http.post(`${BASE_URL}/v1/transactions/transfer`, payload, {
    headers: {
      "Content-Type": "application/json",
      "Idempotency-Key": `k6-tf-${data.runID}-${__VU}-${__ITER}`,
      "X-API-Key": `k6-vu-${__VU}`,
    },
  });

  transferDuration.add(res.timings.duration);
  if (res.status >= 500) {
    serverOrDeadlockErrors.add(1);
  }

  check(res, {
    "transfer HTTP 201": (r) => r.status === 201,
    "balanced double-entry response": (r) => {
      if (r.status !== 201) return false;
      const body = r.json();
      return Array.isArray(body.entries) && body.entries.length === 2;
    },
  });
}

export function idempotencyRetryStorm(data) {
  const payload = JSON.stringify({
    from_account_id: data.retrySenderId,
    to_account_id: data.retryReceiverId,
    amount: 25000,
    currency: "IDR",
  });

  const res = http.post(`${BASE_URL}/v1/transactions/transfer`, payload, {
    headers: {
      "Content-Type": "application/json",
      "Idempotency-Key": data.sharedRetryKey,
      "X-API-Key": `k6-retry-vu-${__VU}`,
    },
  });

  if (res.status >= 500) {
    serverOrDeadlockErrors.add(1);
  }
  if (res.headers["Idempotency-Replayed"] === "true") {
    idempotencyReplays.add(1);
  }

  check(res, {
    "idempotent retry HTTP 201": (r) => r.status === 201,
  });
}

export function teardown(data) {
  const aliceRes = http.get(`${BASE_URL}/v1/accounts/${data.aliceId}`, {
    headers: { "X-API-Key": "k6-teardown" },
  });
  const bobRes = http.get(`${BASE_URL}/v1/accounts/${data.bobId}`, {
    headers: { "X-API-Key": "k6-teardown" },
  });
  const retrySenderRes = http.get(`${BASE_URL}/v1/accounts/${data.retrySenderId}`, {
    headers: { "X-API-Key": "k6-teardown" },
  });

  const aliceBal = aliceRes.json().balance;
  const bobBal = bobRes.json().balance;
  const retrySenderBal = retrySenderRes.json().balance;

  if (aliceBal + bobBal !== data.initialTotal) {
    fail(`Balance conservation violated! alice=${aliceBal} bob=${bobBal} sum=${aliceBal + bobBal} want=${data.initialTotal}`);
  }
  if (retrySenderBal !== 75000) {
    fail(`Idempotency retry storm double-charged! retrySenderBal=${retrySenderBal}, want 75000`);
  }

  console.log(
    `[PASS] Conservation verified: alice=${aliceBal}, bob=${bobBal}, sum=${aliceBal + bobBal}; retrySender=${retrySenderBal} (charged strictly once)`
  );
}
