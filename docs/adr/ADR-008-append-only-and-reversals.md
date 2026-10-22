# ADR-008 — Immutable history: append-only and compensating corrections

**Status:** accepted · **Date:** 2026-07-24

## Context
An auditable ledger has to be able to show what happened and when — corrections
included. That rules out fixing history with `UPDATE` or `DELETE`, because a
corrected row destroys the evidence of what it previously said. In systems the
team has operated, database-level append-only triggers with a narrow, audited
maintenance escape hatch proved to be the defence that survives any application
bug, precisely because they do not depend on application code being correct.

## Decision
- `postings` is **absolutely append-only**: a `BEFORE UPDATE OR DELETE` trigger
  raises an exception.
- `transactions` only allows the transitions `draft→posted→reversed`; a trigger
  validates which columns may change.
- Every correction is a **compensating transaction**, posted and linked to the
  original (`reversed_by`, reference `reversal-of:<id>`). A partial reversal is a
  compensating transaction for the sub-amount.
- The maintenance escape hatch (`ledger.allow_maintenance`) is documented,
  restricted to a dedicated database role, and every use leaves an audit record.

## Consequences
- (+) The balance at any historical date is reconstructible by aggregating
  postings over their transaction's `effective_at`.
- (+) For audit and dispute purposes the evidence is never destroyed.
- (−) "Fixing a value" always costs an extra transaction. That is the feature.

## Amendment — partial reversals and the effective state (6.12, 2026-10-22)
- A partial reversal (`amount`) is a compensating transaction with each side
  of the original scaled pro rata (largest remainder), linked by `reverses`.
  Only single-asset transactions are reversed in part, and a reversal is only
  reversed in full.
- **Invariant:** the reversals of a transaction that are in force never undo
  more than its debit total. A reversal is in force when its chain of
  `reversed_by` links has even length. The original's row lock serializes
  the check.
- The original stays `posted` until the reversals in force cover all of it;
  the one that does sets `reversed_by` and `status = reversed`, as before.
  Stored status is history and never goes back (the trigger only allows
  `posted→reversed`): after a dispute won the original stays `reversed`, and
  the effective state is computed on read (`reversal.effective_status`).
- A reversal may move a leg onto another account (`account_overrides`). The
  ledger has no holder (ADR-020), so "another account of the same holder" is
  the caller's claim, checked only like any posting.
