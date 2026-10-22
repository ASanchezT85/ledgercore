# Journal hash chain and daily anchoring

Every posted entry of a ledger is numbered and chained, so that changing,
removing or reordering history after the fact is detectable — by the operator
from inside the database, and by anyone holding an anchor from outside it.

This page is the reference for the chain format and the runbook for verifying
and anchoring it. Migration: `0014_journal_hash_chain.sql`. Invariant: I-2a in
[`invariants.md`](invariants.md).

## What each entry carries

| Column           | Meaning                                                                 |
|------------------|-------------------------------------------------------------------------|
| `journal_number` | Gap-free position in the ledger: 1, 2, 3, … in posting order.           |
| `prev_hash`      | `entry_hash` of `journal_number - 1`; **32 zero bytes** for entry 1.    |
| `entry_hash`     | SHA-256 of the entry's canonical form (below), which includes `prev_hash`. |

A *ledger entry* is a transaction with status `posted` or `reversed`. Drafts are
not entries: their three columns stay `NULL` and are assigned when the draft is
posted. A reversal is a new entry with its own link; the original keeps its
link (its status change is not hashed).

The link is assigned at `COMMIT` by the deferred constraint trigger
`transactions_chain`, for every posted transaction without one — whatever wrote
it. A per-ledger advisory lock, taken last, makes the numbering strict; other
ledgers do not share or wait on it. Once set, the guard on `transactions`
refuses any change to the three columns. `UNIQUE (ledger_id, journal_number)`
backs the numbering.

## Canonical form, version 1

UTF-8 text, one line per field, **every line ending in `\n`** (no `\r`):

```text
ledgercore.entry.v1
id=<transaction uuid>
ledger=<ledger uuid>
journal_number=<decimal, no padding>
prev_hash=<64 lowercase hex chars>
effective_at=<UTC, YYYY-MM-DDTHH:MM:SS.ffffffZ, always 6 fractional digits>
reverses=<uuid of the reversed transaction, or nothing>
reference=<lowercase hex of the reference's UTF-8 bytes>
description=<lowercase hex of the description's UTF-8 bytes>
posting=<account uuid>|<asset>|<DEBIT or CREDIT>|<amount in minor units>
meta=<hex of the key's UTF-8 bytes>|<hex of the value's UTF-8 bytes>
```

- One `posting=` line per posting and one `meta=` line per metadata key; each
  group is sorted in **byte order** of the whole line. No line for an empty
  group.
- UUIDs are lowercase with dashes. Amounts are positive integers in minor units.
- Free text (reference, description, metadata) is hex-encoded, so there are no
  escaping rules to agree on.
- `entry_hash = SHA-256(canonical form)`.

Example (entry 1 of a ledger, no reference, one metadata key):

```text
ledgercore.entry.v1
id=0192f1c4-5b7a-7cc1-9a1e-2b3c4d5e6f70
ledger=0192f1c4-0000-7000-8000-000000000001
journal_number=1
prev_hash=0000000000000000000000000000000000000000000000000000000000000000
effective_at=2026-10-19T12:34:56.789012Z
reverses=
reference=
description=7061796f7574
posting=0192f1c4-1111-7000-8000-000000000001|USD|DEBIT|10000
posting=0192f1c4-2222-7000-8000-000000000002|USD|CREDIT|10000
meta=6f72646572|412d31
```

The database function `ledger.entry_canonical(id, journal_number, prev_hash)`
produces exactly this text; `TestEntryCanonicalMatchesDocumentedFormat` rebuilds
it in Go from this page and checks both the text and the stored hash. A format
change means a new version line (`ledgercore.entry.v2`), never an edit of v1.

## Canonical form, version 2 (adjustments)

An adjustment of an accounting period (a transaction with `adjusts_period_id`,
migration `0016_accounting_periods.sql`) serializes as v2: the v1 form with
`ledgercore.entry.v2` as the version line and one extra line right after
`reverses=`:

```text
adjusts_period=<uuid of the adjusted accounting period>
```

Every other entry stays v1, so no hash written before v2 existed changes. A
verifier picks the rules by the version line it rebuilds: v2 exactly when the
entry has `adjusts_period_id`. The accounting period an entry falls in is not
hashed: it is derived from `effective_at`, which is.

## Canonical form, version 3 (posting group members)

A member of a posting group (a transaction with `posting_group_id`, migration
`0020_posting_groups_fx_quotes.sql`, [ADR-013](adr/ADR-013-posting-groups-and-fx-quotes.md))
serializes as v3: the v2 rules (the `adjusts_period=` line only when the entry
has one) with `ledgercore.entry.v3` as the version line and one extra line
right after where `adjusts_period=` goes:

```text
posting_group=<uuid of the posting group>
```

v3 exactly when the entry has `posting_group_id`; otherwise v2 or v1 as above,
so no earlier hash changes. The group row and the FX quote it cites are not
hashed: they are immutable by trigger (`immutable_row_guard`), and the member
links to them by the hashed group id.

## Canonical form, version 4 (entries booked from a posting rule)

An entry booked from a canonical event through a posting rule (a transaction
with `posting_rule_id`, migration `0021_posting_rules.sql`,
[ADR-014](adr/ADR-014-versioned-posting-rules.md)) serializes as v4: the v3
rules (the `adjusts_period=` and `posting_group=` lines only when the entry has
them) with `ledgercore.entry.v4` as the version line and one extra line right
after:

```text
posting_rule=<uuid of the posting rule version>
```

v4 exactly when the entry has `posting_rule_id`. The rule's content is not in
the entry hash; the rule row is immutable and carries its own `rule_hash`
(SHA-256 of its event type and lines).

## Canonical form, version 5 (sides of a transfer between ledgers)

Each side of a transfer between ledgers (a transaction with `transfer_id`,
migration `0022_ledger_transfers.sql`,
[ADR-015](adr/ADR-015-transfers-between-ledgers.md)) serializes as v5: the v4
rules (the `adjusts_period=`, `posting_group=` and `posting_rule=` lines only
when the entry has them) with `ledgercore.entry.v5` as the version line and
one extra line right after:

```text
transfer=<uuid of the ledger transfer>
```

The two sides live in two ledgers, so they sit in two chains; both hash the
same transfer id, which is what correlates them.

## Canonical form, version 6 (entries written under a movement)

An entry written under a staged movement (a transaction with `movement_id` and
`movement_stage`, migration `0030_tagged_writes.sql`,
[ADR-019](adr/ADR-019-staged-movements.md)) serializes as v6: the v5 rules (the
`adjusts_period=`, `posting_group=`, `posting_rule=` and `transfer=` lines only
when the entry has them) with `ledgercore.entry.v6` as the version line and two
extra lines right after where `transfer=` goes:

```text
movement=<uuid of the movement>
movement_stage=<authorize, capture, dispatch, complete or fail>
```

v6 exactly when the entry has `movement_id`; otherwise v5 down to v1 as above,
so no earlier hash changes. The two lines come together (a stage without a
movement, or the reverse, cannot be stored). The movement row itself is not
hashed: its status and `last_stage_at` move as the operation goes on, and the
entry links to it by the hashed id. A hold that names a movement is not an
entry and is not in the chain.

What the chain covers: the fields above. What it does not: lifecycle columns
(`status`, `posted_at`, `reversed_by_id`), the idempotency key, and the derived
`account_balances` (checked by `rebuild-balances`, invariant I-6).

## Verifying a ledger

```bash
docker compose exec ledger-core /ledger-core verify-chain -tenant <uuid> -ledger <uuid>
```

Read-only and lock-free. It recomputes every link (`ledger.verify_ledger_chain`)
and prints one JSON line per problem, in chain order, then a summary:

```json
{"breaks":0,"first_break":null,"head":{"entry_hash":"3559…5c4e","journal_number":41,"posted_at":"2026-10-19T11:50:51.951355Z"},"ledger_id":"3542…70bc"}
```

Exit status is `0` when the chain is intact and `1` when it is not, so it can
gate a scheduled job. Problems:

| `problem`     | Meaning                                                                    |
|---------------|----------------------------------------------------------------------------|
| `entry_hash`  | The entry's contents no longer hash to its stored `entry_hash`: it was edited. |
| `prev_hash`   | The entry does not link to the previous one: something before it was re-hashed, removed or inserted. |
| `journal_gap` | `journal_number` is not the entry's position: an entry is missing or numbers were rewritten. |
| `unchained`   | A posted entry without a link (only possible by writing around the trigger). |

`first_break` is where to start looking; later breaks are often consequences of
the first.

**The limit of an in-database check.** Someone able to bypass the guards can
edit an entry *and* re-hash it and every entry after it. The chain is then
consistent again and `verify-chain` alone passes. That is what anchors are for.

## Rebuilding balances on a broken chain

`rebuild-balances -apply` rewrites `account_balances` from the postings. On a
broken chain it refuses, in the same transaction that would write: a balance
that disagrees with the postings is then the only trace of an edit the chain
did not catch on its own, and rewriting it would erase that trace. It writes
nothing, prints the first break and exits `1`. `-force -reason "<why>"` rewrites
anyway; the audit row keeps `forced`, `reason` and `chain_breaks`. The rebuild
does not repair the chain: run `verify-chain` to see the breaks, and an edited
entry stays broken after a forced rebuild.

## Anchoring (daily)

An anchor is the head of each ledger — `journal_number` and `entry_hash` at a
point in time — published somewhere the database's operators cannot rewrite.
Any later rewrite of an entry at or before that number changes the hash stored
at that number, and the anchor no longer matches.

### 1. Take the anchor

```bash
docker compose exec -T ledger-core /ledger-core anchor-heads -tenant <uuid>[,<uuid>...] \
  > anchor-$(date -u +%F).jsonl
```

One JSON line per ledger of the given tenants, in ledger-id order (format
`ledgercore.anchor.v1`; field names and meaning never change under that name):

```json
{"format":"ledgercore.anchor.v1","tenant_id":"d2b5…e905","ledger_id":"3542…70bc","journal_number":41,"entry_hash":"3559…5c4e","head_posted_at":"2026-10-19T11:50:51.951355Z","anchored_at":"2026-10-19T11:52:32.075858Z"}
```

Each ledger that has coverage snapshots ([metadata-y-cobertura.md](metadata-y-cobertura.md))
also gets one line pinning its latest snapshot (format
`ledgercore.anchor.coverage.v1`; same rule about fields), after the chain heads
of its tenant:

```json
{"format":"ledgercore.anchor.coverage.v1","tenant_id":"d2b5…e905","ledger_id":"3542…70bc","snapshot_id":"9a1c…44d0","as_of":"2026-09-30T23:59:59Z","snapshot_hash":"b7e2…0a19","taken_at":"2026-10-02T09:14:03.118Z","anchored_at":"2026-10-03T03:45:02.511Z"}
```

An empty ledger is anchored as `journal_number: 0` with the genesis hash (64
zeros). The command runs with the service's own role, which only sees one
tenant at a time, hence the explicit tenant list: anchor the tenants with live
ledgers (sandbox tenants expire and are purged with their chains).

### 2. Publish it outside the database

Pick at least one; both is better:

- **A signed commit** in a separate repository the database host cannot push
  to, e.g.

  ```bash
  cp anchor-2026-10-19.jsonl anchors/ && cd anchors && git add . \
    && git commit -S -m "anchor 2026-10-19" && git push
  ```

  The signature and the remote's history date the anchor and make it
  tamper-evident in turn.
- **A copy kept off the server** (object storage with retention lock, the
  operator's machine, an email to an auditor). The anchor contains ids and
  hashes only, no amounts or names.

On the demo host steps 1–2 run daily at 03:45 UTC: `infra/host/ledgercore-anchor`
anchors the tenants listed in `/etc/ledgercore-anchor.env`
(`ANCHOR_TENANTS=<uuid>[,<uuid>...]`), keeps every file in
`/var/backups/ledgercore/anchors/` and copies it to the backup bucket under
`anchors/` with the backups' write-only key, so the server can add anchors but
cannot rewrite the off-site copies. Install steps in
[host-hardening.md](host-hardening.md). A signed commit to a separate
repository is still the stronger option for anyone auditing the demo.

### 3. Verify against an anchor

```bash
docker compose exec -T ledger-core /ledger-core verify-chain -tenant <uuid> -ledger <uuid> \
  -anchor - < anchor-2026-10-19.jsonl
```

(`-anchor -` reads the anchor from stdin, since the image has no shell; a path
the process can read works too.) Besides the chain check, the summary gains an `anchor` object: the
anchored `journal_number` and `entry_hash`, the hash the database holds now at
that number, and `ok`. `ok: false` — a different hash, or no entry at that
number any more — means history at or before the anchor was rewritten, even if
the chain itself is consistent. The command exits `1` in that case.

If the anchor file has a coverage line for the ledger, the summary also gains a
`coverage_anchor` object: the anchored `snapshot_id` and `snapshot_hash`, the
hash stored for that snapshot, the SHA-256 recomputed from its stored report,
and `ok`. It is `false` when the snapshot is gone or either hash differs, and the
command exits `1`.

Verify against the **oldest anchor you still trust** to cover the most history;
any anchor proves everything up to its own `journal_number`.

### Verifying without the service

A third party with read access to the data can check an anchor without running
LedgerCore code: rebuild each entry's canonical form from the rules above,
chain the SHA-256 values from the genesis, and compare the hash at the anchored
`journal_number`. To export what is needed:

```sql
SELECT journal_number, encode(prev_hash, 'hex'), encode(entry_hash, 'hex'),
       ledger.entry_canonical(id, journal_number, prev_hash)
FROM ledger.transactions
WHERE ledger_id = '<uuid>' AND journal_number IS NOT NULL
ORDER BY journal_number;
```

(run with `app.tenant_id` set to the ledger's tenant, as every read is under
row-level security).

## Deploying migration 0014

The migration backfills the chain of every existing ledger in posting order
(`posted_at`, then `created_at`, then `id`) inside the migration transaction,
holding `ACCESS EXCLUSIVE` on `transactions` and `postings` meanwhile: postings
stop for its duration, which grows linearly with the number of posted entries
(seconds for thousands). No post-deploy command is needed; run `verify-chain`
on a ledger afterwards as a smoke test and take the first anchor.
