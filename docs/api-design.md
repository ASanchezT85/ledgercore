# API design

The contract lives in [`../contracts/openapi/`](../contracts/openapi/) — four
OpenAPI 3.1 documents, one per service, written before the handlers. This page
explains the conventions they encode and why.

## Shape

REST over JSON. Path-versioned: every route is under `/v1`. Resources are
plural nouns; state changes that are not CRUD are sub-resource verbs
(`POST /v1/transactions/{id}/reverse`, `POST /v1/holds/{id}/capture`) rather than
a `PATCH` with a magic field, because "reverse" and "set status to reversed" are
not the same operation and should not look alike. `PATCH /v1/accounts/{id}`
fits that rule rather than breaking it: freezing, closing or changing the
overdraft policy moves no money and creates nothing — it only sets attributes
of the account — so it is a plain partial update.

| Service | Base | Operations |
|---|---|---|
| ledger-core | `/v1/ledgers`, `/v1/accounts`, `/v1/transactions`, `/v1/holds`, `/v1/fx-quotes`, `/v1/posting-groups`, `/v1/posting-rules`, `/v1/posting-events`, `/v1/ledger-transfers`, `/v1/movements`, `/v1/trial-balance`, `/v1/statements`, `/v1/provider-positions` | 57 |
| reconciliation | `/v1/reconciliation/...` | 8 |
| identity | `/v1/auth`, `/v1/users`, `/v1/tenants`, `/v1/api-keys`, `/.well-known/jwks.json` | 7 |
| webhooks | `/v1/webhook-subscriptions`, `/v1/webhook-deliveries` | 7 |

All four are reachable through one gateway on port 8080, which routes by path
prefix. A client sees a single API.

## Versioning

`v1` is **additive-only**. A new optional field or a new endpoint ships in place;
anything that would break an existing client means `v2`, served alongside `v1`
with a `Sunset` header on the old one.

Pre-1.0 caveat, stated plainly: **`v1` here means the API shape, not a stability
promise backed by a track record.** This project is early-stage. The intent is
additive-only, the discipline is in CI as an anti-drift check, but there is no
history of honouring a deprecation window yet because there has been nothing to
deprecate.

## Money on the wire

```json
{"asset": "USD", "amount": "10000"}
```

An integer in minor units, **encoded as a string**. Two reasons, both learned the
hard way in systems this design reacts to:

- A JSON number in JavaScript is a float. `9007199254740993` does not survive
  `JSON.parse`. A string does.
- A decimal string like `"100.00"` invites a client to do arithmetic on it as a
  float. Minor units make that mistake harder to reach for.

The exponent is not on the amount — it lives in the tenant's asset registry, so
`USD` is 2, `JPY` is 0, `BTC` is 8, and nothing has to agree on a per-request
basis. Formatting happens at the display boundary only.

## Errors

One shape, everywhere:

```json
{"error": {"code": "unbalanced_transaction",
           "message": "debits do not equal credits: asset USD has debits 10000 and credits 5000",
           "request_id": "e0464ae2209d9d17cbc108fa15bd834e"}}
```

- **`code`** is a stable, machine-readable string. It is part of the contract:
  clients branch on it, so renaming one is a breaking change.
- **`message`** is for a human reading a log. It is *not* stable and clients must
  not parse it — but it is written to be worth reading. `"debits 10000 and
  credits 5000"` tells you what to fix; `"validation error"` does not.
- **`request_id`** is on every error and every response, so a support
  conversation can start with an identifier instead of a timestamp.

The catalogue is in [`errores-api.md`](errores-api.md). The codes exercised in
the verification transcript:

| Code | HTTP | Meaning |
|---|---|---|
| `unbalanced_transaction` | 422 | Debits ≠ credits for some asset |
| `idempotency_conflict` | 409 | Key reused with a different payload |
| `insufficient_funds` | 422 | Hold exceeds available balance, or a posting would take an `allow_negative: false` account below zero |
| `account_inactive` | 422 | Transaction or hold touches a closed account, or a frozen one whose freeze mode refuses that posting direction (`all`, `debits`, `credits`; a transaction or reversal with `frozen_override` may touch frozen ones) |
| `account_not_postable` | 422 | Transaction or hold touches a parent account (other accounts live under its `:`-separated name) |
| `parent_account_has_activity` | 422 | New account would sit under an account that already has postings or active holds |
| `period_closed` | 422 | Transaction dated in a closed accounting period (`hard_closed`, or `soft_closed` without `adjusts_period_id` naming it) |
| `fx_quote_expired` | 422 | Posting group cites an FX quote past its `expires_at` |
| `fx_rate_mismatch` | 422 | Posting group's conversion legs do not match the FX quote's rate (more than one minor unit apart) |
| `fx_quote_required` | 422 | The ledger has `require_fx_quote` on and the transaction (or ledger transfer) moves more than one asset without a quote (ADR-018) |
| `transfer_unbalanced` | 422 | Ledger transfer's due accounts do not eliminate (per asset, source plus target net on the due accounts must be 0) |
| `approval_required` | 422 | Adjustment (`adjusts_period_id`) sent to `POST /v1/transactions` instead of an approved adjustment request |
| `self_approval` | 403 | The maker of an adjustment request tried to approve it |
| `request_hash_mismatch` | 409 | An approval names a `request_hash` other than the request's |
| `hold_expired` | 409 | Capture or release (or `hold_id` on a transaction) of a hold past its `expires_at` |
| `movement_stage_invalid` | 409 | A write names a stage its staged movement has already passed (ADR-019) |
| `movement_closed` | 409 | A write names a staged movement that already ended (a replay of an earlier write still returns it) |
| `movement_required` | 422 | A posting on a transit account needs a transaction that names a movement |
| `movement_transit_overdrawn` | 422 | A write would take a movement's transit below zero: it pays out or books more than was captured |
| `conflict` | 409 | Already reversed, already captured, already released, a period transition backwards, or an adjustment request step out of order |
| `metadata_not_scalar` | 422 | A metadata value is an object, an array or null |
| `metadata_too_large` | 422 | Over 50 metadata keys, a key of 0 or over 64 bytes, or a value over 500 bytes |
| `metadata_pii_detected` | 422 | A metadata key or value looks like an email, card number, phone or IBAN (never echoed) |
| `metadata_key_not_allowed` | 422 | The key is outside the ledger's metadata allowlist |
| `validation_failed` | 422 | Malformed input; the message names the field |
| `not_found` | 404 | Absent, or belongs to another tenant — indistinguishable on purpose |

`not_found` covering both absence and another tenant's resource is deliberate: a
`403` would confirm the id exists, which is an enumeration oracle across tenants.

## Idempotency

Required on every mutation, as an `Idempotency-Key` header or an
`idempotency_key` body field (the body wins if both are present). Behaviour:

| Situation | Response |
|---|---|
| First use | `201`, resource created |
| Same key, same payload | `200` + `X-Idempotent-Replay: true`, the original resource |
| Same key, different payload | `409 idempotency_conflict` |

Keys are scoped per tenant and do not expire. Backed by a unique constraint plus
a payload fingerprint, not by a check-then-insert — so concurrent duplicates
cannot both pass. See [`architecture.md`](architecture.md#idempotency).

### Retries after a rejection

A key is recorded only when the request succeeds: the idempotency record is
written in the same transaction as the posting. A request rejected with
`422 insufficient_funds` (or any other error) stores nothing, so its key is not
reserved. Sending the same request again later is evaluated from scratch; if
money has arrived in the meantime, it executes.

This is how payment APIs normally behave, but it is easy to get wrong in a
scheduler that keeps retrying a withdrawal:

- **One key per business operation.** A withdrawal the customer asked for gets
  one key (for example `wd-2026-0042`), reused by every network retry of that
  same request. An attempt that someone decides to make later is a new
  operation, with a new key.
- **Do not retry blindly after a `422`.** A `422` answers about the content or
  the balance, not about the network. Retrying with the same key only succeeds
  if the balance changed, and then the money moves without anyone deciding it
  should. Stop, show the error, or start a new operation on purpose.
- **Retry the network, not the answer.** Timeouts, `5xx` and `429` are retried
  with the same key. A `422` is not.

## Strict request bodies

Every request schema is `additionalProperties: false`, and the handlers enforce
it:

```json
{"error":{"code":"validation_failed","message":"unknown field \"counter_account_id\""}}
```

A typo in a field name is a rejection, not a silently ignored value. For an API
where an ignored field can mean money going somewhere unintended, failing loudly
is the correct trade against convenience.

Query strings are held to the same standard. Each endpoint declares the
parameters it accepts (`httpx.StrictQuery`, one map per service next to its
routes); any other is a `400 validation_failed` that names it:

```json
{"error":{"code":"validation_failed","message":"unknown query parameter \"metadata.order_id\" (accepted: asset, cursor, limit)"}}
```

An ignored filter is worse than a rejected one: the response looks valid and
the report is wrong. A route absent from the map accepts no parameters.

## Pagination

Keyset with an opaque cursor. Responses are `{"data": [...], "next_cursor": "..."}`;
`next_cursor` is absent on the last page. Cursors are opaque by contract — they
encode a sort key, and clients must not construct or decode them.

Offset pagination was rejected: it skips or duplicates rows when the underlying
set changes between pages, which for a ledger means an export that silently
misses a transaction.

## Identifiers

UUIDv7 everywhere. Time-ordered, so they cluster well in an index, without
exposing a sequential count of the business the way an auto-increment does.
Ids are stable and never reused. External references belong in `reference` or
`metadata`, not in the id.

## Authentication

Integrations authenticate with an **API credential** (`api_key` + `api_secret`)
and **sign every request** ([ADR-023](adr/ADR-023-signed-requests-with-api-credentials.md)).
The secret is shown once, never travels, and a token alone is not enough: a copied
request, log line or token is useless for any other request.

| Header | Value |
| --- | --- |
| `X-Api-Key` | the public key id, `ak_<env>_<20 chars>` |
| `X-Timestamp` | unix seconds; the server accepts ±300 s |
| `X-Nonce` | 16–64 chars of `[A-Za-z0-9_-]`, new on every request (remembered 600 s) |
| `X-Signature` | `hex(HMAC-SHA256(api_secret, canonical))` |

```
canonical = "LC1-HMAC-SHA256"  \n METHOD  \n host  \n path  \n query  \n api_key
            \n timestamp  \n nonce  \n idempotency_key  \n hex(sha256(body))
```

- `host` is the lower-cased `Host` the client connects to (the gateway must keep
  it; a proxy that rewrites it breaks the signature). It ties a signature to the
  deployment it was made for.
- `path` is re-encoded segment by segment and `query` is decoded, sorted by key
  then value and re-encoded, both with RFC 3986 unreserved characters only. **The
  query is signed**: changing `?limit=` or `?status=` after signing is
  `signature_invalid`.
- `idempotency_key` is the `Idempotency-Key` header, or empty.
- `body` is the exact bytes sent; the hash of the empty string when there is none.
- The normative examples are `contracts/test-vectors/request-signatures.json`;
  the Go, TypeScript and PHP implementations all pass that file. The SDKs sign
  automatically when configured with a key and a secret.

What the server guarantees: the key id decides the tenant, the environment and
the scopes (closed by default; a credential is created with the list it needs);
a `sandbox` credential is refused by production and the other way round
(`environment_mismatch`); a credential may carry an IP allow-list (IPv4/IPv6
CIDRs) in `observe` mode (the address is only counted) or `enforce` mode
(`403 ip_not_allowed`), judged on the TCP peer or, behind a configured trusted
proxy, the client address it reports; revocation and expiry are read from the database on
every request; a nonce is accepted once per credential, across every service and
replica; if identity cannot be reached the request is refused with `503`, never
accepted unverified. A retry after a timeout is a **new** request: new nonce, new
timestamp, same `Idempotency-Key` for operations that move money. Rotate with
`POST /v1/api-credentials/{id}/rotate`: the old pair keeps working during an
overlap window (24 h by default). Errors: `signature_missing`, `signature_invalid`,
`timestamp_skew`, `nonce_reused`, `credential_expired`, `credential_revoked`,
`environment_mismatch`, `ip_not_allowed` ([catalog](errores-api.md)).

Console users (people) do not sign: they sign in with email and password and the
console uses a 15-minute JWT minted from their session
([ADR-021](adr/ADR-021-console-users-and-sessions.md)). Services validate it
against identity's JWKS.

**Which environments an account may use** depends on its onboarding status
([ADR-024](adr/ADR-024-onboarding-state-machine.md)): sandbox credentials once
email, authenticator and phone are verified, **live credentials only after the
LedgerCore back office approves the account**. Asking for a credential of an
environment the account has not earned is `403 forbidden` with
`account_not_verified` / `account_not_approved` in the message, and a live
credential of an account that stops being approved (suspended) is refused at
signature verification.

**The old `lk_…` API keys** (exchanged for a bearer token at `POST /v1/auth/token`,
[ADR-006](adr/ADR-006-auth-by-token-exchange.md)) are deprecated: until
**2027-02-01** they keep working and every response made on their behalf carries
`Deprecation: true` and `Sunset: Mon, 01 Feb 2027 00:00:00 GMT`; after that date
(or earlier with `LEDGERCORE_LEGACY_API_KEYS=deny`) they answer
`401 legacy_credential_retired`. To migrate: create a credential, give the SDK
`apiKey` + `apiSecret`, remove the token exchange.

Development mode (`LEDGERCORE_AUTH_DISABLED=true`) accepts `X-Tenant-Id`
instead. The hardened compose overlay refuses to start with it.

## Webhooks

`X-LedgerCore-Signature: t=<unix>,v1=<hex hmac>` over the timestamped body.
Verification must reject a stale timestamp, not only a bad MAC — otherwise a
captured request can be replayed forever. Both SDKs ship a verifier; rotation
keeps the previous secret valid for a grace window so a receiver can roll over
without downtime.

Delivery is **at-least-once**. Retries use backoff and give up after a maximum
attempt count. Receivers must deduplicate on the event id.

## Keeping the contract honest

A contract nobody checks becomes documentation of an API that no longer exists.
Two guards:

- **`contracts` CI job** — lints the OpenAPI documents and fails if
  `contracts/openapi/` has drifted from the copies the console serves.
- **SDKs generated from the documents**, so a contract change that nobody
  implemented shows up as an SDK that does not compile.

Neither of these catches a *handler* that diverges from its document while the
document stays self-consistent. That gap is real and is listed in
[`TEST_STRATEGY.md`](oss-transition/TEST_STRATEGY.md#known-gaps): there is no
end-to-end SDK test against a running instance.

## Reading the contract locally

```bash
# In the ledgercore-console repository, checked out next to this one:
pnpm install && pnpm dev
# http://localhost:3000/docs/api — Scalar reference, served from a vendored
# bundle, no external network access required.
```
