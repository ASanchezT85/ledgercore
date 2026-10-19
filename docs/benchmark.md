# Benchmark

How many transactions per second LedgerCore posts, and how long each one takes,
with real concurrency through the public API. Every number here comes from
[`services/ledger-core/cmd/bench`](../services/ledger-core/cmd/bench/main.go);
run it yourself rather than trusting the table.

```bash
docker compose -f infra/compose/docker-compose.yml up -d --build
go run ./services/ledger-core/cmd/bench -c 1,8,32,64 -d 20s
```

Each run creates fresh ledgers and accounts, then `c` workers post balanced
transactions (`POST /v1/transactions`, unique idempotency key each) as fast as
they get answers, for `-d`. Latency is measured by the client, end to end over
HTTP. Every request in the table was a `201`: zero errors.

## Results — 2026-10-19

| scenario | concurrency | tx/s | p50 ms | p95 ms | p99 ms | ok | errors |
|---|---:|---:|---:|---:|---:|---:|---:|
| independent | 1 | 137 | 7.1 | 9.2 | 10.5 | 2747 | 0 |
| independent | 8 | 375 | 20.4 | 27.3 | 31.9 | 7503 | 0 |
| independent | 32 | 391 | 77.7 | 99.1 | 108.1 | 7851 | 0 |
| independent | 64 | 389 | 161.5 | 184.4 | 198.5 | 7840 | 0 |
| hot-account | 1 | 139 | 7.0 | 9.0 | 10.2 | 2790 | 0 |
| hot-account | 8 | 263 | 12.1 | 103.2 | 174.5 | 5276 | 0 |
| hot-account | 32 | 235 | 78.5 | 479.7 | 852.3 | 4729 | 0 |
| hot-account | 64 | 229 | 223.6 | 600.0 | 951.6 | 4644 | 0 |
| ledger-per-worker | 1 | 157 | 6.2 | 8.0 | 9.0 | 3132 | 0 |
| ledger-per-worker | 8 | 849 | 9.2 | 11.7 | 14.2 | 16991 | 0 |
| ledger-per-worker | 32 | 1171 | 26.6 | 34.6 | 41.6 | 23438 | 0 |
| ledger-per-worker | 64 | 1164 | 53.9 | 65.9 | 72.2 | 23340 | 0 |

**Machine:** a laptop — AMD Ryzen 7 7840HS, Docker Desktop 29.8 on Windows 11
(WSL2, 16 vCPU, 6 GB for Docker), the default compose stack: PostgreSQL 17
with stock settings (`fsync` and `synchronous_commit` on), ledger-core with its
default pool (pgx: `max(4, NumCPU)` = 16 connections), client on the same
machine talking to `:8081` directly (no gateway, `X-Tenant-Id`). Expect a
server with a real disk and tuned Postgres to do better; expect the *shape*
to stay the same.

## What the numbers say

- **One ledger is serial at commit: ~390 tx/s here.** Every posted transaction
  takes its ledger's journal-chain advisory lock at `COMMIT` to get the next
  `journal_number` and `entry_hash`
  ([ledger-hash-chain.md](ledger-hash-chain.md)). Workers touching disjoint
  accounts still queue on it, so throughput flattens from 8 workers on and
  extra concurrency only adds latency. This is the price of a strict, gap-free,
  tamper-evident journal per ledger.
- **Ledgers scale: ~1,170 tx/s with one ledger per worker**, 3× the single
  ledger, at a p99 of 42 ms with 32 workers. Other ledgers never wait on that
  lock; here the ceiling becomes the 16-connection pool and the database.
  Splitting volume across ledgers (per product, per region, per tenant) is the
  scaling lever.
- **A hot account costs the tail, not correctness: p99 ~0.9 s at 32–64
  workers.** When every transaction also credits one shared fee account, they
  serialise on its balance row: the balance write holds that row's lock
  until commit ([concurrency.md](concurrency.md)). Throughput drops to ~230 tx/s and the
  slowest requests wait behind dozens of others — but no request fails and
  no balance goes wrong. A real fee or omnibus account this busy is the case
  for batching its postings.

## Not measured

Reads, holds, reversals, the outbox → NATS → webhooks path, the gateway and JWT
verification, multi-node Postgres. Each run is 20 s on a warm database, not a
soak test.
