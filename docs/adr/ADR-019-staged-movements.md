# ADR-019 — Staged movements: one operation, its stages and its own transit

**Status:** accepted (steps 1 to 4 of 6 implemented; plan below) · **Date:** 2026-10-21 · **Scope:** `services/ledger-core`, one consumer in `services/reconciliation`

## Context

Every money operation of the first tenant (a multi-country wallet with banks,
PSPs and payers as providers), and of most businesses, has the same shape:
**origin → destination**, with explicit components (principal, customer fees,
FX spread, markup, provider cost). Each side is either a holder's balance or
money that enters or leaves through a provider. The operation goes through
stages that happen at different times: quote, authorize, capture, dispatch,
then complete, or fail / cancel, and later maybe a return or chargeback.

LedgerCore records each stage, but nothing ties them together:

- a hold (I-10), a posted transaction, a posting event (ADR-014) or a posting
  group (ADR-013) is each its own object;
- ADR-013 groups entries that commit **at the same instant**, and ADR-015
  correlates the **two sides** of one transfer. Neither spans time;
- so nobody can ask the ledger "is this operation finished, and did it leave
  money behind?".

A replay of 1,739 real orders through LedgerCore (2026-10-21, 1,658 movements
after pairing wallet-to-wallet orders) used one generic template for 8 services:
four posting rules (`authorize_external`, `capture_external`, `fail_external`,
`complete`) plus a capture from a holder's hold. Every stage credits or debits a
**transit** for the operation, and the one check that matters is
**"terminal ⇒ transit = 0"**: whatever entered the operation left it, to the
destination, to revenue or to a cost. To verify it, the replay had to create
**one transit account per order (1,658 accounts)**. Result: **0 of 1,412**
terminal movements left transit, **246** were still open (4,980,389.47 USD) and
**138** of those had been open for more than 30 days (deposits and remittances
on hold that nobody closed). The same replay matched 547 of 555 wallets to the
cent from the order history alone.

What the replay could not get from the ledger: the transit without inventing
accounts, the age of open operations, the margin of each one (it computed fees
10,190.90 + spread 3,634.53 + markup 5.25 − costs 3,999.44 by itself), and an
alarm when a finished operation leaves money in transit.

## Decision

### 1. A `movement` is a stateful object that groups the writes of one operation

`movements` (per tenant, in one ledger) holds:

| Column | Meaning |
|---|---|
| `id`, `ledger_id` | one ledger: a movement never spans ledgers |
| `type` | the tenant's own label (`remittance`, `payroll_run`…), opaque to the ledger (C7: nothing in LedgerCore knows what a remittance is) |
| `reference` | the client's id for the operation (order id), indexed, not unique |
| `status` | see §2 |
| `parent_movement_id` | set on a return / chargeback movement (§6) |
| `fx_quote_id` | optional, the quote the operation was priced with (ADR-013) |
| `opened_at`, `last_stage_at`, `closed_at` | timestamps; age is `now − opened_at` |
| `transit_residual` | set at close when transit was not zero (§4) |
| `metadata` | same rules and allowlist as a transaction's (dimensions: service, corridor, provider…) |

`POST /v1/movements` opens one (`idempotency_key` required), `GET
/v1/movements/{id}` returns it with its derived figures (§5), and `GET
/v1/movements` lists by `status`, `type`, `reference` and age.

The existing write endpoints accept **`movement: {id, stage}`**: `POST
/v1/holds`, hold capture and release, `POST /v1/transactions`, `POST
/v1/transactions/{id}/reverse`, `POST /v1/posting-events` and `POST
/v1/posting-groups` (every member gets it). A write that names a movement:

- locks the movement row `FOR UPDATE` first, so the stages of one movement
  serialize and two movements never wait on each other;
- is judged against the movement's status (§2) in the same database
  transaction as the write;
- stores `movement_id` and `movement_stage` on the transaction (immutable, in
  the hash chain as canonical form **v6**: v5 plus a `movement=<uuid>` and a
  `movement_stage=<stage>` line) or on the hold.

Movements are optional, like posting rules: plain writes behave and hash
exactly as before.

### 2. State machine

```
            authorize       capture        dispatch
   open ───────────▶ authorized ───▶ captured ───────▶ dispatched
     │                   │              │                   │
     │                   │              ├── close(completed)┤
     └──── close(failed | cancelled) ───┴───────────────────┘
                     terminal: completed · failed · cancelled
```

- Stages `authorize`, `capture` and `dispatch` are ordered. A write tagged with
  one of them is accepted while the movement is not terminal and has not
  passed that stage, and it moves the status forward to it. Skipping is
  allowed (a wallet-to-wallet transfer goes straight to `capture`); going back
  is not (`409 movement_stage_invalid`). Several writes may share a stage (two
  partial captures).
- Stages `complete` and `fail` tag the writes that pay out, book components or
  undo. They are accepted in any non-terminal status and do not change it.
- **`POST /v1/movements/{id}/close`** with `outcome: completed | failed |
  cancelled` makes it terminal. `completed` needs the movement to have reached
  `captured`. The last write of a movement may carry `movement.close` to write
  and close in one call.
- Close releases the movement's still-active holds (`reason:
  movement_closed`), so no reservation outlives its operation.
- After close, a write tagged with the movement is refused
  (`409 movement_closed`), except stage `correct` (§4). A replay of a write
  accepted earlier returns its stored response whatever the status (I-4 comes
  before the status check).

Which ledger object each stage creates is the template of the flow, not a rule
the ledger imposes (`a / b` = debit `a`, credit `b`):

| Stage | Origin = holder | Origin = outside (provider) | Destination |
|---|---|---|---|
| authorize | **hold** on `holder.available` | **posting event**: `receivable(P)` / `transit` | — |
| capture | **posting event with `hold_id`** (6.1): `holder.available` / `transit` | posting event: `custody(P)` (+ cost) / `receivable(P)` | — |
| dispatch | — | — | outside: **hold** on `custody(P)` (liquidity, C4); a long wait uses the in-flight recipe of 6.9, which is a **posting** |
| complete | — | — | **posting event**: `transit` / destination, `revenue.*`; `cost.*` / `custody(P)` or `payable(P)` |
| fail / cancel | hold **release**; **reversal** of captured stages | posting event `fail_external` | release of the dispatch hold |

### 3. Transit without one account per movement

A ledger has one or a few **transit accounts**, marked with a new account
attribute `transit: true` (set at creation, never changed). The transit of a
movement, per asset, is **derived**: the net of the postings on transit
accounts of the transactions tagged with that movement, signed by the account's
normal balance. It is not stored, so it cannot drift from the postings
(I-6); a movement has a handful of transactions and `transactions.movement_id`
is indexed, so it is computed on demand.

Two rules make the derivation exact:

- **Attribution.** A posting on a transit account in a transaction without a
  movement is refused (`422 movement_required`). So the balance of each transit
  account always equals the sum of the transits of its movements.
- **No overdraw.** At the end of each tagged transaction, the movement's transit
  in every asset must not have crossed zero to the side opposite its normal
  balance (`422 movement_transit_overdrawn`). It catches paying out or booking
  revenue for more than was captured, at the write that does it.

A transit account is a `liability` with `fund_class: customer` by default:
money in transit is still owed, so `/coverage` keeps counting it (as the 6.9
recipe does with `payouts_in_flight`). A tenant may split transit across several
accounts (per provider, per asset) to spread the hot row (see Consequences).

### 4. The invariant "terminal ⇒ transit = 0", and what happens when it breaks

At close, the ledger computes the transit per asset. The close is **not
refused** when it is not zero: the outcome is an external fact (the provider
said "failed") and the ledger records it. Instead, in the same transaction:

- `transit_residual` is set on the movement, with the amounts;
- the outbox emits `ledger.movement.closed` carrying the residual;
- reconciliation, which consumes the event (it never reads the ledger schema,
  architecture rule), opens a **`movement_transit_residual`** exception in its
  queue (owner, SLA, #50), `high` by default.

The fix is a write tagged `stage: correct` on the closed movement. It requires
a `reason` (1–1024 characters, in the idempotency fingerprint) and writes a
`movement.correct` audit row. When the transit returns to zero, the ledger
clears `transit_residual` and emits `ledger.movement.transit_cleared`, which
resolves the exception. The invariant becomes **I-14**: a terminal movement
without `transit_residual` has zero transit in every asset, and a non-zero
residual always has an open exception.

### 5. Margin per movement

`GET /v1/movements/{id}` returns, per asset, `transit`, `revenue` (net credits
on `revenue` accounts), `cost` (net debits on `expense` accounts) and
`margin = revenue − cost`, over the movement's transactions **and those of its
return movements** (§6), so a refunded remittance shows its net margin. No new
account flag: the account type already says what is revenue and what is cost.
`GET /v1/movements` returns the same figures per row, and
`GET /v1/movements/summary` sums them by `type` and period (`from`, `to`, on
`closed_at`). Aggregation by any metadata dimension (service, provider,
corridor, holder) is 6.7's job; the movement's metadata is what it will group
by.

### 6. Posting rules, `hold_id` and partial reversals

- **Rule versions are pinned at open.** A posting event tagged with a movement
  uses, for its event type, the latest rule version that existed at
  `opened_at`, unless it names `rule_version`. A rule published while a
  movement is open does not change how that movement completes: a 30-day-old
  deposit authorized with v1 closes with v1, so its transit still nets out.
  An event type with no rule at `opened_at` is `rule_not_found` unless the
  event names a version.
- **`hold_id` (6.1).** The capture from a holder is the only stage the replay
  could not book through a rule. 6.1 lets `POST /v1/posting-events` take a
  `hold_id`; with it, every stage of the template goes through versioned rules.
  It is a prerequisite of the tagged-writes PR.
- **Returns and chargebacks (6.12).** A completed movement is never reopened. A
  return is a **new movement** with `parent_movement_id` and its own type. Its
  first write is the reversal (full, or partial and proportional once 6.12
  adds `amount`) of the parent's `complete` transaction, tagged with the new
  movement: it puts the money back in the new movement's transit, and the
  return completes by paying the origin (or `holder.receivable` when the
  balance is short). The `reverses` link of I-5 stays on the transaction; the
  movement link adds the operation. A failure **before** close is not a return:
  its reversals are tagged `fail` on the same movement.

### 7. Idempotency

- `POST /v1/movements` takes an `idempotency_key`; the fingerprint covers
  ledger, type, reference, quote and metadata. Same key and payload return the
  same movement; another payload is `idempotency_conflict`.
- Each stage write keeps its own key, as today, and `movement` (id, stage,
  close) joins its fingerprint. The recommended key is `<reference>:<stage>`
  (the replay's convention), derived from the provider's reference and never
  from a callback's event id (see 6.25).
- Close is idempotent by outcome: closing again with the same outcome returns
  the movement; a different outcome is `409 movement_closed`.

### 8. Age of open movements

`GET /v1/movements?status=open&opened_before=…` lists them (open = not
terminal). A ledger setting `stale_movement_after` (an interval, `null` = off,
set with `PUT /v1/ledgers/{id}/movement-policy`, audited) makes a sweeper in
ledger-core emit `ledger.movement.stale` once per movement that crosses it. The
sweeper reuses ADR-016's pattern: a `SECURITY DEFINER` function owned by
`ledgercore_maint` returns `(tenant_id, id)` of due movements, and each one is
handled in its own tenant transaction. Reconciliation turns the event into a
**`movement_stale`** exception, closed by the movement's close event.

### 9. Out of scope

- **Computing components.** The client still computes fees, spread and markup
  and sends them as amounts (ADR-014). Rules with computed amounts and
  repeatable lines are 6.31.
- **Movement templates.** The ledger does not know which event types a `type`
  uses or which stages it must pass; the tenant's integration drives the
  stages. A declared template can come with 6.31.
- **Movements across ledgers.** A ledger transfer (ADR-015) is not taggable in
  this version.
- **Driving stages from provider callbacks.** Reconciliation's inbox
  (ADR-012/017) does not close or advance movements by itself.
- **Which provider holds a holder's money.** That is ADR-020; it reads
  movements but adds nothing to them.

## Options considered

| | (a) No new object: conventions | (b) Correlation row, like ADR-013/015 | (c) Stateful movement (chosen) |
|---|---|---|---|
| What it is | `movement_id` in metadata, one transit account per operation, the client checks | An immutable row grouping transactions and holds | A row with status, stages and derived figures |
| Transit | One account per operation (1,658 in the replay) or a client-side sum | Derivable, but no "finished" to judge it against | Derived from tagged postings on shared transit accounts |
| "Terminal ⇒ transit = 0" | Each client re-implements it | Not expressible: there is no terminal state | Checked at close, exception if broken |
| Age of open operations | Client-side | No status, so no "open" | `opened_at` + status, sweeper |
| Stage order, writes after the end | Unchecked | Unchecked | Enforced under the movement's row lock |
| Cost | None in the ledger, all in each integration | One table, one column | One table, two columns, one account attribute, a sweeper |

(a) is what the replay did; it works for one careful client and fails C7: every
tenant would rebuild the same checks. (b) fits atomic groupings, which is why
ADR-013 and ADR-015 use it, but a movement's whole point is time: it is open,
then it is closed, and the invariant is about that transition. (c) is the
smallest object that has a state to close.

Two variants of (c) were rejected:

- **Ledger-created hidden transit account per movement.** Keeps today's balance
  machinery, but creates and closes an account per operation (account tree,
  `account_balances` rows, close-when-empty races) for a figure that a sum over
  a few postings gives.
- **Stored per-movement transit balance.** Faster to read, but a second
  balance to keep in sync and to verify. Derive first; store only if reading
  it ever shows up in a profile.

## Consequences

- (+) C2 of the general flow ("terminal ⇒ transit = 0") becomes a ledger
  invariant with an exception queue behind it, without one account per
  operation.
- (+) Margin per operation is a read, and the movement's metadata is the
  grouping key 6.7 needs for margin by service, provider, holder or period.
- (+) Stuck operations (the 138 open for more than 30 days) surface by
  themselves.
- (+) Nothing existing changes: untagged writes hash and behave as before.
- (−) A shared transit account is a hot `account_balances` row: every
  movement touches it at least twice. ponytail: one transit account per ledger
  to start; split per provider or per asset when 6.28's benchmark shows the
  contention.
- (−) The ledger trusts the tenant to tag writes with the right stage; it
  enforces order and closure, not the business meaning of each stage.
- (−) A close with residual is accepted. That is deliberate (the outcome is a
  fact), and the residual is never silent: it is on the movement and in the
  exception queue until a correction clears it.

## Implementation plan (small PRs)

1. **Movement object.** Migration (`movements`, `transit` account attribute),
   `POST/GET /v1/movements`, list with filters, idempotent open. No tagged
   writes yet.
   **Done** (migration `0027`). As built: the table also carries
   `parent_movement_id` and `transit_residual` so steps 3 and 6 need no
   migration, but the API does not expose them yet; `fx_quote_id` is accepted
   on open and must be a quote of the tenant. The list filter `status=open`
   means "not terminal" (§8), so it also returns `authorized`, `captured` and
   `dispatched` movements; the other statuses match themselves. A database
   trigger keeps `accounts.transit` fixed after creation, and another keeps a
   movement's identity and content immutable and a terminal status final. The
   rule that a posting on a transit account needs a movement (§3) arrives with
   the tagged writes in step 2.
2. **Tagged writes.** `movement: {id, stage}` on holds, capture/release,
   transactions, reverse, posting events and posting groups; status rules;
   movement row lock; attribution and no-overdraw rules; hash chain v6; rule
   versions pinned at open. Needs 6.1 (`hold_id` on posting events) merged.
   **Done** (migration `0030`). As built, where it differs from or refines the
   text above:
   - **Stages** accepted are `authorize`, `capture`, `dispatch`, `complete` and
     `fail`. `correct` (§4) and `movement.close` arrive with step 3, so today a
     request that sends them is `400 validation_failed`, and the database check
     on `movement_stage` is widened by that step's migration.
   - **The movement row is locked first**, before the ledger, accounts and
     balance rows, on every path: a tagged transaction, a hold, a reversal, an
     event and, once for all its members, a posting group. A capture or release
     of a hold takes the movement lock before the hold's, the order a
     transaction with `hold_id` uses too, so the two never wait on each other.
     The status is judged only after the write is known to be acceptable (a
     hold that expired, or was already settled, moves nothing), and every
     accepted write stamps `last_stage_at`.
   - **A group tags every member.** `movement` sits on the group request, not
     on each member, and each member is stored with it. All members are in the
     group's ledger, so they are in the movement's. Transit is judged once, after
     the last member (they commit at the same instant, ADR-013), not member by
     member.
   - **Holds.** The hold stores `movement_id` and `movement_stage` (the stage it
     was created in). Capture and release may carry `movement`; the hold must
     belong to that movement (`400` otherwise). A hold that belongs to a movement
     is settled, by capture, release or a transaction with `hold_id`, under that
     same movement, never outside it or under another; a hold with no movement
     can be settled by any write.
   - **A reversal does not inherit the original's movement.** It names one
     explicitly (stage `fail` before the movement ends, §6), and without one it
     is `422 movement_required` if it touches a transit account, like any other
     write.
   - **Only posted entries carry a movement.** A draft that names one is
     `400`, and the table refuses it too: a movement accounts for money that
     moved.
   - **Attribution (§3) is a database rule**, not only an application check:
     `BEFORE INSERT` on `postings` refuses a posting on a transit account when
     its transaction names no movement (`check_violation`, constraint
     `movement_required`, mapped to `422 movement_required`), so ledger
     transfers, adjustments and any other writer are covered too.
   - **No overdraw (§3)** is an application check at the end of each tagged
     write, under the movement's row lock, derived from the postings (transit
     accounts of the movement's `posted` and `reversed` transactions, each
     signed by its normal balance). The account-level overdraft rule still
     applies on top: with a default (`allow_negative: false`) transit account,
     a write that would take the whole account below zero is refused as
     `insufficient_funds` before the per-movement check can speak. A group whose
     members need the account to dip below zero between them needs a transit
     account with `allow_negative`.
   - **Hash chain v6** is as written in §1: `movement=` and `movement_stage=`
     lines after `transfer=`, version line `ledgercore.entry.v6`
     ([ledger-hash-chain.md](../ledger-hash-chain.md)).
   - **Rule versions pinned at open (§6)** use `posting_rules.created_at <=
     movements.opened_at`. `rule_version` in the event wins. An event type with
     no rule at `opened_at` is `404`.
   - **Events.** The posted-transaction outbox payload does not carry the
     movement yet; the consumers that need it (reconciliation, steps 4 and 5)
     read `ledger.movement.*`, which step 3 emits.
   - **Error codes:** `movement_stage_invalid` and `movement_closed` (409),
     `movement_required` and `movement_transit_overdrawn` (422).
   - **Not in this step:** `transactions` tagged by ledger transfers (§9, out of
     scope) and the `GET` filters by movement on transactions, which step 6's
     figures will need.
3. **Close and I-14.** `POST /v1/movements/{id}/close` and `movement.close`,
   residual, hold release, `ledger.movement.closed`; `correct` stage with
   reason and audit; `invariants.md` I-14; golden scenario with the remittance
   of the general flow (100 USD, fee 3, spread 1.20, cost 1.50: transit 0,
   margin 2.70).
   **Done** (migration `0033`). As built, where it differs from or refines the
   text above:
   - **`movement.close` and `movement.reason`** sit on the `movement` object of
     the write, next to `id` and `stage`. They are instructions of the request
     (in its idempotency fingerprint), not stored on the transaction, so a `GET`
     returns only `id` and `stage`. `close` is accepted on transactions,
     reversals, posting events and posting groups (once, after the last
     member), never with stage `correct`.
   - **Hold writes** (create, capture, release) take neither `close` nor stage
     `correct` (`400`): a close releases the movement's holds, so a closed
     movement has none to settle.
   - **`correct`** is `409 movement_stage_invalid` on a movement that has not
     ended (it books with `complete` or `fail`) and `409 movement_closed` on a
     closed one with no residual (nothing to correct). Each correction rewrites
     `transit_residual` to the transit it leaves, the no-overdraw rule still
     applies, and only the one that reaches zero emits
     `ledger.movement.transit_cleared` (with the transaction that cleared it).
     The audit row is `movement.correct`, with the residual before and after,
     the transaction and the reason; the close writes `movement.close`.
   - **The residual** is stored and returned as a list of `{asset, amount}`
     (amounts as strings in minor units); "no residual" is always `NULL`, never
     `[]` (a check in `0033`). `GET /v1/movements/{id}` and the list return it as
     `transit_residual`. `ledger.movement.closed` always carries the list, empty
     when there is none.
   - **Hold release at close** emits `ledger.hold.released` with the new reason
     `movement_closed` and the usual `hold.release` audit row, movement row lock
     first, then the holds, the order every write of the movement takes.
   - **Golden scenario** (`TestRemittanceGoldenScenario`): authorize is a hold
     on the holder, capture a transaction with `hold_id`, dispatch a hold on the
     provider's custody, and complete one transaction with the four legs and
     `hold_id` of the dispatch hold, which also closes the movement. The margin
     (2.70) is read from the revenue and cost balances; the derived figures on
     the movement are step 6.
   - **I-14** is in [invariants.md](../invariants.md) for the ledger's half; the
     open exception behind a residual is step 4.
4. **Reconciliation.** Consume `ledger.movement.closed` / `.transit_cleared`:
   open and resolve `movement_transit_residual`.
   - One durable consumer, `recon-movements`, on `ledger.movement.>` (step 5's
     `ledger.movement.stale` lands on it too); events it does not handle are
     acknowledged and skipped.
   - The exception lives on the tenant's system source `ledger:movements`, has
     no run, is `high` by default and has `details.key` = the movement id. A
     movement holds at most one residual in its life, so there is **one
     exception per movement**, in any status (unique index, recon migration
     `0010`): a redelivered close opens nothing.
   - `transit_cleared` resolves it (audited as `discrepancy.update`, actor
     `system`). A clear that overtakes its close (a NAK redelivery reorders the
     two) records the exception already resolved, so the late close opens
     nothing and no exception stays open for a residual that is gone.
5. **Age.** `stale_movement_after`, sweeper, `ledger.movement.stale`,
   `movement_stale` exception.
   - `stale_movement_after` is a Go duration on the wire (`"720h"`, whole
     seconds, 1m to 87600h, `null` = off) and an `interval` in the ledger
     (ledger-core migration `0035`); the change is audited as
     `ledger.movement_policy.update`.
   - Age counts from `opened_at`. The sweeper (`LEDGERCORE_STALE_SWEEP_INTERVAL`,
     default 5m) lists due movements through `due_stale_movements()` and marks
     each in its tenant transaction: `movements.stale_at`, one
     `ledger.movement.stale` and a `movement.stale` audit row (actor
     `system`). It only picks movements with `stale_at` null and checks again
     under the row lock, so a movement is reported **once**, however many
     sweeps run or the setting changes.
   - Reconciliation opens one `movement_stale` per movement (`medium`, same
     source and key as the residual, recon migration `0012`). The close
     resolves it: `ledger.movement.closed` carries `stale_at` when the
     movement was reported, so a close that overtakes its stale event records
     the exception already resolved and the late stale event opens nothing.
6. **Margin and returns.** Derived figures on `GET`, `GET
   /v1/movements/summary`, `parent_movement_id` and return movements (partial
   amounts once 6.12 lands). Acceptance: rerun the replay with movements
   instead of 1,658 transit accounts and get the same C2 result (0 of 1,412).
   **Done** (migration `0036`, an index on `parent_movement_id`). As built:
   - **Figures** are computed on read, one query per page: per asset,
     `transit` (the movement's own, as I-14 judges it), and `revenue`, `cost`
     and `margin` over its transactions and its returns', status `posted` or
     `reversed`. A reversal counts where it is tagged; an untagged reversal of
     a movement's write is not counted (a reversal never inherits the
     original's movement, step 2).
   - **Returns** are one level deep: the parent must be `completed` (else
     `409 movement_stage_invalid`) and cannot itself be a return (400); a
     chargeback of a refund is a new return of the original. The parent is
     read `FOR KEY SHARE` while the return opens. `parent_movement_id` joins
     the open fingerprint with `omitempty`, so movements opened before keep
     their hash.
   - **Summary** (`GET /v1/movements/summary`) sums each closed movement's own
     figures by `type` and asset, so returns show under their own type and
     nothing is counted twice.
   - **Acceptance.** The replay's claim is pinned by a golden test,
     `TestReplayOneTransitAccount`: 40 operations share one transit account;
     every terminal one reads `transit = 0` from its own figures, the open
     ones add up to the account's balance, and the summary gives the margin
     booked. `TestMovementReturnAndFigures` is the general flow's remittance
     refunded in half (parent margin 2.70 → 1.35).
   - **Full replay rerun** (2026-10-22, the 1,739 orders of the replay in
     `ledgercore-cashela-sims`, adapted to open one movement per order and tag
     every write): with **one** transit account instead of 1,658, **0 of
     1,412** terminal movements hold transit or a residual, the 246 open ones
     hold 4,980,389.47 USD (the shared account's balance, the same figure as
     before), and `GET /v1/movements/summary` gives revenue 14,715.68 USD
     (fee 11,075.90 + spread 3,634.53 + markup 5.25, to the cent) and cost
     4,000.88 (provider fees 3,999.44 plus 1.44 of FX loss, also an expense
     account) by service, which the replayer had to compute by itself.
