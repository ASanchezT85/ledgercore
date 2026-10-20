# ADR-016 — Hold expiry: a sweeper moves due holds to `expired`

**Status:** accepted · **Date:** 2026-10-19 · **Scope:** `services/ledger-core`

## Context

Every hold has an `expires_at` (default 7 days), and the schema and OpenAPI
already list `expired` as a hold status. Nothing ever set it. ADR-009 recorded
the gap: a hold past `expires_at` kept reserving funds forever and could still
be captured or released.

The invariant to protect is `available = posted − held`, where
`account_balances.held` is the sum of the **active** holds. The integrity
verifier (`verify_account_balances`, migration 0013) recomputes `held` from
`holds WHERE status = 'active'`, and capture and release keep it exact: they
lock the hold row, then the balance row, and change both in one transaction.

## Options considered

| | (a) Expiry at read time | (b) Sweeper + guard at settle time |
|---|---|---|
| **`held` column** | Stale: it still counts due holds, so every balance read, overdraft check and verifier run must subtract them by `expires_at` | Exact at every commit: the hold row and `held` change together |
| **Locks** | Every posting path would have to read and lock the account's holds to judge `available` | One more writer with release's lock order (hold, then balance row) |
| **Status / events / audit** | Status is computed; there is no transition to emit or audit | A real transition: `expired`, `ledger.hold.expired`, `hold.expire` audit row |
| **Window** | None | A due hold keeps its funds reserved until the next sweep (≤ the interval) |

## Decision

Option **(b)**.

1. **A sweeper in ledger-core** (`Service.RunHoldSweeper`, every
   `LEDGERCORE_HOLD_SWEEP_INTERVAL`, default `1m`, like identity's sandbox
   sweeper) lists the active holds with `expires_at <= now` and expires each
   one in **its own tenant transaction**: lock the hold `FOR UPDATE`, re-check
   that it is still active and due, set `status = 'expired'`, subtract the
   amount from `held`, write the outbox event `ledger.hold.expired` and the
   audit row `hold.expire` (actor `system`). A hold captured or released in the
   meantime is skipped. Several replicas may sweep at once; the row lock and
   the re-check make each hold expire once.
2. **Finding due holds across tenants.** `holds` is `FORCE ROW LEVEL SECURITY`
   and the runtime role sees one tenant at a time. Migration 0023 adds
   `due_holds(now, limit)`, a `SECURITY DEFINER` function owned by
   `ledgercore_maint`, and a SELECT-only policy that is true only for
   `current_user = 'ledgercore_maint'` (the model of webhooks 0004). It returns
   `(tenant_id, id)` and nothing else; the write runs in the hold's tenant
   context. A partial index on `expires_at WHERE status = 'active'` keeps the
   scan cheap.
3. **`expires_at` is enforced at settle time.** Capture, release and a
   transaction that names the hold (`hold_id`) refuse a hold past
   `expires_at` with **409 `hold_expired`**, whether or not the sweeper has
   marked it. Standalone capture and release also expire the hold in the
   same call: they commit the expiry (funds freed, event, audit) and then
   return the error. A transaction with `hold_id` rolls back whole, so it
   leaves the hold for the sweeper.
4. **`expired` is terminal**, like `captured` and `released`. An expired hold
   no longer blocks closing its account or making it a parent.

## Consequences

- (+) `held` and the verifier stay exact. Expiry uses release's lock order,
  so it adds no new deadlock pattern.
- (+) Consumers get one event per expiry. `ledger.hold.released` keeps
  `reason: expired` in its enum for compatibility, but it is now always
  `released`.
- (−) Between `expires_at` and the next sweep, a due hold still lowers
  `available`. This errs on the safe side: nobody can spend or capture those
  funds, and a capture or release attempt frees them at once.
- (−) One batch per tick (500 holds). A larger backlog drains over several
  ticks. Raise the batch or loop within a tick if that ever matters.
- (−) `due_holds` reveals the ids of due holds across tenants to the runtime
  role. It returns no amounts, accounts or metadata.

## Operation

- Migration ledger-core `0023`. No backfill: the first sweep after deploy
  expires every hold that was already past `expires_at`, one event and one
  audit row each.
- `infra/postgres/migrate/grants.sql` already reassigns every `SECURITY
  DEFINER` function in `ledger` to `ledgercore_maint`. Until it runs, the
  function is owned by the migrator, the policy denies every row and the
  sweep finds nothing (it fails closed).
