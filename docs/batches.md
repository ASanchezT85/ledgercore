# Large batches and their approval (6.32)

A payroll of thousands of payments is one **posting group** (ADR-013): a list
of balanced, single-asset transactions that commit together or not at all.

## Result semantics: all or nothing

A group is **all-or-nothing, declared**. Either every member is written, with
its own transaction id, in the order sent (`transactions[i]` of the response is
`transactions[i]` of the request, with the derived key `<idempotency_key>/<i+1>`),
or the call fails and nothing is written. There is no partial result: a payment
that cannot be booked (unknown or frozen account, closed period, insufficient
funds) fails the whole batch with that member's error. A caller that wants
"book what you can" sends several smaller groups.

## The limit and why it is that number

| Bound | Value | Where |
|---|---|---|
| Members per group | **5,000** (was 100) | `domain.MaxGroupMembers` |
| Request body of the group routes | 4 MiB (the other routes keep 1 MiB) | `httpapi.MaxGroupBodyBytes` |

The group stays **one database transaction**: that is what keeps it atomic, and
what the invariants of the posting path (balances, hash chain, periods) already
hold for. So the cost is that of its members, in series. Measured by
`TestPayrollSizeGroupIsOneAtomicWrite` (a hot wallet debited once per member,
5,000 distinct employee accounts credited, Postgres 17 in Docker on a Windows
laptop), the time is linear in the members:

| Members | Time |
|---|---|
| 500 | 4.0 s |
| 1,000 | 9.9 s |
| 2,000 | 20.5 s |
| 5,000 | 53.7 s |

About **10 ms per member** (two postings each: row locks, hash chain, outbox).
No quadratic term showed up. Two consequences to plan for:

- **Timeouts.** A 5,000-member call takes about a minute; the client and any
  proxy in front must allow it (ledger-core itself sets no write timeout). The
  call is idempotent by `idempotency_key`, so a client that times out can send it
  again: it replays the group if it committed and waits behind it if it is still
  running.
- **Hot rows.** The group locks every balance row it touches up front, in a
  fixed order (no deadlocks between groups), and holds them until it commits. A
  payroll that debits one funding account blocks other writers to that account
  for the whole run. For a busy funding account prefer groups of 500–1,000
  (4–10 s) over one of 5,000; the limit is a ceiling, not a recommendation.

Not done: an asynchronous batch (accept, work in the background, poll). It would
add a job table and a worker, and an outcome the caller has to poll for, to
avoid waiting a minute; the synchronous, idempotent call does the same job with
the semantics the rest of the API has. Add it if a customer needs batches above
5,000 or a response in seconds.

## Approval before it books

A batch can be proposed instead of written, and booked only after two other
identities approved it. It reuses the maker-checker of adjustments
([maker-checker.md](maker-checker.md)): the same statuses
(`pending → approved → executed`, `pending → rejected`, `pending|approved →
cancelled`), the same rules (the maker cannot approve, an identity approves
once, an approval binds the `request_hash` it reviewed) and the same guards in
the database, in `posting_group_requests` and `posting_group_approvals`
(migration `0045`).

1. `POST /v1/posting-group-requests` with the body of `POST /v1/posting-groups`.
   The group is checked for shape and its accounts for existence and status; it
   is stored with its `request_hash` (the group fingerprint). Nothing is booked.
2. Two other identities call `POST /v1/posting-group-requests/{id}/approve` with
   the `request_hash` they reviewed.
3. `POST /v1/posting-group-requests/{id}/execute` writes the group through the
   normal path, in the same database transaction that moves the request to
   `executed`. Executing again returns the group already written. If the
   execution is refused (say, funds ran out since the proposal) the request stays
   `approved` and nothing is written.

Approval is **opt-in per batch**: `POST /v1/posting-groups` still writes at
once. A ledger-level threshold that forces approval above an amount or a size is
not built; it is the missing half of the roadmap entry and needs the same
decision as the adjustment policy (what happens to the paths that bypass it).
Every step is audited (`posting_group_request.*`); the audit rows keep the
status, member count and `request_hash`, never the payroll itself.
