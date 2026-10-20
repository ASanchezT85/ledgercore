# ADR-014 — Versioned posting rules: canonical event → entry

**Status:** accepted · **Date:** 2026-10-19 · **Scope:** `services/ledger-core`

## Context

Every client sends raw postings. Two integrations that mean the same business
event ("customer deposit with a fee") can book it differently, the booking
logic lives in each client, and when it changes nothing records which logic
produced an old entry. The roadmap (Fase 4) asks for **versioned posting
rules**: a canonical event goes in, the ledger turns it into entries with a
rule it stores, and each entry names the rule version that produced it. Raw
postings must keep working.

## Decision

1. **A rule is an immutable row per ledger and event type**
   (`posting_rules`, `UNIQUE (ledger_id, event_type, version)`). Publishing a
   rule for an event type that already has one creates version n+1; a trigger
   refuses `UPDATE` and `DELETE`. `rule_hash` is the SHA-256 of the rule's
   canonical JSON (event type and lines), stored with it.
2. **A rule is a list of lines and nothing else.** Each line has:
   - an account: a fixed `account_id` of the ledger, or a role name (`account`)
     the event fills in;
   - a `direction`;
   - an `amount`: the name of one of the event's amounts;
   - an optional `asset` (default: the event's `asset`).

   No arithmetic and no conditions. The event supplies every amount, so
   "gross / net / fee" are three amounts and I-1 rejects an event whose amounts
   do not balance. A line whose amount is `0` is skipped (a fee-free deposit
   uses the same rule).
3. **`POST /v1/posting-events` books a canonical event.** It takes
   `event_type`, `amounts`, `accounts`, `asset`, an optional `rule_version`
   (default: latest), and the usual `reference`, `description`, `metadata`,
   `effective_at` and `idempotency_key`. The rule is applied in the domain and
   the result goes through the normal posting path (`createTransactionTx`).
   Every amount and role the rule names must be present, and nothing else
   (strict, like request bodies).
4. **Provenance is stored and hashed.**
   - The event is stored immutable in `posting_events`, with its parameters,
     the rule id and version, and the transaction it produced.
   - The transaction carries `posting_rule_id`, which is immutable and covered
     by the hash chain (canonical form v4).
   - Re-applying the stored rule to the stored event reproduces the same
     postings.
5. **Idempotency is per event key.** The same key and the same event (rule
   version included as requested) replays the stored transaction. Another
   payload under that key is `idempotency_conflict`. So is a plain transaction
   that already holds the key.
6. **Optional.** `POST /v1/transactions` and posting groups are unchanged.
   Rules produce single transactions; FX conversions stay posting groups
   (ADR-013).

## Options considered

| | (a) Templates in the client SDKs | (b) Expression language (Numscript-like) | (c) Immutable line templates + named amounts |
|---|---|---|---|
| Ledger knows which logic booked an entry | No | Yes | Yes |
| Logic can be audited by reading it | Per client | Needs an interpreter and its semantics | A list of lines |
| Risk | Drift between clients | Large surface (parser, evaluation, errors) | The event must carry every amount |

(c) is the smallest form that answers the question this item is about: which
logic, at which version, produced this entry.

## Consequences

- (+) An entry booked from an event names its rule; the rule cannot change
  under it; old entries stay explainable after version n+1.
- (+) Deterministic replay is testable: same event + same rule version → same
  postings.
- (−) No computed amounts (percent fees, rounding). The client computes them
  and sends them as amounts; I-1 still guards the result.
- (−) A fixed `account_id` in a rule is checked when the rule is published; an
  account frozen or closed later fails the booking with `account_inactive`, as
  a raw posting would.
