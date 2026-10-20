# ADR-012 — Provider callback inbox with deduplication

**Status:** accepted · **Date:** 2026-10-19 · **Scope:** `services/reconciliation`

## Context
Statements arrive as CSV files, once a day at best. Providers (PSPs, payout
rails) also push events as they happen: a payout was paid, a capture settled,
a chargeback opened. They deliver *at least once*, so the same event comes
again on timeouts, on their retries, and on manual replays. These deliveries
are meant to feed reconciliation without double-counting anything.

## Decision
1. **One inbox per source** (`recon.provider_callbacks`), keyed by the
   provider's own event id: `UNIQUE (source_id, event_id)`.
2. **Duplicate = same event id and same canonical payload.** The hash
   covers `event_type`, `occurred_at` (UTC) and `data` re-encoded with sorted
   keys and verbatim numbers. A provider retry that reorders keys or changes
   whitespace still counts as a duplicate. It answers `200` with the stored
   callback and bumps `duplicates`; nothing is processed twice. The same id with
   a different payload is `409`: either the provider reused an id or someone
   tampered with the payload, and neither should be absorbed quietly.
3. **Concurrent first deliveries.** The loser of the unique insert retries
   once and finds the winner's row, so it becomes a duplicate and not an error.
4. **Only one event type is acted on.** `transaction` (canonical data:
   `external_ref`, `amount` in minor units as a string, `asset`, optional
   `direction`) becomes a statement row of the source, under its own import
   `callback:<event_id>`. The next run matches it with whatever rule the source
   has (ADR-010). Every other type is stored as `ignored`: it is kept as
   evidence, with no side effect.
5. **The inbox is behind the platform's auth** (JWT, `reconciliation:write`).
   The tenant's integration receives the provider's webhook, checks the
   provider's signature with the provider's secret, maps the event to the
   canonical shape and relays it. Recon holds no provider secrets.
6. **Stored events are evidence.** A trigger lets only `duplicates` and
   `last_duplicate_at` change.

## Consequences
- (+) A provider's at-least-once delivery becomes exactly-once in the
  statement, and the duplicate count makes noisy providers visible.
- (+) Callbacks and CSV imports share the matcher, the rules and the
  exception queue.
- (−) Providers cannot call LedgerCore directly. Per-source signing secrets
  (stored encrypted, like webhook secrets) and a public endpoint are a
  separate change. *Done in
  [ADR-017](ADR-017-public-signed-provider-callbacks.md).*
- (−) Processing is synchronous inside the request. That is fine for one
  statement row; an async worker is only worth it if callback types with heavy
  work appear.
