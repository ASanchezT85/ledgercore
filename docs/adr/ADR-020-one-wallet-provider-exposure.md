# ADR-020 — Customer funds across providers: one wallet per holder, exposure as a derived view

**Status:** accepted, except §6 (loss allocation), which is **proposed** until
counsel confirms the rule per country · **Date:** 2026-10-21 · **Scope:**
`services/ledger-core`, the coverage and provider views; one consumer in
`services/reconciliation`

## Context

A wallet operator keeps its customers' money at several providers: banks, PSPs,
payers. Two questions must be answerable from the ledger:

1. **How much is at each provider?** The balance of the provider's custody
   account, reconciled against its statement (ADR-011).
2. **Whose money is it?** For a provider P, which holders' funds sit there.

There are two ways to model the second one:

- **Model B — wallet split per provider.** A holder has one liability per
  provider (`liabilities:customer:<c>:<provider>`), and the split is a stored
  balance.
- **Model A — one wallet per holder.** A holder has one liability per asset
  (`holder.available`, plus `incoming` and `receivable`). The per-provider
  split is computed from the provider custody balances and the movements.

Simulations against the local API (2026-10-21, scripts in
`ledgercore-cashela-sims`) ran model B end to end. The books always balanced;
these are the facts that decide:

1. **Every settlement is a rebalance** (`sim_settlement.py`). PSP Z settled batch
   S1, paying 532 into Bank X. The matrix stayed at X +629 / Z −650 until the
   operator reassigned owner by owner, prorating Z's fee. With daily settlement
   and thousands of holders, that is thousands of reassignments a day, each a
   chance to assign wrongly. LedgerCore accepted 200 misassigned (E2) with
   `balanced: true`.
2. **A conversion creates a balance no provider holds yet** (`sim_fx.py`). Ana
   converted 1,000 MXN to 54.45 USD; the USD had to be credited to an arbitrary
   portion (`ana:banco_x`) and the matrix read X −54.45 / SPEI +1,000 until
   treasury executed the trade.
3. **A provider failure splits the loss very differently by rule**
   (`sim_provider_failure.py`). On a loss of 172, allocating by provider (model
   B) versus pro rata over the pool gives Ana 4.52 vs 19.31 and Darío 90.52 vs
   93.54. Darío's 90.52 included money he received *after* the failure, because
   Carla kept spending her Z portion (200 to Darío, 50 withdrawn through Bank X)
   while only Z's own account was frozen. Which rule applies is set by the
   regulation and the terms and conditions, not by the ledger. In many
   e-money regimes (EMIs in the EU, for one) safeguarded funds are a pool and a
   shortfall is shared pro rata. This is not legal advice.
4. **Freezing a holder is not atomic** (`sim_freeze.py`). A parent account
   cannot be frozen (`account_not_postable`), so freezing Beto took 3 PATCH
   calls, and between the first and the last he moved 100 by P2P.

And from the replay of 1,739 real orders (ADR-019): with **one wallet per
holder**, which is how the first tenant's own ledger already works, **547 of
555 wallets matched the operator's balances to the cent** from the order
history alone. The other 8 were manual adjustments the operator made outside
the order flow. No balance needed a per-provider portion to be right.

## Decision

### 1. One wallet per holder

A holder has one `holder.available` liability per asset, plus `holder.incoming`
(funds not yet released) and `holder.receivable` (what the holder owes, an
asset) when the flow needs them, all under the holder's subtree
(`liabilities:holder:<h>:…`). Nothing in the ledger splits it by provider.

A provider has its own accounts per asset: `custody` (money physically there,
asset, `fund_class: customer`), `receivable` and `payable`. Each is identified
as P's by `metadata.provider` or the `provider` path segment
(`domain.ProviderOf`, as `/v1/provider-positions` does today); 6.6 promotes it to
a stored attribute.

Every movement that brings money in or takes it out names the provider's leg
(C3 of the general flow), so `custody(P)` is the ledger's answer to "how much
is at P" and can be reconciled against P's statement.

### 2. Exposure per provider is derived, never stored

**Provider level** (no rule needed). Per ledger, asset and provider:
`custody`, `receivable`, `payable`, and the provider's share of
`customer_assets` in `/coverage`. The ledger-level check stays
`Σ customer assets ≥ Σ customer liabilities` (ADR-011 / #31). Added per
provider: custody of a `customer` account below zero is an exception, since a
provider cannot hold negative money.

**Owner level, the provider × holder matrix (6.3).** Computed on read under the
ledger's loss-allocation rule (§6), never kept as balances:

- **`pro_rata_pool`.** Holder h's exposure to P =
  `balance(h) × custody(P) / Σ customer custody`, per asset. Needs only
  balances.
- **`by_provider`.** A fold over the ledger's movements (ADR-019) in commit
  order, per asset, keeping a portion per (holder, provider):
  - money in through P credited to h: +x on (h, P);
  - money out through P debited from h: −x on (h, P) first, the rest pro rata
    from h's other portions;
  - holder to holder, and fees charged to h: the sender's portions move or
    shrink pro rata;
  - treasury movements between providers (settlements, rebalances) move every
    holder's portions from P to Q pro rata, in **one** step: no
    owner-by-owner reassignment;
  - a conversion's new balance is attributed to the provider whose custody
    receives the bought currency when treasury executes it; until then it is
    reported as `unplaced` (§5).

  ponytail: the fold runs from the start of the ledger on every read. Make it
  start from 6.33's monthly snapshot when it gets slow.

  *Shipped (6.3, `domain.TraceExposure`).* The fold walks every posting of the
  ledger's posted or reversed transactions in `journal_number` order, not only
  tagged ones. Customer liabilities are the buckets (one per holder, one per
  movement for a transit account, one for unnamed ones); customer-class assets
  that name a provider are where money is. The provider of a write comes from
  its movement's net flow on providers (or its own, untagged), so a `complete`
  that only debits transit is still P's. A debit takes from the outflow
  provider first, then pro rata; credits take first what the debited buckets
  gave up, then the inflow providers, else `unplaced`. A transaction whose
  movement touches no bucket is treasury: what leaves P moves every bucket's
  portion at P to the providers money entered, pro rata, capped by what the
  buckets hold at P; money in beyond that places `unplaced` portions; money
  out with nothing in moves nothing (the fee of E1). Transit buckets and
  unnamed liabilities report in the `holder: ""` row.

With no rule set, the owner matrix is refused with
`409 loss_allocation_not_configured`. The provider level always works.

**The check that 6.3 asked for** opens a reconciliation exception, through an
event, as ADR-011 does for custody breaks:

- under `by_provider`: holders' portion at P greater than `custody(P)`
  (*shipped:* break kind `provider_shortfall`, against P's customer assets,
  `custody` plus `claims`, on top of the pool checks below);
- under `pro_rata_pool`: the ledger-level shortfall of `/coverage`, plus any
  negative customer custody. Per-provider backing has no owner meaning in a
  pool.

### 3. Assignment on the ledger side (6.4)

With one wallet there is nothing to assign when debiting a holder: a payout,
P2P or fee debits `holder.available`, under a hold (C4), and that is the whole
decision about the holder. "Which provider pays out" becomes a **dispatch**
decision. The movement names P, and the ledger checks P's liquidity with a hold
on `custody(P)` (`allow_negative: false`), in the same transaction as the
stage. Choosing P (preferred provider, cheapest, largest balance) stays in the
tenant's router. The per-customer split policies 6.4 proposed (largest
balance, pro rata) are dropped, and with them the read→write race of 6.4.

*Shipped (6.4):* `POST /v1/ledgers/{id}/providers/{provider}/holds` resolves
`custody(P)` (the provider's one leaf, customer-class, liquid asset account) and
creates the hold on it; see [invariants.md](../invariants.md).

A settlement or rebalance is one treasury movement: `custody(Q)` (+ fee) /
`custody(P)` or `receivable(P)`. Its fee is the operator's cost, not
prorated across holders.

### 4. Atomic freezing (6.17, 6.26)

- **Holder (6.17).** `POST /v1/accounts/{id}/freeze` on the holder's parent
  account freezes every leaf of the subtree in one database transaction, in id
  order under the same `FOR UPDATE` locks as `PATCH`, so no movement commits
  between the first leaf and the last. With one wallet the subtree is 1–3 leaves
  per asset and has no provider dimension. Modes (`debits`, `credits`, `all`),
  `reason` and `case_ref` shipped with it (6.17); see
  [invariants.md](../invariants.md) I-10b.
- **Provider (6.26).** `POST /v1/ledgers/{id}/providers/{provider}/freeze` freezes its
  custody, receivable and payable accounts: nothing captures, dispatches or
  settles through P. Holders' wallets are **not** frozen: their money is a
  claim on the operator, not on P. Under `by_provider`, the same transaction
  also moves each holder's traced portion at P out of `available` and into
  `holder.provider_claim:<P>`, frozen, recorded with `frozen_override` and the
  reason. That closes the window in which Carla spent her Z portion. Under
  `pro_rata_pool`, nothing else moves until a loss is recognized (§6).
  *Shipped:* the provider freeze (accounts picked by `domain.ProviderOf`, asset
  and liability types; see [invariants.md](../invariants.md) I-10b) and, under
  `by_provider`, the claim move: in the freeze's transaction, under the ledger
  `FOR UPDATE`, the fold of §2 gives each named holder's portion at P
  (`domain.TracedClaims`), one posted transaction (reference
  `provider_claim:<P>`, `frozen_override` with the freeze reason) moves it from
  the holder's wallet leaves (`available` first, up to what is free of holds)
  to `liabilities:holder:<h>:provider_claim:<P>`, created when missing, and
  those accounts are frozen (`all`). The fold keeps a claim account as a
  bucket of its own holding only P, so the holder's later spending never
  touches it and a second freeze moves nothing. With no rule set the freeze
  moves nothing, like under `pro_rata_pool`; unfreezing P leaves the claims
  frozen until a loss booking or an explicit write settles them.

### 5. The window between converting and executing (FX)

A conversion credits the holder in the bought currency before treasury buys
it. The ledger adds no mechanism for this window. It makes it visible and
leaves the policy to the tenant, who picks one of two bookings, both possible
today:

- **Operator inventory (recommended where the operator can pre-fund).** The
  holder is credited at once. The conversion account (ADR-013) is
  `fund_class: own` and carries the operator's open position per currency (6.16
  reports it). Per-asset `/coverage` shows the bought currency short until
  treasury executes, or until the operator keeps a buffer of its own money in
  a customer custody account in that currency. A shortfall that lasts is the
  ledger-level check of §2.
- **Hold until executed.** The holder is credited to `holder.incoming`, and a
  later stage of the conversion movement releases it to `available` when the
  trade settles. Coverage never dips. The holder waits.

Either way there is no arbitrary portion to pick: with one wallet, data point 2
is a per-currency coverage question, and under `by_provider` the balance is
`unplaced` until it has a custody.

### 6. Loss allocation is the tenant's configuration, with no default — **proposed**

> **Proposed, pending legal review.** Which rule applies to a given license and
> country must be confirmed with counsel in that country. Nothing here is legal
> advice.

- `PUT /v1/ledgers/{id}/custody-policy` sets `loss_allocation`:
  `pro_rata_pool` or `by_provider`. It is audited (`ledger.custody_policy.update`),
  returned on every ledger view, and governs what is computed from then on.
- **There is no default.** A ledger without it has a provider-level view only.
  The owner matrix, the per-holder part of the backing check, the claim move of
  §4 and a loss booking are refused with `409 loss_allocation_not_configured`.
  A silent default would pick one side of a legal question for the tenant.
- **Recognizing a loss** is a movement of type `provider_loss`. It writes down
  `custody(P)` against the operator's own funds first, if the tenant books it
  that way (an e-money issuer usually must make customers whole). Whatever
  reaches holders is allocated by the rule: pro rata over every holder's
  balance at that moment, or from each holder's `provider_claim:<P>`. One
  posting group, one reason, one audit row.
- Changing the rule while a loss is open (a provider frozen with claims
  outstanding) is refused with `409 conflict`.

### 7. Closing a holder that still has money (shipped)

Closing a wallet needs a zero balance (I-10b), which a holder inactive for
years never has. With one wallet per holder there is no per-provider balance to
split, so the close is a reclassification inside the holder, not a transfer
out:

- `POST /v1/accounts/{id}/close-holder` on the holder's parent account moves,
  in **one** posted transaction, what every liability leaf holds (per asset) to
  `liabilities:holder:<h>:dormant`, freezes that leaf (`mode: all`, with the
  operator's `reason` and `case_ref`) and closes the emptied leaves. It is
  refused whole for active holds or pending drafts, a negative leaf, a receivable
  with a balance, or a leaf frozen on its own (a compliance freeze is never
  bypassed).
- The dormant leaf is a customer liability of the same holder, so
  `/coverage` and the ledger-level backing check do not move. Under
  `by_provider` the fold reads it as the holder's own bucket (`HolderOf` finds
  `<h>` in the path), so each portion at each provider stays exactly where it
  was; no provider-level check changes either. This is why the sweep does not
  need one dormant account per provider: the split is derived (§2), not stored.
- The holder's money stays the holder's and claimable: unfreeze the dormant leaf
  and pay out with a normal movement. Whether and when unclaimed money escheats
  to the state is law, not ledger: the ledger only makes it visible and
  separate.
- Inactive means no balance change in the holder's liability leaves for N days:
  `GET /v1/ledgers/{id}/inactive-holders?days=N`. It lists; the operator decides.
## Options considered

| | B: wallet split per provider | A: one wallet + derived exposure (chosen) |
|---|---|---|
| Daily PSP settlement | One reassignment per holder per settlement | One treasury movement |
| Conversion before execution | Must credit an arbitrary portion | Per-currency coverage; `unplaced` under `by_provider` |
| Loss allocation | Fixed by the model: by provider | A tenant setting: `pro_rata_pool` or `by_provider` |
| Holder freeze | N provider leaves per asset | 1–3 leaves per asset |
| Accounts | 1 + N per holder per asset; a new provider adds one per holder | Fixed per holder; a new provider adds its own accounts only |
| Spending decision | Which portion to debit, decided by each integration (read→write race) | Only the holder's balance; the provider is a dispatch choice |
| Matches first tenant and replay | No (their ledger is one wallet) | Yes: 547 of 555 wallets to the cent |

B stores an answer that depends on a legal rule. If the rule turns out to be
pro rata, the stored split is wrong by construction and every settlement has
paid for keeping it. A computes the split under whichever rule the tenant
declares, and costs one read-time fold for `by_provider`.

A third option, **provider as a dimension on every posting**, was set aside.
It needs per-posting dimensions the ledger does not have (6.7), and it still
stores a split.

## Consequences

- (+) Settlement, rebalancing and P2P touch no per-provider holder balances, so
  there is nothing to misassign (E2 disappears as a class).
- (+) A holder's balance is one account per asset. That is what the replay
  already proved enough, and what holds, freezes and statements act on.
- (+) The legal question stays a configuration, visible on the ledger and
  audited, instead of being baked into the chart of accounts.
- (−) `by_provider` exposure is computed, not stored: a fold over movements
  that is only as complete as the movements (C3: every external leg must name
  its provider; the replay found 104 orders that did not).
- (−) The owner matrix under `by_provider` depends on ADR-019's movements being
  implemented.
- (−) Tenants that need per-provider segregation by law see the split only
  through the view. If a regulator demands segregated *accounts*, that is a
  chart-of-accounts choice the tenant can still make (the ledger does not
  forbid model B), at model B's costs.

## What changes in the roadmap

- **6.3:** a provider-level exposure endpoint, plus a provider × holder matrix
  computed under the tenant's `loss_allocation` (pool: pro rata; by provider:
  fold over movements), and a backing check that opens an exception through
  reconciliation.
- **6.4:** no per-holder split. The ledger checks provider liquidity with a hold
  on `custody(P)` at dispatch, and choosing the provider stays in the tenant's
  router.
- **6.5:** a new provider adds only its own accounts. A new holder is a fixed
  subtree of 1–3 leaves per asset, created in one call.
- **6.17:** freezing the holder's subtree in one transaction is enough for
  atomicity. Modes, reason and `case_ref` remain.
- **6.26:** freeze P's subtree in one transaction. Under `by_provider`, also move
  each holder's traced portion to a frozen `provider_claim:<P>`. Wallets stay
  active.
