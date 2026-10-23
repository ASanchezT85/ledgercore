// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

// Command bench measures POST /v1/transactions throughput and latency against
// a running ledger-core, through the public API, with real concurrency.
//
// Three scenarios per concurrency level:
//   - independent: every worker moves money between its own pair of accounts
//     in one shared ledger. No row is shared, but every commit still takes
//     the ledger's journal-chain advisory lock (docs/ledger-hash-chain.md).
//   - hot-account: as independent, plus every transaction credits one shared
//     fee account, so all workers also serialise on that account's row lock.
//     This bounds a single busy wallet or fee account.
//   - ledger-per-worker: every worker has its own ledger, so nothing is shared
//     but the database: how throughput scales across ledgers.
//
// Two more, opt-in with -scenarios, model a payment provider's account during a
// peak (every deposit credits the provider, debits the payer's own account):
//   - provider-hot: ONE provider account takes every deposit.
//   - provider-sharded: the same load spread over -shards sub-accounts of the
//     provider (worker w credits shard w mod N), the sharding lever of
//     docs/benchmark.md. Both stay in one ledger, so both share the journal lock.
//
// Usage:
//
//	go run ./services/ledger-core/cmd/bench -c 1,8,32,64 -d 20s
//
// Results go to stdout as a Markdown table; docs/benchmark.md records them.
package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type client struct {
	api  string
	auth [2]string // header name, value
	http *http.Client
}

func (c *client) do(method, path string, body any, out any) (int, error) {
	var buf io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		buf = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.api+path, buf)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.auth[0] != "" {
		req.Header.Set(c.auth[0], c.auth[1])
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("%s %s -> %d: %.300s", method, path, resp.StatusCode, raw)
	}
	if out != nil {
		return resp.StatusCode, json.Unmarshal(raw, out)
	}
	return resp.StatusCode, nil
}

func (c *client) create(path string, body any) string {
	var v struct{ ID string }
	if _, err := c.do(http.MethodPost, path, body, &v); err != nil {
		fail(err)
	}
	return v.ID
}

func posting(account, dir string, amount int) map[string]any {
	return map[string]any{"account_id": account, "direction": dir,
		"amount": map[string]string{"asset": "USD", "amount": strconv.Itoa(amount)}}
}

type result struct {
	scenario    string
	concurrency int
	ok, errs    int
	elapsed     time.Duration
	lat         []time.Duration
}

func (r result) pct(p float64) time.Duration {
	if len(r.lat) == 0 {
		return 0
	}
	return r.lat[int(p*float64(len(r.lat)-1))]
}

// run drives c workers for d against fresh ledgers and returns client-side
// latencies of the successful requests.
func run(cl *client, runID, scenario string, c, shards int, d time.Duration) result {
	newLedger := func(w int) string {
		return cl.create("/v1/ledgers", map[string]string{"name": fmt.Sprintf("bench-%s-%s-c%d-w%d", runID, scenario, c, w)})
	}
	acct := func(ledger, name, typ, nb string) string {
		return cl.create("/v1/accounts", map[string]string{"ledger_id": ledger, "name": name, "type": typ, "normal_balance": nb})
	}
	shared := newLedger(0)
	fees := acct(shared, "revenue:fees", "revenue", "CREDIT")

	// Provider scenarios: the account every deposit credits, one per shard.
	provider := make([]string, max(shards, 1))
	if scenario == "provider-hot" || scenario == "provider-sharded" {
		n := 1
		if scenario == "provider-sharded" {
			n = max(shards, 1)
		}
		provider = make([]string, n)
		for i := range n {
			provider[i] = acct(shared, fmt.Sprintf("liabilities:provider:s%d", i), "liability", "CREDIT")
		}
	}

	var mu sync.Mutex
	res := result{scenario: scenario, concurrency: c}
	ledgers, cash, wallet := make([]string, c), make([]string, c), make([]string, c)
	for w := range c {
		ledgers[w] = shared
		if scenario == "ledger-per-worker" && w > 0 {
			ledgers[w] = newLedger(w)
		}
		cash[w] = acct(ledgers[w], fmt.Sprintf("assets:cash:w%d", w), "asset", "DEBIT")
		wallet[w] = acct(ledgers[w], fmt.Sprintf("liabilities:wallets:w%d", w), "liability", "CREDIT")
	}
	var wg sync.WaitGroup
	start := time.Now()
	deadline := start.Add(d)
	for w := range c {
		ledger, cash, wallet := ledgers[w], cash[w], wallet[w]
		wg.Add(1)
		go func() {
			defer wg.Done()
			var lat []time.Duration
			errs := 0
			for i := 0; time.Now().Before(deadline); i++ {
				postings := []map[string]any{posting(cash, "DEBIT", 1000), posting(wallet, "CREDIT", 1000)}
				if scenario == "provider-hot" || scenario == "provider-sharded" {
					postings = []map[string]any{posting(cash, "DEBIT", 1000), posting(provider[w%len(provider)], "CREDIT", 1000)}
				}
				if scenario == "hot-account" {
					postings = []map[string]any{posting(cash, "DEBIT", 1000), posting(wallet, "CREDIT", 990), posting(fees, "CREDIT", 10)}
				}
				body := map[string]any{"ledger_id": ledger, "postings": postings,
					"idempotency_key": fmt.Sprintf("bench-%s-%s-c%d-w%d-%d", runID, scenario, c, w, i)}
				t0 := time.Now()
				if _, err := cl.do(http.MethodPost, "/v1/transactions", body, nil); err != nil {
					if errs++; errs == 1 {
						fmt.Fprintln(os.Stderr, "first error:", err)
					}
					continue
				}
				lat = append(lat, time.Since(t0))
			}
			mu.Lock()
			res.lat = append(res.lat, lat...)
			res.errs += errs
			mu.Unlock()
		}()
	}
	wg.Wait()
	res.elapsed = time.Since(start)
	res.ok = len(res.lat)
	slices.Sort(res.lat)
	return res
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "bench:", err)
	os.Exit(1)
}

func main() {
	api := flag.String("api", envOr("API", "http://localhost:8081"), "ledger-core base URL")
	tenant := flag.String("tenant", envOr("TENANT", "11111111-1111-1111-1111-111111111111"), "X-Tenant-Id (development mode)")
	apiKey := flag.String("api-key", os.Getenv("API_KEY"), "API key, exchanged for a token at -api/v1/auth/token (instead of X-Tenant-Id)")
	levels := flag.String("c", "1,8,32", "comma-separated concurrency levels")
	dur := flag.Duration("d", 15*time.Second, "duration of each run")
	scenarios := flag.String("scenarios", "independent,hot-account,ledger-per-worker", "comma-separated: independent, hot-account, ledger-per-worker, provider-hot, provider-sharded")
	shards := flag.Int("shards", 8, "sub-accounts of the provider in provider-sharded")
	flag.Parse()

	var cs []int
	for _, s := range strings.Split(*levels, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n < 1 {
			fail(fmt.Errorf("bad -c value %q", s))
		}
		cs = append(cs, n)
	}
	cl := &client{api: strings.TrimRight(*api, "/"), auth: [2]string{"X-Tenant-Id", *tenant},
		http: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: slices.Max(cs)}}}
	if *apiKey != "" {
		var tok struct {
			AccessToken string `json:"access_token"`
		}
		cl.auth = [2]string{}
		if _, err := cl.do(http.MethodPost, "/v1/auth/token", map[string]string{"api_key": *apiKey}, &tok); err != nil {
			fail(err)
		}
		cl.auth = [2]string{"Authorization", "Bearer " + tok.AccessToken}
	}

	runID := strconv.FormatInt(time.Now().Unix(), 36)
	fmt.Println("| scenario | concurrency | tx/s | p50 ms | p95 ms | p99 ms | ok | errors |")
	fmt.Println("|---|---:|---:|---:|---:|---:|---:|---:|")
	ms := func(d time.Duration) string { return strconv.FormatFloat(float64(d.Microseconds())/1000, 'f', 1, 64) }
	for _, scenario := range strings.Split(*scenarios, ",") {
		scenario = strings.TrimSpace(scenario)
		if !slices.Contains([]string{"independent", "hot-account", "ledger-per-worker", "provider-hot", "provider-sharded"}, scenario) {
			fail(fmt.Errorf("bad -scenarios value %q", scenario))
		}
		for _, c := range cs {
			r := run(cl, runID, scenario, c, *shards, *dur)
			fmt.Printf("| %s | %d | %.0f | %s | %s | %s | %d | %d |\n", r.scenario, r.concurrency,
				float64(r.ok)/r.elapsed.Seconds(), ms(r.pct(0.50)), ms(r.pct(0.95)), ms(r.pct(0.99)), r.ok, r.errs)
		}
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
