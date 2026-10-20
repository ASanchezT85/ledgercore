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
- (−) Reversal stays per transaction; reversing one side breaks elimination at
  the balance level (each reversal is itself balanced). A paired reversal is a
  follow-up.
