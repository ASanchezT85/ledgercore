# Concurrency

What happens when two requests arrive at the same time, and why the answer is
not "we hope they do not".

The general approach: **push the race to PostgreSQL and let it be settled by a
constraint or a row lock.** Application-level checks are for fast, descriptive
errors, never for correctness — a `SELECT` followed by an `INSERT` in Go has a
window between them, and money systems find that window.

---

## Isolation model

Transactions run at PostgreSQL's default **Read Committed**. That is a
deliberate choice, not an oversight: the invariants that must survive
concurrency are each protected by something stronger and more specific than an
isolation level.

| Race | Protected by |
|---|---|
| Duplicate request with the same idempotency key | Unique constraint on `(tenant_id, idempotency_key)` + payload fingerprint |
| Two holds against the same funds | `SELECT ... FOR UPDATE` on the balance row |
| Two payments against the same funds | Row lock taken by the balance write, checked on the figures it returned |
| Two transfers between the same accounts in opposite directions | Balance rows always locked in `(account_id, asset)` order |
| A movement and a freeze/close of one of its accounts | Account row: `FOR SHARE` by the movement, `FOR UPDATE` by the status change |
| A movement and the freeze of a whole holder (`POST /v1/accounts/{id}/freeze`) | Ledger `FOR KEY SHARE`, then every account of the subtree `FOR UPDATE` in id order — one transaction, so no movement commits between the first leaf and the last |
| Two reversals of one transaction | Conditional update on `transactions.status` |
| Unbalanced write from any path | Deferred constraint trigger at `COMMIT` |
| Event published without its state change | Same-transaction outbox insert |
| Two outbox pollers | `FOR UPDATE SKIP LOCKED` |

Serializable isolation would add retry-on-serialization-failure handling to
every write path in exchange for guarantees these mechanisms already give. If a
future invariant genuinely needs it, it should be adopted for that path, with
the retry loop written, not switched on globally and hoped for.

## Duplicate requests

Two identical `POST /v1/transactions` with the same key arriving simultaneously
race on the unique index. One inserts; the other gets a unique violation, reads
the stored fingerprint, finds it matches, and returns the original result with
`X-Idempotent-Replay: true`. If the fingerprint does not match, it is a
`409 idempotency_conflict`.

There is no window, because there is no check-then-insert: the constraint *is*
the check.

**Measured.** 20 identical requests fired in parallel against a clean stack:

```
      1 201      (created)
     19 200      (replay)
balance: posted 5000   —   not 100000
```

## Concurrent holds against the same balance

Creating a hold takes a row lock on `account_balances` for that
`(account_id, asset)` before reading availability:

```sql
SELECT posted_debits, posted_credits, held
FROM account_balances
WHERE account_id = $1 AND asset = $2
FOR UPDATE
```

Everything from the availability check to the `held` increment happens inside
that lock, so concurrent holds serialise on the account rather than all reading
the same stale availability.

**Measured.** An account funded with USD 100.00; 20 holds of USD 10.00 fired in
parallel — exactly ten fit:

```
     10 201                (accepted)
     10 422                (insufficient_funds)
balance: held 10000, available 0
```

Not one cent over-reserved.

> **Edge case, stated honestly.** If no `account_balances` row exists yet, `FOR
> UPDATE` has nothing to lock, so two first-ever holds on a brand-new account
> can both pass the lock. Both then compute an availability of zero and are both
> rejected, so no over-reservation is possible — but the protection in that
> instant comes from the account being empty, not from the lock.

## Concurrent payments against the same balance

An account with `allow_negative: false` must not be overdrawn by two payments
that each saw enough money. There is no separate read-then-write: the balance
write itself is the lock.

```sql
INSERT INTO account_balances (...) VALUES (...)
ON CONFLICT (account_id, asset) DO UPDATE SET posted_debits = ... + EXCLUDED...
RETURNING posted_debits, posted_credits, held
```

The second payment's upsert waits on the first one's row lock; under Read
Committed it then re-applies its delta to the row the first one committed, and
`RETURNING` hands back that combined result. The overdraft check runs on those
figures, still holding the lock, and a violation rolls everything back. Unlike
the hold path, this also covers a brand-new balance row: concurrent first
inserts collide on the primary key, and the loser takes the update path.

Every transaction aggregates its postings per `(account_id, asset)` and writes
them in that order, so two transfers between the same accounts in opposite
directions lock the same rows in the same order and cannot deadlock.

**Tested.** `TestConcurrentSpendsCannotShareABalance` fires 20 payments of 600
against a balance of 1000 — exactly one is accepted and the wallet ends at 400.
`TestOppositeTransfersDoNotDeadlock` fires 40 alternating-direction transfers
between two accounts; all succeed.

## Freezing or closing an account under traffic

Every transaction and new hold reads the accounts it touches `FOR SHARE`, in id
order, and checks their status there. `PATCH /v1/accounts/{id}` reads the
account `FOR UPDATE`. Both take the ledger row `FOR KEY SHARE` first, so the
lock order is the same and the account's `postable` flag is settled against a
concurrent child creation. The two account lock modes conflict, so:

- a freeze waits for the postings already in flight on the account to commit;
- a posting that arrives during a freeze waits for it, and under Read Committed
  re-reads the locked row — it sees `frozen` and fails with `account_inactive`;
- postings among themselves only share-lock the account, so they are not
  serialised by it.

The `FOR UPDATE` is taken before anything is read, not just by the final
`UPDATE`. The `UPDATE` alone would also wait, but a close judges emptiness on
the balances it read first: without the lock up front it could read an empty
account, wait for a deposit in flight, and then close an account holding that
deposit. With it, the balances are read only once no movement can still be
running.

**Tested.** `TestFreezeAndPostingsSerializeOnTheAccountRow` holds the account
lock in one transaction and races the other side against it: a freeze waits for
a share-locked posting; a close waits for an in-flight deposit and then refuses
with `conflict`; a payment and a hold that arrive during a freeze wait and are
rejected with `account_inactive`. Removing either lock makes the matching
subtest fail.

**A holder's subtree (6.17).** `POST /v1/accounts/{id}/freeze` (and `/unfreeze`)
takes the same two locks as a single-account change, over the account and every
account under its path: the ledger `FOR KEY SHARE` first (a leaf created
meanwhile waits for it, so none appears mid-freeze), then the account rows
`FOR UPDATE` in id order, the order a movement share-locks them. Movements
therefore wait or see the whole freeze, never a half-frozen holder.
`TestFreezeSubtreeIsAtomic` runs payments against two leaves and two readers
that look for one leaf frozen while its sibling is not, and checks nothing
commits after the call returns.

**A provider (6.26).** `POST /v1/ledgers/{id}/providers/{provider}/freeze` picks
the provider's asset and liability accounts under the ledger `FOR KEY SHARE`
(none can be created or become a parent meanwhile), then locks them `FOR UPDATE`
in id order with the same code as the holder freeze. `TestFreezeProviderIsAtomic`
races payments against custody, receivable and payable and checks no account of
the provider is seen frozen while a sibling is not, and nothing commits after the
call returns.

**Known limit: a freeze waits behind unbroken traffic.** Movements hold the
account rows `FOR SHARE`, and PostgreSQL lets new share lockers join without
queueing behind a waiting `FOR UPDATE`. A freeze (holder or provider) on an
account that receives an unbroken stream of postings can therefore wait longer
than the traffic has gaps; it never commits a half-frozen state, it only waits.
The race tests pause new payments while the freeze is pending for that reason
(the ones in flight still race it). Not solved yet: a fix has to make movements
queue behind a pending freeze (a table-level or intent lock), which changes the
hot path, so it is left as a follow-up to 6.17 and 6.26.

## Concurrent reversals

Reversing sets `transactions.status` to `reversed` conditionally on it still
being `posted`. The first writer wins; every other one finds the row already
moved and gets `409 conflict`. The reversal transaction itself is written in the
same database transaction, so there is no state where a transaction is flagged
reversed without its compensating entries existing.

**Measured.** 10 reversals of one transaction fired in parallel, each with a
*different* idempotency key — so idempotency cannot be what saves it:

```
      1 201      (reversal created)
      9 409      (conflict: already reversed)
balance: posted 0, posted_debits 5000, posted_credits 5000
```

One reversal, and the gross history is still visible.

## Hold, capture and release

Capture and release both transition the hold's status conditionally, the same
way reversal does, so:

- capture then capture → the second is `conflict`;
- capture then release → `conflict`;
- release then capture → `conflict`.

Capture does not post accounting entries (see
[`architecture.md`](architecture.md#holds)), so there is no race between the
capture and a balance movement — the movement is a separate transaction the
caller posts, and linking it is what capture does.

**Measured** for the sequential double-capture and release-after-capture cases;
the *simultaneous* capture-and-release pair is **not** covered by an automated
test. See [`TEST_STRATEGY.md`](oss-transition/TEST_STRATEGY.md#known-gaps).

## Writes under a staged movement

A write that names a movement ([ADR-019](adr/ADR-019-staged-movements.md))
takes the movement's row `FOR UPDATE` **before anything else**: before the
ledger, the accounts and the balance rows of a transaction, and before the hold
a capture or release touches. One order for every path (transaction, hold,
reversal, event, group, capture, release), so a capture of a hold and a
transaction that settles the same hold with `hold_id` cannot wait on each other.
Two consequences:

- The stages of **one** movement serialize: eight payouts racing against a
  transit that holds three of them let exactly three through, because each sees
  the others' committed postings when it checks the movement's transit
  (`TestConcurrentPayoutsCannotOverdrawTransit`), and concurrent writes at
  different stages end with the movement at the highest one
  (`TestConcurrentStagesEndAtTheHighest`).
- Two **different** movements never wait on each other through this lock. They
  still meet on the shared transit account's balance row, the hot row ADR-019
  warns about: split transit per provider or per asset if a benchmark shows it.

## The balance check under concurrency

The double-entry trigger is `DEFERRABLE INITIALLY DEFERRED`, so it evaluates at
`COMMIT`, when every posting of the transaction exists. That matters for
concurrency in a specific way: a transaction that inserts its postings across
several statements is never judged on a partial view of itself, and two
concurrent transactions never see each other's uncommitted postings, so neither
can be failed by the other's work in flight.

Since migration `0009`, the guard functions pin their own `search_path`, so the
check behaves identically no matter which session or role triggers it.

## Creating a child account while its parent is being moved

A posting to `assets:cash` and the creation of `assets:cash:usd` each check a
fact the other changes (is it a parent? does it have postings?). Both lock the
ledger row first: account creation under a path takes `FOR UPDATE`, every
transaction and hold takes `FOR KEY SHARE`. Movements are compatible with each
other (it is the lock their foreign key to `ledgers` takes anyway), so the
only cost is that creating a nested account waits for the ledger's in-flight
movements and briefly holds new ones back. Account creation is rare; posting
is not, and posting pays nothing extra. A lock on the parent row alone would
not do: the parent can be created in the same instant as its child, and a row
that does not exist yet cannot be locked. `TestConcurrentChildAndPostingSerialise`
races the two 20 times and fails if both ever commit.

## The outbox poller

Pollers claim rows with:

```sql
SELECT ... FROM outbox WHERE published_at IS NULL
ORDER BY created_at FOR UPDATE SKIP LOCKED LIMIT n
```

`SKIP LOCKED` means several poller instances can run without coordinating: each
takes rows the others are not holding. There is no leader election and no
distributed lock.

A poller that crashes between publishing to NATS and stamping `published_at`
republishes on restart. That is why delivery is **at-least-once** and why every
consumer is idempotent — deterministic ids plus `ON CONFLICT DO NOTHING`.

## Webhook delivery

Deliveries are claimed with a `SECURITY DEFINER` function
(`webhooks.claim_due_deliveries`) that uses the same `FOR UPDATE SKIP LOCKED`
pattern, so multiple dispatcher instances do not double-send a claimed delivery.

Duplicates remain possible across the network boundary: a request that times out
after the receiver processed it is retried. Receivers must deduplicate on the
event id. LedgerCore does not promise exactly-once and will not.

## What is not protected

Stated plainly, because these are the places a reader should look first:

- **No global rate limiting.** Nothing in the services bounds how many
  concurrent requests a tenant can make. A single tenant can saturate the
  connection pool.
- **No queue fairness.** The outbox is FIFO by `created_at` across all tenants;
  one tenant emitting heavily delays everyone's events.
- **Simultaneous capture-and-release** of one hold is reasoned about but not
  covered by a test.
- **No chaos or crash-injection testing.** The outbox's crash-recovery behaviour
  follows from the design; nothing kills a poller mid-publish to prove it.
- **Connection-pool exhaustion** is not handled beyond pgx defaults.

## Reproducing the measurements

Every figure on this page came from the transcript in
[`oss-transition/VERIFICATION.md`](oss-transition/VERIFICATION.md), run against a
stack started with `docker compose -f infra/compose/docker-compose.yml up -d`.
They are shell loops firing `curl` in the background — crude, but they exercise
the real HTTP path, the real database and the real locks.
