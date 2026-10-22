# Architecture

Four Go services over one PostgreSQL instance, with NATS JetStream carrying
events published through a transactional outbox. Every design choice below has
an ADR in [`adr/`](adr/); this document is the map, the ADRs are the reasoning.

## Boundaries

```mermaid
flowchart TB
  subgraph client[Client]
    SDK[SDK / curl]
  end

  SDK --> GW[Traefik gateway :8080]

  subgraph services[Go services]
    L["ledger-core :8081<br/>ledgers · accounts · transactions<br/>postings · holds · reports"]
    I["identity :8082<br/>tenants · API credentials<br/>signature check · JWKS"]
    R["reconciliation :8083<br/>external imports · matching"]
    W["webhooks :8084<br/>subscriptions · signed delivery"]
  end

  GW --> L
  GW --> I
  GW --> R
  GW --> W

  subgraph db[PostgreSQL — one schema per service]
    SL[(ledger)]
    SI[(identity)]
    SR[(recon)]
    SW[(webhooks)]
  end

  L --> SL
  I --> SI
  R --> SR
  W --> SW

  L -. outbox poller .-> N[(NATS JetStream)]
  I -. outbox poller .-> N
  N --> R
  N --> W

  I -. JWKS .-> L
  I -. JWKS .-> R
  I -. JWKS .-> W
```

Two rules hold this together, and breaking either is what turns a set of
services back into a distributed monolith:

1. **A service reads only its own schema.** There is no cross-schema query
   anywhere. If `reconciliation` needs to know a transaction was posted, it
   learns it from an event, not from `ledger.transactions`.
2. **A service never calls another service on the write path.** The only
   synchronous cross-service dependency is fetching identity's public JWKS,
   which is cached and does not touch a database.

## Domain model

```mermaid
erDiagram
  TENANT ||--o{ LEDGER : owns
  LEDGER ||--o{ ACCOUNT : contains
  LEDGER ||--o{ TRANSACTION : records
  TRANSACTION ||--|{ POSTING : "has 2..n"
  ACCOUNT ||--o{ POSTING : "is debited or credited by"
  ACCOUNT ||--o{ HOLD : reserves
  HOLD }o--o| TRANSACTION : "captured against"
  TRANSACTION }o--o| TRANSACTION : "reversed by"
```

| Entity | Notes |
|---|---|
| **Ledger** | A book of accounts. A tenant may have many; they do not interact. |
| **Account** | A path-like name (`assets:cash`), a type (`asset`, `liability`, `equity`, `revenue`, `expense`) and a normal balance (`DEBIT` or `CREDIT`). Types are fixed; the naming convention is yours. |
| **Transaction** | `draft` → `posted` → `reversed`, or `draft` → `discarded`. Only firm transactions are checked for balance. |
| **Posting** | Immutable. One account, one direction, one asset, a strictly positive `BIGINT` amount. |
| **Hold** | A reservation against an account's available balance. Not an accounting entry. |

Identifiers are UUIDv7: time-ordered, so they index well, without exposing a
sequential count of your business.

## The posting model

A transaction carries two or more postings. Each is a single-sided movement:

```
DEBIT   assets:cash                 USD 10000
CREDIT  liabilities:customer:wallet USD  9700
CREDIT  revenue:fees                USD   300
```

There is no "from/to" field, deliberately. A transfer with a fee is not two
accounts, it is three — and a model that forces every movement into a pair
either loses the fee or invents a second transaction that can drift from the
first. The constraint is the accounting one: per asset, debits equal credits.

Amounts are integers in minor units, with the exponent living in the tenant's
asset registry rather than on each row. Over the API they travel as strings, so
a JavaScript client cannot silently lose precision past 2^53.

### Lifecycle

```mermaid
stateDiagram-v2
  [*] --> draft: create with status=draft
  [*] --> posted: create (default)
  draft --> posted: POST /transactions/{id}/post
  draft --> discarded: POST /transactions/{id}/discard
  posted --> reversed: POST /transactions/{id}/reverse
  reversed --> [*]
  note right of posted
    Balance check runs here.
    Postings become immutable.
  end note
  note right of reversed
    A NEW posted transaction is
    created. The original is not
    edited — only flagged.
  end note
```

A `draft` is staging, not a financial fact: it is created in one request with
all its postings (they are append-only from insert, so it cannot be edited or
assembled over several requests) and is not balance-checked until it becomes
firm. It leaves that state by being posted or by being discarded (`discarded`,
terminal; its pending amounts are released and it never enters the hash
chain). Once `posted`, the postings can never change. A
correction is always a new compensating transaction.

## Balances

Four numbers, reported separately because they answer different questions:

| Field | Meaning |
|---|---|
| `posted` | The sum of posted postings. The accounting truth. |
| `held` | Sum of active holds. Money reserved but not moved. |
| `available` | `posted` minus `held`. What a new hold or debit can draw on. |
| `pending` | Movement from transactions that are not yet firm. |

`posted_debits` and `posted_credits` are also returned, so a net of zero can be
distinguished from no activity at all — which is what makes a reversal legible
in the balance rather than invisible.

`account_balances` is a materialised projection updated in the **same database
transaction** as the postings that move it. There is no eventual-consistency
window and no reconciliation job to catch up. A verifier
(`ledger.verify_account_balances`) recomputes it from the postings and active
holds on demand and reports drift; `ledger.rebuild_account_balances` (operator
command `ledger-core rebuild-balances`) fixes it under the posting locks.

Posted history is also **tamper-evident**: every entry of a ledger carries a
gap-free `journal_number` and an `entry_hash` chained to the previous entry,
assigned at COMMIT under a per-ledger lock. `ledger-core verify-chain`
recomputes the chain and `ledger-core anchor-heads` exports each ledger's head
for publishing outside the database ([ledger-hash-chain.md](ledger-hash-chain.md)).

## Holds

A hold is a **reservation layer**, and the semantics are worth stating plainly
because ambiguity here is where systems lose money:

- Creating a hold lowers `available`. It does **not** create postings and does
  not change `posted`.
- A hold larger than `available` is rejected with `insufficient_funds`.
- **Capture does not move money.** Either post the payment with `hold_id` —
  the hold is captured, linked and released in the same commit, before the
  overdraft check, so the payment may spend exactly what was reserved — or post
  it yourself and pass its id to the capture call afterwards. A partial capture
  releases the remainder. On an `allow_negative: false` account only the first
  form works once the reservation covers the balance: an unlinked payment
  cannot spend reserved funds.
- Capturing or releasing a hold twice is a `conflict`.
- Holds carry an expiry.

The consequence: holds do not appear in the trial balance, because nothing has
been posted. If you need reserved funds to show up in your accounts, model them
as a posting to a dedicated liability account and use the hold only for the
availability check.

## Idempotency

Every mutation requires a key, either as `Idempotency-Key` or in the body.

```mermaid
sequenceDiagram
  participant C as Client
  participant S as ledger-core
  participant D as PostgreSQL

  C->>S: POST /v1/transactions (key=K, payload=P)
  S->>D: INSERT ... UNIQUE(tenant_id, key) + fingerprint(P)
  alt first time
    D-->>S: inserted
    S-->>C: 201 Created
  else same key, same payload
    D-->>S: unique violation, stored fingerprint == fingerprint(P)
    S-->>C: 200 + X-Idempotent-Replay: true (original result)
  else same key, different payload
    D-->>S: unique violation, fingerprint differs
    S-->>C: 409 idempotency_conflict
  end
```

The uniqueness is a database constraint, not a `SELECT` followed by an
`INSERT` — so two identical requests racing each other cannot both find "no
existing row" and both write. The fingerprint covers the fields that change the
meaning of the request and ignores the ones that do not, which is what
`TestIdempotencyFingerprintSemanticFields` pins down.

## Authentication

Integrations sign every request with an API credential
([ADR-023](adr/ADR-023-signed-requests-with-api-credentials.md)); people in the
console use a JWT minted from their session
([ADR-021](adr/ADR-021-console-users-and-sessions.md)).

```mermaid
sequenceDiagram
  participant C as Client
  participant L as ledger-core
  participant I as identity

  C->>L: POST /v1/transactions + X-Api-Key, X-Timestamp, X-Nonce, X-Signature
  L->>L: hash the body (bounded), keep it for the handler
  L->>I: POST /internal/v1/signatures/verify (signature material + body hash)
  I->>I: credential lookup (revocation, expiry), HMAC, window, environment, nonce INSERT
  I-->>L: tenant, environment, scopes
  L->>L: scope check, handler
  L-->>C: 201
```

The `api_secret` is shown once and stored **encrypted** with the master key
(the server has to recompute the HMAC), and only identity ever decrypts it, only
for the length of a verification. The price of that is one internal hop per
request and identity on the critical path of the three data services; if
identity cannot be reached the request is refused (503), never accepted. There
is no verification cache: revocation, expiry and the one-use nonce are read from
the database every time, and the nonce's primary key makes a replay fail across
services and replicas alike. The services never read identity's tables.

The console's 15-minute EdDSA JWT is validated the other way: the service
checks the signature against identity's cached JWKS, with no per-request round
trip. Signing keys are encrypted at rest with the same master key; rotation
means publishing a new `kid` in the JWKS. The old `lk_` API keys (token
exchange, [ADR-006](adr/ADR-006-auth-by-token-exchange.md)) are accepted with a
deprecation notice until 2027-02-01.

For local development, `LEDGERCORE_AUTH_DISABLED=true` takes the tenant from an
`X-Tenant-Id` header. The hardened compose overlay refuses to start with it.

## Events and the outbox

Publishing an event after a commit loses it whenever the process dies in
between. So nothing publishes directly:

```mermaid
sequenceDiagram
  participant A as Service
  participant D as PostgreSQL
  participant P as Outbox poller
  participant N as NATS JetStream

  A->>D: BEGIN
  A->>D: write state change
  A->>D: INSERT INTO outbox (event)
  A->>D: COMMIT
  Note over D: state and event commit together,<br/>or neither exists
  P->>D: SELECT ... FOR UPDATE SKIP LOCKED
  P->>N: publish
  P->>D: mark published_at
```

`SKIP LOCKED` lets several poller instances run without coordinating. Delivery
is **at-least-once**: a crash between publishing and marking republishes the
event. Every consumer is therefore idempotent, using deterministic ids and
`ON CONFLICT DO NOTHING`. Event schemas are JSON Schema documents in
[`../contracts/events/`](../contracts/events/).

## Multi-tenancy

Pooled multi-tenancy: one database, one set of tables, `tenant_id` on every
business row, and Row-Level Security doing the filtering.

```sql
CREATE POLICY tenant_isolation ON postings
  USING      (tenant_id = current_setting('app.tenant_id')::uuid)
  WITH CHECK (tenant_id = current_setting('app.tenant_id')::uuid);
ALTER TABLE postings FORCE ROW LEVEL SECURITY;
```

`FORCE` matters: without it the policy does not apply to the table's owner.
`WITH CHECK` matters: without it a tenant could *write* a row belonging to
another and simply not see it afterwards.

Every access goes through `pgxutil.WithTenantTx`, which opens a transaction and
issues `SET LOCAL app.tenant_id`. A query that skips it sees nothing, which
fails loudly rather than leaking.

Four database roles, one per service, all `NOSUPERUSER NOBYPASSRLS`, each with
privileges on its own schema only. A fifth role owns migrations; a sixth
(`ledgercore_maint`, no login) owns the `SECURITY DEFINER` maintenance
functions, so a compromised service cannot call itself into a purge. The full
model is in [`postgres-role-model.md`](postgres-role-model.md).

## Concurrency

See [`concurrency.md`](concurrency.md).

## Persistence and migrations

Goose migrations, embedded in each service's binary, numbered and never edited
after merge. They run as the migrator role — the runtime roles hold no DDL
privilege at all, so a compromised service cannot alter a table or drop a
trigger. In compose, a one-shot `migrate` container runs them and exits before
the services start.

## Observability

Structured JSON logs via `log/slog`, a request id on every response and every
error body, and a `/healthz` per service. OpenTelemetry is wired through the
standard `OTEL_*` environment variables and is a **no-op when they are unset** —
which is the honest description of its current state: the plumbing exists, the
instrumentation is thin.

## What is not here

- No KMS. The master key is an environment variable.
- No global rate limiting. The gateway can do per-IP limiting; nothing in the
  services enforces a quota.
- No high availability. One PostgreSQL, one of each service, no failover story.
- No FX engine (rates arrive as client-supplied immutable quotes, ADR-013), no
  settlement, no payment-provider connectivity.
