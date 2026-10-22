# ADR-028 — Converting posting rules book a posting group

**Status:** accepted · **Date:** 2026-10-22 · **Scope:** `services/ledger-core`

## Context

A posting rule ([ADR-014](ADR-014-versioned-posting-rules.md)) produces one
transaction, and a currency conversion is a posting group of single-asset
entries citing an immutable quote ([ADR-013](ADR-013-posting-groups-and-fx-quotes.md)).
So the customer rate, the spread and the rounding of a conversion lived in each
integration: `sim_fx.py` built "1,000 MXN → 54.45 USD + 0.55 spread" by hand,
and nothing recorded which logic priced it. Roadmap 6.15 asks for a rule that
produces the group, with its quote and conversion account and the amounts per
currency, and keeps the version.
[ADR-027](ADR-027-computed-amounts-and-repeated-rule-lines.md) gave rules the
arithmetic; this ADR adds the conversion.

## Decision

1. **`fx` on a rule.** A rule may carry `fx: {account_id}` or `fx: {account}`
   (a role the event fills): its conversion account. It is part of the
   `rule_hash` (omitted when unset, so other rules keep their hash) and stored
   in `posting_rules.fx` (migration `0039`).
2. **The event names the quote.** An event for such a rule must send
   `fx_quote_id`; an event for any other rule must not. The quote id is part
   of the stored parameters and of the idempotency fingerprint (omitted when
   unset, so older fingerprints are unchanged).
3. **`convert`, a computed amount.** `{op: "convert", of: [amount],
   rounding}` prices an amount in minor units of the quote's base asset in
   minor units of its quote asset: `× rate × 10^(exp(quote) − exp(base))`,
   rounded by the declared mode, the same arithmetic as ADR-027's `mul`. Only a
   rule with `fx` may use it. The customer rate and the spread are ordinary
   computed amounts on top (e.g. `mul` by `0.99`, then `sub`).
4. **The result is a posting group.** The rule's postings, which must balance
   per asset (I-1), are split into one member per asset, in the order each
   asset first appears in the lines. The group cites the quote and the
   conversion account and goes through the same code as
   `POST /v1/posting-groups` (`createGroupTx`): the quote must not be expired
   and the conversion account's legs must match its rate within one minor
   unit (`fx_quote_expired`, `fx_rate_mismatch`, 422), members are written
   atomically under `<key>/1`, `<key>/2`, … Every member carries
   `posting_rule_id`, so its entry hashes as v4 with the `posting_group=` line.
5. **Provenance.** `posting_events.posting_group_id` (migration `0039`) names
   the group; `transaction_id` is its first member. Re-applying the stored rule
   to the stored event, with the stored quote, reproduces every member's
   postings.
6. **Limits.** A converting event cannot settle a hold (a group member is
   never a hold capture, ADR-013) and its key is at most 240 characters, like
   a group's. Rules without `fx` are unchanged.

## Options considered

| | (a) Client builds the group | (b) Rule books a group with `fx` + `convert` | (c) Rule emits a multi-asset transaction |
|---|---|---|---|
| Which logic priced it is recorded | No | Rule version on every member | Rule version |
| Rate checked against a quote | Yes (group) | Yes (same check) | No (ADR-018 refuses it when required) |
| One entry = one asset | Yes | Yes | No |

(b) reuses the group and the quote check as they are; the rule only decides
the amounts.

## Consequences

- (+) A conversion with a customer rate and a spread is one versioned event;
  the quote, the conversion account, the rule version and every leg are linked
  and immutable.
- (+) The rate check is the one every group and transfer already uses.
- (−) The quote's base→quote orientation is the direction `convert` prices. A
  desk that sells the other way quotes the other pair.
- (−) Reversal stays per member, as for any group (ADR-013).
