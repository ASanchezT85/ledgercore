# Invariants

The properties LedgerCore is supposed to hold, where each one is enforced, and
the test that would fail if it stopped holding.

An invariant with no test is a wish. If you add one to this file, add its test
in the same change; if you find one here without a test, that is a bug in the
document.

Legend for **Enforced by**:

- **DB** — a constraint, trigger or policy in PostgreSQL. Holds even against a
  direct SQL write that never touched the application.
- **App** — Go domain or application code. Gives a fast, descriptive error, but
  only on the paths that go through it.
- **DB + App** — both, deliberately. The application answers quickly; the
  database is the backstop.

---

## I-1 · Debits equal credits, per asset

Every *firm* transaction (`posted` or `reversed`) has, for each asset,
`SUM(debits) = SUM(credits)`, and at least two postings. Drafts are exempt while
they are being assembled; the check runs when they become `posted`.

**Enforced by:** DB + App.
A `DEFERRABLE INITIALLY DEFERRED` constraint trigger evaluates it at `COMMIT`
(`0003_double_entry_constraint.sql`), so postings inserted across several
statements, or out of order, are all present when it runs.
`domain.ValidateBalanced` rejects it earlier with a 422.

**Tests:**
- `TestValidateBalanced` — domain rules.
- `FuzzValidateBalancedIsOrderIndependent` — acceptance does not depend on the
  order postings arrive in.
- `TestDoubleEntryConstraintRejectsUnbalancedDirectSQL` — a direct SQL insert
  bypassing the domain is refused at `COMMIT`.
- `TestBalanceGuardIsSearchPathIndependent` — the guard still runs the real
  check from a session that does not have `ledger` on its `search_path`.

> Balancing is **per asset**. A USD debit against a EUR credit does not balance
> and is rejected; LedgerCore never converts implicitly. See I-9.

## I-1a · A transaction stays inside one ledger

Every posting's account belongs to the same ledger as its transaction. Value
never moves between two charts of accounts through a single entry.

**Enforced by:** DB + App.
`postings.ledger_id` (copied from the transaction, `0011_postings_same_ledger.sql`)
carries two composite foreign keys, `(transaction_id, ledger_id) →
transactions (id, ledger_id)` and `(account_id, ledger_id) → accounts (id,
ledger_id)`: one value cannot match two ledgers, so a cross-ledger posting
fails on `INSERT`, whoever writes it. The migration refuses to run if existing
data already violates it. The store rejects it earlier with a 400
(`validation_failed`).

Value moves between two ledgers of a tenant only as a **transfer** (I-1d):
two transactions, one per ledger, correlated by `transfer_id`. Each of them
still stays inside its own ledger, so this invariant holds for them verbatim.

**Tests:** `TestPostingCannotCrossLedgersInDatabase` — direct SQL with an
account of another ledger, with the account's ledger instead of the
transaction's, and without `ledger_id`: all refused; the same-ledger insert
commits.

## I-1b · A posting group member holds one asset; an FX group converts at its quote

A posting group ([ADR-013](adr/ADR-013-posting-groups-and-fx-quotes.md)) is
2–100 posted transactions written in one database transaction: all commit or
none does, and each one is held to I-1, I-1a, I-10a–I-10d and the hash chain
like any other entry. Each member holds exactly one asset. A group that cites
an FX quote moves its conversion account by `b` in the base asset and `q` in
the quote asset with opposite signs, and `|q|` is `|b| × rate ×
10^(exp(quote) − exp(base))` rounded down or up to a whole minor unit, before
the quote's `expires_at`. Quotes, groups and membership never change.

**Enforced by:** DB + App. `domain.ValidateGroupMembers` and
`domain.CheckConversion` answer first (400 `validation_failed`, 422
`fx_rate_mismatch` / `fx_quote_expired`), inside the group's database
transaction. Migration `0020`: the `postings_group_single_asset` trigger
refuses a second asset in any member whoever writes it;
`immutable_row_guard` refuses `UPDATE`/`DELETE` on `fx_quotes` and
`posting_groups` (only the sanctioned purge passes); `transactions_guard`
keeps `posting_group_id` immutable; a composite foreign key keeps a member in
its group's ledger. The rate check itself is App only: asset exponents live in
the Go registry.

**Tests:** `TestCheckConversion` (exact, rounded down/up, one unit off,
reverse direction, exponent 0 and 8, wrong asset, same-side legs, expired),
`TestValidateGroupMembers`, `TestParseRate`, `TestFXQuoteValidate`,
`TestPostingGroupConvertsAtTheQuote` (members, derived keys, replay, conflict,
canonical v3, chain verifies), `TestPostingGroupRejectsWithoutWriting` (rate,
expiry, taken member key, mixed member, a later member overdrawing rolls the
earlier one back), `TestPostingGroupDatabaseGuards` (quote/group/membership
edits refused, mixed member via SQL refused), `TestOppositeGroupsDoNotDeadlock`
(groups locking the same rows with members in opposite order all commit: the
group takes every member's locks up front, in the posting path's order) and
scenario K of
[`examples/golden-scenarios.sh`](../examples/golden-scenarios.sh).

## I-1c · An entry booked from an event names an immutable rule version

A posting rule ([ADR-014](adr/ADR-014-versioned-posting-rules.md)) never changes
once published: a change is version n+1 of the same ledger and event type,
versions are 1, 2, 3… without gaps, and each carries its `rule_hash`. An entry
booked through `POST /v1/posting-events` records the rule version it used
(`posting_rule_id`, immutable and in the hash chain) and the event it came
from, stored immutable with its parameters. Applying the stored rule to the
stored event gives the stored postings. The booked entry goes through the
normal posting path, so I-1, I-1a, I-4 and I-10a–I-10d hold for it as for any
other. Computed amounts, repeated and signed lines
([ADR-027](adr/ADR-027-computed-amounts-and-repeated-rule-lines.md)) are part
of the stored rule and its `rule_hash`; a rule without them hashes, and an
event without `lists` fingerprints, exactly as before ADR-027. A converting
rule ([ADR-028](adr/ADR-028-converting-posting-rules.md)) books a posting group
that cites the event's quote: every member names the rule, the event names
the group, and the group is judged against the quote as any other (I-9's
conversion check).

**Enforced by:** DB + App. `domain.PostingRule.Validate` and `Apply` answer
first (400 `validation_failed`; amounts that do not balance are I-1's 422).
Migration `0021`: `immutable_row_guard` on `posting_rules` and
`posting_events`, `UNIQUE (ledger_id, event_type, version)`, a per-(ledger,
event type) advisory lock when publishing, `transactions_guard` keeping
`posting_rule_id` immutable, and composite foreign keys that keep the rule in
the entry's ledger.

**Tests:** `TestPostingRuleValidate`, `TestPostingRuleApply`, `TestRuleHash`,
`TestRuleHashGoldenADR014`, `TestEventFingerprintGoldenADR014`,
`TestPostingRuleRepeatedLinesAndComputedAmounts`, `TestPostingRuleSignedLine`,
`TestPostingEventWithRepeatedLines`, `TestPostingRuleConvert`,
`TestPostingEventConvertsThroughARule`,
`TestPostingRulesAreVersionedAndReplayable` (explicit and latest versions,
replay after a newer version, conflict, deterministic re-application,
canonical v4, chain verifies), `TestPostingEventsRejectWithoutWriting`
(foreign account, unbalanced, missing amount, unknown version, key held by a
transaction, and rule/event/link edits refused),
`TestConcurrentRulePublishesGetDistinctVersions` and scenario L of
[`examples/golden-scenarios.sh`](../examples/golden-scenarios.sh).

## I-1d · A transfer between ledgers is a correlated pair that eliminates

A transfer ([ADR-015](adr/ADR-015-transfers-between-ledgers.md)) is exactly
two posted transactions, one in each of two different ledgers of a tenant,
written in one database transaction and carrying the same `transfer_id`
(immutable, in both hash chains). Each side names its ledger's inter-ledger
account (due-from in one book, due-to in the other). For every asset, the net
movement of the source due account plus that of the target due account is
zero, and something moves: the receivable in one book is the payable in the
other, so the pair eliminates on consolidation. Transfer headers never change.

**Enforced by:** DB + App. `domain.LedgerTransfer.CheckElimination` answers
first (400 `validation_failed` for one ledger, 422 `transfer_unbalanced`).
Migration `0022`: the deferred constraint triggers `ledger_transfers_check`
and `transactions_transfer_check` run `check_ledger_transfer` at COMMIT, so a
missing side, a third member or due accounts that do not eliminate are
refused whoever writes them; `ledger_transfers_two_ledgers`; composite foreign
keys that keep each due account in its side's ledger; `immutable_row_guard`
on `ledger_transfers`; `transactions_guard` keeps `transfer_id` immutable. Both
sides take their locks up front in the posting path's order.

**Tests:** `TestTransferCheckElimination`, `TestLedgerTransferIsACorrelatedPair`
(sides, derived keys, balances, replay, conflict, canonical v5 in both chains,
both chains verify), `TestLedgerTransferRejectsWithoutWriting` (one unit off,
one ledger, a posting in the other ledger), `TestLedgerTransferDatabaseGuards`
(header edits refused, a third member and a lonely header refused at COMMIT)
and scenario M of [`examples/golden-scenarios.sh`](../examples/golden-scenarios.sh).

## I-1e · The transit of a movement is attributed, derived and never negative

A staged movement ([ADR-019](adr/ADR-019-staged-movements.md)) accounts for
money in flight through its **transit**: the net, per asset, of the postings on
transit accounts (`accounts.transit`, fixed at creation) of the posted
transactions written under it, each signed by the account's normal balance. It
is derived, never stored, so it cannot drift from the postings (I-6). Three
rules make it exact:

- **Attribution.** A posting on a transit account belongs to a transaction that
  names a movement (`422 movement_required`, whoever writes it, reversals and
  ledger transfers included), so the balance of each transit account is the sum
  of the transits of its movements.
- **No overdraw.** At the end of each tagged write the movement's transit in
  every asset is not below zero (`422 movement_transit_overdrawn`), judged under
  the movement's `FOR UPDATE` row lock so concurrent stages serialize.
- **Order.** A write is judged against the movement's status in the same
  database transaction: stages only move forward, a terminal movement admits
  nothing (`409 movement_stage_invalid`, `409 movement_closed`), and a replay of
  a write accepted earlier returns its stored response whatever the status (I-4
  first).

Writes under a movement are in the hash chain (`movement=` and
`movement_stage=`, canonical form v6; I-2a). What a terminal movement may leave
in transit is I-14.

**Enforced by:** DB + App. Migration `0030`: `BEFORE INSERT` trigger on
`postings` (attribution, constraint `movement_required`), composite foreign keys
that keep a write in its movement's ledger, `CHECK`s that movement and stage go
together and that a draft names none, `transactions_guard()` and
`holds_movement_guard()` keeping both immutable. `domain.Movement.Admit` and
`checkMovementTransitTx` for the status machine and the overdraw check.

**Tests:** `TestMovementAdmit`, `TestTaggedTransactionsWalkTheStatusMachine`,
`TestTaggedWriteIsRefusedOnATerminalMovement`, `TestTransitPostingsNeedAMovement`,
`TestTransitCannotBeOverdrawn`, `TestConcurrentPayoutsCannotOverdrawTransit`,
`TestConcurrentStagesEndAtTheHighest`, `TestTaggedHolds`,
`TestTaggedPostingGroup`, `TestRuleVersionsArePinnedAtOpen`,
`TestEntryCanonicalV6`, `TestTaggedWritesAreIsolatedByTenant`.

## I-2 · Posted history is append-only

A row in `postings` can never be updated or deleted. A `transactions` row moves
only `draft → posted → reversed` or `draft → discarded`, and a trigger validates
which columns may change on that move.

**Enforced by:** DB.
`postings_append_only()` and `transactions_guard()` raise on
`BEFORE UPDATE OR DELETE`. This holds for a superuser as well — verified by
hand during the transition audit, not only through the application.

The one sanctioned exception is the maintenance escape hatch
(`ledger.allow_maintenance`), restricted to the `ledgercore_maint` role, which
no running service can authenticate as.

**Tests:**
- `TestPostingsAreAppendOnly`
- `TestRuntimeRoleCannotBypassAppendOnly` — the runtime role cannot use the
  escape hatch either; only the sanctioned purge function can.
- `TestPurgeExpiredSandboxTenant` — the purge path works *and* is owned by
  `ledgercore_maint`.

## I-2a · Posted history is tamper-evident

Every posted entry of a ledger has a gap-free `journal_number` (1, 2, 3, … per
ledger) and an `entry_hash`: SHA-256 over a documented canonical form of the
entry that includes the previous entry's hash. Editing, removing, inserting or
reordering an entry breaks the chain at that link; rewriting a whole suffix
consistently is caught against a published anchor of an earlier head.

**Enforced by:** DB. The deferred constraint trigger `transactions_chain`
assigns the link at COMMIT under a per-ledger advisory lock, for every posted
transaction whatever path wrote it; `UNIQUE (ledger_id, journal_number)`; CHECKs
that drafts carry no link and links are complete; `transactions_guard()` refuses
any change to a link once set. Verifier `ledger.verify_ledger_chain` (operator
command `ledger-core verify-chain`, optionally against an anchor from
`ledger-core anchor-heads`). Migration `0014_journal_hash_chain.sql`; format and
runbook in [`ledger-hash-chain.md`](ledger-hash-chain.md).

**Tests:**
- `TestJournalSequenceIsGapFreeUnderConcurrentPostings` — 16 postings on
  disjoint accounts, a draft being posted and a reversal race in one ledger;
  the numbers are 1..n with every `prev_hash` linked, drafts stay unchained, and
  the runtime role cannot renumber an entry.
- `TestJournalSequencesAreIndependentPerLedger` — two ledgers of one tenant
  each count from 1.
- `TestEntryCanonicalMatchesDocumentedFormat` — the canonical form rebuilt in
  Go from the documentation matches the database's, byte for byte, and its
  SHA-256 is the stored hash.
- `TestVerifyChainDetectsTampering` — an amount edited behind the guards breaks
  its entry; re-hashing it moves the break to the next link; a consistently
  rewritten suffix passes the chain check but no longer matches the anchor.

## I-2c · The audit trail is tamper-evident

Every tenant's `audit_log` rows, in each service, have a gap-free `chain_seq`
(1, 2, 3, … per tenant) and an `entry_hash`: SHA-256 over a documented
canonical form that includes the previous row's hash. Editing, removing,
inserting or reordering a row breaks the chain at that link, also for someone
who can switch the append-only trigger off; rewriting a whole suffix
consistently is caught against a published anchor (`audit-heads`).

**Enforced by:** DB. The `BEFORE INSERT` trigger `audit_log_chain` assigns the
link under a per-tenant advisory lock held to COMMIT, so no insert path skips
it; `UNIQUE (tenant_id, chain_seq)`; `NOT NULL` link columns. Verifier
`verify_audit_chain` (operator command `audit-verify`, `GET /v1/audit-log/verify`
in ledger-core). Migration `audit_log_hash_chain` of each service (ledger-core
`0034`); format and runbook in [`audit-log.md`](audit-log.md).

**Tests:**
- `TestAuditChainLinksRowsInOrder` - rows are numbered from 1 and linked from
  the genesis hash; the canonical form rebuilt in Go from the documentation
  matches the database's, and its SHA-256 is the stored hash.
- `TestAuditChainIsPerTenant` - two tenants each count from 1.
- `TestAuditChainDetectsTampering` - an edited row breaks its own hash;
  re-hashing it moves the break to the next link; a consistently rewritten
  suffix passes the chain check but no longer matches an earlier head; a
  deleted row shows as a gap.
- `TestAuditLogChainsInThisSchema` (identity, webhooks, reconciliation) - the
  same chain in the other three schemas, tampering included.

## I-2b · Only posted entries are financial facts; drafts are staging

A *financial fact* is a `transactions` row with `journal_number IS NOT NULL`,
that is, one that is `posted` or `reversed`. Every ledger guarantee is stated
over facts only: the hash chain and its anchors, periods at post time,
balances, reports, events and reconciliation. A `draft` and a `discarded` row
are staging: they never enter the chain, never emit `ledger.transaction.posted`
and never move `available`. They share the table, so a query over
`transactions` that wants facts must filter by `journal_number IS NOT NULL` or
by status. See [ADR-009](adr/ADR-009-posted-only-financial-facts.md).

A draft has one exit besides posting: `POST /v1/transactions/{id}/discard`
moves it to the terminal status `discarded`.

- Its pending amounts are released (`pending_debits/credits` go back down). The
  row never receives a `journal_number` and is never chained. Its postings stay
  (they are append-only); the status alone excludes them, as `draft` already
  does.
- It is audited (`transaction.discard`) and emits `ledger.transaction.discarded`
  in the same database transaction.
- It is allowed when the draft's `effective_at` falls in a soft- or
  hard-closed accounting period: it is the exit for a draft stuck there (I-10d).
  It also unblocks closing an account that has pending draft amounts (I-10b).
- It is idempotent: discarding an already-discarded transaction returns it
  unchanged, with no second audit row or event.
- A `posted` or `reversed` transaction cannot be discarded (409 `conflict`),
  and a `discarded` one cannot be posted (409 `conflict`).

**Enforced by:** DB + App. `transactions_guard()` allows `draft → discarded`
and nothing out of `discarded`; the `transactions_chain_only_facts` CHECK
(migration 0019) keeps a `journal_number` off every row that is not posted or
reversed.

**Tests:** scenario J of
[`examples/golden-scenarios.sh`](../examples/golden-scenarios.sh) (create
draft → discard → pending back to 0 → post is 409), `TestDiscardReleasesAStuckDraft`
and `TestDiscardRefusesFacts`.

## I-3 · Money is exact

Amounts are `int64` minor units plus an asset code. No float is used anywhere on
a money path. Parsing rejects rather than rounds: more fractional digits than
the asset's exponent allows is an error, and so is anything outside `int64`.

**Enforced by:** App (`libs/go/money`) + DB (`amount BIGINT`,
`CHECK (amount > 0)`).

**Tests:**
- `TestParseUnits`, `TestParseFormatRoundTrip`, `TestAdd`, `TestSub` — including
  the `0.1 + 0.2` class of case and explicit overflow checks.
- `FuzzParseFormatRoundTrip` — for any `int64` and any exponent, format then
  parse returns the identical number of minor units.
- `FuzzParseUnitsNeverRounds` — anything `ParseUnits` accepts survives a round
  trip, and it never accepts more fractional digits than the exponent allows.

## I-4 · Idempotency is deterministic

The same idempotency key with the same payload returns the original result and
sets `X-Idempotent-Replay: true`. The same key with a *different* payload is an
`idempotency_conflict`, never a second transaction.

**Enforced by:** DB.
A unique constraint over `(tenant_id, idempotency_key)` plus a stored
fingerprint of the semantic payload (`0004_idempotency_fingerprint.sql`). It is
a constraint, not a check-then-insert, so two concurrent identical requests
cannot both pass the check.

**Tests:**
- `TestIdempotencyFingerprintConflict`
- `TestIdempotencyFingerprintSemanticFields` — the fingerprint covers the fields
  that change meaning and ignores the ones that do not.
- `TestReverseIdempotencyFingerprint`
- `TestCreateTransactionIdempotencyAndBalances`

## I-5 · A reversal is a new accounting event

Reversing does not modify the original transaction. It writes a new `posted`
transaction with the opposite directions, referencing the original
(`reversed_by`, `reference: reversal-of:<id>`).

Two behaviours that are easy to conflate, both verified:

- **Retrying the same reversal** — no explicit idempotency key — derives the key
  `reversal-of:<id>` and **replays**: `200` with `X-Idempotent-Replay: true`,
  returning the same reversal. Retrying after a timeout is therefore safe.
- **Asking for a second, distinct reversal** — a different explicit key — is a
  `409 conflict`.

**Enforced by:** App, on top of I-2 (the original *cannot* be edited even if the
application tried).

**Tests:** `TestReverse`, `TestReverseTransaction`, `TestDirectionOpposite`,
`TestReverseIdempotencyFingerprint`, and scenario E of
[`examples/golden-scenarios.sh`](../examples/golden-scenarios.sh), which asserts
both branches and that the gross `posted_debits` / `posted_credits` grow rather
than being rewritten.

## I-6 · A balance is derivable from postings

Every balance is an aggregation over postings. `posted`, `available`, `pending`
and `held` are reported separately, along with the gross `posted_debits` and
`posted_credits` behind the net figure. `account_balances` is maintained in the
**same transaction** as the postings that move it, so it is a cache that cannot
lag, and a verifier can recompute it from scratch and detect drift.

`held` is derived the same way, from the active holds. When the cache does
drift (a manual `UPDATE`, a bug), `ledger.rebuild_account_balances` recomputes
it from postings and holds under the posting path's locks, in one transaction,
and touches only the rows that differ.

**Enforced by:** App, with a DB-side verifier and rebuild
(`ledger.verify_account_balances`, `ledger.rebuild_account_balances`,
`0013_rebuild_account_balances.sql`; operator command `ledger-core
rebuild-balances`).

**Tests:**
- `TestBalanceMath`, `TestRunningBalance`
- `TestVerifyBalancesDetectsDrift` — drift between the materialised balance and
  the postings is detected rather than trusted.
- `TestRebuildBalancesFixesDrift` — wrong posted and held figures, a missing
  and an orphan row are reported by the dry run, fixed per account and per
  ledger, and a second run writes nothing.
- `TestRebuildBalancesUnderConcurrentTraffic` — rebuilds racing postings and
  hold releases lose no delta.
- `TestTrialBalanceAsOfReconstructsHistory` — the balance at a past date is
  reconstructed by aggregating postings over their transaction's `effective_at`.
- `TestStatementOpeningRunningClosing` — opening + movements = closing.

## I-7 · A tenant cannot reach another tenant's data

Row-Level Security is `FORCE`d, with a `USING` and a `WITH CHECK` clause, on
every business table. Services connect as `NOSUPERUSER NOBYPASSRLS` roles and
set `app.tenant_id` per transaction through `pgxutil.WithTenantTx`.

**Enforced by:** DB.

**Tests:** `TestRLSCrossTenantIsolation`, `TestTenantIsolation`, and a
`rls_isolation_test.go` in each of the four services. These run **as the real
runtime role**, not as a superuser, which is the only way the assertion means
anything.

## I-8 · Every service stays inside its own schema

`ledger`, `identity`, `recon` and `webhooks` are separate schemas. A service's
runtime role has privileges on its own schema only, and cross-schema access is
explicitly revoked.

**Enforced by:** DB grants and explicit cross-schema `REVOKE`s in
`infra/postgres/init/01-init.sql`.

**Test:** the `role-separation` CI job, which applies the real `01-init.sql` to a
clean PostgreSQL and then asserts, as the actual `ledgercore_ledger_rt` role,
that it:

1. is `NOSUPERUSER` and `NOBYPASSRLS`;
2. cannot run DDL even in its own schema, while DML still works;
3. **cannot `SELECT` from a sibling schema**;
4. cannot `SET ROLE ledgercore_maint`.

**Caveat, stated because it matters:** GitHub Actions has never executed for this
repository (billing), and `scripts/ci-local.sh` does not include this gate — it
deliberately avoids requiring `psql`. All four assertions were therefore run by
hand against a disposable PostgreSQL during the transition audit and passed; see
[`VERIFICATION.md`](oss-transition/VERIFICATION.md). Until CI actually runs, this
invariant is verified but not continuously enforced.

## I-9 · Asset boundaries are respected

A posting carries an asset code; an amount without one is impossible to
construct. Balancing is per asset, so a transaction mixing currencies without a
matching pair on each side is rejected as unbalanced. There is no implicit FX
anywhere: a conversion is explicit, a posting group priced by a quote (I-1b).

A plain transaction in several assets, and a transfer between ledgers that
converts, are still allowed by default and carry no price check. A ledger can
close that door with `require_fx_quote`
([ADR-018](adr/ADR-018-fx-quote-required.md)): while it is on, a plain
transaction in more than one asset is `422 fx_quote_required`, and so is a
transfer in more than one asset whose ledgers include it unless it cites
`fx: {quote_id, account_id}`, in which case its conversion account is judged by
the same rule as a posting group (`fx_rate_mismatch`, `fx_quote_expired`).
Reversals and replays of what was accepted earlier are never refused by it.

**Enforced by:** DB + App. The policy and the transfer's rate check are App
only (`domain.MovesSeveralAssets`, `domain.CheckConversion`, inside the
movement's database transaction, under the ledger lock). Migration `0025`
stores the flag on `ledgers` and the cited quote on `ledger_transfers`.

**Tests:** `TestValidateBalanced` (mixed-asset cases),
`FuzzValidateBalancedIsOrderIndependent` (its seeds mix assets),
`TestAssetExponent`, `TestRequireFXQuoteOffKeepsAcceptingAnyRate`,
`TestRequireFXQuoteRefusesRawConversions`,
`TestLedgerTransferJudgesItsConversionAgainstTheQuote`,
`TestRequireFXQuoteOnATransferBetweenLedgers`.

## I-10 · A hold reduces availability without touching posted balance

A hold is a **reservation**, not an accounting entry. Creating one lowers
`available` and leaves `posted` unchanged. A hold larger than `available` is
`insufficient_funds`. Capturing links the hold to a separately posted
transaction — capture does not create accounting entries of its own. Capturing
or releasing twice is a `conflict`.

A hold stops reserving at `expires_at`
([ADR-016](adr/ADR-016-hold-expiry.md)). The sweeper moves it to `expired` and
subtracts it from `held` in one transaction, under the same locks as a
release, so `held` is always the sum of the active holds. A capture, release
or `hold_id` past `expires_at` is `hold_expired` (409), even before the sweep.
Until the sweep, a due hold still lowers `available`, which errs on the safe
side. A due hold also cannot be extended: `POST /v1/holds/{id}/extend` expires
it and answers `hold_expired`, so an extension never revives funds that were
already free to spend. Extending moves only `expires_at` of an `active` hold,
forward, under the hold's row lock; the amount and the `held` cache do not
change, and a hold tagged with a movement keeps its tag (the extension is not a
stage). A movement's close releases its holds, so those can no longer be extended.

**Enforced by:** App.

**Tests:** `TestHoldLifecycle`, `TestHoldExpiry`,
`TestHoldSweeperExpiresDueHolds`, `TestSettlingADueHoldExpiresIt`, `TestExtendHold`,
`TestExtendTaggedAndProviderHold`, scenario N of
[`examples/golden-scenarios.sh`](../examples/golden-scenarios.sh), and
`0008_hold_request_hash.sql` extends I-4 to hold requests.

> Because holds are a reservation layer, they have no representation in the
> trial balance. That is a deliberate limitation, stated in the README, not an
> oversight.

## I-10a · A strict account never goes below zero available

An account with `allow_negative: false` never ends a committed transaction
with `available` (posted net minus active holds, signed by its normal balance)
below zero because of a posting that lowered it. The check covers every path
that moves posted money: creating a posted transaction, posting a draft and
reversing. A deposit is never rejected. A payment that names a hold
(`hold_id`) captures it first, so it may spend exactly what the hold reserved.

New `liability` accounts default to strict; every other type, and every account
that existed before migration `0010`, defaults to permissive.

**Enforced by:** App, under a DB row lock. The balance write
(`INSERT ... ON CONFLICT DO UPDATE ... RETURNING`) locks each touched
`account_balances` row, in `(account_id, asset)` order, and the check reads the
figures it returned — which already include every concurrent writer that
committed first. A violation rolls the whole transaction back with
`insufficient_funds`.

**Tests:** `TestCheckOverdraft`, `TestBalanceDeltasAggregatesAndSorts`,
`TestDefaultAllowNegative`, `TestOverdraftPolicyOnPost`,
`TestOverdraftPolicyOnDraftPostAndReverse`, `TestOverdraftPolicyRespectsHolds`,
`TestPaymentSettlesItsHold`, `TestConcurrentSpendsCannotShareABalance` (20
concurrent spends of 600 against 1000: exactly one wins),
`TestOppositeTransfersDoNotDeadlock`, and scenarios D and E of
[`examples/golden-scenarios.sh`](../examples/golden-scenarios.sh).

## I-10b · Only active accounts move

A transaction (created, posted from draft, or reversed) or a hold that touches
a `frozen` or `closed` account is rejected with `account_inactive`. The touched
accounts are read `FOR SHARE` in id order inside the same transaction, so a
status change cannot slip in between the check and the commit.

The status is changed with `PATCH /v1/accounts/{id}`, which locks the account
row `FOR UPDATE`: it waits for the movements already in flight on the account,
and new ones wait for it and then see the new status. `active` and `frozen`
move freely into each other. `closed` is final — no reopening, no further
change (409 `conflict`) — and only an empty account can be closed: zero posted
balance, no active holds and no draft amounts pending in every asset (409
`conflict` otherwise). The emptiness check reads the balances after the row
lock, so a deposit in flight cannot land on an account a moment after it was
judged empty. Only a postable account can be changed: a parent receives no
movements, so its status would govern nothing (422 `account_not_postable`).
Every change emits `ledger.account.updated`.

**Enforced by:** App.

**Tests:** `TestCheckActive`, `TestApplyAccountUpdate`,
`TestInactiveAccountsRejectMovements`, `TestUpdateAccountFreezeAndPolicy`,
`TestCloseAccountRequiresAnEmptyAccount`,
`TestFreezeAndPostingsSerializeOnTheAccountRow`, `TestCheckMovableFrozenOverride`,
`TestFrozenOverrideRecordsPaymentOnFrozenAccount`,
`TestFrozenOverrideNeverReachesClosedAccounts`,
`TestFrozenOverrideReversesOntoFrozenAccount`, `TestFrozenOverrideScopeAndReason`,
`TestCheckMovableByFreezeMode`, `TestFreezeSubtreeModes`, `TestFreezeSubtreeIsAtomic`,
`TestFreezeSubtreeAuditAndEvents`, `TestFreezeSubtreeScope`, `TestFreezeModesAndHolds`,
`TestFreezeModesWithFrozenOverride`, `TestFreezeRequestValidation`,
`TestFreezeProviderScopeAndWalletsStayActive`, `TestFreezeProviderUnfreezeAndNotFound`,
`TestFreezeProviderAuditAndEvents`, `TestFreezeProviderIsAtomic`, `TestFreezeProviderRequestValidation`.

> Capture and release of an existing hold stay allowed on a frozen account,
> since neither moves money.

**Freezing a holder (6.17).** A parent account cannot be changed with PATCH, so
freezing a holder one leaf at a time left a window between the first call and
the last. `POST /v1/accounts/{id}/freeze` freezes the account **and every
account under its path** in one database transaction: the ledger `FOR KEY SHARE`
(a leaf created meanwhile waits), then the account rows `FOR UPDATE` in id order,
the lock order every movement uses. No movement commits between the first leaf
and the last, and none commits on any leaf once the call has returned.
`POST /v1/accounts/{id}/unfreeze` is the inverse.

The call carries a `mode`, read against the **direction of each posting**, not
against the account's normal balance: `all` (the default; no posting), `debits`
(DEBIT postings are refused, CREDIT ones accepted — on a wallet, the money going
out is blocked and a deposit still lands) and `credits` (the opposite). A hold
reserves money that a later debit spends on a credit-normal account, so it
follows `debits` there. `reason` (1 to 1024 characters) is required and
`case_ref` (up to 128) is optional; both are stored on the frozen accounts
(`freeze_mode`, `freeze_reason`, `freeze_case_ref` in `Account`), written to the
audit log (`account.freeze` / `account.unfreeze`, one row per account that
changed) and sent in `ledger.account.updated`. Closed accounts are skipped. A
retry of the same freeze changes nothing; another mode or reason replaces them.
`frozen_override` relaxes a freeze of any mode, and its audit row lists only the
frozen accounts it actually relaxed (a deposit into a `debits` freeze relaxes
nothing). A bare `PATCH status: frozen` on a leaf keeps working: mode `all`, no
reason.

**Freezing a provider (6.26).** When a provider fails or must be cut off, the
money it holds is stuck, but the holders' claim on the operator is not.
`POST /v1/ledgers/{id}/providers/{provider}/freeze` (and `/unfreeze`) freezes
every `asset` and `liability` account of the ledger that identifies provider
`P` (`domain.ProviderOf`: `metadata.provider`, or the `provider` path segment,
case-insensitive) in one transaction, with the locks, modes, `reason`,
`case_ref`, audit rows (`provider` and `ledger_id` in place of
`root_account_id`) and `ledger.account.updated` events of the holder freeze: the
ledger `FOR KEY SHARE`, then the rows `FOR UPDATE` in id order. Nothing
captures, dispatches or settles through `P` from the moment the call returns.
Three things stay as they were: the **holders' wallets** (they do not carry
`P`'s name; they keep paying, receiving and withdrawing through other
providers), `P`'s **expense** accounts (fees and loss write-downs can still be
booked) and every other provider. A provider with no accounts in the ledger is
404. A loss of `P` is then recognized outside this call: under `pro_rata_pool`
nothing moves at freeze time and the loss is shared pro rata over the pool when
it is recognized (6.3). Under `by_provider` the traced portion of each named
holder at `P` moves, in the same transaction, from its wallet to a frozen
`liabilities:holder:<h>:provider_claim:<P>` (ADR-020 §4): the freeze then takes
the ledger `FOR UPDATE` (it waits for the writes in flight and no write commits
between the fold and the move), books one transaction with `frozen_override`
and the reason, and freezes the claim accounts. After it, no holder can spend
what it had at `P`, and the rest of its wallet stays active. Held money is not
moved (it is capped at what each wallet leaf has free of holds). Tests:
`TestFreezeProviderMovesTracedPortionsToClaims`,
`TestFreezeProviderUnderPoolMovesNothing`,
`TestTraceClaimKeepsTheFrozenProvidersPortion`.

**Closing a holder that has money.** `PATCH` keeps refusing a close with
balance. `POST /v1/accounts/{id}/close-holder` (ADR-020 §7) is the way out for a
holder: under the ledger `FOR UPDATE` and the holder's rows `FOR UPDATE` in id
order, one posted transaction (reference `dormant_sweep:<holder id>`) moves each
liability leaf's balance, per asset, to `liabilities:holder:<h>:dormant`, a
customer liability of the same holder; that leaf is frozen and the emptied
leaves are closed with the emptiness check of `PATCH`, all or nothing. Because
the money stays in the holder's own customer liabilities, `/coverage`, the
provider backing check and (under `by_provider`) the holder's portion at each
provider are the same before and after. A repeat finds the leaves closed and
moves nothing. `GET /v1/ledgers/{id}/inactive-holders?days=N` lists the
candidates. Tests: `TestSweepHolderClosesWithBalanceAcrossProviders`,
`TestSweepHolderRefusals`, `TestSweepHolderRefusesAReceivable`,
`TestInactiveHolders`.

**Traced exposure under `by_provider` (6.3).** The provider × holder matrix of
a `by_provider` ledger is a read-time fold (`domain.TraceExposure`, ADR-020 §2)
and is never stored, so it cannot drift from the postings. Two properties hold
by construction and are tested (`TestTrace*`,
`TestByProviderMatrixFollowsMovementsAndSettlements`): a bucket's portions add
up to its net balance in every asset (every debit gives up exactly what it
takes, and every credit receives exactly its amount, from what was given up,
the inflow providers or `unplaced`), and no portion at a provider goes below
zero (debits and treasury moves only take positive portions; an overdraft lands
in `unplaced`). When the holders' portions at `P` exceed `P`'s customer assets,
the backing check reports `provider_shortfall` and reconciliation opens an
exception.

**Reserving a provider's liquidity (6.4).** A dispatch names the provider that
pays, and the ledger checks that provider can: `POST
/v1/ledgers/{id}/providers/{provider}/holds` is `POST /v1/holds` on
`custody(P)`, the one leaf `asset` account of the ledger that identifies `P`
(`accounts.provider`, 6.6) with `fund_class: customer` and `liquidity: liquid`, the
accounts the exposure view counts as custody (ADR-020 §3). It adds no rule of
its own: the hold's availability check (posted net minus active holds, under the
balance row `FOR UPDATE`, whatever `allow_negative`) is what stops two
concurrent dispatches from reserving the same liquidity, and the account checks
of a hold refuse a frozen or closed custody, so a frozen provider (6.26)
reserves nothing. No custody is 404, several are 409 (name the account with
`POST /v1/holds`). Choosing `P` stays in the tenant's router; there is no
per-holder split to decide. Tests: `TestProviderHoldReservesCustodyLiquidity`,
`TestProviderHoldResolution`, `TestProviderHoldConcurrentDispatchesNeverOverReserve`,
`TestProviderHoldRequestValidation`.

**Frozen override.** Some facts must be recorded on a frozen account whatever
the customer does: a payout the bank already paid, a chargeback the PSP already
deducted, a seizure order. `POST /v1/transactions` and
`POST /v1/transactions/{id}/reverse` accept `frozen_override: {"reason": "..."}`
(1 to 1024 characters; 400 without it), which needs the
`ledger:frozen_override` scope (403 without it; no default key has it). It
relaxes `frozen`, never `closed`, on the accounts the request touches; balance,
overdraft, periods, metadata and the hash chain apply unchanged. Only posted
transactions and reversals take it: posting groups, posting events, ledger
transfers, drafts and holds do not. Each use that relaxed at least one frozen
account writes a `transaction.frozen_override` audit row
([audit-log.md](audit-log.md)); the reason is part of the idempotency
fingerprint.

**Deposit-only keys.** `ledger:post` is the narrow half of `ledger:write`: a
key holding only it can book money (`POST /v1/transactions` and `/post`,
`/v1/movements` and `/close`, `/v1/holds` and their capture, release and
extend, `/v1/posting-events`, `/v1/posting-groups`) and gets 403 on every other
write (ledgers, accounts, freezes, policies, periods, reversals, discards,
approvals, transfers) and on every read, unless it also holds `ledger:read`.
`ledger:write` implies `ledger:post`, so every existing key keeps every route.
The check is the one `ident.RequireScope` per route group in the router, not
per handler; keys are managed from a console session only, so no API key can
mint, rotate or revoke keys. Tests: `TestLedgerPostScope`,
`TestHasScopePostImpliedByWrite`, `TestCreateAPIKeyPostScope`,
`TestAPIKeyBearerCannotManageCredentials`.

## I-10c · Only leaf accounts move; a parent is the sum of its children

Accounts form a tree by name: `:` separates levels, so `assets:cash:usd` lives
under `assets:cash` and `assets` (intermediate levels need not exist). An
account with any descendant is a **parent**: transactions and holds on it fail
with `account_not_postable`, and its balance is the sum of its subtree, read
from the children's `account_balances` on demand — never stored, so it cannot
drift. The trial balance stays leaf-only; adding parents would count money
twice.

The model is derived, not declared: `postable` is computed from the tree on
every read, so there is no flag that could disagree with the accounts that
exist. Its one consequence needs a rule: a new account must not turn an
account with postings (drafts included) or active holds into a parent, because
those funds could then never move again. That creation fails with
`parent_account_has_activity`; create a sibling instead.

**Enforced by:** App, serialised by a row lock. Creating an account under a
path locks its ledger row `FOR UPDATE`; every transaction and hold locks it
`FOR KEY SHARE` (the lock its foreign key takes anyway, so movements never wait
on each other) before checking postability. The two checks therefore never
interleave, including when the parent itself is created concurrently with its
child. Accounts that already had both postings and children before this rule
(possible only on data older than it) keep their history; their own rows are
included in their aggregate.

**Tests:** `TestAncestorPaths`, `TestIsDescendantPathAgreesWithAncestorPaths`,
`TestCheckPostable`, `TestAggregateBalances`, `TestParentAccountIsAnAggregate`,
`TestChildUnderAccountWithActivityIsRejected`,
`TestConcurrentChildAndPostingSerialise` (20 races of a posting against a
child: never both), and scenario H of
[`examples/golden-scenarios.sh`](../examples/golden-scenarios.sh).

## I-10d · A closed accounting period takes no entries

A ledger may define accounting periods `[starts_at, ends_at)`. They are
contiguous: the first starts anywhere, each next one starts where the last one
ends, none is resized or deleted, so they never overlap or leave gaps. A
period's status only moves forward, `open` → `soft_closed` → `hard_closed`.
A transaction is judged by its `effective_at` when it is written (draft or
posted) and when a draft is posted:

- `open`, or no period covers the date: accepted (a ledger without periods
  behaves as before periods existed);
- `soft_closed`: only an **adjustment of that period** (`adjusts_period_id`
  naming it);
- `hard_closed`: rejected with 422 `period_closed`.

A draft left in a period that has since closed cannot be posted, but it can
still be discarded (I-2b), which is its exit.

A later correction is an adjustment dated in an open period whose
`adjusts_period_id` names the closed period it corrects. The referenced period
must belong to the same ledger, be closed, and not start after the
adjustment's `effective_at`. A reversal is dated now, so an entry of a closed
period is still reversed from the open one. `adjusts_period_id` is immutable
and covered by the journal hash (canonical form v2, `ledger-hash-chain.md`).

**Enforced by:** DB + App. `domain.CheckPeriod` answers with the typed error;
the `transactions_period_guard` triggers apply the same rules to every writer,
and `accounting_periods_contiguous` / `accounting_periods_guard` keep periods
contiguous and forward-only (migration `0016`). Closing locks the period row
`FOR UPDATE` and every entry dated in it reads that row `FOR SHARE`, so a close
waits for the entries in flight and no entry lands after it commits. Each
transition writes a `period.transition` audit row in the same transaction.

**A hard close strands no adjustment request without an audited decision
(6.19, [ADR-029](adr/ADR-029-period-close-checklist.md)).** Moving a period to
`hard_closed` while adjustment requests dated in it are `pending` or
`approved` is refused with 409 `period_pending_adjustments`: after the close
they could never execute. `force: true` with a `reason` lets it through, and
the `period.transition` audit row records `forced`, the reason and how many
requests it stranded. The count is read under the period's `FOR UPDATE` lock
and creating a request reads the period `FOR SHARE`, so no request slips in
between. Every close answers with the period's checklist (open movements,
transit residuals, active holds, pending requests, suspense balances, coverage
gaps); only the pending requests block. **Enforced by:** App, under the period
lock (a direct SQL writer can still close; such requests then fail at
execution with `period_closed`).

**Tests:** `TestCheckPeriod`, `TestPeriodTransition`, `TestCheckNextPeriod`,
`TestPeriodsAreContiguous`, `TestPeriodTransitionsAreForwardOnlyAndAudited`,
`TestHardClosedPeriodRejectsEntries`,
`TestSoftClosedPeriodAcceptsOnlyItsAdjustments`, `TestPeriodChecklistCheckClose`,
`TestPeriodCloseChecklist`, `TestHardCloseWithNothingPendingIsNotForced`.

## I-10e · An adjustment takes a maker and two other checkers

Every adjustment (a transaction with `adjusts_period_id`, I-10d) is written by
executing an adjustment request, never directly. The request holds the
complete proposed transaction and its `request_hash`, the SHA-256 of a
canonical form computed by the database; after creation its content never
changes. Two distinct actors, neither of them the maker, approve that exact
hash; the second approval makes it `approved`. One execution writes the
transaction through the normal path (periods, metadata allowlist, journal
chain) and links it to the request; any further execution returns that same
transaction. Status only moves forward. Every step is audited. An adjustment
is never a draft (ADR-009): the execution writes it `posted` in one step, and
a draft with `adjusts_period_id` is refused (400 `validation_failed`).

**Enforced by:** DB + App. `domain.AdjustmentRequest.Approve/Close/Transaction`
answer with typed errors. Migration `0018`: `adjustment_requests_hash` sets the
hash and makes every request start `pending`; `adjustment_requests_guard`
freezes the content and allows only forward transitions (`approved` needs two
approvals); `adjustment_approvals` has `PRIMARY KEY (request_id, approver)`,
`CHECK (approver <> maker)` and a foreign key to the request's
`(id, request_hash, maker)`; `transactions_require_approval` refuses any
adjustment row without an executed request linked to it. Migration `0024`:
`transactions_adjustment_not_draft` (`CHECK`, `NOT VALID` so that rows from
before `0018` are not re-checked) refuses a draft adjustment from any writer,
including one that forges the execution in SQL. Approval and
execution lock the request `FOR UPDATE`, so they are judged one at a time.
The database cannot authenticate actors: identities come from the API
(`audit.ActorFromContext`).

**One exception, by rule (6.20, ADR-029 addendum).** When a ledger opts in
(`auto_approve_reconciliation`), a request that names its reconciliation
`origin` (only a key with `ledger:reconciliation_source` may) and is dated in
the soft-closed period it adjusts is approved by the rule: one approval by
`system:reconciliation_rule` stands in for the two checkers, audited as
`adjustment_request.auto_approve`, and the request is executed at once. The
database accepts that approval row only under those same conditions
(`adjustment_approvals_guard`, migration `0043`), and no actor approves under
that name. A hard-closed period takes nothing.

**Tests:** `TestReconciliationAutoApproval`, `TestAutoApproves`,
`TestApproveNeedsTwoDistinctCheckersOnTheSameHash`,
`TestCloseAndExecuteOnlyMoveForward`, `TestAdjustmentRequestMakerChecker`,
`TestAdjustmentRequestConcurrentExecutionWritesOnce`,
`TestAdjustmentRequestLifecycleAndDatabaseGuards`,
`TestAdjustmentIsNeverADraft`, `TestAdjustmentsAreNeverDrafts`, and scenario O
of [`examples/golden-scenarios.sh`](../examples/golden-scenarios.sh).

## I-11 · Webhook delivery is at-least-once, and signatures are verifiable

Deliveries retry with backoff and are marked dead after a maximum number of
attempts. Each carries an HMAC signature over a timestamped payload; verification
rejects a tampered body, a tampered timestamp, the wrong secret and a stale
timestamp. Rotation keeps the previous secret valid for a grace window.

**Enforced by:** App.

**Tests:** `TestSignKnownVectors`, `TestVerifyRejectsTamperedBody`,
`TestVerifyRejectsTamperedTimestamp`, `TestVerifyRejectsWrongSecret`,
`TestVerifyRejectsStaleTimestamp`, `TestProcessSchedulesBackoffOnFailure`,
`TestProcessMarksDeadAfterMaxAttempts`, `TestSafeClientRejectsLoopback`,
`TestSafeControlBlocksMetadata` (SSRF).

**Not guaranteed:** exactly-once delivery, and ordering between events.
Consumers must be idempotent.

## I-11a · A reconciliation exception's clock is consistent

A discrepancy's `resolved_at` is set if and only if its status is `resolved`,
its `due_at` is never before its `created_at`, and its `owner` is a handle
(`^[A-Za-z0-9._:-]{1,128}$`), never an email or a name: the owner is copied
into the audit log, which holds no PII.

**Enforced by:** DB + App.
Recon `0004_discrepancy_exceptions.sql` adds the CHECKs
`discrepancies_resolved_at_iff_resolved`, `discrepancies_due_after_created` and
the owner pattern. `domain.Discrepancy.SetStatus` / `SetSeverity` keep the
fields in step and `domain.ValidOwner` rejects a bad handle earlier with a 400.

**Tests:** `TestDiscrepancyExceptionLifecycle` (Postgres integration, in
`services/reconciliation/internal/adapters/postgres`) and
`TestDiscrepancyExceptionClock` (domain unit test).

## I-11b · A ledger entry backs at most one match, and a matched statement row always names its match

A mirrored ledger entry belongs to at most one match, across runs and across
cardinalities, and a statement row is `matched` if and only if it points to a
match. Match rules are immutable: a run's `rule_version` always names the logic
that produced its matches.

**Enforced by:** DB + App.
Recon `0005_match_rules.sql` adds the CHECK `external_tx_matched_iff_match`;
`InsertMatch` updates only statement rows still unmatched and entries with
`match_id IS NULL`, and fails with `ErrConflict` (HTTP 409) otherwise, which
rolls the whole run back. The trigger `match_rules_no_update` refuses any
`UPDATE` of `match_rules`.

**Tests:** `TestMatchRulesVersionedAndAggregate` (Postgres integration, in
`services/reconciliation/internal/adapters/postgres`), `TestMatchOneToManyByMetadata`
and `TestMatchManyToOneWithTolerance` (domain unit tests).

## I-11c · A custody snapshot and a settled batch are evidence

A custody snapshot is never updated, and it has an exception exactly when
`reported` ≠ `ledger`. A settlement batch is `mismatched` exactly when it has an
exception, and leaves `open` only once: `settled` and `mismatched` are final.

**Enforced by:** DB + App.
Recon `0006_custody_and_settlement.sql` adds the trigger
`custody_balances_no_update` and the CHECKs on `custody_balances` and
`settlement_batches`; `net` is a generated column. `evaluateBatch` only touches
open batches (`OpenSettlementBatches` locks them `FOR UPDATE`).

**Tests:** `TestCustodyBalancesAndSettlementBatches` (Postgres integration, in
`services/reconciliation/internal/adapters/postgres`) and `TestEvaluateBatch`
(domain unit test).

## I-11d · A provider event reaches the statement at most once

Each `(source, event_id)` is stored once. A redelivery with the same canonical
payload is counted and never reprocessed; a different payload under the same id
is refused (409). The stored event cannot change except for its duplicate
counter.

**Enforced by:** DB + App.
Recon `0007_provider_callbacks.sql` adds `UNIQUE (source_id, event_id)` and the
trigger `provider_callbacks_guard`, which lets only `duplicates` and
`last_duplicate_at` change. `ReceiveCallback` compares the canonical payload
hash; the loser of a concurrent first delivery retries once and finds the
winner's row.

**Tests:** `TestProviderCallbackInbox` (Postgres integration, in
`services/reconciliation/internal/adapters/postgres`, includes concurrent
deliveries), `TestPrepareCallbackCanonicalHash` and `TestCallbackRow` (domain
unit tests).

## I-11e · A public callback is accepted only with its source's signature

The public callback route takes no JWT. A delivery reaches the inbox only if
its `LedgerCore-Signature` is the HMAC-SHA256, under the source's current
secret (or the previous one before `previous_expires_at`), of the timestamp and
the exact body, with the timestamp within 300 s. The secret is looked up under
the tenant named in the URL, so another tenant's secret never validates it.
Secrets are stored only encrypted. Every failure is the same 401.

**Enforced by:** DB + App.
Recon `0008_callback_secrets.sql` adds `callback_secrets` with RLS by
`tenant_id` and a CHECK that `secret` and `previous_secret` are `enc:v1:`
blobs. `domain.VerifyCallbackSignature` checks the window and compares MACs
with `hmac.Equal`; `AuthenticateCallback` reads the secrets in a tenant
transaction for the URL's tenant before the body is decoded.

**Tests:** `TestPublicSignedCallbacks` (Postgres integration, in
`services/reconciliation/internal/adapters/postgres`: signed delivery,
duplicate, bad signature, rotation grace, plaintext refused, cross-tenant URL),
`TestVerifyCallbackSignature` (domain unit test) and
`TestPublicCallbackRouteBypassesJWT` (HTTP).

## I-12 · An event exists only if its transaction committed

Events are written to an `outbox` table in the same database transaction as the
state change. A poller (`FOR UPDATE SKIP LOCKED`) publishes them to NATS
afterwards. If the transaction rolls back, the event never existed; if the
publish fails, it is retried from the table.

**Enforced by:** DB (same-transaction insert) + App (poller).

**Tests:** the outbox is exercised through the service integration tests. There
is no test that kills the poller mid-publish — see
[`TEST_STRATEGY.md`](oss-transition/TEST_STRATEGY.md#known-gaps).

## I-13 · Credentials are never stored in the clear

API key secrets are stored as SHA-256 hashes with a prefix, and shown once. JWT
signing keys and webhook subscription secrets are encrypted at rest with a
master key supplied by the environment; the service refuses to start in a
hardened deployment without one.

**Enforced by:** App.

**Tests:** `TestCreateAPIKeyStoresOnlyHash`,
`TestEnsureSigningKeyEncryptsAtRest`,
`TestEnsureSigningKeyEncryptedWithoutMasterKeyFails`,
`TestEnsureSigningKeyWrongMasterKeyFails`, `TestTokenIssuanceWithEncryptedKey`,
and the webhooks `secret_crypt_test.go`.

**Not guaranteed:** the master key itself is an environment variable, not a
managed KMS. See the README's Limitations.

## I-14 · A terminal movement leaves no transit, or says how much it left

A staged movement ([ADR-019](adr/ADR-019-staged-movements.md) §4) that reaches
`completed`, `failed` or `cancelled` with `transit_residual = NULL` has zero
transit (I-1e) in every asset. Whatever entered the operation left it: to the
destination, to revenue or to a cost.

The close is never refused because transit is not zero: the outcome is an
external fact. Instead, in the same database transaction as the status change,
the close records the transit left, per asset, in `transit_residual` and emits
`ledger.movement.closed` carrying it (I-12). After the close the only write the
movement accepts is one at stage `correct`, with a reason, and only while a
residual is recorded; each one rewrites the residual to the transit it leaves
(never below zero, I-1e), clears it to `NULL` when that is zero, emitting
`ledger.movement.transit_cleared`, and writes a `movement.correct` audit row. So
the residual of a terminal movement always equals its transit, and "no residual"
always means zero. The close also releases the movement's active holds (reason
`movement_closed`): no reservation outlives its operation.

The second half, "a non-zero residual always has an open exception", is
reconciliation's side of the events (ADR-019 step 4): `ledger.movement.closed`
with a residual opens a `movement_transit_residual` exception, and
`ledger.movement.transit_cleared` resolves it. It holds once the consumer has
caught up with the outbox; one exception per movement (recon migration `0010`)
keeps redeliveries and out-of-order events from opening a second one or leaving
one open. Tested by `TestMovementTransitResidualOpensAndResolves`.

**Enforced by:** App + DB. `closeMovementTx` and `finishMovementTx` (the close,
`movement.close` on a write and stage `correct`) compute the transit under the
movement's `FOR UPDATE` row lock, so no write can move it between the figure and
the status; `domain.Movement.Admit` / `CloseTo` refuse every other write after
the close. Migrations `0027` and `0033`: a residual only on a closed movement, a
terminal status that never changes back, and a residual that is `NULL` or a
non-empty list (never `[]`).

**Tests:** `TestRemittanceGoldenScenario` (the remittance of the general flow:
100 USD, fee 3, spread 1.20, cost 1.50, closed by its last write with transit 0
and margin 2.70), `TestCloseRecordsResidualAndCorrectClearsIt`,
`TestCloseRules`, `TestMovementAdmit`, `TestMovementCloseTo`,
`TestMovementGuards`, `TestCloseMovementEndpoint`.

---

## I-15 · A corrected discrepancy is closed by the system, once, with its cause linked

A reconciliation exception whose cause was corrected does not wait for a person
to close it. Each of these resolves it in the same database transaction as the
write that corrected the cause (roadmap 6.24):

- `missing_internal` / `missing_external`: a run pairs the statement row (or the
  mirror entry) the exception names; `details.resolved_by` is the run and match.
- `balance_mismatch`: a later custody snapshot for the same account and asset
  agrees with the ledger; `resolved_by` is that snapshot.
- `provider_backing_break`: a `ledger.provider_backing.checked` pass over the
  ledger no longer lists the break (the ledger sends one per pass, healthy or
  not, so a ledger that is down closes nothing).
- `movement_transit_residual` / `movement_stale`: the movement events of
  ADR-019 (`transit_cleared`, `closed`).

The close sets `status = resolved`, `resolved_at`, `details.auto_resolved = true`
and `details.resolved_by`, and writes a `discrepancy.update` audit row by the
system. It is idempotent: an exception already resolved is never touched again,
so a repeated run, snapshot or event changes nothing. A break that comes back
after being closed opens a new exception, never reopens the old one.
`amount_mismatch`, `duplicate` and `settlement_mismatch` are not auto-closed:
their rows are disputed or final, so a person decides.

**Enforced by:** App. `autoResolve` is the only path; every trigger runs inside
the tenant transaction that wrote the correction.

**Tests:** `TestCorrectedDiscrepanciesCloseThemselves`,
`TestMovementTransitResidualOpensAndResolves`.

## I-16 · The due accounts of a transfer eliminate, reversals included, at every COMMIT

For every transfer between ledgers (ADR-015) and every asset, the net movement
of its source due account plus that of its target due account, counted over the
whole family of the transfer (its two sides and every reversal of them, a
reversal of a reversal included), is zero. Reversing a transfer therefore
reverses both sides, in one database transaction
(`POST /v1/ledger-transfers/{id}/reverse`); reversing one leg alone, or a
partial reversal that is not matched on the other side, aborts at COMMIT
(422 `transfer_unbalanced`). Whatever still breaks it (data older than the
rule, or rows written behind the guards) is found by the periodic intercompany
check and opens a critical `intercompany_break` exception in the reconciliation
queue, which closes by itself when the break is gone (roadmap 6.22).

**Enforced by:** DB. The deferred constraint triggers `ledger_transfers_check`,
`transactions_transfer_check` and `transactions_transfer_reversal_check` call
`check_ledger_transfer()`, which uses `transfer_elimination_nets()` (migration
`0042`); the application answers first with `transfer_unbalanced`. Detection:
App (`SweepIntercompany`) and reconciliation (`RecordIntercompanyChecked`).

**Tests:** `TestLedgerTransferReversesAsAPair`,
`TestOneSidedReversalOfATransferLegIsRefused`, `TestSweepIntercompanyListsBreaks`,
`TestIntercompanyBreaksOpenAndCloseThemselves`.

## I-17 · A convention is a stored attribute, not a name

What the ledger does with an account because of the provider it is with
(custody, receivable, payable, the provider freeze, the exposure views, the
backing check) is decided by `accounts.provider`, and a holder's frozen claim
by `accounts.claim_provider` (6.6). Neither is read from the path or from
`metadata` after creation. A client that sends no `provider` gets the one the
name implies (`domain.ProviderOf`), except a transit account, which gets none
and cannot name one; `provider: ""` says none whatever the name. The attribute
is set at creation and never changes; the two columns are never both set
(`accounts_claim_not_provider_check`). Migration 0044 filled them once for the
accounts that existed, from the names they had.

`fund_class` stays as an explicit attribute with a conservative default
(liabilities `customer`): a liability that is not owed to customers must be
created `own`, or `/coverage` counts it against the backing (see `FundClass` in
the OpenAPI).

**Enforced by:** DB (`accounts_provider_check`, `accounts_claim_provider_check`,
`accounts_claim_not_provider_check`) and App (`CreateAccount`).

**Tests:** `TestAccountProviderIsAnAttribute`, the exposure, freeze and
provider-hold integration tests.

## I-18 · Onboarding is atomic and idempotent

`POST /v1/ledgers/{id}/holders` and `/providers` (6.5) create their accounts in
one transaction under the ledger lock: either all the missing accounts of the
call exist afterwards or none was created. Repeating a call creates nothing and
returns the same accounts; an existing account of another type, fund class,
liquidity or provider fails the call (409) instead of being changed. Onboarding
a provider never adds an account to a holder, and vice versa.

**Enforced by:** App and DB (`OnboardAccounts` runs in one tenant transaction
with `ledgers FOR UPDATE`; `accounts_tenant_ledger_path_key` uniqueness backs it).

**Tests:** `TestOnboardHolderAndProvider`, `TestHolderAndProviderAccounts`.

## I-19 · A webhook sequence is gapless per subscription and a duplicate never consumes one

Every delivery of a subscription gets `sequence = previous + 1`, assigned at
fan-out in the same transaction as the delivery insert, under a row lock on the
subscription. So the sequences of a subscription are exactly 1..N in commit
order, a NATS redelivery of an event already queued inserts nothing and takes
no number, and a retry (automatic or manual) keeps the event id and the
sequence. A receiver can therefore dedupe by event id, order by sequence, and
treat any jump as a gap to fill with `after_sequence`
([client contract](webhooks-client-contract.md)).

**Enforced by:** App and DB (`InsertPending` single statement; unique
`deliveries_subscription_sequence_idx`).

**Tests:** `TestDeliverySequenceAndReplay`, `TestAfterSequenceNeedsSubscriptionAndAnInteger`.

## What is deliberately *not* an invariant

- **Exactly-once webhook delivery.** At-least-once, always.
- **Event ordering.** Delivery is unordered; consumers are idempotent and receivers reorder with the per-subscription sequence (I-19).
- **A stable error code when an input is wrong in several ways at once.**
  Validation returns on the first problem it meets, so a payload that is both
  negative and overflowing may report either. It is always *rejected* — that
  part is the invariant, and it is what the property test asserts.
- **Holds appearing in the trial balance.** They are a reservation layer.
- **Cross-currency balancing.** There is no implicit FX: a conversion is a
  posting group of single-asset entries priced by an explicit quote (I-1b),
  never a USD debit balancing a EUR credit. See I-9.
