# ADR-011 — Custody balances and settlement batches from the posting mirror

**Status:** accepted · **Date:** 2026-10-19 · **Scope:** `services/reconciliation`, one event in `services/ledger-core`

## Context
Matching (ADR-010) pairs statement *lines* with postings. Two checks it cannot
make:

1. **Custody.** The bank or PSP holding our money reports a balance for an
   account at a cut-off. That balance must equal the ledger's balance for the
   account that represents it.
2. **Settlement.** A PSP settles many captures in one batch: it reports the
   gross captured and the fees it kept, then pays out the net. The captures must
   add up to the gross, and the payout on the bank statement must equal the net.

Reconciliation must never read the ledger schema (architecture rule). It has
only the posting mirror fed by `ledger.transaction.posted`. A reversal emitted
only `ledger.transaction.reversed` (ADR-009 follow-up #2), so the mirror missed
every compensating posting, and any balance computed from it was wrong after
the first reversal.

## Decision
1. **The reversal's compensating transaction also emits
   `ledger.transaction.posted`.** It is a posted transaction like any other.
   `.reversed` still follows and links the two. This closes ADR-009 follow-up
   #2.
2. **The ledger side of a custody balance comes from the mirror.**
   Σ debits − Σ credits of every mirrored posting on the account, in the asset,
   with `posted_at ≤ as_of`. This is computed in SQL (`SUM` is `NUMERIC`, so it
   cannot wrap). A snapshot (`recon.custody_balances`) stores both figures and
   is append-only. A correction is a new snapshot. A difference opens a
   `balance_mismatch` exception, `critical` by default (the exception
   queue with owner and SLA, #50).
3. **A settlement batch is a declared expectation, checked and never
   consumed.** `recon.settlement_batches` stores `batch_ref`, `gross`, `fees`
   (`net` is generated), the clearing account and the metadata key that tags
   the captures (`settlement_id` by default). It is evaluated when created and
   on every run of its source. With no payout row it stays `open`. Otherwise it
   becomes `settled`, or `mismatched` with a `settlement_mismatch` exception;
   both are final. The payout row is only referenced, so ADR-010 matching still
   pairs it with the ledger's payout posting.
4. **Captures are the debit legs** tagged with the batch on the clearing
   account. The ledger's own payout booking (a credit on the same account,
   often carrying the same tag) is not a capture.
5. **Exceptions no longer need a run.** A discrepancy names its source;
   `run_id` is optional.

## Consequences
- (+) Custody breaks and short settlements land in the same SLA-tracked
  exception queue as matching discrepancies.
- (+) Consumers of `.posted` (webhooks subscribers too) now see reversal
  postings. This is a behavior change, noted in the CHANGELOG.
- (−) The mirror balance is only as complete as the mirror. Postings from
  before the reconciliation consumer existed, or ledger history the stream has
  lost, make the ledger side short. The stream has no retention limit today.
- (+) Chargebacks and refunds are lines of the batch (6.13):
  `net = gross − fees − chargebacks − refunds`. The ledger side is the credit
  legs of *linked reversals* (`reverses` carried by `ledger.transaction.posted`
  and mirrored as `reverses_id`, recon 0013) tagged with the batch on the
  clearing account; the payout booking has no link, so it never counts. A
  chargeback therefore keeps its link to the original deposit (6.12). The two
  kinds are verified together: the ledger cannot tell them apart.
- (−) The new exception kinds are not published as
  `recon.discrepancy.detected`, because the event requires a `run_id` and has
  no kind for them. They are visible through the API and the overdue queue.
  Widening the event contract is a separate change.
