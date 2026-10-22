# ADR-015 — Transfers between ledgers: a correlated pair of entries

**Status:** accepted · **Date:** 2026-10-19 · **Scope:** `services/ledger-core`

## Context

A ledger is an isolated chart of accounts, and I-1a forbids an entry from
crossing ledgers (composite foreign keys). Real groups still move value
between books: a parent entity pays on behalf of a subsidiary, customer funds
move from one book to another. Accounting answers this with **due-to /
due-from** accounts: each book records its own side against an
inter-ledger account, and the two balances eliminate on consolidation.

## Decision

1. **A transfer is two transactions, one per ledger, never one cross-ledger
   transaction.** `POST /v1/ledger-transfers` takes a `source` and a `target`
   side, each with its `ledger_id`, its `due_account_id` (the inter-ledger
   account of that ledger) and its postings. Each side is a normal posted
   transaction: per-asset balance at COMMIT, every posting in its own ledger
   (I-1a untouched), periods, metadata, overdraft, account status, hash chain.
   Both commit in one database transaction or neither does.
2. **Correlation.** A `ledger_transfers` row (immutable) holds the pair; each
   side carries `transfer_id`, which is immutable and in the hash chain
   (canonical form v5). Member keys are `<key>/source` and `<key>/target`.
3. **The due accounts eliminate.** For every asset, the net movement of the
   source due account plus that of the target due account is zero, and at
   least one asset moves. One side books a receivable and the other a payable
   of the same amount. A deferred constraint trigger checks it at COMMIT,
   whoever writes, together with "exactly two members, one in each ledger".
   The application answers first with `transfer_unbalanced` (422).
4. **Same tenant, two different ledgers.** RLS scopes every row to the
   caller's tenant. Same-ledger moves stay plain transactions.
5. **No saga.** Both ledgers live in one PostgreSQL, so one database
   transaction makes the pair atomic. A saga (reserve → confirm/compensate)
   would only be needed with ledgers in separate databases, which LedgerCore
   does not have.

## Consequences

- (+) I-1a still holds verbatim: no entry has postings in two ledgers.
- (+) Inter-ledger balances always eliminate, enforced by the database.
- (−) A transfer is two transactions, so it is reversed as two transactions;
  section 6 makes that a pair, never one side.

## Amendment: pair reversal and intercompany verification (2026-10-22, roadmap 6.22)

Section 3 judged elimination only at the COMMIT of the transfer, so reversing
one side (each reversal is itself balanced) left the due accounts apart for
good, and nothing reported it. In the simulation they ended 500 apart.

6. **The family of a transfer is its two sides plus every reversal of them**
   (a reversal of a reversal included). `POST /v1/ledger-transfers/{id}/reverse`
   reverses both sides in one call and one database transaction, source first,
   through the same path as `POST /v1/transactions/{id}/reverse`: each
   reversal keeps its `reverses` link, `reason`, `metadata` and
   `frozen_override` apply to both, and `amount` makes it partial (6.12): it
   is in the source side's asset and the target side is scaled by the same
   proportion, rounded down. The sides' reversals are keyed `<key>/source` and
   `<key>/target`, so a retry replays the pair.
7. **A one-sided reversal is refused, not flagged.** The deferred constraint
   trigger of section 3 now also runs when a reversal of a family member is
   inserted, and demands that the due accounts still eliminate per asset over
   the whole family (the "something moved" and "one member per ledger" tests
   stay on the two sides alone). Reversing one leg with
   `POST /v1/transactions/{id}/reverse`, in full or in part, aborts at COMMIT
   and the API answers 422 `transfer_unbalanced`, pointing to the pair
   endpoint. Refusing, rather than allowing and flagging, keeps the invariant
   of section 3 true at every COMMIT whoever writes, instead of only checking
   it later. A reversal of a reversal is judged the same way, so a dispute won
   on one side is refused until the other side is restored too. Rows that
   already broke before the trigger (migration `0042`) are not rewritten; the
   reversal of their remaining leg is allowed because it restores elimination.
8. **A periodic check reports what still slipped through** (old one-sided
   reversals, or rows written behind the guards by a superuser). Every
   `LEDGERCORE_INTERCOMPANY_CHECK_INTERVAL` (default `10m`) ledger-core finds,
   per tenant with transfers, the transfers whose due accounts do not
   eliminate per asset over their family
   (`transfer_elimination_nets(transfer)`) and publishes
   `ledger.intercompany.checked` with them, also when there are none.
   Reconciliation opens one critical `intercompany_break` exception per
   transfer and asset and closes it as `auto_resolved` when a later check no
   longer lists it (I-15, I-16). The tenants are found across tenants through
   `intercompany_tenants()`, a `SECURITY DEFINER` function owned by
   `ledgercore_maint` that returns ids only (the model of `provider_ledgers()`).
