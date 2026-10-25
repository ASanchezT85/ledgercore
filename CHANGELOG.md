# Changelog

Notable changes to LedgerCore. Dates are ISO-8601.

The project is **pre-1.0**. Until `1.0.0`, a minor version may contain a
breaking change; each one is listed here explicitly.

## [Unreleased]

### Changed

- **Licence: FSL-1.1-ALv2 → proprietary, all rights reserved.** LedgerCore is
  sold as a hosted service and the repository is private. `LICENSE`, `NOTICE`,
  the README and every source header (`LicenseRef-Proprietary`) say so.
  Releases already published keep their licences (v0.1.0 and earlier
  Apache-2.0, v0.2.0–v0.3.0 FSL-1.1-ALv2); the SDKs under `sdks/` stay MIT.

### Added

- **Email actually goes out (SMTP, roadmap 7.9).** Invitations, password resets
  and signup verification codes are sent through the `smtp` integration (host,
  port, from, optional username/password), resolved from the back office's
  Integrations tab or the `LEDGERCORE_SMTP_*` fallback for the environment of
  `LEDGERCORE_INTEGRATION_ENV`. STARTTLS when the server offers it, credentials
  never in clear, 20 s deadline per delivery. Works with Gmail
  (`smtp.gmail.com:587` and an app password). With no host configured mail is
  still written to the service log, as before.
- **Deposit-only API keys** (roadmap scenario "permisos de API keys"). New scope
  `ledger:post`: a credential created with it can book money (transactions and
  their `/post`, movements, holds, posting events and groups) and nothing else
  — no policies, accounts, periods, freezes, reversals or approvals. A
  read-only auditor key was already `ledger:read` alone. `ledger:write`
  implies `ledger:post`, so every existing key and the default scopes behave as
  before; no migration. One `RequireScope` per route group, not per handler.
  Console parity: the scope picker of ledgercore-console needs the new value.
- **Closing a holder that still has money** (ledger-core, roadmap scenario
  "inactive wallets"). `POST /v1/accounts/{id}/close-holder` on a holder's
  parent account moves, in one posted transaction, what every liability leaf
  holds (per asset) to `liabilities:holder:<h>:dormant`, freezes that leaf with
  the operator's reason and closes the emptied leaves; `PATCH` still refuses a
  close with balance. The money stays the holder's own customer liability, so
  coverage, the provider backing check and the holder's per-provider portions
  under `by_provider` do not change (ADR-020 §7). Refused whole for holds,
  drafts, a negative or receivable leaf, or a frozen leaf; a retry is a no-op;
  audited as `holder.sweep`. `GET /v1/ledgers/{id}/inactive-holders?days=N`
  lists holders with money and no balance change for N days, oldest first. No
  migration.
- **Rounding recipes for posting rules** (roadmap scenario "percentage fees
  and rounding"). Tests and an ADR-027 note pin that a percentage fee, a fee
  prorated per provider and a payment split across providers always balance to
  the cent, and where the odd cent lands (the net, the per-item sum, or a
  declared rounding account). No behaviour change.
- **Optional legacy domain on the sandbox gateway.** `LEDGERCORE_LEGACY_DOMAIN`
  makes every route answer on a previous domain too, so the API can move to a
  new host (the demo moves to `ledgercore-api.sanchezavila.com`) without
  breaking old links, scripts or SDK configs.
- **Webhook delivery sequence and replay** (webhooks, roadmap "events out of
  order, repeated or lost"). Every delivery now has a per-subscription,
  gapless, monotonic `sequence` (assigned at fan-out under a row lock, so it
  follows commit order and a NATS duplicate never consumes a number), sent as
  `X-LedgerCore-Sequence` and returned in `GET /v1/webhook-deliveries`. That
  listing takes `after_sequence` (with `subscription_id`) to return what a
  receiver missed, oldest first, any status, payload included. A manual retry
  keeps the event id and the sequence. Migration `0007` backfills history and
  recreates `claim_due_deliveries` (infra grants re-apply ownership). The
  client contract (dedupe by event id, order by sequence, fill a gap, balances
  re-read from the ledger) is in `docs/webhooks-client-contract.md`.
- **Passkeys (WebAuthn) as a second 2FA method** (identity + console, roadmap
  decision D2). A user adds as many passkeys as they like (up to 10) from their
  profile, proving a fresh TOTP code first, and revokes them one by one. A
  passkey answers the second factor at login (`POST /v1/auth/2fa/verify`) and
  the step-up of ADR-030 (`POST /v1/auth/2fa/step-up`), with the same lockout
  as a wrong code; a clone (sign counter that does not advance) is refused.
  TOTP stays the mandatory baseline and the 2FA reset also removes the
  passkeys. Registered, used and revoked passkeys are audited in the hash
  chain. New routes under `/v1/auth/passkeys`; the relying party comes from
  `LEDGERCORE_WEBAUTHN_RP_ID` and `LEDGERCORE_WEBAUTHN_ORIGINS` (default: the
  console URL). Uses `github.com/go-webauthn/webauthn`. Migration `0014`
  (identity).
- **Large batches and their approval** (ledger-core, roadmap 6.32). A posting
  group now takes up to 5,000 members (was 100), still one atomic transaction:
  all members or none, in the order sent. The group routes accept 4 MiB bodies.
  Measured at about 10 ms per member (5,000 in 54 s), written down with the
  semantics and the cost of hot rows in `docs/batches.md`. A batch can go
  through the maker-checker before it books: `POST /v1/posting-group-requests`
  stores it pending with a `request_hash`, two identities other than the maker
  approve (`/approve`), and `/execute` writes the group once (`/reject`,
  `/cancel` and `GET` as for adjustment requests). Audited. Migration `0045`.
- **One-call onboarding of a holder and of a provider** (ledger-core, roadmap
  6.5, ADR-020). `POST /v1/ledgers/{id}/holders` creates a holder's fixed
  subtree in one transaction: the parent `liabilities:holder:<h>` and the leaves
  asked for (`available` by default, `incoming`, `receivable`).
  `POST /v1/ledgers/{id}/providers` creates a provider's own accounts
  (`custody`, `receivable`, `payable`) with the `provider` attribute from 6.6.
  Both are idempotent (201 when something was created, 200 otherwise; an
  existing account of another shape is 409) and a new provider adds nothing
  per holder.


- **Extend a hold** (ledger-core, roadmap 6.10). `POST /v1/holds/{id}/extend`
  with `{"expires_at"}` moves the expiry of an `active` hold forward in place:
  same hold, same reservation, no new availability check. Going back or into
  the past is 400, the same `expires_at` is a replay (`X-Idempotent-Replay`),
  a captured or released hold is 409 `conflict`, and a hold already past its
  expiry is expired by the call and answers 409 `hold_expired`. Audited as
  `hold.extend` and published as `ledger.hold.extended` (new event schema and
  webhook topic). It works the same on movement-tagged holds (the tag and the
  movement's status stay) and on the custody liquidity hold of a provider.
- **Hot-account benchmark** (ledger-core, roadmap 6.28). `cmd/bench` gains
  `-scenarios` and `-shards` plus the `provider-hot` and `provider-sharded`
  scenarios; `scripts/bench-hot-account.sh` runs them against a throwaway
  ledger-core and PostgreSQL in Docker. `docs/benchmark.md` records the
  measurement, the bottleneck (the account row, then the journal lock) and how
  to shard a provider account.

- **Provider conventions as data** (ledger-core, roadmap 6.6, I-17). Accounts
  carry a stored `provider` (and `claim_provider` for a holder's frozen claim)
  instead of the code reading it from the name: `/provider-positions`,
  `/exposure`, the provider freeze and holds, the backing sweeper
  (`provider_ledgers()`) and the by_provider fold all read the attribute.
  `POST /v1/accounts` takes `provider` (a lower-cased string; `""` for none; a
  transit account cannot name one) and still infers it from the name when it is
  omitted, except for a transit account, so the transit-versus-`provider`-segment
  trap is gone. Migration 0044 backfilled existing accounts once from their
  names. The `fund_class` default (liabilities born `customer`) is kept and
  documented as the trap it is: create a non-customer liability `own`.

- **Value-dated reconciliation items in a soft-closed period** (ledger-core +
  identity, roadmap 6.20, ADR-029 addendum). A ledger may opt in with
  `PUT /v1/ledgers/{id}/adjustment-policy` `{auto_approve_reconciliation}`.
  Then an adjustment request that names its reconciliation `origin`
  (`{source_id, external_ref}`) and is dated in the soft-closed period it
  adjusts is approved by the rule (`system:reconciliation_rule`, audited as
  `adjustment_request.auto_approve`) and executed in the same call, keeping
  the statement's value date as `effective_at`. Only a key with the new scope
  `ledger:reconciliation_source` may send `origin`; one live request per
  statement line and ledger. Everything else still takes two checkers, and a
  hard-closed period takes nothing. Requests and ledgers gain `origin`,
  `auto_approved` and `auto_approve_reconciliation` (ledger-core migration
  `0043`).

- **Country by IP, offline** (identity, roadmap 7.8). `internal/geoip` reads an
  IPinfo Lite MMDB from `LEDGERCORE_GEOIP_DB` (no call per request, cached,
  "unknown" for private, unlisted or malformed addresses and when the file is
  missing or unreadable). Login signals now carry the country.
  `scripts/geoip-refresh.sh` downloads the file with the `ipinfo` token;
  `*.mmdb` is git-ignored. Trusted-device 2FA and the per-tenant country
  policy build on this resolver.

- **Custody screen: positions per ledger and FX position** (console, roadmap
  6.8). `/providers` shows the provider positions of the selected ledger with
  a switch to the consolidated view of every ledger of the tenant (6.23), and
  an FX position card (6.16) that values the conversion accounts and customer
  funds in a reporting asset with the quote ids the user enters.

- **FX position report and valuation in a reporting asset** (ledger-core,
  roadmap 6.16). `GET /v1/ledgers/{id}/fx-position` reports, per asset, the net
  of the ledger's conversion accounts (the open position) next to the customer
  funds and liabilities of `/coverage`. With `reporting_asset` and the
  `quote_id` of one or more FX quotes it also values each row and a `total` in
  that asset (half-even rounding, a quote usable in either direction); assets
  no quote reaches are in `unvalued`. Derived: it books nothing and sources no
  rates.

- **Provider positions per ledger and consolidated trial balance** (ledger-core,
  roadmap 6.23). `GET /v1/provider-positions` accepts `ledger_id` (404 when the
  ledger does not exist); without it the position is consolidated over every
  ledger of the tenant, as before, so a provider with accounts in two ledgers
  is no longer unseparable. New `GET /v1/trial-balance/consolidated` adds the
  trial balances of 2 to 20 ledgers (repeat `ledger_id`) and takes out the due
  accounts of the tenant's ledger transfers, reported apart in `eliminated`.
  The TypeScript and PHP SDKs take the `ledger_id` filter.
- **Period close checklist** (ledger-core + reconciliation, roadmap 6.19,
  ADR-029). `GET /v1/periods/{id}/close-checklist` lists what is still open
  for a period, each line with its count, the date and age of the oldest and
  the oldest ids: movements in transit or in flight (by status), transit
  residuals, active holds, adjustment requests `pending` or `approved` dated
  in the period, suspense balances with the age of the oldest entry they
  still hold (FIFO), and the assets `/coverage` reports uncovered at the
  period end. `PATCH /v1/periods/{id}` returns it in `checklist` whenever the
  period ends up closed. Reconciliation's half is
  `GET /v1/reconciliation/close-checklist?as_of=`: unmatched statement rows
  and open settlement batches per source. Accounts gain `suspense` (create
  and `PATCH`, audited) to mark where unidentified money is parked
  (ledger-core migration `0040`).

- **API portal hardening and guides** (console, roadmap 7.12, part 1). The
  API reference loads Scalar at an exact version (`1.75.0`, no range) with a
  Subresource Integrity hash that the prebuild verifies against the package,
  and with telemetry off. New guides: statuses (the lifecycle of transactions,
  accounts, holds, movements, periods, adjustments and deliveries) and the
  sandbox. The idempotency guide and the error catalog now say that reusing a
  key with another payload is `409 idempotency_conflict`, and drop the
  retired `not_available_yet`. New gates in `make verify`: a leak guard over
  the contracts, the guides and the downloads (no secrets, private keys,
  internal hosts or personal emails), and a CHANGELOG entry whenever
  `contracts/` changes. Downloads in `/docs`: a Postman collection with every
  signed operation (its pre-request script signs each request with the
  ADR-023 scheme and is replayed in the gate against the same
  `contracts/test-vectors/request-signatures.json` the Go, TypeScript and PHP
  suites pass), the sandbox environment and the signing vectors; a gate fails
  when they are stale.

- **Console: auto-resolved discrepancies** (console, roadmap 7.11, 6.24).
  The reconciliation discrepancy list marks the ones the service closed by
  itself (`details.auto_resolved`); what resolved each one is in its details.

- **Step-up by amount, enforced by the server** (identity, ledger-core,
  console, roadmap 7.14, ADR-030). New `POST /v1/auth/2fa/step-up {code}`
  on identity: from an active session, a fresh TOTP code (same lockout and
  single-use steps as the login factor; no recovery codes) returns a
  5-minute token carrying `step_up_at`, audited `2fa.step_up`. New
  `PUT /v1/ledgers/{id}/step-up-policy {"thresholds": {"USD": 1000000}}`
  sets, per asset, the gross amount at or above which a console user must
  hold that elevation to post (posted transactions, posting a draft,
  reversals, posting events and groups, ledger transfers, executing an
  adjustment); otherwise the write answers `403 step_up_required` and writes
  nothing. The check runs inside the write transaction, so calling the API
  with the console JWT does not skip it. `{}` (the default) is off; changing
  an active policy also needs the elevation and is audited
  `ledger.step_up_policy.update`. Signed requests with API credentials are
  never asked. The ledger view gains `step_up_thresholds`. The console asks
  for the code when a write is refused and retries it.

- **Reversing a transfer between ledgers as a pair, and intercompany
  verification** (ledger-core + reconciliation, roadmap 6.22,
  [ADR-015](docs/adr/ADR-015-transfers-between-ledgers.md) amendment, invariant
  I-16). `POST /v1/ledger-transfers/{id}/reverse` reverses both sides in one
  call and one database transaction, keeping each `reverses` link, in full or
  in part (`amount`, in the source side's asset; the target side is scaled by
  the same proportion, 6.12); the sides' reversals are keyed `<key>/source` and
  `<key>/target`, so a retry replays. **Behaviour change:** reversing one side
  of a transfer with `POST /v1/transactions/{id}/reverse` used to be accepted
  and left due-to / due-from apart for good; it is now refused with 422
  `transfer_unbalanced` (migration `0042`: the deferred check of ADR-015 also
  runs on reversals and counts the whole family of the transfer). Transfers
  already broken before the migration are not rewritten; reversing their
  remaining leg is allowed because it restores elimination. New periodic
  check: every `LEDGERCORE_INTERCOMPANY_CHECK_INTERVAL` (default `10m`)
  ledger-core publishes `ledger.intercompany.checked` per tenant with
  transfers (new event, healthy or not, listing the transfers whose due
  accounts do not eliminate per asset); tenants are found through
  `intercompany_tenants()`, a `SECURITY DEFINER` function owned by
  `ledgercore_maint`. Reconciliation consumes it (durable `recon-intercompany`),
  opens a `critical` `intercompany_break` discrepancy on the tenant's system
  source `ledger:intercompany` (one unresolved per transfer and asset, recon
  migration `0014`) and closes it as `auto_resolved` when a later check no
  longer lists it.

- **Console: reconciliation on the real service** (console, roadmap 7.11,
  slice 7). With a session, `/reconciliation` shows the per-source report
  and launches runs, triages discrepancies (status, severity, owner, note,
  filters, overdue), creates sources and, per source, imports a CSV
  statement, records custody balances and settlement batches, publishes
  match rules, lists callbacks and rotates the callback secret (shown once).
  Without a session the demo page stays. No backend change.

- **Console: posting rules and webhooks** (console, roadmap 7.11, slice 6).
  `/rules` lists the versions of every posting rule, publishes a new version
  and creates posting groups from a JSON body (their contract is deeply
  nested; the API validates), books an event from a form (amounts, accounts,
  advanced JSON), and looks up events and groups by id. `/webhooks` creates
  endpoints, pauses and resumes them, rotates the signing secret and lists
  deliveries with retry; a secret is shown once and never kept. No backend
  change.

- **Console: periods, adjustments, FX and transfers, audit log** (console,
  roadmap 7.11, slice 5). `/periods` creates periods and closes them (soft,
  hard) after a confirmation. `/adjustments` files adjustment requests and
  runs the maker-checker flow (approve showing the postings being approved,
  reject, cancel, execute). `/transfers` creates FX quotes and transfers
  between two ledgers. `/audit` lists the hash-chained audit log with filters
  and verifies the chain (6.35). No backend change.

- **Corrected discrepancies close themselves** (reconciliation, roadmap 6.24,
  invariant I-15). An exception whose cause was corrected resolves in the same
  transaction as the correction, flagged `details.auto_resolved = true` and
  linked in `details.resolved_by`, with a `discrepancy.update` audit row by the
  system, and stays idempotent: a later run that pairs a `missing_internal` /
  `missing_external` row, a later custody snapshot that agrees (`balance_mismatch`),
  and a backing check that no longer finds the break (`provider_backing_break`);
  `movement_transit_residual` and `movement_stale` keep closing on their
  movement events and now carry the same markers. New event
  `ledger.provider_backing.checked` (one per ledger per pass of the backing
  sweeper, with the breaks found, empty when healthy) and consumer
  `recon-backing-checked`. `amount_mismatch`, `duplicate` and
  `settlement_mismatch` are not auto-closed. No migration.

- **Console: write flows** (console, roadmap 7.11, slice 4). The console can
  now create ledgers and accounts, set a ledger's policies (loss rule, FX
  quotes, stale movements, metadata keys), read the coverage report and take
  snapshots, post or save as draft a manual double-entry transaction (balance
  checked per asset before sending, confirmation before money moves), post or
  discard drafts, and reserve, capture and release holds, including a
  provider's custody (`/holds`). The reversal success notice no longer
  disappears when the list reloads. No backend change.

- **Console: integration credentials** (console, roadmap 7.11 slice 3 and 7.9).
  The back office has an Integrations tab for platform operators: SMTP, SMS
  and IP-info keys per environment with their readiness, source (database or
  server environment) and who rotated them and when. A key is stored or
  replaced from a password field that is cleared after sending, and removed
  from the database after a confirmation; no secret value is ever shown, in
  the page or in any API answer. No backend change.

- **Converting posting rules** (ledger-core, roadmap 6.15,
  [ADR-028](docs/adr/ADR-028-converting-posting-rules.md)). A rule with
  `fx: {account_id | account}` books a posting group instead of one
  transaction: one member per asset, citing the event's `fx_quote_id` and the
  conversion account, judged against the quote like any group
  (`fx_rate_mismatch`, `fx_quote_expired`). The computed op `convert` prices an
  amount at the quote's rate with a declared rounding, so the customer rate and
  the spread live in the versioned rule (`1,000 MXN → 54.45 USD + 0.55 spread`
  is one event). Every member carries `posting_rule_id`; the event returns
  `posting_group_id` (its `transaction` is the first member). Migration `0039`
  adds `posting_rules.fx` and `posting_events.posting_group_id`. Rules without
  `fx` and events without `fx_quote_id` hash, fingerprint and evaluate as
  before.

- **Console: partial reversal, transaction and statement filters, provider
  positions** (console, roadmap 7.11, slice 2). The transaction drawer can
  reverse a posted transaction in full or in part (6.12) with a confirmation
  step, showing the effective reversal state and what is left to reverse. The
  transactions page filters by ledger, status, account (a parent covers its
  subtree) and a metadata pair, server side; the statement drawer takes a
  period and a metadata pair and shows the account path on parent-account
  statements (6.7). `/providers` also lists provider positions. No backend
  change.

- **Console: providers and movements screens** (console, roadmap 7.11, slice 1).
  `/providers` shows the provider exposure and the provider × holder matrix of
  a ledger (6.3) and freezes / unfreezes every account of a provider with a
  reason and case reference (6.26). `/movements` lists movements with status,
  type and reference filters, per-asset figures and transit residual, the
  margin summary of a period, opening a movement or a return, and closing one
  with an outcome (6.36). Both use the API through the session token; no
  backend change. The console gained a write path in `lib/live.ts` (`ApiError`
  with the contract's error code, idempotency keys).

- **Posting rules with computed amounts, repeated lines and signed lines**
  (ledger-core, roadmap 6.31 and 6.38,
  [ADR-027](docs/adr/ADR-027-computed-amounts-and-repeated-rule-lines.md)). A
  rule may declare `computed` amounts (`sum`, `sub`, or `mul` by a decimal
  `factor` with a declared `rounding`: `down`, `up`, `half_up`, `half_even`),
  lines that repeat over a list of the event (`each`, fed by the event's
  `lists`, e.g. one credit per seller with a 12 % commission each), and
  `signed` lines whose negative amount books the other side, optionally on a
  `negative_account_id` / `negative_account` (a spread that can be a gain or a
  loss). Strict like before: exactly the lists, item amounts and roles the
  rule uses; at most 1000 items and 1000 postings per event. Rules without the
  new fields hash and evaluate exactly as before, and events without `lists`
  keep their idempotency fingerprint (golden tests). Migration `0038` adds
  `posting_rules.computed`. `amounts` is no longer required on
  `POST /v1/posting-events` (an event can be only lists).

- **Chargebacks and refunds in settlement batches** (reconciliation, roadmap
  6.13, [ADR-011](docs/adr/ADR-011-custody-balances-and-settlement-batches.md)).
  `POST /v1/reconciliation/sources/{id}/settlement-batches` accepts
  `chargebacks` and `refunds` (default `0`): `net = gross − fees − chargebacks
  − refunds`. The batch also reports `reversed`, the credit legs on the
  clearing account of linked reversals (6.12/6.14) tagged with the batch; a
  batch settles only when it equals `chargebacks + refunds`, so a chargeback
  declared as a fee, or not reversed in the ledger, leaves the batch
  `mismatched`. `ledger.transaction.posted` now carries `reverses` (the
  original transaction) and the mirror stores it (recon migration `0013`,
  which also adds the columns and regenerates `net`); reversals mirrored
  before it carry no link and never count. Documented: the default matcher
  pairs `external_ref` with the payout posting's idempotency key (use
  `batch_ref` as the key, or a `group_by=metadata` rule).

- **Provider freeze moves traced portions to claims under `by_provider`**
  (ledger-core, roadmap 6.26 part 2, [ADR-020](docs/adr/ADR-020-one-wallet-provider-exposure.md)
  §4). On a `by_provider` ledger, `POST /v1/ledgers/{id}/providers/{provider}/freeze`
  also moves, in the same database transaction, each named holder's portion
  traced to the provider (the fold of 6.3) out of its wallet into a frozen
  `liabilities:holder:<h>:provider_claim:<P>` (created when missing): one
  posted transaction with reference `provider_claim:<P>`, booked with
  `frozen_override` and the freeze reason. The wallets stay active, so a
  holder keeps spending what it has at other providers but no longer the
  failed provider's money (the Carla/Dario case of `sim_provider_failure`).
  The freeze takes the ledger lock exclusively for that, so it waits for the
  writes in flight. Under `pro_rata_pool`, or with no rule, nothing is
  reclassified. The response also lists the claim accounts. The matrix keeps
  showing each claim as the holder's exposure to P. No migration.

- **Provider × holder matrix and per-holder backing under `by_provider`**
  (ledger-core, roadmap 6.3, [ADR-020](docs/adr/ADR-020-one-wallet-provider-exposure.md)
  §2). `GET /v1/ledgers/{id}/exposure-matrix` on a `by_provider` ledger is no
  longer `501 not_available_yet` (the code is gone): it folds the ledger's
  postings in commit order and keeps a portion per (holder, provider). Money in
  through P is P's, a holder's debit takes first from the provider the money
  leaves through and then pro rata, P2P and transit stages carry portions
  along (the provider of a stage comes from its movement, ADR-019, and each
  movement's transit keeps its own portions), a settlement or rebalance moves
  every holder's portion from P to Q in one step, and a conversion's bought
  currency stays `unplaced` until treasury books it into a custody. `as_of`
  works as before. `GET /v1/ledgers/{id}/provider-exposure` and the backing
  sweeper add the per-holder check on those ledgers: a new break kind
  `provider_shortfall` (holders' traced portions at P above P's customer
  assets), sent as `ledger.provider_backing.broken` and opened by
  reconciliation as a `provider_backing_break` exception, unchanged otherwise.
  A fee a provider kept out of customer money (roadmap E1) now shows at the
  provider that received less. No migration.

- **Staged movements, step 6: margin, summary and returns** (ledger-core,
  roadmap 6.36, [ADR-019](docs/adr/ADR-019-staged-movements.md) §5, §6).
  `GET /v1/movements/{id}` and `GET /v1/movements` return `figures` per asset
  (`transit`, `revenue`, `cost`, `margin`; revenue and cost add the
  movement's returns) and `parent_movement_id`. `POST /v1/movements` takes
  `parent_movement_id` to open a return of a completed movement, built on
  the partial linked reversal of 6.12. New `GET /v1/movements/summary` sums
  closed movements by type and asset over `[from, to)` on `closed_at`.
  Migration ledger-core `0037` (index on `parent_movement_id`). Acceptance:
  the replay of the 1,739 orders rerun with movements and **one** transit
  account (was 1,658) leaves 0 of 1,412 terminal movements with transit, and
  the summary's revenue matches the replay's to the cent; the claim is also
  pinned by a golden test, `TestReplayOneTransitAccount`.

- **Per-holder history and metadata queries** (ledger-core, roadmap 6.7).
  `GET /v1/statements` and `GET /v1/accounts/{id}/entries` accept a parent
  account and cover its whole subtree; statement entries now carry
  `account_id` and `account_path`. `GET /v1/transactions` takes `account_id`
  (the account or its subtree) and, together with statements and entries,
  `metadata_key` + `metadata_value`: an exact match on transaction metadata
  (on a statement it limits opening, entries and closing, i.e. the balance of
  one order or category inside a shared account). The pair goes through the
  write-side metadata rules, so PII is refused with `metadata_pii_detected`.
  Migration `0036` adds a GIN index on `transactions.metadata`.

- **Partial linked reversals** (ledger-core, roadmap 6.12).
  `POST /v1/transactions/{id}/reverse` takes `amount` to reverse part of a
  single-asset transaction (postings scaled pro rata, largest remainder) and
  `account_overrides` to move a leg onto another account of the same ledger;
  the reversal keeps `reverses`. The original stays `posted` until the
  reversals in force cover all of it. `ledger.transaction.reversed` gains
  `partial`, `asset` and `amount`. `GET /v1/transactions/{id}` returns
  `reversal: {effective_status, reversed_amount}`, which also shows an
  original whose reversal was reversed (a dispute won) as effectively
  `posted`. No migration.

- **Staged movements, step 5: stale open movements** (ledger-core and
  reconciliation, roadmap 6.36, [ADR-019](docs/adr/ADR-019-staged-movements.md)
  §8). `PUT /v1/ledgers/{id}/movement-policy` sets the ledger's
  `stale_movement_after` (a duration such as `"720h"`, or `null` = off, the
  default; audited as `ledger.movement_policy.update`) and the ledger view
  returns it. A sweeper in ledger-core (`LEDGERCORE_STALE_SWEEP_INTERVAL`,
  default `5m`) finds open movements older than it through the maint-owned
  `due_stale_movements()`, sets their new `stale_at` (on `GET /v1/movements`)
  and emits the new event `ledger.movement.stale` once per movement, with a
  `movement.stale` audit row. Reconciliation opens a `movement_stale`
  exception (new kind, `medium`, no run, source `ledger:movements`), one per
  movement; `ledger.movement.closed`, which now carries `stale_at`, resolves
  it, also when the close overtakes the stale event. Migrations ledger-core
  `0035`, reconciliation `0012`.

- **Integration credentials in the database, not in `.env`** (7.9, ADR-026,
  identity). New `integration_secrets` table (migration `0013`): provider,
  environment, key name, value sealed with the master key (same AES-256-GCM
  envelope as the TOTP and callback secrets, bound to its row), who rotated it
  and when. A resolver reads the database first and falls back to
  `LEDGERCORE_<PROVIDER>_<KEY>` for the environment the process serves
  (`LEDGERCORE_INTEGRATION_ENV`, default `live`), with a 30 s cache that a
  rotation invalidates. Contracts for `smtp`, `sms` and `ipinfo` say which keys
  each needs and whether it is ready. Platform operators get
  `GET /v1/backoffice/integrations` and `PUT`/`DELETE
  /v1/backoffice/integrations/{provider}/{environment}/{name}`; no response ever
  carries a value, and each change is an `integration_secret.*` audit entry (in
  the hash chain) with the operator as actor. Real SMTP/SMS transports are not
  part of this.

- **Audit trail hash chain and read endpoint** (6.35, I-2c). Every tenant's
  `audit_log`, in ledger-core, identity, webhooks and reconciliation, is now a
  hash chain like the journal's: `chain_seq`, `prev_hash` and `entry_hash`
  (SHA-256 of `ledgercore.audit.v1`, documented in `docs/audit-log.md`),
  assigned by a `BEFORE INSERT` trigger under a per-tenant lock. A deleted or
  edited row, even behind the append-only trigger, shows in the new operator
  command `audit-verify` (every service); `audit-heads` prints each tenant's
  head for publishing outside the database, and ledger-core's `anchor-heads`
  now includes it (`ledgercore.anchor.audit.v1`; `verify-chain` skips those
  lines, `audit-verify -anchor` checks them). `GET /v1/audit-log` (filters
  `from`, `to`, `action`, `resource_type`, `resource_id`; paged in chain order)
  and `GET /v1/audit-log/verify` (`ledger:read`) expose ledger-core's trail;
  `audit-log` rows gain the three chain fields. Migrations ledger-core `0034`,
  identity `0012`, webhooks `0006`, reconciliation `0010` chain existing rows in
  `(occurred_at, id)` order inside the migration. Audited actions of one tenant
  now serialize on a lock held to commit.

### Security (- **CORS limited to the allowed origins** (all services, audit 2026-10-22).
  The shared middleware (`httpx.CORS`, was `CORSDev`) answers only the origins
  in `LEDGERCORE_CORS_ORIGINS` and never allows credentialed requests; the
  sandbox stack defaults it to its own domain. Empty keeps mirroring any
  origin, for local development. Webhooks now answers browser preflights too.
- **The console can run away from the backend** (identity, gateway, console;
  phase 0 of moving the console to Vercel). With `LEDGERCORE_CONSOLE_TOKEN`
  shared by the console's server, identity and the gateway, the console reports
  the browser address in `X-Ledgercore-Client-Ip` (login lockout and a
  per-browser rate limit at the gateway), and the gateway publishes the
  console's identity routes (`/v1/api-credentials`, `/v1/onboarding`,
  `/v1/backoffice`) only to requests carrying it. Empty: nothing changes.
- The console no longer lists a database driver (`pg`) nor waits for Postgres
  in compose, and the local gate fails if one comes back.
7.10)

- **Authentication events are audited and anomalies raise alerts** (7.10 step 5,
  identity). Every refused signed request now leaves an audit row
  (`signature.rejected`, with its error code and address; under the credential's
  tenant when the key id names one, else under the nil tenant and never with the
  claimed key). New append-only `security_alerts` rows, tenant-scoped, are
  raised for a credential's first use (`credential_first_use`), a use from an
  address it never had (`credential_new_ip`) and 20 refusals from one address or
  one credential inside 5 minutes (`rejection_burst`); each is also a
  `security alert` log line. `GET /v1/security-alerts` (owners and admins) lists
  them. Accepted requests are not one row each: only the first request from a
  new address is. Migration `0011_security_monitoring.sql`.

- **Rate limits per address and per credential in the shared middleware** (7.10
  step 4). Every request counts against its client address (50/s, burst 100) and,
  once authenticated, against its principal (100/s, burst 200); an address that
  fails authentication more than 10 times gets `429 rate_limited` with
  `Retry-After` before its credential is even looked at (10 more per minute).
  A scope denial and an identity outage do not count as failures. Tunable with
  `LEDGERCORE_RATE_LIMIT_IP` / `LEDGERCORE_RATE_LIMIT_KEY` (`rate/burst` or
  `off`); each replica counts on its own. Dev mode (`AUTH_DISABLED`) is exempt. The address is the one
  the 7.7 resolver gives (`LEDGERCORE_TRUSTED_PROXIES`): behind a gateway without
  it every caller shares the gateway's address and one bucket.

- **Webhook endpoints are checked at creation and at connect time** (7.10 step 3).
  A subscription URL with credentials, `localhost`, an internal name or a
  private, loopback, link-local, CGNAT or reserved IP (also wrapped in IPv6:
  mapped, NAT64, 6to4, Teredo) is now `400 validation_failed`. The dispatcher
  already vetted the resolved IP at connect time (DNS rebinding); it now covers
  those wrapped and reserved ranges too and follows redirects only within the
  same host, never from https to http. A sandbox subscription to `localhost`
  used to be accepted but could never be delivered; it is now rejected.

### Changed — BREAKING

- **The console leaves this repository** (phase 2 of the console split). It
  lives in `ledgercore-console`, with its history, and deploys to Vercel;
  `apps/console`, the compose `console` service and the `web` profile are
  gone, with the web build and OpenAPI-copy gates of `make verify`. The
  sandbox overlay now requires `LEDGERCORE_CONSOLE_URL` (invitation links,
  passkey relying party, default CORS origin) and `LEDGERCORE_CONSOLE_TOKEN`;
  any non-API path on `LEDGERCORE_DOMAIN` redirects (302) to the console URL,
  path and query kept. Passkeys registered under the old console host stop
  matching the new relying party and must be added again; password + TOTP
  are unaffected. `update-demo.sh` drops the removed container
  (`--remove-orphans`) and checks `/readyz` from the gateway.
- **A hard close no longer strands adjustment requests** (ledger-core,
  roadmap 6.19). `PATCH /v1/periods/{id}` to `hard_closed` with requests
  `pending` or `approved` dated in the period answers 409
  `period_pending_adjustments`, unless the body carries `force: true` and a
  `reason`; the `period.transition` audit row then records `forced`, the
  reason and how many requests it stranded. Clients that hard-close
  periods with open requests must now resolve them or force the close.

- **Two-factor authentication (TOTP) is mandatory for every console user** (7.3,
  identity). A correct password now only opens a `password_verified` session;
  it becomes `active` after a TOTP code (Google Authenticator and compatible
  apps) or one of ten single-use recovery codes. A user without an authenticator
  can do only one thing after the password: set it up
  (`POST /v1/auth/2fa/enrollment`, **idempotent** - a pending enrolment keeps
  its secret, so a QR already scanned stays valid - then
  `POST /v1/auth/2fa/enrollment/confirm`, which returns the recovery codes once).
  Codes are RFC 6238 (SHA-1, 6 digits, 30 s, +-1 step) and a time step is never
  accepted twice. The secret is stored encrypted with `LEDGERCORE_MASTER_KEY`
  (the stable key that already seals the signing keys: it must not rotate per
  deploy). Wrong codes use the existing progressive lockout, and a correct
  password no longer clears the account counter (the second factor does), so
  knowing the password does not give unlimited code guesses. An owner (anyone)
  or admin (operators, viewers, auditors) resets another user's 2FA
  (`DELETE /v1/users/{id}/2fa`); nobody resets themselves. New audit actions:
  `2fa.enrollment_started`, `2fa.enrolled`, `2fa.verified`, `2fa.failed`,
  `2fa.recovery_used`, `2fa.recovery_regenerated`, `2fa.reset`. `User` gets
  `two_factor_enabled`; login answers `second_factor: verify | enroll`.
  Migration `0006` deletes every open session. **Breaking**: everyone enrols at
  their next login; API-key integrations are unaffected (`POST /v1/auth/token`).
  See [ADR-022](docs/adr/ADR-022-mandatory-totp-second-factor.md).

- **Integrations sign every request with an API credential (key + secret)**
  (roadmap 7.6, [ADR-023](docs/adr/ADR-023-signed-requests-with-api-credentials.md)).
  One value was enough to obtain a token and the token was enough to move money;
  now the secret never travels and each request carries
  `X-Api-Key`, `X-Timestamp`, `X-Nonce` and `X-Signature`
  (HMAC-SHA256 over method, host, path, **query**, key id, timestamp, nonce,
  `Idempotency-Key` and the body hash). ledger-core, reconciliation and webhooks
  accept a signed request through the shared `libs/go/ident` middleware, which asks
  identity to verify it (identity is the only process that ever opens the secret;
  nothing is cached, so revocation and expiry are immediate; if identity cannot be
  reached the request fails closed with `503`). A credential is sealed to one
  environment — a `sandbox` credential is refused by production
  (`LEDGERCORE_API_ENVIRONMENT`, `environment_mismatch`) —, has closed scopes,
  expires (180 days by default) and rotates with an overlap window. New stable
  errors: `signature_missing`, `signature_invalid`, `timestamp_skew`,
  `nonce_reused`, `credential_expired`, `credential_revoked`,
  `environment_mismatch`, `legacy_credential_retired`
  ([catalog](docs/errores-api.md)). All four OpenAPI documents describe the
  `signedRequest` scheme and the headers; the TypeScript and PHP SDKs sign
  automatically when configured with a key and a secret and share the normative
  vectors in `contracts/test-vectors/request-signatures.json`; the console's
  Developers page creates credentials (the secret is shown once) and rotates
  them. **Operators**: every service needs the same `LEDGERCORE_INTERNAL_TOKEN`
  (and `LEDGERCORE_MASTER_KEY` in identity) for signed requests to work, and a
  production deployment should set `LEDGERCORE_API_ENVIRONMENT=live`.
  **Transition of the old `lk_…` keys**: accepted until **2027-02-01** with a
  `Deprecation: true` / `Sunset` response header and a `deprecated api key used`
  warning in the log; from that date (or earlier with
  `LEDGERCORE_LEGACY_API_KEYS=deny`) they answer `401 legacy_credential_retired`.
  Migrate by creating a credential and giving the SDK `apiKey` + `apiSecret`.
  Unauthenticated requests are still `401 unauthorized` (the message now names
  both ways in). `examples/demo-data.sh` and `golden-scenarios.sh` still use the
  old key until their own migration.
- **Console: the two-factor screens** (7.3). After the password, `/login/2fa`
  asks identity what to show: first-time enrolment (QR drawn in the browser with
  `uqr`, pinned, no network call; the secret as text as an alternative; a
  confirmation code; then the ten recovery codes, shown once with a copy
  button) or the code prompt (TOTP, or a recovery code). The Users page shows who
  has 2FA, lets an owner/admin reset another user's, and lets each user
  regenerate their recovery codes. `GET /v1/auth/2fa` also returns the session's
  `csrf_token`, so a reloaded page can keep going.
- **The console signs in with email + password, not with an API key** (7.2).
  The login page used to take an API key and keep it in `sessionStorage` /
  `localStorage` ("remember on this device"); that is gone. People now sign in
  with an email and password and get a server-side session (`HttpOnly; Secure;
  SameSite=Lax` cookie, CSRF header on writes, 30-minute idle timeout, 12-hour
  cap) that mints the same 15-minute JWT the services already validate. API keys
  remain the credential for integrations (`POST /v1/auth/token` is unchanged)
  and the console never stores one. The browser talks to identity only through
  the console's same-origin proxy (`/api/identity/*`, which needs
  `LEDGERCORE_IDENTITY_URL` on the console server). New screens: accept an
  invitation (`/invite`), forgot / reset password, and a Users page (invite,
  change role, disable) for owners and admins. The public sandbox signup now
  shows "check your email" (the first `owner` sets their password from the
  invitation) plus the API key for integrations, instead of presenting the key
  as the way in. **Breaking** for anyone who entered the console with a key: an
  owner has to invite them (`POST /v1/tenants/{id}/owner-invitations` with the
  admin token for the first owner of a tenant created through the admin API).
  Demo mode is unchanged. There is no SMTP transport yet (roadmap 7.9): the
  invitation and reset links are written to identity's log. See
  [ADR-021](docs/adr/ADR-021-console-users-and-sessions.md).
- **Unknown query parameters are rejected** (all four services). Request bodies
  were already strict, query strings were not: a parameter the endpoint does
  not declare was ignored and the response looked valid. A simulation asked
  `GET /v1/trial-balance?...&from=...&as_of=...` and got a "October result"
  that included a September 28 salary; `GET /v1/accounts/{id}/entries?metadata.order_id=x`
  silently returned every entry. Now any undeclared parameter is
  `400 validation_failed` and the message names it
  (`unknown query parameter "from" (accepted: ...)`). One shared check,
  `httpx.StrictQuery`, with a map of accepted parameters per route next to each
  service's routes; a route not in the map accepts none. **Breaking** for
  clients that sent parameters the API never read. The console, both SDKs,
  `examples/` and `scripts/` only send declared ones.
- **`GET /v1/ledgers/{id}/coverage` no longer nets negative wallets** (ledger-core).
  `customer_liabilities` summed the net balance of every customer liability, so a
  wallet in the red (`allow_negative`) subtracted what the platform owes the other
  customers. In a chargeback simulation a wallet left at −500 made `/coverage`
  report a shortfall of 515 when the customers with a balance were short by 1,015.
  Now `customer_liabilities` adds only the accounts with a positive balance, and
  the negatives are reported apart as `customer_receivables` (their sum, as a
  positive number) and `negative_accounts` (how many); they never count as backing.
  `shortfall` is still `max(0, customer_liabilities - customer_assets)`; assets are
  signed as before. **Behavior change**: a ledger that read "covered" because of
  a negative wallet can now show a shortfall, and `customer_liabilities` is higher.
  Both fields are new in the response, OpenAPI and the TypeScript SDK types;
  `docs/metadata-y-cobertura.md` has the rule.

### Deprecated

- **`POST /v1/auth/token` and the `lk_…` API keys** are retired on
  **2027-02-01** (roadmap 7.6). Until then they work exactly as before, and the
  token exchange answers with `Deprecation: true` and
  `Sunset: Mon, 01 Feb 2027 00:00:00 GMT` and logs a `deprecated api key used`
  warning. From that date, or earlier with `LEDGERCORE_LEGACY_API_KEYS=deny`, the
  exchange answers `401 legacy_credential_retired`. Migrate to an API
  credential (key + secret) and sign each request.

### Changed

- **`rebuild-balances -apply` refuses on a broken journal chain** (ledger-core).
  A rebuild rewrites the drifted balance rows from the postings; after an edit
  made around the guards, that drift is the only trace the chain cannot give on
  its own, and the rebuild would erase it. With `-apply` the ledger's chain is
  now verified in the same transaction first: if it has breaks, nothing is
  written, the command prints a `refused` summary with the first break and exits
  `1`. `-force -reason "<why>"` applies anyway; the reason is required and the
  `balances.rebuild` audit row records `forced`, `reason` and `chain_breaks`. The
  dry run is unchanged and its summary now carries `chain_breaks` and
  `first_break`. A healthy chain applies as before.

### Added

- **Staged movements, step 4: a transit residual opens a reconciliation
  exception** (reconciliation, roadmap 6.36,
  [ADR-019](docs/adr/ADR-019-staged-movements.md) §4, I-14). New durable consumer
  `recon-movements` on `ledger.movement.>`: `ledger.movement.closed` with a
  non-empty `transit_residual` opens a `movement_transit_residual` discrepancy
  (new kind, `high` by default, no run) on the tenant's system source
  `ledger:movements`, and `ledger.movement.transit_cleared` resolves it. One
  exception per movement in any status, so redeliveries and a clear that
  overtakes its close neither duplicate nor strand it. Recon migration
  `0011_movement_transit_residual.sql`; OpenAPI (both copies) lists the kind.

- **Staged movements, step 3: close, transit residual and stage `correct`**
  (ledger-core, roadmap 6.36, [ADR-019](docs/adr/ADR-019-staged-movements.md)).
  `POST /v1/movements/{id}/close` with `outcome: completed | failed | cancelled`
  ends a movement (`completed` needs it captured, else `409
  movement_stage_invalid`); it is idempotent by outcome (another outcome is `409
  movement_closed`). A tagged write can close its movement in the same call with
  `movement.close`. The close releases the movement's active holds
  (`ledger.hold.released` with the new reason `movement_closed`), and is never
  refused for leftover transit: it records it as `transit_residual` on the
  movement (now in `GET /v1/movements` and `/{id}`, `null` when none) and emits
  the new event **`ledger.movement.closed`**. The only write a closed movement
  accepts is one at the new stage **`correct`**, with `movement.reason`
  (1-1024 chars, audited as `movement.correct`), while it holds a residual; the
  one that brings it back to zero clears it and emits
  **`ledger.movement.transit_cleared`**. New invariant **I-14**: a terminal
  movement without a residual has zero transit. Hold writes take neither `close`
  nor `correct`. Golden scenario: the remittance of the general flow (100 USD,
  fee 3, spread 1.20, cost 1.50) ends with transit 0 and margin 2.70. Migration
  `0033`. OpenAPI (both copies), event schemas, TypeScript and PHP SDKs
  (`movements.close`). Go API note: the store port gains `CloseMovement`.
  Not yet: reconciliation's `movement_transit_residual` exception (step 4).

- **Liquidity hold on a provider's custody at dispatch** (ledger-core, roadmap
  6.4, [ADR-020](docs/adr/ADR-020-one-wallet-provider-exposure.md) section 3).
  `POST /v1/ledgers/{id}/providers/{provider}/holds` creates a hold on
  `custody(P)`, the ledger's one leaf, customer-class, liquid `asset` account of
  that provider, so a payout reserves the provider's liquidity atomically: 422
  `insufficient_funds` when `P`'s available custody is short, 422
  `account_inactive` while `P` is frozen (6.26), 404 for an unknown provider and
  409 when it has several custody accounts (use `POST /v1/holds`). Same body as
  `POST /v1/holds` without `account_id` and `ledger_id`, same idempotency,
  expiry, events and `movement` tag. There is no per-holder split: choosing the
  provider stays in the tenant's router (ADR-020 narrowed 6.4 to this).

- **Provider backing check opens a reconciliation exception** (ledger-core +
  reconciliation, roadmap 6.3 step 2, [ADR-020](docs/adr/ADR-020-one-wallet-provider-exposure.md)).
  ledger-core checks every ledger that has provider accounts every
  `LEDGERCORE_BACKING_CHECK_INTERVAL` (default `5m`) and publishes
  `ledger.provider_backing.broken` (new event, one per break: `ledger_shortfall`
  or `negative_custody`) through the outbox. The ledgers are found across tenants
  through `provider_ledgers()`, a `SECURITY DEFINER` function owned by
  `ledgercore_maint` (migration `0032`, same model as `due_holds()`). Reconciliation
  consumes it (durable `recon-backing`) and opens a `critical`
  `provider_backing_break` discrepancy, with no run, on the tenant's system source
  `ledger:provider-backing`; the event repeats while the break lasts and only one
  unresolved exception exists per break (migration recon `0009`). Under
  `by_provider` the per-holder part of the check still waits for ADR-019 step 2.
- **Freezing a provider** (ledger-core, roadmap 6.26,
  [ADR-020](docs/adr/ADR-020-one-wallet-provider-exposure.md) section 4).
  `POST /v1/ledgers/{id}/providers/{provider}/freeze` freezes, in one database
  transaction, every `asset` and `liability` account of the ledger that
  identifies provider `P` (`metadata.provider` or the `provider` path segment,
  as `GET /v1/provider-positions` reads them): custody, receivable and payable.
  It reuses the holder freeze (same locks, `mode`, required `reason`, optional
  `case_ref`, one `account.freeze` audit row and one `ledger.account.updated`
  event per account that changed, now with `provider` and `ledger_id`);
  `POST …/unfreeze` is the inverse. Holders' wallets stay active, as do `P`'s
  expense accounts and every other provider; an unknown provider is 404. Under
  `pro_rata_pool` nothing else moves at freeze time and a loss is shared pro rata
  when it is recognized. Moving each holder's traced portion to a frozen
  `provider_claim:<P>` under `by_provider` waits for the movement walk and the
  `loss_allocation` setting (6.3). TypeScript `ledgers.freezeProvider` /
  `unfreezeProvider` and PHP `ledgers->freezeProvider()` / `unfreezeProvider()`.
- **Exposure per provider and the provider × holder matrix** (ledger-core,
  roadmap 6.3, [ADR-020](docs/adr/ADR-020-one-wallet-provider-exposure.md)).
  `GET /v1/ledgers/{id}/provider-exposure` reports, per provider and asset, the
  customer money held there (`custody`), `claims`, the platform's own money
  (`own`) and `payable`, plus `breaks`: `ledger_shortfall` (the `/coverage`
  shortfall) and `negative_custody` (a provider cannot hold negative money).
  `GET /v1/ledgers/{id}/exposure-matrix` spreads each holder's balance over the
  providers by custody (`pro_rata_pool`), computed on read, never stored. Both
  take `?as_of=` like `/coverage` and follow its rules: no negative wallet lowers
  a balance, claims never back. A holder is `metadata.holder` or the path segment
  after `holder`. `PUT /v1/ledgers/{id}/custody-policy` sets `loss_allocation`
  (`pro_rata_pool` or `by_provider`), audited as `ledger.custody_policy.update`
  and returned on every ledger as `loss_allocation`. **There is no default**: a
  ledger that never set it returns `null` and the matrix answers `409
  loss_allocation_not_configured` (new code); the provider level always works.
  `by_provider` can be configured but its matrix answers `501 not_available_yet`
  (new code) until ADR-019 step 2 gives it the movements to fold. Migration
  `0031`. The exception that reconciliation opens when a provider breaks its
  backing follows in a second change.
- **Back office of LedgerCore** (roadmap 7.5, identity + console,
  [ADR-025](docs/adr/ADR-025-back-office-platform-operators.md)). A new role,
  `platform_operator`, for LedgerCore staff: a user of a platform tenant
  (migration `0010`, fixed id) who signs in with email, password and the
  mandatory TOTP, holds no scope on any tenant's data and can never be assigned
  by a tenant; a CHECK on `users` keeps the role inside that tenant and only
  that role inside it. Operators are invited with the admin token
  (`POST /v1/platform/operators`). The desk: `GET /v1/backoffice/accounts`
  (the review queue, `status` filter), `GET /v1/backoffice/accounts/{id}` (signup
  data and audited history) and `POST /v1/backoffice/accounts/{id}/decision`
  (`approve | reject | suspend | reinstate`, **a reason every time**, each from
  its own status so concurrent decisions cannot both win). Every decision is
  audited with the operator as actor; suspending also suspends the tenant.
  Console: `/backoffice` (queue, detail, decision form) and, for accounts, the
  activation wizard `/onboarding`, the signup `/register` and
  `/register/verify`, with progress, the "under review" screen and a way home
  from each. **No maker-checker yet**: one operator decides alone.

- **IP allow-list per API credential** (identity + the shared auth middleware,
  roadmap 7.7). A credential carries `allowed_cidrs` (IPv4 and IPv6, up to 50, a
  bare address is a /32 or /128) and an `ip_mode`: `observe` lets a request from
  outside the list through and counts the address; `enforce` answers
  `403 ip_not_allowed`. An empty list still means any address. A `live`
  credential created with a list is born in `enforce`, any other in `observe`
  (`allowed_cidrs` and `ip_mode` are accepted by `POST /v1/api-credentials` and
  the admin create; rotation copies them). `PUT /v1/api-credentials/{id}/ip-allowlist`
  edits list and mode, `GET /v1/api-credentials/{id}/ip-events` lists the last
  50 addresses seen outside the list with a hit counter. The check is in
  identity's verification (after the HMAC, before the nonce is consumed), so it
  covers ledger-core, reconciliation and webhooks. The client address is the TCP
  peer; `X-Forwarded-For` is read only when the peer is in the new
  `LEDGERCORE_TRUSTED_PROXIES` (IPs/CIDRs), walking it from the right to the
  first untrusted hop, so a forged header never counts. Audited:
  `api_credential.ip_allowlist.update` and, per refusal,
  `api_credential.ip_rejected` with `ip_not_allowed`. Migration `0009`
  (`ip_mode`, `api_credential_ip_events`, RLS). The Developers page edits the
  list, switches the mode and shows the last addresses; both SDKs know the new
  code. The sandbox overlay trusts the compose network's private ranges as
  proxies.

- **Onboarding with verification before operating** (roadmap 7.4, identity,
  [ADR-024](docs/adr/ADR-024-onboarding-state-machine.md)). A company or a person
  signs up with `POST /v1/onboarding/accounts` (kind, legal name, tax id, country,
  region, city, address, postal code normalized per country, phone in E.164;
  validated on the server, no KYC) and the account walks a state machine —
  `registered → email_verified → mfa_enrolled → sandbox → under_review →
  approved | rejected`, plus `approved ⇄ suspended` — with every transition in the
  audit log (`account.register`, `account.status_changed`, `verification.*`). Email
  and phone are checked with one-time 6-digit codes (hash only, 10 minutes, 5
  attempts, one code per 60 s and 5 per hour, a new code revokes the old one);
  `LogSMS` sits behind a new `SMSSender` interface like `LogMailer` does for
  email, no real provider. **Decision D1:** with email, authenticator and phone
  verified the account gets **sandbox** credentials; **live** credentials, live
  signed requests and the live console token exist only once the account is
  `approved` — enforced when a credential or legacy key is created or rotated and
  on every signature verification, and fail-closed for a tenant with no record.
  New: `GET /v1/onboarding`, `POST /v1/onboarding/{email/verify,email/resend,
  phone/send,phone/verify,review}`; the session gains `account_status`. Migration
  `0008` backfills existing tenants (no TTL → `approved`, public sandbox →
  `sandbox`). Opt-in with `LEDGERCORE_ONBOARDING=true` (on in the dev compose
  stack). Until 7.9 and an SMS provider the codes are written to the service log.

- **Freezing a holder atomically, with modes, a reason and a case reference**
  (ledger-core, roadmap 6.17, [ADR-020](docs/adr/ADR-020-one-wallet-provider-exposure.md) section 4).
  `POST /v1/accounts/{id}/freeze` freezes the account **and every account under
  its path** in one database transaction (it works on a parent, which `PATCH`
  refuses with `account_not_postable`), under the ledger `FOR KEY SHARE` and the
  account rows `FOR UPDATE` in id order: no movement commits between the first
  leaf and the last, and none after the call returns. `POST
  /v1/accounts/{id}/unfreeze` is the inverse. `mode` is `all` (the default and
  what a freeze always was), `debits` (DEBIT postings refused, CREDIT ones
  accepted: on a wallet the money going out is blocked and a deposit still
  lands) or `credits`; `CheckActive` / `account_inactive` read the direction of
  each posting, and a hold follows the direction it reserves. `reason` (1-1024
  characters) is required and `case_ref` (up to 128) optional; both are stored on
  the frozen accounts (`Account` gains `freeze_mode`, `freeze_reason`,
  `freeze_case_ref`, present only while frozen), written to the audit log
  (`account.freeze` / `account.unfreeze`, one row per account that changed, with
  `root_account_id`) and sent in `ledger.account.updated` (new optional
  `freeze_mode`, `previous_freeze_mode`, `reason`, `case_ref`). Closed accounts
  are skipped and a retry changes nothing. `frozen_override` (6.18) keeps
  relaxing a freeze of any mode, and its audit row now lists only the frozen
  accounts it really relaxed. A bare `PATCH status: frozen` still works (mode
  `all`, no reason). TypeScript `accounts.freeze` / `accounts.unfreeze` and PHP
  `accounts->freeze()` / `unfreeze()`. Migration `0029`. See
  [invariants.md](docs/invariants.md) I-10b and [audit-log.md](docs/audit-log.md).
- **Liquidity of customer assets** (ledger-core, roadmap 6.27). An asset account
  can be `liquidity: claim` (`POST /v1/accounts`, `PATCH /v1/accounts/{id}`; the
  event `ledger.account.updated` gains `liquidity` and `previous_liquidity`). A
  claim is money that may take years to collect. `GET /v1/ledgers/{id}/coverage`
  no longer counts it as backing and reports it apart as `customer_claims`, per
  asset. Every account is `liquid` by default and before this change, so a ledger
  without claims reports the same numbers. Only assets may be claims (400
  otherwise). The `as_of` report uses the liquidity in force at that date, read
  from the same audit rows as `fund_class`. New coverage snapshots are
  `ledgercore.coverage.v2` (they carry `customer_claims`); stored `v1` snapshots
  keep their bytes and their hash and read back with no claims. Migration `0028`.
  See [metadata-y-cobertura.md](docs/metadata-y-cobertura.md).
- **Metadata on reversals** (ledger-core, roadmap 6.14). `POST
  /v1/transactions/{id}/reverse` accepts `metadata`, checked like a transaction's
  (scalars, no personal data, the ledger's `transaction_keys` allowlist). It is
  stored on the reversal, emitted in `ledger.transaction.reversed` (new optional
  `metadata` field), and part of the idempotency fingerprint through an
  `omitempty` field: a retry with other metadata under the same key is a 409, and
  reversals without `metadata` keep their fingerprint. A chargeback can now carry
  the `settlement_id` of the batch it was deducted in, so reconciliation finds it.
  The TypeScript and PHP SDKs expose the field on `transactions.reverse`.
- **Staged movements, step 2: writes tagged with a movement** (ledger-core,
  roadmap 6.36, [ADR-019](docs/adr/ADR-019-staged-movements.md)). A write can now
  say which operation and stage it belongs to with `movement: {id, stage}`
  (`authorize`, `capture`, `dispatch`, `complete` or `fail`) on `POST
  /v1/transactions`, `POST /v1/holds`, hold capture and release (the optional
  body of the release is new), `POST /v1/transactions/{id}/reverse`, `POST
  /v1/posting-events` and `POST /v1/posting-groups` (the group's movement tags
  every member). Responses carry `movement` (`null` when untagged). A tagged
  write locks the movement row first, so the stages of one movement serialize and
  two movements never wait on each other, and is judged against its status in the
  same database transaction: `authorize`, `capture` and `dispatch` move it forward
  (skipping is allowed, going back is `409 movement_stage_invalid`); `complete`
  and `fail` never move it; a terminal movement admits nothing (`409
  movement_closed`), except that the replay of a write accepted earlier still
  returns its stored response. A posting on a **transit account** now needs a
  transaction that names a movement (`422 movement_required`; a database rule, so
  reversals, ledger transfers and adjustments are covered), and at the end of each
  tagged write the movement's transit (derived from its postings on transit
  accounts) cannot be below zero in any asset (`422 movement_transit_overdrawn`).
  A posting event under a movement uses, without `rule_version`, the latest rule
  version that existed when the movement opened, so a rule published meanwhile
  does not change how it completes. A hold that belongs to a movement is settled
  (capture, release, or `hold_id` on a transaction) under that same movement. The
  journal hash chain gains **canonical form v6** for entries written under a
  movement (`movement=` and `movement_stage=` lines; every earlier entry keeps its
  bytes; [ledger-hash-chain.md](docs/ledger-hash-chain.md)). The movement and stage
  join the idempotency fingerprint of every write that carries them (absent
  otherwise, so stored fingerprints still match). Untagged writes behave and hash
  as before, **except** that a posting on an account created with `transit: true`
  is now refused without a movement. New error codes: `movement_stage_invalid`,
  `movement_closed`, `movement_required`, `movement_transit_overdrawn`. Not yet:
  the close, `stage: correct` and the invariant "terminal => transit = 0"
  (step 3). Migration `0030`. OpenAPI (both copies), the TypeScript and PHP SDKs,
  the error guides and the invariants (I-1e) cover it. Go API note:
  `ReverseTransaction`, `CaptureHold` and `ReleaseHold` of the store port take the
  movement as a new argument.
- **Staged movements, step 1: the movement object** (ledger-core, roadmap 6.36,
  [ADR-019](docs/adr/ADR-019-staged-movements.md)). A movement is one operation
  of the tenant (a remittance, a payroll run) in one ledger, from the moment it
  opens to the moment it ends, so that "is this operation finished, and did it
  leave money behind?" has a place to be asked. `POST /v1/movements` opens one in
  status `open` (`ledger_id`, `type`, `reference`, optional `fx_quote_id`,
  `metadata` under the ledger's `transaction_keys` allowlist); `idempotency_key`
  is required and covers all of those: the same key and request replays the
  movement (200 + `X-Idempotent-Replay: true`), another request is 409
  `idempotency_conflict`. `GET /v1/movements/{id}` reads it and
  `GET /v1/movements` lists, newest first, by `ledger_id`, `status`, `type`,
  `reference`, `opened_before` and `opened_after`; `status=open` means "not
  terminal" (it also returns `authorized`, `captured` and `dispatched`), so
  `status=open&opened_before=<30 days ago>` finds the operations nobody closed.
  Accounts take `transit: true` at creation, fixed afterwards (a database
  trigger refuses to change it): the transit of a movement will be derived from
  the postings on those accounts. **Nothing is tagged with a movement yet**: no
  write accepts `movement: {id, stage}`, nothing moves the status and there is
  no close; those are steps 2 and 3 of the ADR, and until then a movement and a
  transit account change nothing about how money is booked. Migration `0027`
  adds `movements` (RLS forced, never deleted except by the tenant purge,
  identity and content immutable, a terminal status final) and `accounts.transit`;
  the table already carries `parent_movement_id` and `transit_residual` for the
  later steps, not exposed by the API. OpenAPI (both copies), the TypeScript and
  PHP SDKs and `services/ledger-core/README.md` cover it.
- **API credentials: key + secret, and a signature on every request — identity
  side** (roadmap 7.6, [ADR-023](docs/adr/ADR-023-signed-requests-with-api-credentials.md)).
  An `api_key` (public, `ak_<env>_…`) and an `api_secret` (`as_<env>_…`, shown
  once; stored **encrypted** with `LEDGERCORE_MASTER_KEY`, because the server
  has to recompute the HMAC). Created by an owner or admin from a console
  session (`POST /v1/api-credentials`) or with the admin token
  (`POST /v1/tenants/{id}/api-credentials`); `scopes` is required (nothing is
  granted by default), the term is 180 days by default (365 at most), sealed to
  one environment, with `allowed_cidrs` reserved for the IP allow-list (7.7, not
  enforced yet). `POST /v1/api-credentials/{id}/rotate` issues a successor and
  keeps the old pair valid for an overlap window (24 h by default, 7 days at
  most); `DELETE` revokes immediately. Identity verifies the signature for the
  other services at `POST /internal/v1/signatures/verify` (guarded by
  `LEDGERCORE_INTERNAL_TOKEN`, not published by the gateway): HMAC-SHA256 over
  method, host, path, **query**, key id, timestamp, nonce, `Idempotency-Key` and
  the body hash, ±300 s window, one-use nonces kept 600 s (the primary key of
  `signature_nonces` is the replay guard, so it holds across replicas), revoked
  / expired / wrong-environment states revealed only to a valid signer. The
  scheme lives in `libs/go/reqsig`; the normative test vectors are in
  `contracts/test-vectors/request-signatures.json`.

- **`hold_id` on `POST /v1/posting-events`** (roadmap 6.1). An event can settle
  an active hold, as `hold_id` does on `POST /v1/transactions`: the rule's
  transaction captures and links the hold in the same database transaction, so
  "capture from the wallet" can go through a versioned rule. `hold_id` is part of
  the event's idempotency fingerprint (omitted when unset, so existing
  fingerprints do not change): the same key with another hold is
  `idempotency_conflict`, and a hold past `expires_at` is `hold_expired`. The
  TypeScript and PHP SDKs take `hold_id` on posting events.

- **Console users** (identity, roadmap 7.2). `users` per tenant (email unique
  across the platform, Argon2id hash — 19 MiB, t=2, p=1 — and status `invited` /
  `active` / `disabled`) with five roles mapped to the existing scopes: `owner`
  and `admin` (read+write everywhere), `operator` (read+write ledger and
  reconciliation, read webhooks), `viewer` (read ledger and reconciliation),
  `auditor` (read all three); `ledger:frozen_override` is never granted to a
  user and a tenant always keeps one active owner. Owners and admins invite by
  email (one-time token, SHA-256 stored, 7 days) and the invitee sets a password
  (12–128 characters, not a common one, not the email). Password reset by email
  (one-time, 1 hour, closes every session). Endpoints: `POST /v1/auth/login`,
  `/logout`, `GET /v1/auth/session`, `POST /v1/auth/session/token`,
  `/invitations/accept`, `/password/forgot`, `/password/reset`, `GET /v1/users`,
  `POST /v1/users/invitations`, `PATCH /v1/users/{id}`,
  `POST /v1/tenants/{id}/owner-invitations` (admin). Login opens a server-side
  session (`HttpOnly; Secure; SameSite=Lax` cookie, `X-CSRF-Token` on writes,
  30-minute idle timeout, 12-hour cap) that mints the same 15-minute JWT the
  services already validate (`sub` `user:<id>`, scopes from the role). Email goes
  through a `Mailer` interface whose only implementation logs the message until
  SMTP (7.9). These endpoints are meant for the console's server: a request with
  an `Origin` header is refused. The public sandbox signup now also creates the
  tenant's first `owner` (invited) in the same transaction. See
  [ADR-021](docs/adr/ADR-021-console-users-and-sessions.md).
- **Progressive login lockout**, enforced before the password is checked: 5 free
  failures per account and 20 per IP, then a wait that doubles from 30 s up to
  15 minutes (`429 rate_limited`, `Retry-After`; not even the right password gets
  in during the wait). Counters are keyed by a hash of the email / IP, so an
  unknown account answers exactly like a real one. Sessions carry a `state`
  (`password_verified` → `active`) as the hook for the second factor of 7.3.
  Every authentication event is audited (`user.invite`, `user.accept_invitation`,
  `user.role_change`, `user.disable`, `login.success`, `login.failed`, `logout`,
  `password.reset_requested`, `password.reset`), without secrets or emails.

- **Reproducible safeguarding report** (ledger-core, roadmap 6.33). A regulator asks
  for the month-end report and that it not change afterwards; neither was possible.
  `GET /v1/ledgers/{id}/coverage` now takes `as_of` (RFC 3339): the report is rebuilt
  from postings with `effective_at <= as_of`, like `trial-balance?as_of=`, **with the
  `fund_class` each account had at `as_of`**. The class history is read from
  `audit_log` (`account.update` stores before and after), so there is no new
  history table: the class at T is the `before` of the first change after T, or the
  current one. Reclassifying an account no longer rewrites past reports (a simulated
  report went from a shortfall of 0 to 430 after reclassifying a provider).
  `POST /v1/ledgers/{id}/coverage-snapshots` freezes the report at an `as_of` in an
  append-only table (`coverage_snapshots`, migration 0026; a trigger refuses UPDATE
  and DELETE) with a `snapshot_hash`, the SHA-256 of its canonical JSON
  (`ledgercore.coverage.v1`); `GET` lists and reads them. `anchor-heads` also
  publishes the id and hash of each ledger's latest snapshot
  (`ledgercore.anchor.coverage.v1` lines) and `verify-chain -anchor` checks it.
  Migration 0026 also adds an `audit_log` index by resource. OpenAPI (both copies),
  TypeScript and PHP SDKs and `docs/metadata-y-cobertura.md` updated. Note for
  anchor consumers: the anchor file can now hold lines with a second `format`;
  `verify-chain` handles both, other readers must skip unknown formats.


- **Design records for staged movements and provider custody** (docs only, no
  code yet). [ADR-019](docs/adr/ADR-019-staged-movements.md): a `movement`
  groups the holds and transactions of one operation through its stages, with a
  transit derived from tagged postings on shared transit accounts and the
  invariant "terminal ⇒ transit = 0" backed by a reconciliation exception; six
  small PRs to implement it. [ADR-020](docs/adr/ADR-020-one-wallet-provider-exposure.md):
  one wallet per holder, exposure per provider as a derived view, atomic
  holder and provider freezes, and loss allocation as a tenant setting with no
  default (that section is proposed, pending legal review per country).
- **Authorized movements on frozen accounts** (`frozen_override`). A `frozen`
  account rejected everything, but some facts must be recorded whatever the
  customer does: a payout the bank already paid, a chargeback the PSP already
  deducted (`POST /v1/transactions/{id}/reverse`), a seizure order. The only way
  was to unfreeze, record and freeze again, leaving a window in which the
  customer could move their money. `POST /v1/transactions` and `.../reverse`
  now take `frozen_override: {"reason": "..."}`: it needs the new
  `ledger:frozen_override` scope (403 without it; no default key has it, and
  identity now accepts it when creating an API key, which also documents
  `scopes` in the contract) and a reason of 1 to 1024 characters (400 without
  it). It relaxes `frozen` only, never `closed`, on the accounts the request
  touches: balance, overdraft, periods, metadata and the hash chain are
  unchanged. Each use that relaxed a frozen account writes a
  `transaction.frozen_override` audit row (actor, frozen accounts, reason) in
  the same database transaction. Posted transactions and reversals only:
  drafts, posting groups, posting events, ledger transfers and holds do not take
  it. Both OpenAPI copies, TS and PHP SDKs, `docs/invariants.md` (I-10b) and
  `docs/audit-log.md` updated.
- **A ledger can require an FX quote for every conversion** (ADR-018). The quote
  check of ADR-013 only ran in posting groups; a plain transaction in several
  assets, and a side of a transfer between ledgers, could convert at any rate (a
  simulation booked 0.01 MXN → 500 USD in a ledger transfer). New
  `PUT /v1/ledgers/{id}/fx-policy` (`{"require_fx_quote": true}`, off by
  default, audited as `ledger.fx_policy.update`, returned as `require_fx_quote`
  on the ledger). While it is on, a transaction in more than one asset is
  `422 fx_quote_required` (new code; convert with a posting group), and so is a
  transfer between ledgers in more than one asset when either ledger has it,
  unless it cites `fx`. `POST /v1/ledger-transfers` now takes
  `fx: {quote_id, account_id}` like a posting group: the conversion account's
  legs are judged by the same `CheckConversion` (`fx_rate_mismatch`,
  `fx_quote_expired`), and the quote is stored on the transfer. Reversals and
  replays are never refused by the policy. Migration `0025`. Both SDKs:
  `ledgers.setFxPolicy` / `setFxPolicy`, `fx` on transfers, the new error code.
- **Recipe for a payout in flight** (`docs/payouts-en-vuelo.md`, golden scenario
  `Q`). A withdrawal already sent to a bank is not booked with a hold: once the
  hold expires the funds are free, the customer can spend them and the bank's
  confirmation can no longer be recorded. Send = wallet → `liabilities:payouts_in_flight:<provider>`
  (fee to revenue); confirm = in flight → provider custody; bank rejects =
  reverse the send. It does not expire, cannot be double-spent, keeps `/coverage`
  correct and the confirmation posts with the wallet frozen. The `hold_id` and
  `POST /v1/holds` descriptions in OpenAPI now say holds are for short
  authorizations, and golden scenario `D` points to the recipe. No code change.
- **Recipe for a provider notice booked to the ledger** (`docs/aviso-proveedor-a-ledger.md`).
  The callback inbox only creates statement rows for reconciliation; the client's
  integration credits the holder. The idempotency key of that credit is the bank's
  reference (`external_ref`), not the notice's `event_id`: a provider resend with a
  new id is a second statement row, flagged `duplicate` by the next run, and keyed by
  the event id the customer was credited twice in the simulation. The recipe covers
  the flow, what to do with a `duplicate`, and why `payout.status` (ignored) confirms
  nothing. The reconciliation callback description in OpenAPI links it. No code change.
- **Retries after a rejection are documented** (`docs/api-design.md`, Idempotency).
  The idempotency record is written only with a successful posting, so a request
  rejected with `422 insufficient_funds` stores nothing: the same key sent hours
  later is evaluated again and executes if money has arrived in the meantime. The
  section recommends one key per business operation and no blind retry after a
  `422`. No code change.
- **`GET /v1/trial-balance?from=`: results of a period.** With `from` and
  `as_of`, each row sums only the movements with `effective_at` in
  `[from, as_of]` (a statement of results for the period). `from` without
  `as_of` ends now; `from` after `as_of` is `400`. Without `from` nothing
  changes. The response carries `from` when it was sent. Both SDKs take it
  (`from` / `$from`).

### Fixed

- **The sandbox sign-up page has the site header** (console). It had no way
  back to the home page: only links to log in, the dashboard and the
  quickstart. It now uses the shared `PublicHeader`, like the login page, with
  Home, Docs, Quickstart and Log in, and without its own "Try the sandbox"
  link. The duplicate language toggle is gone.
- **A UUID in metadata no longer reads as a card number.** The PII detector
  joined the digit groups of a UUID across its dashes, and some of those runs
  pass Luhn (`…ef47-4898-8818-8331…` read as `47489888188331`). Transactions,
  posting events and holds that carried their own order id were rejected with
  `metadata_pii_detected`. Replaying a real production dump hit this on 3 of
  1,739 orders. UUIDs are now blanked before every PII check, so a card
  number next to one is still caught.

### Security

- **Go toolchain 1.27.3** in `go.work` and every module (`toolchain go1.27.3`),
  for GO-2026-6809 (crypto/x509 now distrusts compromised intermediate
  certificates). `govulncheck` reached it through `uuid.NewV7`, so `make verify`
  was red on `main`. Rebuild the images so they pick up the patched
  `golang:1.27-alpine`.

### Operations

- **Gate rejects clashing migration versions**: `scripts/ci-local.sh` fails when the
  pushed ref and `origin/main` together hold two migrations with the same version in
  one service (#112 and #113 both added reconciliation `0010`; fixed in #114).
- **Daily journal anchor on the hosted demo**: `infra/host/ledgercore-anchor`
  (cron 03:45 UTC) runs `anchor-heads` for the tenants in
  `/etc/ledgercore-anchor.env`, keeps each file in
  `/var/backups/ledgercore/anchors/` and copies it to the backup bucket with the
  write-only key. Runbook in `docs/ledger-hash-chain.md`.

## [0.3.0] — 2026-10-20

### Added

- **Public provider callbacks signed with per-source secrets**
  (reconciliation,
  [ADR-017](docs/adr/ADR-017-public-signed-provider-callbacks.md)). Closes
  the open consequence of ADR-012. `POST
  /v1/reconciliation/sources/{id}/callback-secret` (`reconciliation:write`)
  creates (201) or rotates (200) a source's `lccb_` signing secret and shows
  it once; after a rotation the old one verifies for 24 h. `POST
  /v1/reconciliation/public/{tenant_id}/sources/{source_id}/callbacks` takes
  no JWT: `LedgerCore-Timestamp` (±300 s) and `LedgerCore-Signature:
  v1=<hex HMAC-SHA256(secret, ts + "." + body)>` authenticate it, then the
  body goes through the same inbox as the JWT route. Migration recon `0008`:
  `callback_secrets` (RLS by tenant, purged with the tenant). Audit actions
  `callback_secret.create` / `callback_secret.rotate`. Golden scenario P.

- **Hold expiry** (ledger-core,
  [ADR-016](docs/adr/ADR-016-hold-expiry.md)). A sweeper (every
  `LEDGERCORE_HOLD_SWEEP_INTERVAL`, default `1m`) moves each active hold past
  `expires_at` to `expired` in its tenant's transaction: it frees the
  reservation (`held`), emits the new event `ledger.hold.expired` (JSON schema,
  webhooks) and writes a `hold.expire` audit row as `system`. Capture,
  release, or `hold_id` on `POST /v1/transactions` past `expires_at` fails with
  the new error `hold_expired` (409); a standalone capture or release also
  expires the hold. Migration `0023`: `due_holds()` (SECURITY DEFINER,
  maint-owned, ids only), a maint-only read policy on `holds` and a partial
  index. Golden scenario N.

- **Transfers between ledgers** (ledger-core,
  [ADR-015](docs/adr/ADR-015-transfers-between-ledgers.md)).
  `POST`/`GET /v1/ledger-transfers` write one posted transaction in each of
  two ledgers of the tenant, in one database transaction, with keys
  `<key>/source` and `<key>/target` and the same `transfer_id`. Each side
  names its due-to / due-from account; per asset the two must eliminate,
  otherwise the request fails with the new `transfer_unbalanced` (422). No
  transaction crosses ledgers: I-1a is unchanged. Migration `0022`:
  `ledger_transfers` (immutable, RLS by tenant), `transactions.transfer_id`
  (immutable, hash canonical form v5) and deferred checks at COMMIT (exactly
  one side per ledger, due accounts eliminate). Golden scenario M.

- **Versioned posting rules** (ledger-core,
  [ADR-014](docs/adr/ADR-014-versioned-posting-rules.md)).
  `POST`/`GET /v1/posting-rules` publish and read immutable rules per ledger
  and `event_type`: each publish is version n+1, with a `rule_hash`. A rule is
  a list of lines (fixed `account_id` or an `account` role, `direction`, the
  name of an event `amount`, optional `asset`). `POST`/`GET /v1/posting-events`
  book a canonical event (`event_type`, `amounts`, `accounts`, `asset`,
  optional `rule_version`, idempotency key) as one posted transaction through
  the normal path. Zero amounts skip their lines, and unknown or missing
  names are `validation_failed`. Transactions expose `posting_rule_id`.
  Migration `0021`: `posting_rules`, `posting_events` (immutable, RLS by
  tenant), `transactions.posting_rule_id` (immutable, hash canonical form v4).
  Raw postings are unchanged. Golden scenario L.

- **Posting groups and immutable FX quotes** (ledger-core,
  [ADR-013](docs/adr/ADR-013-posting-groups-and-fx-quotes.md)).
  `POST`/`GET /v1/fx-quotes` store an immutable rate (`base_asset`,
  `quote_asset`, decimal-string `rate` with up to 18 fractional digits,
  `source`, `quoted_at`, `expires_at`). `POST`/`GET /v1/posting-groups` write
  2–100 posted single-asset transactions in one database transaction, each
  through the normal posting path, with one `idempotency_key` (members get
  `<key>/1`, `<key>/2`, …). With `fx: {quote_id, account_id}` the conversion
  account must take one asset in and pay the other out, and the quote-asset
  amount must be the base amount × rate rounded down or up to a whole minor
  unit: new errors `fx_rate_mismatch` and `fx_quote_expired` (422). A member
  mixing assets is `validation_failed`. Transactions expose `posting_group_id`.
  Migration `0020`: `fx_quotes`, `posting_groups` (both immutable by trigger,
  RLS by tenant), `transactions.posting_group_id` (immutable, covered by the
  hash chain as canonical form v3) and a trigger that refuses a second asset in
  a group member. Golden scenario K.

- **Reconciliation exceptions: owner, severity, SLA and age** (reconciliation).
  A discrepancy now carries `severity` (`low|medium|high|critical`, default by
  kind: `amount_mismatch`/`duplicate` high, the rest medium), `owner` (a handle
  matching `^[A-Za-z0-9._:-]{1,128}$`, never an email or name), `due_at` (created
  + SLA: critical 4h, high 24h, medium 72h, low 7d), `resolved_at` and, computed
  at read time, `age_seconds` and `sla_breached`. `GET /v1/reconciliation/discrepancies`
  filters by `severity`, `owner` and `overdue=true`; the report adds
  `overdue_discrepancies` per source and in the totals; `recon.discrepancy.detected`
  events add optional `severity` and `due_at`. Migration recon `0004` backfills
  existing rows (severity by kind, `due_at` from the SLA table, `resolved_at`
  from the last audited resolve or `created_at`) and adds DB checks. API change:
  `PATCH …/discrepancies/{id}` is now a partial update and no longer requires
  `status` (at least one of `status`, `severity`, `owner`, `resolution_note`);
  backward compatible with existing callers.

- **Reconciliation: versioned match rules with 1:N and N:1 matching**
  (reconciliation, [ADR-010](docs/adr/ADR-010-versioned-match-rules.md)).
  `POST` and `GET /v1/reconciliation/sources/{id}/match-rules` create (version
  n+1, rules are immutable) and list a source's rules. A rule has four knobs:
  `cardinality` (`one_to_one|one_to_many|many_to_one`), `group_by`
  (`reference|metadata` plus `metadata_key`), `account_id` and `amount_tolerance`
  (minor units, string). `account_id` is required for `one_to_many` and
  `many_to_one`, because a sum over both legs of a transaction is meaningless.
  `POST /v1/reconciliation/runs` takes an optional `rule_version` (0 or omitted =
  latest, or the built-in v1 rule when the source has none; 400 if it does not
  exist; 409 if a concurrent run paired the same row or entry); runs report
  `rule_version` and discrepancies carry it in `details` (plus
  `group_external_ids` for a failed group). New `recon.matches` table, and the
  mirror now stores transaction metadata for `group_by=metadata` (only for
  postings mirrored after the migration). Migration recon `0005` backfills the
  existing 1:1 pairs as matches with no run; if two statement rows had been
  paired with one entry by different runs, the entry keeps the first pairing.

- **Reconciliation: custody balances and settlement batches** (reconciliation,
  [ADR-011](docs/adr/ADR-011-custody-balances-and-settlement-batches.md)).
  `POST` and `GET /v1/reconciliation/sources/{id}/custody-balances` store the
  balance a custodian reports for a ledger account at a cut-off next to the
  mirror's balance (Σ debits − Σ credits of mirrored postings up to `as_of`);
  snapshots are append-only and a difference opens a `critical`
  `balance_mismatch` discrepancy. `POST` and `GET
  /v1/reconciliation/sources/{id}/settlement-batches` declare a PSP settlement
  (`batch_ref`, clearing `account_id`, `metadata_key`, `gross`, `fees`; `net` is
  derived, 409 on a repeated `batch_ref`) and list them with a `status` filter.
  A batch is evaluated on creation and on every run of its source: `open` until
  the payout row (`external_ref = batch_ref`) appears, then `settled` (payout =
  net and captured debits = gross) or `mismatched` with a `high`
  `settlement_mismatch` discrepancy; both are final, refunds are not netted. The
  mirror balance is only as complete as the mirror. The new kinds are not
  published as `recon.discrepancy.detected` yet. Migration recon `0006` adds
  `custody_balances` and `settlement_batches`, adds `discrepancies.source_id`
  (backfilled from each row's run) and makes `discrepancies.run_id` nullable.

- **Reconciliation: provider callback inbox with deduplication**
  (reconciliation, [ADR-012](docs/adr/ADR-012-provider-callback-inbox.md)).
  `POST /v1/reconciliation/sources/{id}/callbacks` stores a provider event
  `{event_id, event_type, occurred_at, data}` once per `(source, event_id)`:
  `201` for a new event, `200` for a redelivery with the same canonical payload
  (key order, whitespace and time zone do not matter; the stored callback comes
  back with `duplicates` incremented and nothing is reprocessed) and `409` when
  the same `event_id` arrives with a different payload. A `transaction` event
  (`external_ref`, `amount` in minor units, `asset`, optional `direction`) becomes
  a statement row that the next run matches like a CSV row; any other type is
  stored as `ignored`. `GET` on the same path lists a source's callbacks
  (paginated, `status` filter `processed|ignored`). The tenant's integration
  verifies the provider's signature and relays the event; reconciliation holds
  no provider secrets. The trigger `provider_callbacks_guard` lets only the
  duplicate counter change. Migration recon `0007` adds `provider_callbacks`.

### Changed

- **A reversal also emits `ledger.transaction.posted`** for its compensating
  transaction (ledger-core), before `ledger.transaction.reversed`, so posting
  mirrors such as reconciliation see the compensating legs (ADR-009 follow-up
  #2). Webhook subscribers of `.posted` receive one more event per reversal.
- **Discrepancies carry `source_id`; `run_id` can be null** (reconciliation API).
  Additive except that `run_id` is now `uuid | null`: it is null for custody and
  settlement exceptions raised outside a run.
- **`lucide-react` 0.544 → 1.59** (console). v1 dropped brand icons, so the GitHub
  mark on the SDKs page is now a small inline SVG.

### Security

- **Callback signing secrets are encrypted at rest and the public route is
  not an oracle** (reconciliation, ADR-017). Secrets are sealed with
  AES-256-GCM under `LEDGERCORE_MASTER_KEY` (AAD `tenant_id:source_id`); a
  CHECK refuses any non-`enc:v1:` value, the audit log never carries one, and
  reconciliation now refuses to start in `sandbox-public` without a master key
  (the sandbox compose overlay requires it). Every authentication failure on
  the public route, including malformed ids and unknown tenants, is the same
  401.

- **`golang.org/x/net` v0.59.0 → v0.60.0** in every Go module. govulncheck
  reports GO-2026-6603, -6610, -6611, -6612 and -6617 (HTTP/2) as reachable
  from the services; `make verify` failed on all five modules until the bump.

### Operations

- **Daily golden scenarios against the hosted demo**: `infra/host/ledgercore-golden`
  (cron 05:40 UTC) runs `examples/golden-scenarios.sh` with `SIGNUP=1` against the
  public URL and logs one line per run to `/var/log/ledgercore-golden.log`, with
  the full output when a scenario fails. Install steps in `docs/host-hardening.md`.
- **`make verify` runs the Go gates in a container on Windows**
  (`scripts/ci-local.sh`): Smart App Control blocked freshly built test
  binaries at random and turned the gate red for no code reason. On
  Git Bash/MSYS the build/vet/test/govulncheck and Postgres integration gates
  now run in `golang:1.27-alpine` (sharing the throwaway Postgres' network);
  `LEDGERCORE_CI_GO=host` keeps the local toolchain.

### Fixed

- **An adjustment is never a draft** (ledger-core, ADR-009 follow-up #4).
  `POST /v1/transactions` with `adjusts_period_id` and `status: draft` is now
  400 `validation_failed` (it was 422 `approval_required`): not even an
  approved request writes a draft. Executing a request always writes a posted
  entry. Migration `0024` adds the `transactions_adjustment_not_draft` CHECK
  (`NOT VALID`, so rows from before `0018` are not re-checked), which also
  stops a writer that marks a request executed by hand. Golden scenario O.

- **Settling a hold with `hold_id` is audited** (ledger-core). A payment
  that captures a hold through `hold_id` on `POST /v1/transactions` now writes
  the same `hold.capture` audit row as `POST /v1/holds/{id}/capture`, in the
  same database transaction (actor, request id, before/after). An idempotent
  replay adds no row. Found while writing ADR-009.

- **OpenTelemetry spans are named `METHOD /route` again** (all services): spans
  arrived as bare `GET`/`POST` because `httpx.RequestID` clones the request
  before the mux sets `r.Pattern`. `obs.Route` now wraps each service's
  innermost mux and `obs.HTTP` renames the span and sets `http.route`.

- **A mirror entry could be paired again by a later run** (reconciliation): two
  statement rows could end up matched to one ledger posting. Entries that belong
  to a match are no longer candidates, and pairing is enforced in the database
  (see invariant I-11b).

- **Sandbox signups with the same company name no longer collide** (identity).
  The slug suffix came from the first 6 hex digits of the tenant's UUIDv7,
  which are its millisecond timestamp and repeat for about 4.6 hours, so a
  second signup with the same name in that window got 409 `conflict` ("a tenant
  with that slug already exists"). It now comes from the UUID's random tail.

- **`scripts/update-demo.sh` smoke right after the gateway restart**: it now waits
  up to 60 s for the public routes (`/.well-known/jwks.json`) and reports a
  network error as `FAIL … HTTP 000` instead of exiting silently under `set -e`.

## [0.2.0] — 2026-10-19

### Security

- **Maker-checker for adjustments** (ledger-core). Every adjustment (a
  transaction with `adjusts_period_id`, which every entry dated in a
  `soft_closed` period is) is now written only by executing an adjustment
  request: `POST /v1/adjustment-requests` stores the complete proposed
  transaction and its `request_hash` (SHA-256 of a canonical form computed by
  the database; the content never changes after), two identities other than
  the maker approve that exact hash (`POST …/{id}/approve`), and one execution
  (`POST …/{id}/execute`) posts it through the normal path (periods, metadata
  allowlist, journal hash chain) and links request and transaction; a repeated
  or concurrent execution returns the same transaction. Requests can be
  rejected or cancelled, status only moves forward, and every step is audited
  in the same transaction. The database enforces it too (migration `0018`:
  immutable content, distinct approvers, approver ≠ maker, approvals bound to
  the hash, forward-only status, no adjustment row without an executed
  request) and the tenant purge clears the new tables. New error codes
  `approval_required` (422), `self_approval` (403) and `request_hash_mismatch`
  (409). Docs in `docs/maker-checker.md` (I-10e). **Breaking:** an adjustment
  sent to `POST /v1/transactions` is now 422 `approval_required`.
- **Metadata rules and a per-ledger allowlist** (ledger-core). Metadata of
  ledgers, accounts, transactions and holds must be a flat object of scalars
  (numbers and booleans are stored as their JSON text), within 50 keys, 64-byte
  keys and 500-byte values, and free of obvious PII in keys and values: emails,
  card numbers (Luhn), phone numbers (`+` and 8-15 digits) and IBANs (mod 97).
  `PUT /v1/ledgers/{id}/metadata-policy` sets which keys a ledger accepts on
  transactions/holds and on accounts; ledgers without one (every existing
  ledger) accept any key. Rejections are 422 with the stable codes
  `metadata_not_scalar`, `metadata_too_large`, `metadata_pii_detected` and
  `metadata_key_not_allowed`, and never echo the rejected value. Policy changes
  are audited (`ledger.metadata_policy.update`) in the same transaction. Docs in
  `docs/metadata-y-cobertura.md`. **Breaking** for clients that sent `null` or
  nested metadata values: a nested value was a 400 and `null` was stored as
  `""`; both are now 422 `metadata_not_scalar`.
- **Audit log of privileged actions.** Every service keeps an append-only
  `audit_log` in its schema (actor, tenant, action, resource, minimal
  before/after without secrets or PII, request id, time), written in the same
  transaction as the action. Covered: identity's admin API (tenant create, API
  key create/revoke) and sandbox sweeper; ledger-core's account PATCH, hold
  create/capture/release, `rebuild-balances -apply` and tenant purge; webhooks'
  subscription create/update/secret rotation and purge; reconciliation's
  discrepancy triage and purge. A trigger rejects UPDATE, DELETE and TRUNCATE for
  every role, superuser included. Read it with the new `audit-log -tenant …
  [-from …] [-to …]` subcommand of each service binary. Shared code in
  `libs/go/audit`; migrations ledger-core `0015`, identity `0004`,
  reconciliation `0003`, webhooks `0005`. Census in `docs/audit-log.md`.
- **Read-only Postgres role `ledgercore_reader`** for reports, BI and support:
  column-level `SELECT` on the four schemas except secret columns (API key
  hashes, signing keys, webhook secrets), no writes, `NOBYPASSRLS` (tenant RLS
  still applies). Created `NOLOGIN` by `infra/postgres/init/02-reader-role.sql`;
  its grants are refreshed by the `migrate` one-shot
  (`infra/postgres/migrate/reader-grants.sql`). Runbook to enable it on an
  existing server in `docs/postgres-reader-role.md`.
- The `SECURITY DEFINER` maintenance functions are no longer executable by
  `PUBLIC`; only their schema's runtime role (explicit grant) can call them.

### Operations

- **Daily encrypted Postgres backups for the hosted demo**: `pg_dumpall` → `gzip` →
  `age`, 7 days on the server and 30 days in a write-only Backblaze B2 bucket.
  Scripts in `infra/backup/`, runbook and restore drill in `docs/backups.md`.
- **One-line update of the hosted demo**: `scripts/update-demo.sh` pulls `main`,
  rebuilds and restarts the sandbox stack and the gateway, checks `/readyz` of the
  four services and posts one balanced transaction in a throwaway sandbox tenant.
  Runbook in `docs/update-demo.md`. The smoke signup uses a per-run email
  (`smoke+<timestamp>@example.com`): a fixed one hit 409 `conflict` from the
  second run on, since each email gets one sandbox signup.
- **Live metrics on the hosted demo (Grafana)**: with `LEDGERCORE_OBS=1` and
  `LEDGERCORE_OTEL_ENDPOINT=http://otel-lgtm:4318` in `infra/compose/.env`,
  `scripts/update-demo.sh` starts the `obs` profile (`grafana/otel-lgtm:0.36.0`,
  1 GB cap, `restart: unless-stopped`) and the Go services export telemetry to it.
  Grafana is bound to `127.0.0.1:3100` (SSH tunnel only); no OTLP port is published.
  Off by default. See `docs/update-demo.md`.

### Added

- **OpenTelemetry traces and HTTP metrics** (`libs/go/obs`). When
  `OTEL_EXPORTER_OTLP_ENDPOINT` is set, `obs.Setup` installs OTLP/HTTP trace and
  metric providers (service name per service, standard `OTEL_*` variables, W3C
  tracecontext+baggage) and returns a shutdown that flushes both; unset, it stays
  a pure no-op. `obs.HTTP` wraps the root handler of ledger-core, identity,
  reconciliation and webhooks with spans named `METHOD route` (low cardinality)
  and the `http.server.*` metrics; `/healthz` and `/readyz` are not traced.
- **TypeScript and PHP SDKs in sync with the OpenAPI contract**: `holds`
  (create/get/capture/release), accounting `periods` (create/list/transition),
  maker-checker `adjustmentRequests` (create/list/get/approve/reject/cancel/
  execute), `accounts.entries`/`entriesAll` (`GET /v1/accounts/{id}/entries`),
  `hold_id` and `adjusts_period_id` on transaction creation, and the matching
  types. Holds and adjustment requests auto-generate the `idempotency_key`
  like `transactions.create`.
- **"Why LedgerCore" README section**: an honest comparison table against
  Formance Ledger, TigerBeetle and Modern Treasury Ledgers, including what
  LedgerCore does not do.
- **Golden scenarios in token mode** (`examples/golden-scenarios.sh`). With
  `API_KEY` (or `SIGNUP=1` for a throwaway sandbox tenant) the script exchanges
  the key for a token and runs against a real deployment; the concurrency
  scenario is skipped there (it would trip the gateway rate limit).
- **Benchmark** (`services/ledger-core/cmd/bench`, results in
  `docs/benchmark.md`). Stdlib Go load generator over the public API: posts
  balanced transactions with N concurrent workers and reports tx/s and
  p50/p95/p99 per scenario — independent accounts in one ledger, a hot shared
  fee account, and one ledger per worker. First published run (laptop, stock
  compose): ~390 tx/s per ledger, bounded by the per-ledger journal-chain lock;
  ~1,170 tx/s across ledgers; zero errors.

- **Demo data** (`examples/demo-data.sh`). Loads a realistic wallet scenario
  through the public API so the console is not empty: a `demo-wallets` ledger,
  three customer wallets, a bank and a fee revenue account, three deposits and
  two withdrawals each with a fee, one reversed deposit, one card hold captured
  by its purchase and one discarded draft. Idempotent (ledger and accounts are
  looked up by name, every write uses a fixed idempotency key); runs against
  local compose with `X-Tenant-Id` or against any deployment with `API_KEY`.

- **Accounting periods per ledger.** `POST /v1/periods`, `GET
  /v1/periods?ledger_id=…` and `PATCH /v1/periods/{id}`: contiguous periods
  `[starts_at, ends_at)` (no overlaps, no gaps) whose status only moves forward,
  `open` → `soft_closed` → `hard_closed`; each transition leaves a
  `period.transition` audit row in the same transaction. A transaction dated in
  a `hard_closed` period, or in a `soft_closed` one without being an adjustment
  of it, is rejected with the new error code **422 `period_closed`** — in the
  domain and, for any other writer, by triggers in the database. Corrections
  are adjustments: the new optional `adjusts_period_id` on `POST
  /v1/transactions` names the closed period they correct (same ledger, closed,
  not dated before it). Adjustments hash as canonical form **v2** (v1 plus an
  `adjusts_period=` line); every other entry stays v1, so no existing
  `entry_hash` changes. Ledgers without periods behave as before. Migration
  `0016_accounting_periods` (no backfill, no post-deploy command); invariant
  I-10d. `period_closed` added to the SDK error catalogs.

- **Fund class and customer-funds coverage** (ledger-core). Accounts carry
  `fund_class` (`customer` | `own`; default `customer` for liabilities and
  `own` otherwise, existing accounts included), settable on create and with
  `PATCH /v1/accounts/{id}` (audited, and carried by `ledger.account.updated`).
  `GET /v1/ledgers/{id}/coverage` compares, per asset, the posted balance of the
  customer-class asset accounts with that of the customer-class liabilities and
  reports `covered` and the `shortfall`. Migration ledger-core `0017`. SDKs:
  `ledgers.setMetadataPolicy` / `ledgers.coverage` (TS),
  `ledgers->setMetadataPolicy` / `ledgers->coverage` (PHP), new error codes.
- **Journal sequence and hash chain per ledger.** Every posted entry now has a
  gap-free `journal_number` per ledger plus `prev_hash` and `entry_hash`
  (SHA-256 over a documented canonical form v1 that covers ids, ledger,
  position, previous hash, effective date, reference, description, postings
  and metadata; 32 zero bytes as genesis). The link is assigned at COMMIT by a
  deferred constraint trigger under a per-ledger advisory lock, for every
  posted transaction whatever wrote it; drafts get theirs when posted; the
  guard makes it immutable. New operator commands: `ledger-core verify-chain
  -tenant … -ledger … [-anchor file|-]` recomputes the chain, reports every
  broken link and exits 1 when broken or when it no longer matches an anchor;
  `ledger-core anchor-heads -tenant …` prints each ledger's head
  (`ledgercore.anchor.v1` JSON lines) to publish outside the database.
  Migration `0014_journal_hash_chain` backfills existing ledgers in posting
  order (no post-deploy command). Invariant I-2a; format and anchoring runbook
  in `docs/ledger-hash-chain.md`.

- **Rebuild of the balance projections.** `ledger.rebuild_account_balances`
  recomputes `account_balances` from postings and active holds for a ledger or
  one account: a dry run reports the drift, `apply` rewrites only the drifted
  rows in one transaction under the posting path's locks (ledger, accounts by
  id, balance rows), so concurrent postings and hold captures/releases lose
  nothing; a second run changes nothing. Operators run it with
  `ledger-core rebuild-balances -tenant … -ledger … [-account …] [-apply]`
  inside the container — no endpoint, no new credential. The verifier now also
  checks `held` and takes an optional account. Migration
  `0013_rebuild_account_balances`, invariant I-6.

- **Parent accounts are aggregates.** Account names form a tree on `:`
  (`assets:cash:usd` lives under `assets:cash` and `assets`). An account with
  children cannot receive transactions or holds (new 422
  `account_not_postable`), and `GET /v1/accounts/{id}/balances` on it returns
  the sum of its subtree, computed on read, with `"aggregate": true`. Every
  account now carries a derived, read-only `postable` flag. The trial balance
  stays leaf-only. Creating an account under one that already has postings
  (drafts included) or active holds fails with the new 422
  `parent_account_has_activity`. Account creation under a path and every
  movement lock the ledger row (`FOR UPDATE` / `FOR KEY SHARE`), so the two
  checks cannot interleave. Migration `0012_account_tree_index`. OpenAPI, SDK
  catalogs and types, error guides, invariant I-10c, golden scenario H.

- **A transaction cannot cross ledgers, enforced by PostgreSQL.** `postings`
  gains `ledger_id` (backfilled from its transaction) with composite foreign
  keys to `transactions (id, ledger_id)` and `accounts (id, ledger_id)`, so a
  direct SQL insert that attaches a posting to another ledger's account fails.
  Migration `0011_postings_same_ledger` refuses to run if existing data already
  violates it. Invariant I-1a.

- **Overdraft policy per account (`allow_negative`).** A posting that lowers an
  account with `allow_negative: false` may not leave its available balance
  (posted net minus active holds) below zero; it fails with 422
  `insufficient_funds`. Checked when a transaction is created posted, when a
  draft is posted and when a transaction is reversed, inside the same database
  transaction and under the balance-row lock taken by the write, so concurrent
  payments cannot spend the same balance. Set it on `POST /v1/accounts`; it is
  returned on every account. Migration `0010_account_allow_negative`.
  **Defaults:** accounts that already exist are `true` (nothing that worked
  before starts failing); new `liability` accounts — customer wallets — are
  `false`; other types are `true`.

- **`hold_id` on `POST /v1/transactions`** (posted only): the payment captures
  the hold in the same commit and releases its reservation before the overdraft
  check, so it can spend the funds the hold set aside. The separate
  `POST /v1/holds/{id}/capture` still works. `hold_id` is part of the
  idempotency fingerprint (requests without it hash as before).

- **Frozen and closed accounts reject movements**: transactions (create, post,
  reverse) and new holds touching them fail with the new 422
  `account_inactive` error code (OpenAPI, SDK catalogs and error guides
  updated).

- **`PATCH /v1/accounts/{id}`** changes an account's `status` and/or
  `allow_negative` (write scope). `active` and `frozen` move freely into each
  other; `closed` is **final** (no reopening, no further change: 409
  `conflict`) and only an empty account can be closed — zero posted balance,
  no active holds and no draft amounts pending, in every asset (409 `conflict`
  otherwise). The account row is locked `FOR UPDATE`, so a freeze waits for the
  postings in flight and new ones wait for it; new holds now share-lock the
  account like postings already did. A parent account cannot be changed (422
  `account_not_postable`): movements only check the leaf they land on, so its
  status and policy would govern nothing. A change emits the new
  **`ledger.account.updated`** event (schema in `contracts/events`,
  subscribable from webhooks — `*` subscriptions receive it too) with the new
  and previous values; a request that changes nothing is a no-op and emits
  nothing. SDKs: `accounts.update` (TypeScript), `accounts->update` (PHP). No
  migration.

- **`POST /v1/transactions/{id}/discard`** gives a draft an exit
  (ADR-009). A `draft` moves to the new terminal status `discarded`: its pending
  amounts are released, it never receives a `journal_number` and never enters the
  hash chain, and its postings stay (append-only), excluded by the status. It is
  allowed even when the draft's `effective_at` falls in a soft- or hard-closed
  period (the way out for a draft stuck there) and it unblocks closing an account
  that has pending draft amounts. Idempotent: discarding a discarded transaction
  returns it unchanged (200); a `posted` or `reversed` one is 409 `conflict`, and
  posting a `discarded` one is 409 `conflict` too. Write scope; every discard
  leaves a `transaction.discard` row in `audit_log` (create, post and reverse stay
  unaudited) and emits the new **`ledger.transaction.discarded`** event (schema in
  `contracts/events`, subscribable from webhooks — `*` subscriptions receive it
  too). `TransactionStatus` gains `discarded` (also accepted by the `status`
  filter of `GET /v1/transactions`). SDKs: `transactions.discard` (TypeScript),
  `transactions->discard` (PHP); the console shows the status as neutral
  "Discarded". Migration `0019`. `docs/invariants.md` now defines a *financial
  fact* (a `transactions` row with `journal_number IS NOT NULL`: posted or
  reversed) and states that drafts and discarded rows are staging.

- **Authorship and licensing notices.** `NOTICE` now credits the author
  (Alexander J. Sánchez T.) with a link, and every first-party source file
  (Go, TypeScript, SQL, shell, Dockerfiles, PHP) carries a copyright line and an
  `SPDX-License-Identifier` (`FSL-1.1-ALv2`; `MIT` under `sdks/`). Vendored,
  generated and lock files are left untouched. The console, landing and `/docs`
  footers credit the author, and the console and SDK manifests declare `author`.

- **Contributor License Agreement** (`CLA.md`, adapted from the Apache ICLA
  v2.2). Contributors keep their copyright and grant the maintainer a licence
  that includes the right to relicense. Contributors accept it with a checkbox in
  the new pull request template.

### Changed

- **Landing: source-available pitch instead of "ledger as a service"**
  (console). The marketing figures (94% / 52% / "6 figures") are replaced by
  the measured benchmark (~390 tx/s per ledger, ~1,170 tx/s across ledgers, p99
  42 ms at 32 workers, linked to `docs/benchmark.md`); "What's included" becomes
  the README guarantees, linked to "What LedgerCore guarantees"; a new "Try it
  in 1 minute" section gives `docker compose up`, `examples/demo-data.sh` and
  `examples/golden-scenarios.sh`. The hero links to that section and to the
  GitHub repo; the hosted sandbox and demo console stay in the closing CTA. The
  login and signup taglines drop "as a service".

- **Behaviour change for clients that create liability accounts without
  `allow_negative`**: those accounts can no longer be overdrawn. Pass
  `"allow_negative": true` to keep the old behaviour. On such accounts, a
  payment against an active hold must carry `hold_id` (or the hold must be
  released first); golden scenario D now does this.

- **Behaviour change for ledgers whose account names nest**: an account whose
  name prefixes another's plus `:` (e.g. `assets` next to `assets:cash`) now
  rejects transactions and holds with `account_not_postable`, including one
  that received postings before this release (its history stays, and is
  included in its aggregate balance). Direct SQL writers must now set
  `postings.ledger_id`.

- **Balance writes are aggregated per `(account, asset)` and applied in that
  order**, which removes a deadlock between transfers that touch the same
  accounts in opposite order.

- **Licence: Apache-2.0 → FSL-1.1-ALv2** (Functional Source License 1.1 with
  Apache 2.0 as the future license) for every release after 0.1.0. Use,
  modification and redistribution stay allowed for any purpose except a
  competing commercial product or service, and each version converts to
  Apache-2.0 on the second anniversary of its release. **0.1.0 and earlier
  remain Apache-2.0.** The SDKs under `sdks/` remain MIT. `LICENSE` is the
  verbatim text from fsl.software; `NOTICE`, the source headers, the README and
  the console manifest follow it.

### Security

- **The public sandbox no longer exposes the identity admin API.**
  `traefik-dynamic.sandbox.yml` stopped routing `/v1/tenants` and `/v1/api-keys`
  to identity; on a public deploy they were reachable from the internet, guarded
  only by `LEDGERCORE_ADMIN_TOKEN`. Operators call them from inside the docker
  network (`http://identity:8082`). The dev gateway still publishes them.
- **Console: patched React2Shell** (CVE-2025-55182 / CVE-2025-66478, unauthenticated
  remote code execution through React Server Components) and the follow-up
  December 2025 advisories (denial of service, Server Function source exposure).
  `next` 15.5.4 → 15.5.28 and `react` / `react-dom` 19.1.0 → 19.1.10. Every
  self-hosted console built from 0.1.0 is exposed: rebuild the image
  (`docker compose --profile web up -d --build`).
- Console lockfile: `postcss` forced to `^8.5.23` through a pnpm override (Next
  pins 8.4.31) and `sharp`, `nanoid`, `source-map-js` and `vue` moved to patched
  releases. `pnpm audit` is down to one low-severity advisory in a dev-only
  dependency of the bundled API reference (`@ai-sdk/provider-utils`).

### Fixed

- **The footer credit linked to `__AUTHOR_URL__`.** The "Designed and built by"
  link in the console, landing and `/docs` footers shipped the unfilled
  placeholder; it now points to https://alexander.sanchezavila.com.
- **The console rendered in Spanish while the landing was English.** The
  console pages (dashboard, ledgers, transactions, reconciliation, developers),
  their shared components, the demo dataset labels and the date formatter
  (`Jul 24, 2026`) are now English, and the root `<html lang>` is `en`.
- **The sandbox gateway routed the core ledger API to the console.** In
  `traefik-dynamic.sandbox.yml` the `ledger-core` router (`/v1`) and the console
  catch-all both had priority 1, so `/v1/ledgers`, `/v1/accounts` and
  `/v1/transactions` reached Next.js and answered 404 HTML on a public deploy.
  `ledger-core` now has priority 50. The dev routing file has no catch-all and
  was not affected.
- **"Send" in the API reference (`/docs/api`) targeted localhost on a
  deployment.** The OpenAPI specs only declare `localhost` servers, so a visitor
  trying a request reached their own machine. Off localhost, the reference now
  points requests at the page's own origin; local development keeps the spec
  servers.
- **The landing's "How it works" example was not the real API.** The curl
  snippet targeted a made-up host (`api.ledgercore.dev`) with path-string
  `ledger`/`account` fields and numeric amounts. It now shows the actual
  `POST /v1/transactions` request (`ledger_id`, account ids, string-encoded
  minor-unit amounts, `Idempotency-Key` header, `X-Tenant-Id` against
  `localhost:8081`) and the real `201` response captured from the compose stack.

## [0.1.0] — 2026-08-31

The first open-source release. LedgerCore was previously a private codebase
backing a hosted commercial sandbox; this release ends that and makes the
project self-hostable, licensed and publishable.

### Added

- **Apache-2.0 licence** and `NOTICE`. Rationale in
  [`docs/oss-transition/LICENSE_DECISION.md`](docs/oss-transition/LICENSE_DECISION.md).
- `SECURITY.md`, `CONTRIBUTING.md`, `.env.example`, `.gitattributes`.
- **`examples/golden-scenarios.sh`** — 37 assertions covering every guarantee the
  README makes, including the concurrency races, runnable against a local stack.
- **Three property tests** using Go's built-in fuzzing, no new dependency:
  `FuzzParseFormatRoundTrip`, `FuzzParseUnitsNeverRounds`,
  `FuzzValidateBalancedIsOrderIndependent`.
- **`TestBalanceGuardIsSearchPathIndependent`**, a regression test for the fix
  below, verified to fail without it.
- Documentation, in English: `docs/architecture.md`, `docs/invariants.md`
  (13 invariants, each pointing at its test), `docs/concurrency.md`,
  `docs/api-design.md`, and `docs/oss-transition/` (state, audits, decisions,
  test strategy and the verification transcript).
- Every published container port is now overridable
  (`LEDGERCORE_GATEWAY_PORT`, `LEDGERCORE_POSTGRES_PORT`, …).

### Fixed

- **Double-entry guard depended on the caller's `search_path`** (migration
  `0009`). The six `SECURITY INVOKER` guard functions in the `ledger` schema
  resolved table and function names through the *caller's* `search_path`. From a
  session without `ledger` on its path — a `psql` session, a restore, a
  maintenance script — `COMMIT` failed with
  `function check_transaction_balance(uuid) does not exist` **instead of running
  the balance check**, and a caller able to create objects earlier on the path
  could have made the guard validate different tables. Direct SQL writes are
  precisely what migration `0003` exists to catch. `search_path` is now pinned on
  all seven functions and the internal call is schema-qualified.
- **Go module path pointed at a namespace owned by someone else.** It was
  `github.com/ledgercore/ledgercore/...`; that GitHub organisation exists and is
  not the author's, so `go get` would have resolved against a third party. Now
  `github.com/ASanchezT85/ledgercore/...`.
- **Unauthenticated signup and a 14-day tenant-deletion sweeper were always on.**
  Both are trial-service machinery: one lets anyone on the network create a
  tenant, the other hard-deletes tenants and their ledger data on a timer. They
  now require `LEDGERCORE_ENV=sandbox-public`. Also fixed the nil-pointer-in-an-
  interface trap that would have registered the endpoint anyway.
- **`docker compose up` failed on any host already using 4222, 5432 or 8080.**
  Ports are overridable and NATS is no longer published to the host.
- README quickstart referenced a compose path that does not exist
  (`infra/docker-compose.yml`) and the wrong clone URL.
- ADR-008 claimed balances are reconstructed from `postings.effective_at`. That
  column is on `transactions`, not `postings`.

### Changed — BREAKING

- **Webhook secrets now use the `lcwh_` prefix instead of `whsec_`.** The old
  prefix was Stripe's format, borrowed. GitHub's secret scanner typed every
  webhook test fixture in the repository as a leaked "Stripe Webhook Signing
  Secret" — ten alerts on the day of publication — and would have done the same
  in every fork and for every contributor adding a webhook test. It also implied
  a Stripe integration that does not exist.

  Any secret issued before this change stops matching the documented format.
  There is no compatibility shim: the change lands at `v0.1.0`, before there is
  anyone holding one. The prefix now has a single definition
  (`domain.SecretPrefix`), and the test that previously hardcoded it references
  the constant instead.

  **The SDKs are unaffected in code** — they use the secret as an opaque HMAC key
  and never parse the prefix — so neither package needs republishing. The
  signature known-answer vectors were recomputed, since the secret is the HMAC
  key; they were derived with an independent implementation rather than from the
  code under test.

### Changed

- **Retired the hosted SaaS model.** `ledgercore.sanchezavila.com` and
  `api.ledgercore.sanchezavila.com` are decommissioned; the VPS that served them
  is released. Nothing in the project depends on infrastructure the author owns.
  See [`docs/oss-transition/VPS_RETIREMENT.md`](docs/oss-transition/VPS_RETIREMENT.md).
- The retired domain is gone from the four OpenAPI documents, the console and
  both SDK READMEs. Both SDKs already defaulted to `http://localhost:8080`.
- All eight ADRs rewritten in English and anonymised. Project documentation is
  now English throughout; the console UI remains bilingual.
- Real payment-provider names in examples replaced with fictional ones.
- Repository description and topics set; no website points at the retired domain.

### Removed

- **Public blog and comment moderation** — 3 239 lines, its own `blog` schema,
  database role and migration. It was marketing for the discontinued commercial
  positioning and the only unauthenticated write path in the product.
- **Commercial pricing tiers** from the landing page.
- Pitch deck and PDFs, hosted-sandbox terms and privacy pages, internal security
  policies, VPS runbooks, brand guide, audit correspondence and phase reports —
  none of which belong in an open-source repository. Preserved outside it.
- The shared-VPS compose overlay, the Caddy snippet, the systemd unit and the
  host backup/ops scripts, all specific to the retired deployment.
- The `infra/postgres/policytest` module, whose only test covered the removed
  blog role.

### Security

- Full-history `gitleaks` scan **with the project allowlist disabled**: 63
  commits, 6.15 MB, **no findings**. Every credential-shaped string in the
  repository is a documented example or a test fixture. See
  [`docs/oss-transition/SECRET_AUDIT.md`](docs/oss-transition/SECRET_AUDIT.md).
- Every secret belonging to the retired deployment is treated as compromised and
  must never be reused. The repository's deploy key was revoked.

### Known limitations

Unchanged by this release and stated plainly in the README: no KMS, no HA, no
global rate limiting, OpenTelemetry wired but no-op, and holds have no accounting
representation of their own.

**GitHub Actions is disabled on this repository.** A run triggered on the first
public push and all fourteen jobs died in four seconds with zero steps executed —
an account-level block, not a cost and not a defect in the workflow. The failed
runs were deleted and Actions switched off rather than leave a permanently red
badge on a project whose tests pass. The workflow file is kept because it is
accurate and because it works in a fork. `scripts/ci-local.sh` runs the same
gates from a clean checkout and is what this project actually uses.

---

## Before this

The project's earlier history was a private commercial codebase. It is not
described here as releases, and it is **not part of this repository**: it
contained a former employer's confidential material and was purged before
publication. It survives only in private mirrors held by the author.
