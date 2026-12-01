package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"
)

type accountResp struct {
	ID      string `json:"id"`
	Balance int64  `json:"balance"`
}

type transferJob struct {
	fromID string
	toID   string
	amount int64
}

type jobResult struct {
	statusCode int
	latency    time.Duration
	err        error
}

func main() {
	baseURL := flag.String("base-url", "http://localhost:8080", "VaultPay API base URL")
	workers := flag.Int("workers", 32, "Number of concurrent worker goroutines")
	pairs := flag.Int("pairs", 100, "Number of bidirectional transfer pairs (total requests = pairs * 2)")
	amount := flag.Int64("amount", 1000, "Amount in IDR per transfer")
	flag.Parse()

	if *workers <= 0 || *pairs <= 0 || *amount <= 0 {
		fmt.Fprintln(os.Stderr, "workers, pairs, and amount must be positive integers")
		os.Exit(1)
	}

	client := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        *workers * 2,
			MaxIdleConnsPerHost: *workers * 2,
			IdleConnTimeout:     30 * time.Second,
		},
	}

	fmt.Printf("VaultPay Ledger Concurrency Load Generator\n")
	fmt.Printf("Target: %s | Workers: %d | Bidirectional Transfers: %d (%d A->B + %d B->A)\n\n",
		*baseURL, *workers, *pairs*2, *pairs, *pairs)

	// 1. Provision two fresh wallets and fund them equally.
	accA := mustCreateAccount(client, *baseURL, "LoadGen Account A")
	accB := mustCreateAccount(client, *baseURL, "LoadGen Account B")
	initialFund := int64(*pairs) * (*amount) * 2
	mustTopUp(client, *baseURL, accA.ID, initialFund)
	mustTopUp(client, *baseURL, accB.ID, initialFund)

	// 2. Build bounded worker pool: jobs channel -> N worker goroutines -> results channel.
	totalRequests := *pairs * 2
	jobs := make(chan transferJob, totalRequests)
	results := make(chan jobResult, totalRequests)

	for i := 0; i < *pairs; i++ {
		jobs <- transferJob{fromID: accA.ID, toID: accB.ID, amount: *amount}
		jobs <- transferJob{fromID: accB.ID, toID: accA.ID, amount: *amount}
	}
	close(jobs)

	startTime := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < *workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				results <- executeTransfer(client, *baseURL, job)
			}
		}()
	}

	wg.Wait()
	close(results)
	elapsed := time.Since(startTime)

	// 3. Aggregate latencies and status codes.
	var (
		succeeded int
		failed    int
		latencies = make([]time.Duration, 0, totalRequests)
	)
	for res := range results {
		latencies = append(latencies, res.latency)
		if res.err == nil && res.statusCode == http.StatusCreated {
			succeeded++
		} else {
			failed++
		}
	}

	stats := ComputeLatencyStats(latencies)
	rps := float64(totalRequests) / elapsed.Seconds()

	// 4. Verify conservation of money after all concurrent transfers settle.
	finalA := mustGetAccount(client, *baseURL, accA.ID)
	finalB := mustGetAccount(client, *baseURL, accB.ID)
	conserved := (finalA.Balance == initialFund) && (finalB.Balance == initialFund)

	fmt.Printf("=== Benchmark Results ===\n")
	fmt.Printf("Total Requests : %d\n", totalRequests)
	fmt.Printf("Succeeded (201): %d\n", succeeded)
	fmt.Printf("Failed / Errors: %d\n", failed)
	fmt.Printf("Elapsed        : %s\n", elapsed.Round(time.Millisecond))
	fmt.Printf("Throughput     : %.2f req/s\n", rps)
	fmt.Printf("Latency (min)  : %.2f ms\n", ms(stats.Min))
	fmt.Printf("Latency (p50)  : %.2f ms\n", ms(stats.P50))
	fmt.Printf("Latency (p95)  : %.2f ms\n", ms(stats.P95))
	fmt.Printf("Latency (p99)  : %.2f ms\n", ms(stats.P99))
	fmt.Printf("Latency (max)  : %.2f ms\n", ms(stats.Max))
	fmt.Printf("\n=== Consistency Verification ===\n")
	fmt.Printf("Account A Balance: %d (expected %d)\n", finalA.Balance, initialFund)
	fmt.Printf("Account B Balance: %d (expected %d)\n", finalB.Balance, initialFund)
	if conserved && failed == 0 {
		fmt.Printf("Status: PASS (0 deadlocks, 0 lost updates, 100%% balance conservation)\n")
	} else {
		fmt.Printf("Status: FAIL (failed=%d, conserved=%v)\n", failed, conserved)
		os.Exit(1)
	}
}

func ms(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000.0
}

func executeTransfer(client *http.Client, baseURL string, job transferJob) jobResult {
	payload, _ := json.Marshal(map[string]any{
		"from_account_id": job.fromID,
		"to_account_id":   job.toID,
		"amount":          job.amount,
		"currency":        "IDR",
	})
	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/transactions/transfer", bytes.NewReader(payload))
	if err != nil {
		return jobResult{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "loadgen-"+uuid.NewString())

	start := time.Now()
	resp, err := client.Do(req)
	latency := time.Since(start)
	if err != nil {
		return jobResult{latency: latency, err: err}
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return jobResult{statusCode: resp.StatusCode, latency: latency}
}

func mustCreateAccount(client *http.Client, baseURL, name string) accountResp {
	payload, _ := json.Marshal(map[string]string{"owner_name": name, "currency": "IDR"})
	resp, err := client.Post(baseURL+"/v1/accounts", "application/json", bytes.NewReader(payload))
	if err != nil || resp.StatusCode != http.StatusCreated {
		fmt.Fprintf(os.Stderr, "failed to create account %s: err=%v resp=%v\n", name, err, resp)
		os.Exit(1)
	}
	defer resp.Body.Close()
	var acc accountResp
	if err := json.NewDecoder(resp.Body).Decode(&acc); err != nil {
		fmt.Fprintf(os.Stderr, "decode account: %v\n", err)
		os.Exit(1)
	}
	return acc
}

func mustTopUp(client *http.Client, baseURL, accountID string, amount int64) {
	payload, _ := json.Marshal(map[string]any{
		"account_id": accountID,
		"amount":     amount,
		"currency":   "IDR",
	})
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/transactions/topup", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "loadgen-topup-"+uuid.NewString())
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != http.StatusCreated {
		fmt.Fprintf(os.Stderr, "failed to topup %s: err=%v resp=%v\n", accountID, err, resp)
		os.Exit(1)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}

func mustGetAccount(client *http.Client, baseURL, accountID string) accountResp {
	resp, err := client.Get(baseURL + "/v1/accounts/" + accountID)
	if err != nil || resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "failed to get account %s: err=%v resp=%v\n", accountID, err, resp)
		os.Exit(1)
	}
	defer resp.Body.Close()
	var acc accountResp
	if err := json.NewDecoder(resp.Body).Decode(&acc); err != nil {
		fmt.Fprintf(os.Stderr, "decode account: %v\n", err)
		os.Exit(1)
	}
	return acc
}
