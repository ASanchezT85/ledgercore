# LedgerCore

![LedgerCore — source-available double-entry ledger](docs/banner.svg)

**Source-available ([Fair Source](https://fair.io)) double-entry ledger service for building auditable financial systems.**

Post balanced transactions, place holds on funds, reverse mistakes without
rewriting history, and derive every balance from the postings that produced it.
The accounting invariants are enforced by PostgreSQL, not by application code.

[![Go 1.27](https://img.shields.io/badge/Go-1.27-0f172a?logo=go&logoColor=white)](https://go.dev)
[![PostgreSQL 17](https://img.shields.io/badge/PostgreSQL-17-10b981?logo=postgresql&logoColor=white)](https://www.postgresql.org)
[![NATS JetStream](https://img.shields.io/badge/NATS-JetStream-10b981?logo=natsdotio&logoColor=white)](https://nats.io)
[![OpenAPI 3.1](https://img.shields.io/badge/OpenAPI-3.1-10b981)](contracts/openapi)
[![license](https://img.shields.io/badge/license-FSL--1.1--ALv2-1e6b3a)](LICENSE)
[![status](https://img.shields.io/badge/status-early--stage%20%C2%B7%20pre--1.0-8a5a00)](#limitations)
[![version](https://img.shields.io/badge/version-0.3.0-0f172a)](CHANGELOG.md)
[![live demo](https://img.shields.io/badge/demo-ledgercore.sanchezavila.com-10b981)](https://ledgercore.sanchezavila.com)

> **Status: early-stage, pre-1.0, reference implementation.**
> LedgerCore is not a regulated financial product and has not been through
> independent review. Read [Limitations](#limitations) before considering it for
> anything that moves real money.

---

## Why LedgerCore

LedgerCore is a small, readable ledger on plain PostgreSQL that you run yourself.
It is not the fastest, the most featureful or the most mature option, and the
table says where. Other products' cells come from their public docs, checked on
2026-10-19; "not documented" means we did not find it, not that it is absent.

| | LedgerCore | [Formance Ledger](https://github.com/formancehq/ledger) | [TigerBeetle](https://docs.tigerbeetle.com) | [Modern Treasury Ledgers](https://docs.moderntreasury.com/ledgers/docs/ledgers-overview) |
|---|---|---|---|---|
| License / hosting | FSL-1.1-ALv2 (source-available, Apache-2.0 after two years). Self-hosted; hosted demo only | MIT open source; Private Cloud and assisted self-hosting are paid | Apache-2.0. Self-hosted; no managed offering documented | Commercial, fully managed cloud service |
| Data store | PostgreSQL 17, one instance | v2: PostgreSQL. v3 (release candidate): embedded Pebble over Raft | Its own storage engine; six replicas recommended | Managed by the vendor; not documented |
| Double-entry enforcement | Per asset, by a deferred constraint trigger at `COMMIT`; direct SQL is checked too. Raw postings, or canonical events booked by immutable, versioned posting rules | Postings and Numscript; enforcement mechanism not documented | Every transfer debits one account and credits another | Debits equal credits per currency, per transaction |
| Idempotency | Key required on every mutation; DB unique constraint over a payload fingerprint | Idempotency keys; references unique per ledger | Client-chosen transfer `id`; a retry returns `exists` | Idempotency keys on `POST` |
| Holds / reservations | Yes: reduce `available`, never touch `posted`; capture links a separately posted transaction | Not documented | Yes: pending transfers, post/void/expire, partial post | Pending transactions and an `available` balance |
| Reversals | New posted transaction; a second distinct reversal is a `conflict` | Revert, with `force` and `atEffectiveDate` modes | New transfers (immutable transfers) | Reversal endpoint, posted transactions only |
| Multi-currency | Per-asset balancing, no implicit FX; conversions are posting groups of single-asset entries checked against an immutable FX quote | Per-asset volumes; FX not documented | `ledger` field per currency; exchange via linked transfers | Balanced per currency; FX not documented |
| Accounting periods / close | `open` → `soft_closed` → `hard_closed`, adjustments need a maker and two checkers | Not documented | Not documented (account-closing recipe only) | Settlements for payout cut-offs; period close not documented |
| Audit / hash chain | Gap-free SHA-256 chain per ledger; `anchor-heads` exports the heads for outside anchoring; append-only postings | Raft-replicated audit log; integrity check verifies a hash chain | Storage is checksummed and hash-chained; no per-ledger audit chain documented | Entries behind each `lock_version` are queryable; no hash chain documented |
| Reconciliation | Narrow: matches imported external records to postings. Not settlement | Enterprise-only module (proprietary) | Not documented | Reconciles bank or vendor balances against ledger accounts |
| Throughput claims | ~390 tx/s per ledger, ~1,170 tx/s across ledgers; one laptop, public API ([benchmark](docs/benchmark.md)) | ~106,000 tx/s, 3 Raft nodes, bulk of 50 per request (vendor staging test) | Design target of 1 million tx/s | None found |
| Who it is for | Teams that want an auditable ledger in their own PostgreSQL, and to read all of it | Teams that want a programmable ledger (Numscript) with open source or a vendor | Teams with very high transfer volume and a separate store for names and metadata | Teams that want no database to operate, tied to Modern Treasury payments |

What LedgerCore does **not** do: no HA, no KMS-backed keys, no compliance
(KYC, AML, PCI, SOC 2), no payment processing, no FX rate sourcing, no independent security
review, and it is pre-1.0. See [what it does not guarantee](#what-ledgercore-does-not-guarantee).

- **Pick LedgerCore when** you already run PostgreSQL, want the accounting rules
  enforced inside it, and need to audit or fork the whole system.
- **Pick LedgerCore when** you need closed periods with a maker-checker adjustment
  flow and a tamper-evident journal, at hundreds of tx/s per ledger.
- **Pick Formance when** you want Numscript, open source under MIT, or throughput
  well beyond a single PostgreSQL ledger, and accept a larger system to run.
- **Pick TigerBeetle when** raw transfer volume and latency dominate and you can
  keep names, metadata and policy in another database.
- **Pick Modern Treasury when** you want a managed service and are not
  willing to operate a ledger yourself.

---

## Quickstart

Requires Docker with Compose v2. Nothing else.

```bash
git clone https://github.com/ASanchezT85/ledgercore.git
cd ledgercore
docker compose -f infra/compose/docker-compose.yml up -d --build
```

That brings up PostgreSQL, NATS, a Traefik gateway and the four Go services, and
runs the migrations. Ports are overridable — see [Running locally](#running-locally).

Development mode has authentication disabled, so the tenant comes from a header:

```bash
API=http://localhost:8081
T='X-Tenant-Id: 11111111-1111-1111-1111-111111111111'
```

**Create a ledger and three accounts**

```bash
LEDGER=$(curl -s -X POST $API/v1/ledgers -H "$T" -H 'Content-Type: application/json' \
  -d '{"name":"Quickstart"}' | jq -r .id)

mkacct() { curl -s -X POST $API/v1/accounts -H "$T" -H 'Content-Type: application/json' \
  -d "{\"ledger_id\":\"$LEDGER\",\"name\":\"$1\",\"type\":\"$2\",\"normal_balance\":\"$3\"}" | jq -r .id; }

CASH=$(mkacct assets:cash asset DEBIT)
WALLET=$(mkacct liabilities:customer:wallet liability CREDIT)
FEES=$(mkacct revenue:fees revenue CREDIT)
```

**Post a balanced transaction** — a USD 100.00 deposit, 97.00 to the customer and
3.00 to fee revenue. Amounts are string-encoded integers in minor units.

```bash
curl -s -X POST $API/v1/transactions -H "$T" -H 'Content-Type: application/json' -d "{
  \"ledger_id\": \"$LEDGER\",
  \"idempotency_key\": \"dep-0001\",
  \"description\": \"Customer USD deposit\",
  \"postings\": [
    {\"account_id\":\"$CASH\",  \"direction\":\"DEBIT\",  \"amount\":{\"asset\":\"USD\",\"amount\":\"10000\"}},
    {\"account_id\":\"$WALLET\",\"direction\":\"CREDIT\", \"amount\":{\"asset\":\"USD\",\"amount\":\"9700\"}},
    {\"account_id\":\"$FEES\",  \"direction\":\"CREDIT\", \"amount\":{\"asset\":\"USD\",\"amount\":\"300\"}}
  ]
}"
```

**Check a balance**

```bash
curl -s $API/v1/accounts/$WALLET/balances -H "$T"
```

```json
{"data":[{"asset":"USD","exponent":2,"posted":"9700","pending":"0",
          "available":"9700","held":"0",
          "posted_debits":"0","posted_credits":"9700","version":1}]}
```

**Try an invalid transaction** — 100.00 debited against 50.00 credited:

```json
{"error":{"code":"unbalanced_transaction",
          "message":"debits do not equal credits: asset USD has debits 10000 and credits 5000"}}
```

**Reverse the deposit** — a new compensating transaction, not an edit:

```bash
curl -s -X POST $API/v1/transactions/$TXID/reverse -H "$T" \
  -H 'Content-Type: application/json' -H 'Idempotency-Key: rev-0001' -d '{}'
```

The balance returns to `"posted":"0"` — but `posted_debits` and `posted_credits`
both still read `"9700"`. Nothing was erased.

Every command above was run against a clean `docker compose up` while this
README was written, and all of it is automated in
[`examples/golden-scenarios.sh`](examples/golden-scenarios.sh) — 37 assertions,
including the cases that must fail. The transcript is in
[`docs/oss-transition/VERIFICATION.md`](docs/oss-transition/VERIFICATION.md).

---

## What LedgerCore guarantees

Each of these is enforced in code and covered by a test.

### Balanced

Every posted transaction balances, per asset. The check is a **deferred
constraint trigger in PostgreSQL** that runs at `COMMIT`, so a direct SQL
`INSERT` bypassing the application is rejected too.

### Immutable history

`postings` are append-only: `UPDATE` and `DELETE` raise an exception in the
database — including for a superuser. A `transactions` row may only move
`draft → posted → reversed`.

### Exact money

Amounts are `BIGINT` in minor units plus an asset code and exponent. No floats
anywhere on the money path. More decimals than the asset allows, negative
amounts, and values outside `int64` are rejected rather than rounded.

### Idempotent writes

An idempotency key is required on every mutation. The same key with the same
payload returns the original result with `X-Idempotent-Replay: true`; the same
key with a different payload is an `idempotency_conflict`. Uniqueness is a
database constraint over a payload fingerprint, not a check-then-insert.

### Reversible corrections

A reversal creates a new posted transaction referencing the original; the
original postings are never touched. Retrying the same reversal replays it
(`200` + `X-Idempotent-Replay: true`), because the key is derived from the
original transaction. Asking for a *second, distinct* reversal is a `conflict`.

### Auditable balances

A balance is an aggregation of postings. `posted`, `available`, `pending` and
`held` are reported separately, and `posted_debits` / `posted_credits` expose the
gross movement behind the net figure.

### Tenant isolation in the database

Every business table has Row-Level Security `FORCE`d with a `WITH CHECK` clause,
so one tenant cannot read or write another tenant's rows. Each service connects
as its own `NOSUPERUSER NOBYPASSRLS` role, and the isolation tests run as those
real roles rather than as a superuser.

Schema separation between services is enforced by explicit grants and
cross-schema `REVOKE`s in
[`infra/postgres/init/01-init.sql`](infra/postgres/init/01-init.sql), and checked
by a gate that applies that file to a clean database and then verifies, as the
real runtime role, that it cannot read a sibling schema, cannot run DDL, and
cannot escalate to the maintenance role.

## What LedgerCore does not guarantee

- **No compliance of any kind** — no KYC, AML, sanctions screening, tax handling
  or regulatory reporting. Not PCI, not SOC 2, not audited.
- **Not a payment processor.** It records money movement; it does not move money
  and has no PSP connectivity.
- **No implicit FX, no rate source.** A transaction balances *per asset*. A USD
  debit against a EUR credit is rejected as unbalanced, not silently converted. A
  conversion is a posting group of single-asset entries that cites an FX quote you
  supply (`POST /v1/fx-quotes`); the ledger checks the legs against the quote's
  rate, but it does not fetch rates or revalue balances.
- **No universal reconciliation.** The reconciliation service matches imported
  external records against internal postings. That is one narrow kind of
  reconciliation — not settlement, not provider reconciliation.
- **Webhook delivery is at-least-once**, never exactly-once. Consumers must be
  idempotent.
- **Key management is not production-grade.** Signing keys live encrypted in the
  database under a master key supplied by the environment. A managed KMS is the
  right answer and is not implemented.
- **No independent security review**, no HA story. Benchmarks are from one
  laptop ([docs/benchmark.md](docs/benchmark.md)): ~390 tx/s per ledger (the
  journal chain serialises commits within a ledger), ~1,170 tx/s across ledgers.
  Backups are automated only for the hosted demo ([docs/backups.md](docs/backups.md)).

## Core concepts

| Concept | Meaning |
|---|---|
| **Ledger** | A book of accounts. A tenant may have many. |
| **Account** | A named node — `assets:cash`, `liabilities:customer:wallet` — with a type and a normal balance. |
| **Transaction** | A set of postings that must balance per asset. `draft` or `posted`. |
| **Posting** | One debit or credit against one account, in one asset. Immutable. |
| **Hold** | A **reservation**, not an accounting entry. It reduces `available` and leaves `posted` untouched. Capture links the hold to a separately posted transaction; it does not create one. |
| **Reversal** | A new posted transaction that compensates an earlier one. |

Money is always `{"asset": "USD", "amount": "10000"}` — a string-encoded integer
in minor units, with the exponent held in the tenant asset registry.

## Architecture

Four Go services over one PostgreSQL instance, one schema each, with NATS
JetStream carrying events published through a transactional outbox.

```mermaid
flowchart LR
  C[Client / SDK] --> G[Traefik gateway :8080]
  G --> L[ledger-core :8081]
  G --> I[identity :8082]
  G --> R[reconciliation :8083]
  G --> W[webhooks :8084]
  L --- DB[(PostgreSQL — schemas: ledger, identity, recon, webhooks)]
  I --- DB
  R --- DB
  W --- DB
  L -- outbox poller --> N[(NATS JetStream)]
  N --> R
  N --> W
  I -. JWKS .-> L
```

An integration signs every request with an API credential (key + secret,
HMAC-SHA256 over method, host, path, query and body); the other services ask
`identity` to verify the signature, so the secret lives in exactly one process
and no service ever reads another service's tables
([ADR-023](docs/adr/ADR-023-signed-requests-with-api-credentials.md)). People in
the console use a 15-minute Ed25519 JWT that the services validate against
identity's JWKS. The old `lk_` API keys keep working until 2027-02-01.

Detail: [`docs/architecture.md`](docs/architecture.md) ·
[`docs/invariants.md`](docs/invariants.md) ·
[`docs/concurrency.md`](docs/concurrency.md) ·
[`docs/adr/`](docs/adr/)

## SDKs

| Language | Package | Repository |
|---|---|---|
| TypeScript | [`@ledgercore/sdk`](https://www.npmjs.com/package/@ledgercore/sdk) | [ledgercore-sdk-typescript](https://github.com/ASanchezT85/ledgercore-sdk-typescript) |
| PHP | [`ledgercore/sdk`](https://packagist.org/packages/ledgercore/sdk) | [ledgercore-sdk-php](https://github.com/ASanchezT85/ledgercore-sdk-php) |

Both take a configurable base URL pointing at your own deployment. Neither
depends on any hosted service.

## Running locally

```bash
docker compose -f infra/compose/docker-compose.yml up -d --build          # core stack
docker compose -f infra/compose/docker-compose.yml --profile web up -d    # + console on :3000
docker compose -f infra/compose/docker-compose.yml --profile obs up -d    # + Grafana on :3100
```

Every published port is overridable, so the stack coexists with whatever else you
already run:

```bash
LEDGERCORE_GATEWAY_PORT=18080 LEDGERCORE_POSTGRES_PORT=55432 \
  docker compose -f infra/compose/docker-compose.yml up -d
```

See [`.env.example`](.env.example) for the full list; copy it to
`infra/compose/.env` to make the values stick.

**If the first `up` fails partway** (a port clash, a Ctrl-C), PostgreSQL is left
with a half-initialised data directory and skips its init script on every later
start, producing `no schema has been selected to create in`. Reset with:

```bash
docker compose -f infra/compose/docker-compose.yml down -v
```

### Demo data

An empty console shows nothing. [`examples/demo-data.sh`](examples/demo-data.sh)
loads a small wallet scenario through the public API — a `demo-wallets` ledger
with three wallets, a bank and a fee account, deposits and withdrawals with
fees, one reversal, one captured hold and one discarded draft. Every write
carries a fixed idempotency key, so rerunning it changes nothing.

```bash
bash examples/demo-data.sh                                                    # local compose (X-Tenant-Id)
API=https://ledgercore.sanchezavila.com API_KEY=lk_sandbox_... bash examples/demo-data.sh   # with an API key
```

## Testing

```bash
make test-go
```

Runs vet plus unit tests for every Go module, no database required.
Integration, RLS-isolation and purge tests need PostgreSQL; point them at a
superuser DSN and each service provisions its own roles and schema:

```bash
LEDGERCORE_TEST_ADMIN_URL='postgres://postgres:postgres@localhost:5432/ledgercore' make test-go
```

`scripts/ci-local.sh` runs the whole gate against a clean `git archive`
checkout. **This is the gate this project actually runs.**

> **GitHub Actions is disabled on this repository.** The workflow in
> `.github/workflows/ci.yml` is real and complete — seven jobs covering the Go
> matrix, per-service PostgreSQL integration, database role separation, the
> console build, compose validation, secret scanning and OpenAPI drift — but it
> has never executed here, for reasons on the account rather than in the code.
> Rather than leave a permanently red badge on a repository whose tests pass,
> Actions is switched off.
>
> The file is kept deliberately: **it works in a fork.** Actions is free and
> unmetered on public repositories, so forking this project and pushing gives
> you the full pipeline on your own account. Until then, treat `ci-local.sh` and
> `examples/golden-scenarios.sh` as the evidence, and treat "the tests pass" as
> a claim verified on a machine rather than on every commit.

To check the guarantees end to end against a running stack — including the
concurrency races — run the golden scenarios:

```bash
bash examples/golden-scenarios.sh
```

37 assertions covering deposits, every rejection case, idempotency replay and
conflict, the hold lifecycle, reversal, two concurrency races and the trial
balance. See [`docs/oss-transition/TEST_STRATEGY.md`](docs/oss-transition/TEST_STRATEGY.md).

## Security

See [`SECURITY.md`](SECURITY.md). Short version: report privately, never open a
public issue for a vulnerability, and assume this project has never been
independently audited.

## Contributing

See [`CONTRIBUTING.md`](CONTRIBUTING.md). One rule above the rest: **a
contribution may not weaken a financial invariant.** A change touching the ledger
schema, the money package or the guard triggers needs a test that fails without
it.

## Limitations

The honest list of what is unfinished is in
[`docs/oss-transition/FINAL_REPORT.md`](docs/oss-transition/FINAL_REPORT.md).
Highlights: no KMS, no HA, no global rate limiting, OpenTelemetry wired but
no-op, holds have no accounting representation of their own, and **CI does not
run here** — see [Testing](#testing).

## License

[FSL-1.1-ALv2](LICENSE) (Functional Source License, Version 1.1, with Apache 2.0
as the future license). You may use, modify and redistribute LedgerCore for any
purpose except offering a commercial product or service that competes with it.
**Each version becomes Apache-2.0 on the second anniversary of its release.**

- **v0.1.0 and earlier stay Apache-2.0**, permanently: that licence was granted
  when they were released and cannot be withdrawn. Releases after v0.1.0 are
  FSL-1.1-ALv2.
- The SDKs under [`sdks/`](sdks) remain MIT.

Rationale in
[`docs/oss-transition/LICENSE_DECISION.md`](docs/oss-transition/LICENSE_DECISION.md).
