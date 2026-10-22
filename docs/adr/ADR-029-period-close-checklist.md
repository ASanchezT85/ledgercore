# ADR-029 — Period close checklist, and what blocks a hard close

**Status:** accepted · **Date:** 2026-10-22 · **Scope:** `services/ledger-core`, `services/reconciliation`

## Context

Accounting periods (I-10d) close in two steps: `soft_closed` admits only
adjustments of the period, `hard_closed` admits nothing. A simulation of a
month-end (`sim_period_close.py`, 2026-10-21) closed a period, soft and hard,
with no warning while 200.00 sat in transit, 50.00 was in flight to a bank, a
hold was active and, worse, an adjustment request dated in the period was still
`pending`. After the hard close that request can never execute: its
`effective_at` falls in a period that admits nothing, and its date is part of
what was approved (I-10e), so it cannot be moved either. A custody simulation
(`sim_custody.py`) showed the other blind spot: an unidentified deposit parked
in a suspense account can stay there forever and nothing reports it.

The facts a close needs live in two services. Movements, holds, adjustment
requests, suspense balances and `/coverage` are ledger-core's; unmatched
statement rows and open settlement batches are reconciliation's. A service
reads only its own schema (architecture rule 1), and reconciliation knows no
ledgers (its sources are per tenant).

## Decision

1. **A checklist per period, in each service.**
   `GET /v1/periods/{id}/close-checklist` (ledger-core) lists, each with its
   count, the date of the oldest and the oldest few ids:
   - movements not yet terminal (transit and in flight), split by status;
   - closed movements still holding a transit residual (ADR-019 §4);
   - active holds;
   - adjustment requests `pending` or `approved` dated in the period;
   - suspense balances at the period end, with the date of the oldest entry
     the balance still contains (FIFO);
   - the assets `/coverage` reports uncovered at the period end.

   An object counts when it started before the period end and is still open
   now. `GET /v1/reconciliation/close-checklist?as_of=<period end>` lists, per
   source, the statement rows still `unmatched` dated before `as_of` and the
   settlement batches still `open` declared before it. The console (or any
   client) shows both; neither service calls the other.

2. **Soft and hard close surface it.** `PATCH /v1/periods/{id}` returns the
   ledger's checklist in `checklist` whenever the period ends up closed. It is
   read in the same transaction, under the period's `FOR UPDATE` lock.

3. **Only stranded adjustments block, and only the hard close.** Everything
   else on the list is an operational fact that a close does not change: a
   movement in transit keeps moving in the next period, a hold is released or
   captured later. A pending adjustment request dated in the period is
   different: the hard close makes it unexecutable for good. So a hard close
   with such requests is refused with 409 `period_pending_adjustments`, unless
   it carries `force: true` and a `reason` (1–1024 characters). The forced
   close writes its `period.transition` audit row with `forced`, `reason` and
   `stranded_adjustment_requests`, in the hash-chained audit log (6.35).
   Execute, reject or cancel the requests is the normal way out; a stranded
   request can still be cancelled after a forced close.

   This follows the pattern the ledger already uses to relax a rule (the
   frozen override, I-10b): an explicit flag, a mandatory reason, and an audit
   row in the same transaction. Refusing outright was rejected: the operator
   must be able to close the books on time even if a request cannot be
   resolved that day, and the audit row records who chose to.

   A soft close is never refused. Requests dated in the period that adjust an
   earlier period are also stranded by it, until the period is closed hard and
   they can only be cancelled; the checklist lists them for that reason.

4. **Suspense is an account attribute.** `accounts.suspense` (set at creation
   or with `PATCH`, audited as `account.update`) marks the accounts that park
   unidentified money. The ledger cannot tell a suspense account by its name:
   nothing in LedgerCore knows a tenant's chart of accounts.

## Consequences

- (+) A month-end can no longer pass in silence; the response to the close is
  the list of what is still open, with ages.
- (+) No adjustment request is stranded without an audited decision.
- (−) The race between a hard close and a new request is closed by locks, not
  by a database rule: creating a request reads the period `FOR SHARE`
  (`checkPeriodTx`), so it waits for the close or sees it. A writer that
  bypasses the API can still close a period with pending requests; they then
  fail at execution with 422 `period_closed`, as before.
- (−) Reconciliation's half is per tenant, not per ledger, and it is a second
  call. Mapping sources to ledgers is a separate change.
- (−) The suspense age is FIFO: it assumes what left the account was the
  oldest money. With partial identifications in another order the age may be
  younger than the real oldest deposit; it is never older.
