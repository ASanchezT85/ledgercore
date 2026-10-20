# ADR-013 — Posting groups and immutable FX quotes

**Status:** accepted · **Date:** 2026-10-19 · **Scope:** `services/ledger-core`

## Context

A transaction may already carry several assets: I-1 balances it per asset,
so a USD debit never pays a EUR credit (I-9, "no implicit FX"). A currency
conversion can be written today as one transaction through a conversion
account:

```
DEBIT  customer:usd   100.00 USD   CREDIT fx:usd   100.00 USD
DEBIT  fx:eur          92.13 EUR   CREDIT customer:eur  92.13 EUR
```

It balances, but nothing records *why* 100.00 USD became 92.13 EUR. The rate
lives in the client's head or in free-text metadata, nothing checks the two
legs against it, and the entry mixes two currencies, so a per-currency view of
the journal has to split it.

The roadmap (Fase 4) asks for the model regulated ledgers use instead: **one
entry balanced per asset**, multi-currency operations as a **posting group** of
such entries, and an **immutable FX quote** the group cites.

## Decision

1. **An FX quote is an immutable row** (`fx_quotes`, per tenant): base asset,
   quote asset, `rate` (decimal string, at most 18 fractional digits, > 0:
   1 unit of base = `rate` units of quote, in major units), `source` (a short
   label such as `ecb` or `desk`), `quoted_at` and `expires_at`. A trigger
   refuses `UPDATE` and `DELETE` for every role except the maintenance purge.
   A quote is a rate, not an execution: it may back any number of groups until
   it expires. `POST /v1/fx-quotes`, `GET /v1/fx-quotes/{id}`.
2. **A posting group is N ≥ 2 single-asset transactions written atomically**
   (`posting_groups`, `POST /v1/posting-groups`, `GET /v1/posting-groups/{id}`).
   Every member goes through the normal posting path — per-asset balance at
   COMMIT, one ledger, periods, metadata allowlist, overdraft, account status,
   hash chain — inside one database transaction: all members commit or none
   does. Members are `posted`, never drafts, holds captures or adjustments.
   Each member carries `posting_group_id`, set at insert and immutable.
3. **A member holds one asset.** The API rejects a mixed member with
   `validation_failed`; a trigger on `postings` refuses a second asset in any
   transaction that has a `posting_group_id`, whoever writes it. Plain
   transactions keep I-9 as before: still allowed to carry several assets.
4. **A group may cite a quote and a conversion account** (`fx: {quote_id,
   account_id}`). Then, across the group's members, the conversion account's
   net movement in the base asset (`b`) and in the quote asset (`q`) must be
   non-zero, of opposite sign (the account takes one currency in and pays the
   other out), and `q` must be `b × rate × 10^(exp(quote) − exp(base))`
   rounded down or up to a whole minor unit — the ledger does not pick a
   rounding mode, it refuses anything further than one unit (`fx_rate_mismatch`,
   422). The quote must not be expired when the group is written
   (`fx_quote_expired`, 422). Other legs (fees, spreads in a third account)
   are free; only the conversion account is judged.
5. **Idempotency is per group.** One `idempotency_key` covers the request,
   with a fingerprint over every member; members get the derived keys
   `<key>/1`, `<key>/2`, …. Same key and payload replays the group; a
   different payload, or a derived key already taken by another transaction,
   is `idempotency_conflict`.
6. **The hash chain covers membership.** A member serializes as canonical
   form v3: v1/v2 plus a `posting_group=<uuid>` line
   ([`ledger-hash-chain.md`](../ledger-hash-chain.md)). Every existing entry
   keeps its v1/v2 bytes.

## Options considered

| | (a) Rate in metadata | (b) FX inside one multi-asset transaction | (c) Group of single-asset entries + quote |
|---|---|---|---|
| Rate recorded | Free text, mutable by allowlist changes | Quote id on the transaction | Immutable quote row |
| Legs checked against the rate | No | Yes | Yes |
| One entry = one asset | No | No | Yes |
| Existing API | Unchanged | Unchanged | Unchanged (additive endpoints) |

(b) checks the rate but keeps mixed entries, which is the part the roadmap
asks to remove from FX flows. (c) costs one table and one column more and
gives per-currency entries.

## Consequences

- (+) A conversion is reproducible: the quote that priced it, the account that
  absorbed it and every leg are linked, immutable and covered by the chain.
- (+) Nothing existing changes: transactions without a group behave and hash
  exactly as before.
- (−) Reversal stays per transaction. Reversing one member of an FX group
  leaves an open position on the conversion account, visible in its balance;
  reversing a whole group in one call is a follow-up.
- (−) The rate check is enforced by the application, inside the group's
  database transaction, not by a database constraint: the asset exponents
  live in the Go asset registry. The database enforces single-asset members
  and the immutability of quotes, groups and membership.
- (−) The quote's content is not in the members' hash, only the group id is;
  the quote and group rows are protected by their immutability triggers.
