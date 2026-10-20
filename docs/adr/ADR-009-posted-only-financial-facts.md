# ADR-009 — Financial facts are posted entries; drafts stay, but as non-facts

**Status:** accepted · **Date:** 2026-10-19

## Context
Phase 2 of the roadmap left one open question: should the journal hold only
`posted` facts, with the `draft → posted` flow moved to a separate table or
event stream? The roadmap flagged it as a large change that touches the core of
the API and both SDKs, to be decided before anyone builds it.

This is how drafts exist on `main` (`9f9fcee`). Paths are relative to
`services/ledger-core/internal/adapters/postgres/`; `mig/` means its
`migrations/` directory.

- **One table, three states.** `transactions.status` is
  `CHECK (status IN ('draft','posted','reversed'))` (`mig/0001_init.sql:77`).
  There is no `pending`, `void` or `held` transaction state. "Pending" exists
  only as the `pending_debits/credits` balance columns, which sum the postings
  of drafts (`mig/0001_init.sql:222`). Holds are a separate table with their own
  lifecycle (`mig/0001_init.sql:235`).
- **Transitions.** `transactions_guard()` allows only `draft→posted` and
  `posted→reversed` (`mig/0016_accounting_periods.sql:231-243`). The header is
  immutable even while the row is a draft. Postings are append-only from insert
  (`mig/0005`), so a draft cannot be edited, assembled over several requests or
  discarded.
- **The hash chain already treats drafts as non-facts (#28).** Only `posted`
  and `reversed` rows are chained. The deferred trigger assigns
  `journal_number`, `prev_hash` and `entry_hash` at the COMMIT that posts the
  row (`mig/0014_journal_hash_chain.sql:116, 158-163`). A check constraint
  forbids a draft from carrying a link (`transactions_chain_not_draft`,
  `mig/0014:41`). The canonical form excludes `status`, `posted_at` and
  `reversed_by_id` (`mig/0014:66-67`). Neither posting nor reversing changes a
  hash, and `verify_ledger_chain` skips drafts.
- **Periods (#30).** The period of a transaction is decided by `effective_at`.
  The guard runs on insert of any status and again on `draft→posted`
  (`mig/0016:177-184`; app mirror in `store.go:1038, 1189, 1293`). A draft
  dated in a period that later closes can never be posted. It cannot be
  discarded either, so it stays stuck forever.
- **Balances and reports.** `available = posted − held`; drafts never reduce
  it (`internal/domain/domain.go:279-282`). Drafts are excluded from the trial
  balance, statements, coverage and the posted columns of rebuild/verify. They
  still block closing an account (`domain.go:637`) and turning an account into
  a parent (`store.go:287`).
- **Events.** Creating a draft emits nothing (`store.go:1066-1069`).
  `draft→posted` emits `ledger.transaction.posted` (`store.go:1207`), the same
  event a direct post emits. Reconciliation subscribes only to that subject
  (`services/reconciliation/internal/adapters/natsconsumer/consumer.go:72`).
  Downstream consumers therefore never see drafts.
- **Public surface.** These parts of the API expose drafts:
  - `POST /v1/transactions` takes `status: draft|posted`, default `posted`.
  - `POST /v1/transactions/{id}/post`.
  - `GET /v1/transactions?status=`.
  - The `TransactionStatus` enum (`contracts/openapi/ledger.v1.yaml:612, 837, 1741`).

  Both SDKs expose `post()` and the status filter
  (`sdks/typescript/src/client.ts:274-292`,
  `sdks/php/src/Resources/Transactions.php:67-80`). The console shows drafts as
  "pending", read-only (`apps/console/app/(console)/transactions/transactions-view.tsx:54-60`).
- **Audit and reversals.** Transaction create/post/reverse are deliberately
  outside `audit_log` (`docs/audit-log.md:11-12`). Reversal requires a posted
  original (`domain.go:763`).
- **Maker-checker** (in progress in parallel) models an adjustment as a
  separate request with its own hash, approvals and a single execution. That
  intention lives outside `transactions` by construction.

So the evidence layer is already posted-only. The chain, the anchors, the
balances that matter, the reports and the event stream all ignore drafts. What
remains is a storage and API question: draft rows sit in the same table as
facts, and they have no exit other than being posted.

## Options considered

| | (a) Leave as is | (b) Posted-only table; intents elsewhere | (c) Keep drafts in place, close the gaps |
|---|---|---|---|
| **Hash chain (#28)** | Already posted-only | No gain: `transactions_chain_not_draft` already guarantees it. The 0014 backfill and `entry_canonical` would have to be carried across a table split. | No change |
| **Periods (#30)** | Stuck drafts in closed periods | Intents need their own period check at execution; the stuck case moves, not disappears | Discard gives stuck drafts an exit |
| **Maker-checker** | Unaffected | Could share an "intent" table with drafts, but the two have different lifecycles (hash + 2 approvers vs. a single post) | Rule: maker-checker never stores its intent as a draft; execution writes a posted entry directly |
| **Audit** | No change | No change | Discard is audited; post stays unaudited like create |
| **Reconciliation** | Sees only posted (correct) | No change | No change |
| **API / SDKs** | No change | **Breaking:** `status: draft`, `/post`, the status filter, `pending` balance and the enum change shape in OpenAPI, both SDKs and the console | Additive: one endpoint, one enum value, one event |
| **Data migration** | None | Move every existing draft and its postings and pending balances. That requires the maintenance hatch on append-only tables, with RLS and FKs. | None |
| **Effort** | 0 | ≈ 3–4 sessions plus SDK releases | ≈ 1 session |

## Decision
Option **(c)**. We do not split the table.

- **Definition.** A *financial fact* is a `transactions` row with
  `journal_number IS NOT NULL`, which means `posted` or `reversed`. Every
  ledger guarantee is stated over facts only: the chain, anchors, periods at
  post time, balances, reports, events and reconciliation. This holds today.
  The ADR writes it down; it does not build it.
- **A draft is staging, not a fact.** It never enters the chain or the event
  stream and never moves `available`. The `transactions` table may keep holding
  drafts.
- **Drafts get an exit.** We add a terminal transition `draft→discarded`. It
  releases the pending balance, writes a `transaction.discard` audit row and
  emits a `ledger.transaction.discarded` event. It also unblocks account close
  and stuck drafts in closed periods. Postings stay untouched (append-only); the
  discarded status alone excludes them, exactly as `draft` already does. A
  discarded row is never chained.
- **Maker-checker does not use drafts.** An adjustment request is its own
  intention record. Its execution creates a posted transaction in one step.
- **Revisit (b)** only if a concrete need appears that (c) cannot meet. Two
  examples: a regulator or auditor requires that the journal table hold
  nothing but facts, or drafts need editable postings. If that happens, it
  should land before 1.0, while breaking changes are still allowed.

## Consequences
- (+) No breaking change to the API, the SDKs or the console. No data
  migration.
- (+) The posted-only guarantee rests on database constraints that already
  exist, not on a refactor.
- (−) Facts and staging rows share a table, so any query over `transactions`
  must filter by `journal_number IS NOT NULL` or by status. The reports
  already do.
- (−) The `transactions_guard()` transition list grows by one. The next
  `CREATE OR REPLACE` must start from the body in 0016.

## Follow-up work (roadmap items, not implemented here)
1. **Discard drafts.** `POST /v1/transactions/{id}/discard`:
   - add `discarded` to the status CHECK and to `transactions_guard()`;
   - move pending balances back;
   - audit the action and emit the outbox event plus its JSON schema;
   - update OpenAPI and both SDKs;
   - add an integration test that a draft in a hard-closed period can be
     discarded.
2. **Reversal mirrors reach reconciliation.** A reversal creates a posted
   mirror but emits only `ledger.transaction.reversed` (`store.go:1316`).
   Reconciliation listens only to `.posted`, so it never sees the
   compensating postings. Either emit `.posted` for the mirror or teach
   reconciliation `.reversed`.
   Done in ADR-011: the compensating transaction emits `.posted` too.
3. **Fix docs that contradict the code.**
   - `docs/architecture.md:125` says a draft "can be assembled over several
     requests". Postings are append-only, so it cannot.
   - The OpenAPI says `pending` "includes … uncaptured holds"
     (`ledger.v1.yaml:524`). Holds feed only `held`.
   - Write the "financial fact" definition into `docs/invariants.md`.
4. **Maker-checker guard.** State in its doc and test that executing an
   approved request writes a posted transaction and never a draft.

Related findings, outside this decision:
- Expired holds are never set to `expired`, and capture ignores `expires_at`
  (`store.go:1550-1619`). This contradicts the OpenAPI.
- In-transaction capture via `hold_id` writes no `hold.capture` audit row
  (`store.go:676-719`).
