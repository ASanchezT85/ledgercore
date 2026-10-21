# ADR-018 — A ledger can require a quote for every conversion

**Status:** accepted · **Date:** 2026-10-21 · **Scope:** `services/ledger-core`

## Context

[ADR-013](ADR-013-posting-groups-and-fx-quotes.md) judges a conversion against
an immutable quote (±1 minor unit, before `expires_at`), but only in a posting
group. Two other paths convert without any check:

- a plain transaction with postings in several assets, which I-9 allows as
  long as each asset balances;
- a side of a transfer between ledgers ([ADR-015](ADR-015-transfers-between-ledgers.md)),
  whose target can swap the asset it received through a conversion account.

A simulation of 20 money scenarios (2026-10-21) booked **0.01 MXN → 500 USD** in
a ledger transfer. The ledger balanced, because the conversion account absorbs
the difference, and nothing said no. The books were right; the rate was not.

## Decision

1. **`ledgers.require_fx_quote`, off by default.** Set with
   `PUT /v1/ledgers/{id}/fx-policy` (`{"require_fx_quote": true}`), audited as
   `ledger.fx_policy.update`, returned on every ledger view. It locks the
   ledger `FOR UPDATE`, like the metadata policy, so each movement is judged by
   the value committed before it. It governs movements written from then on;
   nothing stored is re-judged.
2. **A plain transaction in more than one asset is refused while it is on**
   (`422 fx_quote_required`), drafts included. It carries no quote on purpose:
   a transaction's entry hash would have to cover it, and a posting group is
   already the unit that holds one. Convert with a posting group, or with a
   ledger transfer that cites `fx`. Replays of transactions accepted earlier
   still return the stored response, and reversals are not blocked: undoing a
   conversion is never refused by the policy.
3. **`POST /v1/ledger-transfers` accepts `fx: {quote_id, account_id}`**, as a
   posting group does. `account_id` is the conversion account, on either side.
   The postings of both sides are judged by `domain.CheckConversion`, the same
   function as ADR-013: opposite signs, `|q| = |b| × rate × 10^(exp(quote) −
   exp(base))` within one minor unit, quote not expired (`fx_rate_mismatch`,
   `fx_quote_expired`). The quote and the account are stored on
   `ledger_transfers` (`fx_quote_id`, `fx_account_id`, immutable) and are part
   of the idempotency fingerprint.
4. **A transfer that moves more than one asset without `fx` is refused if
   either of its two ledgers has the policy on.** A transfer of one asset is
   unaffected.
5. **Out of scope.** Posting rules and adjustments keep booking what their
   definitions say; a rule that converts is the tenant's own, versioned
   decision (ADR-014).

## Options considered

- **Always require it.** Breaks every client that converts without a quote
  today. Off by default, on per ledger, lets a tenant move at its own pace.
- **Put `fx` on `POST /v1/transactions`.** The quote would have to join the
  transaction's canonical form (a new hash-chain version) or be checked and
  forgotten. Refusing and pointing at posting groups costs a client nothing it
  could not already do.
- **Reuse `PUT /v1/ledgers/{id}/metadata-policy`.** That call replaces its
  body; a client that sends only its allowlists would silently switch the
  policy off. A separate call cannot do that.

## Consequences

- (+) With the policy on, no conversion in the ledger lacks a quote check.
  `0.01 MXN → 500 USD` is `fx_rate_mismatch`.
- (+) One rule for the rate: transfers and groups share `CheckConversion`.
- (−) A ledger that turns it on can no longer book a multi-asset plain
  transaction; those clients move to posting groups.
- (−) The check judges the conversion account only. A transfer moving a third
  asset the quote does not cover is not refused for it, as with a group.
