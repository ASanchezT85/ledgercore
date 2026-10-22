// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: MIT

/**
 * API types mirrored by hand from contracts/openapi/ledger.v1.yaml,
 * identity.v1.yaml and webhooks.v1.yaml. All monetary amounts are int64
 * minor units, string-encoded.
 */

export type Direction = "DEBIT" | "CREDIT";
export type Environment = "sandbox" | "live";
export type TransactionStatus = "draft" | "posted" | "reversed" | "discarded";
export type AccountType = "asset" | "liability" | "equity" | "revenue" | "expense";
export type AccountStatus = "active" | "frozen" | "closed";
export type HoldStatus = "active" | "captured" | "released" | "expired";
/**
 * Which postings a frozen account refuses, read against each posting's
 * direction: `debits` refuses DEBIT postings (on a wallet, the money going out)
 * and accepts CREDIT ones; `credits` is the opposite; `all` refuses both.
 */
export type FreezeMode = "all" | "debits" | "credits";
export type FundClass = "customer" | "own";
/** `claim` assets may take years to collect; they never back customer liabilities. */
export type Liquidity = "liquid" | "claim";
/** Metadata as returned: every value is a string. */
export type Metadata = Record<string, string>;
/**
 * Metadata as sent: flat scalars. Numbers and booleans are stored as their
 * JSON text ("10.50", "true"); objects, arrays and null are rejected.
 */
export type MetadataInput = Record<string, string | number | boolean>;

export interface MoneyValue {
  asset: string;
  /** int64 in minor units, string-encoded (e.g. "10000" = USD 100.00). */
  amount: string;
}

/**
 * A page of a collection. Default page size 50, maximum 200. `next_cursor`
 * is always present and null on the last page; a malformed cursor is a
 * 400 `invalid_cursor`.
 */
export interface Page<T> {
  data: T[];
  next_cursor: string | null;
}

// ---- Ledgers --------------------------------------------------------------

export interface Ledger {
  id: string;
  name: string;
  description?: string;
  environment: Environment;
  metadata: Metadata;
  metadata_policy?: MetadataPolicy;
  /** Whether a transaction (or ledger transfer) in more than one asset needs an FX quote. */
  require_fx_quote?: boolean;
  created_at: string;
}

export interface LedgerCreateParams {
  name: string;
  description?: string;
  metadata?: MetadataInput;
}

/**
 * The ledger's metadata allowlists. null: no allowlist (any key); an empty
 * list accepts no key.
 */
export interface MetadataPolicy {
  transaction_keys?: string[] | null;
  account_keys?: string[] | null;
}

/** One asset of `GET /v1/ledgers/{id}/coverage`; amounts in minor units. */
export interface CoverageRow {
  asset: string;
  exponent: number;
  customer_assets: string;
  /** Customer asset accounts marked `claim`: reported apart, never backing. */
  customer_claims: string;
  customer_liabilities: string;
  /** Negative balances of customer liability accounts, as a positive number; never netted into liabilities. */
  customer_receivables: string;
  negative_accounts: number;
  covered: boolean;
  shortfall: string;
}

export interface Coverage {
  ledger_id: string;
  /** Present when the report was asked with `asOf`. */
  as_of?: string;
  /** True when every asset is covered. */
  covered: boolean;
  data: CoverageRow[];
}

/**
 * A coverage report frozen at `as_of`: immutable, with the SHA-256 (hex) of its
 * canonical form in `snapshot_hash`, which the daily anchor publishes.
 */
export interface CoverageSnapshot {
  id: string;
  ledger_id: string;
  as_of: string;
  taken_at: string;
  taken_by: string;
  snapshot_hash: string;
  covered: boolean;
  data: CoverageRow[];
}

// ---- Accounts -------------------------------------------------------------

export interface Account {
  id: string;
  ledger_id: string;
  name: string;
  type: AccountType;
  normal_balance: Direction;
  status: AccountStatus;
  allow_negative: boolean;
  fund_class: FundClass;
  liquidity: Liquidity;
  /** The freeze in force; only present while `status` is `frozen`. A bare PATCH freezes with mode `all` and no reason. */
  freeze_mode?: FreezeMode;
  freeze_reason?: string;
  freeze_case_ref?: string;
  /** A transit account (ADR-019); see `AccountCreateParams.transit`. */
  transit: boolean;
  /** False for a parent account (others live under its name): it rejects postings and holds. */
  postable: boolean;
  metadata?: Metadata;
  created_at: string;
}

export interface AccountCreateParams {
  ledger_id: string;
  name: string;
  type: AccountType;
  normal_balance: Direction;
  /** Overdraft policy. Defaults to false for liabilities, true otherwise. */
  allow_negative?: boolean;
  /** Defaults to customer for liabilities, own otherwise. */
  fund_class?: FundClass;
  /** Defaults to liquid. `claim` is for assets only. */
  liquidity?: Liquidity;
  /** Marks a transit account (ADR-019). Set here and never changed afterwards. Defaults to false. */
  transit?: boolean;
  metadata?: MetadataInput;
}

/**
 * Fields of `PATCH /v1/accounts/{id}`; send at least one. `closed` is final
 * and requires an empty account (no balance, holds or pending drafts).
 */
export interface AccountUpdateParams {
  status?: AccountStatus;
  allow_negative?: boolean;
  fund_class?: FundClass;
  liquidity?: Liquidity;
}

/** Body of `POST /v1/accounts/{id}/freeze`. */
export interface AccountFreezeParams {
  /** Defaults to `all`. */
  mode?: FreezeMode;
  /** Required, 1-1024 characters. */
  reason: string;
  /** Optional case or ticket number, up to 128 characters. */
  case_ref?: string;
}

/** Body of `POST /v1/accounts/{id}/unfreeze`. */
export interface AccountUnfreezeParams {
  /** Required, 1-1024 characters. */
  reason: string;
  case_ref?: string;
}

export interface Balance {
  asset: string;
  exponent: number;
  posted: string;
  pending: string;
  available: string;
  held: string;
  posted_debits: string;
  posted_credits: string;
  version: number;
}

// ---- Transactions ---------------------------------------------------------

export interface Posting {
  id?: string;
  account_id: string;
  direction: Direction;
  amount: MoneyValue;
}

/**
 * The step of a movement a write belongs to (ADR-019). `authorize`, `capture`
 * and `dispatch` are ordered and move the movement's status forward (stages
 * may be skipped, going back is a 409 `movement_stage_invalid`); `complete`
 * and `fail` are accepted at any time before the movement ends and do not
 * move it.
 */
export type MovementStage = "authorize" | "capture" | "dispatch" | "complete" | "fail" | "correct";

/** The terminal statuses a close can give a movement. */
export type MovementOutcome = "completed" | "failed" | "cancelled";

/**
 * The `movement` object of a tagged write: the movement it belongs to and the
 * stage it is written in. A movement that ended is a 409 `movement_closed`.
 */
export interface MovementRef {
  id: string;
  stage: MovementStage;
  /** Close the movement with this outcome right after the write (not with stage `correct`, not on hold writes). Not returned by reads. */
  close?: MovementOutcome;
  /** Required with stage `correct` (1-1024 chars), refused otherwise. Not returned by reads. */
  reason?: string;
}

export interface Transaction {
  id: string;
  ledger_id: string;
  idempotency_key: string;
  reference?: string;
  description?: string;
  status: TransactionStatus;
  postings: Posting[];
  metadata: Metadata;
  reversed_by: string | null;
  reverses: string | null;
  /** The accounting period this transaction adjusts, when it is an adjustment. */
  adjusts_period_id?: string | null;
  /** The posting group this transaction belongs to; null for a standalone transaction. */
  posting_group_id?: string | null;
  /** The posting rule version this transaction was booked through; null when it was not booked from an event. */
  posting_rule_id?: string | null;
  /** The ledger transfer this transaction is one side of; null for a standalone transaction. */
  transfer_id?: string | null;
  /** The staged movement and stage this transaction was written under; null when it names none. */
  movement?: MovementRef | null;
  effective_at: string;
  created_at: string;
  posted_at: string | null;
}

export interface TransactionCreateParams {
  ledger_id: string;
  /** Generated (UUID v4) by the SDK when omitted. */
  idempotencyKey?: string;
  reference?: string;
  description?: string;
  status?: "draft" | "posted";
  postings: Array<{ account_id: string; direction: Direction; amount: MoneyValue }>;
  effective_at?: string;
  metadata?: MetadataInput;
  /**
   * An active hold this payment settles (only with `status: "posted"`): it is
   * captured and linked in the same database transaction.
   */
  hold_id?: string;
  /**
   * Makes this an adjustment of a soft/hard-closed period. The server only
   * writes adjustments through an executed adjustment request; sent here a
   * valid one is 422 `approval_required`.
   */
  adjusts_period_id?: string;
  /**
   * Records the transaction on frozen accounts (never closed ones): a payout
   * the bank already paid, a chargeback, a seizure. Needs the
   * `ledger:frozen_override` scope (403 without it) and a reason of 1 to 1024
   * characters. Only with `status: "posted"`. Audited.
   */
  frozen_override?: { reason: string };
  /**
   * Writes the transaction as a stage of a staged movement (only with
   * `status: "posted"`). A posting on a transit account needs one (422
   * `movement_required`), and a write cannot take the movement's transit
   * below zero (422 `movement_transit_overdrawn`).
   */
  movement?: MovementRef;
}

// ---- Account entries ------------------------------------------------------

/** One posting that hit an account (`GET /v1/accounts/{id}/entries`), newest first. */
export interface AccountEntry {
  id: string;
  transaction_id: string;
  account_id: string;
  direction: Direction;
  amount: MoneyValue;
  created_at: string;
}

// ---- Holds ----------------------------------------------------------------

export interface Hold {
  id: string;
  ledger_id: string;
  account_id: string;
  idempotency_key: string;
  amount: MoneyValue;
  status: HoldStatus;
  /** The transaction linked on capture; null otherwise. */
  transaction_id?: string | null;
  /** The staged movement and stage the hold was created under; null when it names none. */
  movement?: MovementRef | null;
  expires_at?: string;
  metadata?: Metadata;
  created_at: string;
}

export interface HoldCreateParams {
  /** Optional; derived from the account when omitted. */
  ledger_id?: string;
  account_id: string;
  /** Generated (UUID v4) by the SDK when omitted. */
  idempotencyKey?: string;
  amount: MoneyValue;
  /** When the hold auto-releases; the server defaults to 7 days. */
  expires_at?: string;
  metadata?: MetadataInput;
  /** Creates the hold as a stage of a staged movement (usually `authorize` or `dispatch`). */
  movement?: MovementRef;
}

/** Body of `POST /v1/holds/{id}/capture`; every field optional. */
export interface HoldCaptureParams {
  /** Amount to capture; defaults to the full hold amount (a partial capture releases the rest). */
  amount?: MoneyValue;
  /** Posted transaction to link as the money movement of this capture. */
  transaction_id?: string;
  /** The movement the hold belongs to and the stage of the capture. */
  movement?: MovementRef;
}

/** Body of `POST /v1/holds/{id}/release`; optional. */
export interface HoldReleaseParams {
  /** The movement the hold belongs to and the stage of the release. */
  movement?: MovementRef;
}

// ---- Accounting periods ---------------------------------------------------

export type PeriodStatus = "open" | "soft_closed" | "hard_closed";

export interface Period {
  id: string;
  ledger_id: string;
  name: string;
  starts_at: string;
  ends_at: string;
  status: PeriodStatus;
  created_at: string;
  updated_at: string;
}

/** Periods of a ledger are contiguous: `starts_at` must equal the last period's `ends_at`. */
export interface PeriodCreateParams {
  ledger_id: string;
  name: string;
  /** Inclusive start. */
  starts_at: string;
  /** Exclusive end; after `starts_at`. */
  ends_at: string;
}

// ---- Adjustment requests (maker-checker) ----------------------------------

export type AdjustmentStatus = "pending" | "approved" | "executed" | "rejected" | "cancelled";

export interface AdjustmentApproval {
  /** Identity that approved (e.g. `api_key:<id>`). */
  approver: string;
  request_hash: string;
  approved_at: string;
}

export interface AdjustmentRequest {
  id: string;
  ledger_id: string;
  idempotency_key: string;
  status: AdjustmentStatus;
  /** SHA-256 of the canonical form, hex-encoded. Approvers send it back to approve. */
  request_hash: string;
  /** Identity that created the request (e.g. `api_key:<id>`). */
  maker: string;
  reference?: string;
  description?: string;
  effective_at: string;
  adjusts_period_id: string | null;
  metadata: Metadata;
  postings: Posting[];
  approvals: AdjustmentApproval[];
  /** The transaction written by the execution, once `executed`. */
  transaction_id: string | null;
  created_at: string;
  updated_at: string;
}

export interface AdjustmentRequestCreateParams {
  ledger_id: string;
  /** Generated (UUID v4) by the SDK when omitted. */
  idempotencyKey?: string;
  reference?: string;
  description?: string;
  /** Required: the date is part of what is approved. */
  effective_at: string;
  adjusts_period_id?: string;
  postings: Array<{ account_id: string; direction: Direction; amount: MoneyValue }>;
  metadata?: MetadataInput;
}

// ---- FX quotes and posting groups -----------------------------------------

/** Immutable rate: 1 unit of `base_asset` is `rate` units of `quote_asset`, in major units. */
export interface FXQuote {
  id: string;
  base_asset: string;
  quote_asset: string;
  /** Decimal string (up to 18 fractional digits), never a float. */
  rate: string;
  source: string;
  quoted_at: string;
  expires_at: string;
  created_at: string;
}

export interface FXQuoteCreateParams {
  base_asset: string;
  quote_asset: string;
  /** Decimal string, greater than zero, at most 18 fractional digits. */
  rate: string;
  /** Short label of where the rate comes from (e.g. `ecb`, `desk`). */
  source: string;
  /** When the rate was observed; the server defaults to now. */
  quoted_at?: string;
  /** After this instant no new posting group can cite the quote. */
  expires_at: string;
}

/** The quote that prices a posting group and the conversion account whose legs are checked. */
export interface GroupFX {
  quote_id: string;
  account_id: string;
}

export interface PostingGroup {
  id: string;
  ledger_id: string;
  idempotency_key: string;
  reference?: string;
  description?: string;
  fx: GroupFX | null;
  /** The staged movement and stage every member was written under; null when it names none. */
  movement?: MovementRef | null;
  transactions: Transaction[];
  created_at: string;
}

/** A member of a posting group: always posted, one asset only. */
export interface GroupTransactionParams {
  reference?: string;
  description?: string;
  metadata?: MetadataInput;
  postings: Array<{ account_id: string; direction: Direction; amount: MoneyValue }>;
}

export interface PostingGroupCreateParams {
  ledger_id: string;
  /** Covers the whole group; generated (UUID v4) by the SDK when omitted. Max 240 chars. */
  idempotencyKey?: string;
  reference?: string;
  description?: string;
  /** Shared by every member; the server defaults to now. */
  effective_at?: string;
  fx?: GroupFX;
  /** Writes every member under the movement and stage; the movement's transit is judged once, after the last one. */
  movement?: MovementRef;
  /** Two or more single-asset transactions, written atomically. */
  transactions: GroupTransactionParams[];
}

// ---- Posting rules and canonical events -----------------------------------

/** One line template of a posting rule: exactly one of `account_id` and `account`. */
export interface RuleLine {
  /** Fixed account this line always posts to. */
  account_id?: string;
  /** Account role; the event supplies the account in `accounts`. */
  account?: string;
  direction: Direction;
  /** Name of one of the event's `amounts`. */
  amount: string;
  /** Defaults to the event's asset. */
  asset?: string;
}

/** An immutable version of the mapping from an event type to transaction lines. */
export interface PostingRule {
  id: string;
  ledger_id: string;
  event_type: string;
  version: number;
  description?: string;
  lines: RuleLine[];
  /** Hex SHA-256 of the rule's event type and lines. */
  rule_hash: string;
  created_at: string;
}

export interface PostingRuleCreateParams {
  ledger_id: string;
  /** `^[a-z0-9][a-z0-9._-]{0,63}$`. */
  event_type: string;
  description?: string;
  /** 2 to 100 lines, at least one DEBIT and one CREDIT. */
  lines: RuleLine[];
}

export interface PostingEvent {
  id: string;
  ledger_id: string;
  event_type: string;
  idempotency_key: string;
  rule_id: string;
  rule_version: number;
  asset?: string;
  /** Amount name to string-encoded integer in minor units. */
  amounts: Record<string, string>;
  /** Account role to account id. */
  accounts: Record<string, string>;
  /** The staged movement and stage the event was booked under; null when it names none. */
  movement?: MovementRef | null;
  transaction: Transaction;
  created_at: string;
}

export interface PostingEventCreateParams {
  ledger_id: string;
  event_type: string;
  /** Generated (UUID v4) by the SDK when omitted. Max 240 chars. */
  idempotencyKey?: string;
  /** 0 or omitted applies the latest version of the rule. */
  rule_version?: number;
  reference?: string;
  description?: string;
  effective_at?: string;
  metadata?: MetadataInput;
  /** Asset for the rule lines that name none. */
  asset?: string;
  /** Amount name to string-encoded integer (minor units); exactly the names the rule uses. */
  amounts: Record<string, string>;
  /** Account role to account id; exactly the roles the rule uses. */
  accounts?: Record<string, string>;
  /** An active hold this event settles: captured and linked in the same booking, as `hold_id` on a transaction. */
  hold_id?: string;
  /**
   * Books the event as a stage of a staged movement. Without `rule_version`,
   * the rule applied is the latest version that existed when the movement
   * opened.
   */
  movement?: MovementRef;
}

// ---- Transfers between ledgers --------------------------------------------

/** One side of a transfer: a posted transaction in its own ledger. */
export interface TransferSide {
  ledger_id: string;
  due_account_id: string;
  transaction: Transaction;
}

export interface LedgerTransfer {
  id: string;
  idempotency_key: string;
  reference?: string;
  description?: string;
  source: TransferSide;
  target: TransferSide;
  /** The quote and conversion account the transfer cites, if any. */
  fx: GroupFX | null;
  created_at: string;
}

export interface TransferSideParams {
  /** The two sides must name different ledgers. */
  ledger_id: string;
  /** The inter-ledger due-to / due-from account of `ledger_id`. */
  due_account_id: string;
  reference?: string;
  description?: string;
  metadata?: MetadataInput;
  /** Every posting must be on an account of `ledger_id`; must balance per asset. */
  postings: Array<{ account_id: string; direction: Direction; amount: MoneyValue }>;
}

export interface LedgerTransferCreateParams {
  /** Covers the whole transfer; generated (UUID v4) by the SDK when omitted. Max 240 chars. */
  idempotencyKey?: string;
  reference?: string;
  description?: string;
  /** Shared by both transactions; the server defaults to now. */
  effective_at?: string;
  source: TransferSideParams;
  target: TransferSideParams;
  /**
   * Prices a conversion between the sides: the quote and the conversion
   * account (of either side) whose legs are checked against it. Required when
   * a ledger has require_fx_quote on and the transfer moves more than one asset.
   */
  fx?: GroupFX;
}

// ---- Movements ------------------------------------------------------------

/**
 * Where a movement stands. It starts at `open` and only moves forward to a
 * terminal status (`completed`, `failed`, `cancelled`).
 */
export type MovementStatus =
  | "open"
  | "authorized"
  | "captured"
  | "dispatched"
  | "completed"
  | "failed"
  | "cancelled";

/** A staged movement (ADR-019): one operation of the tenant in one ledger. */
export interface Movement {
  id: string;
  ledger_id: string;
  /** The tenant's own label for the kind of operation; opaque to the ledger. */
  type: string;
  /** The tenant's id for the operation. Absent when opened without one. */
  reference?: string;
  status: MovementStatus;
  fx_quote_id: string | null;
  opened_at: string;
  /** When it last advanced; `opened_at` until it does. */
  last_stage_at: string;
  /** Set when the movement reaches a terminal status. */
  closed_at: string | null;
  /** Transit the movement still held when it closed, per asset; `null` when none (I-14). */
  transit_residual: MoneyValue[] | null;
  metadata: Metadata;
}

export interface OpenMovementParams {
  /** The ledger of the movement. A movement never spans ledgers. */
  ledger_id: string;
  /** Replays the movement already opened for the same key and request; generated (UUID v4) by the SDK when omitted. Max 240 chars. */
  idempotencyKey?: string;
  /** The tenant's label for the kind of operation (`remittance`, `payroll_run`): `^[a-z0-9][a-z0-9._-]{0,63}$`. */
  type: string;
  /** The tenant's id for the operation, such as an order id. Indexed, not unique. Max 255 chars. */
  reference?: string;
  /** The quote the operation was priced with (an `FXQuote` of the tenant), if any. */
  fx_quote_id?: string;
  metadata?: MetadataInput;
}

export interface ListMovementsParams {
  ledgerId?: string;
  /** A status, or `open` for every movement that has not ended (`open`, `authorized`, `captured`, `dispatched`). */
  status?: MovementStatus;
  type?: string;
  /** Exact match on the tenant's reference. */
  reference?: string;
  /** Only movements opened strictly before this instant (RFC 3339). */
  openedBefore?: string;
  /** Only movements opened strictly after this instant (RFC 3339). */
  openedAfter?: string;
  limit?: number;
  cursor?: string;
}

// ---- Reports --------------------------------------------------------------

export interface TrialBalanceRow {
  account_id: string;
  account_name: string;
  account_type: AccountType;
  asset: string;
  debits: string;
  credits: string;
  net: string;
}

export interface TrialBalanceTotal {
  asset: string;
  debits: string;
  credits: string;
  balanced: boolean;
}

export interface TrialBalance {
  ledger_id: string;
  as_of: string;
  rows: TrialBalanceRow[];
  totals: TrialBalanceTotal[];
}

export interface AssetBalance {
  asset: string;
  exponent: number;
  amount: string;
}

export interface StatementEntry {
  id: string;
  transaction_id: string;
  reference?: string;
  direction: Direction;
  amount: MoneyValue;
  effective_at: string;
  running_balance: string;
}

export interface Statement {
  account: Account;
  period: { from: string; to: string };
  opening_balance: AssetBalance[];
  entries: StatementEntry[];
  closing_balance: AssetBalance[];
  next_cursor: string | null;
}

export interface ProviderPosition {
  asset: string;
  exponent: number;
  net: string;
  direction: "they_owe_us" | "we_owe_them" | "flat";
  accounts: string[];
}

export interface ProviderPositions {
  data: Array<{ provider: string; positions: ProviderPosition[] }>;
  hint?: string;
}

// ---- Webhooks -------------------------------------------------------------

export type WebhookEventType =
  | "ledger.transaction.posted"
  | "ledger.transaction.reversed"
  | "ledger.transaction.discarded"
  | "ledger.hold.created"
  | "ledger.hold.captured"
  | "ledger.hold.released"
  | "ledger.hold.expired"
  | "ledger.hold.extended"
  | "ledger.account.updated"
  | "recon.discrepancy.detected"
  | "*";

export interface WebhookSubscription {
  id: string;
  url: string;
  event_types: WebhookEventType[];
  active: boolean;
  created_at: string;
}

export interface WebhookSubscriptionWithSecret extends WebhookSubscription {
  /** Returned exactly once, on creation. */
  secret: string;
}

export interface WebhookSubscriptionCreateParams {
  url: string;
  event_types: WebhookEventType[];
}

export interface WebhookSubscriptionUpdateParams {
  url?: string;
  event_types?: WebhookEventType[];
  active?: boolean;
}

/** Response of POST /v1/webhook-subscriptions/{id}/rotate-secret. */
export interface RotatedSecret {
  id: string;
  /** The new lcwh_... secret, shown exactly once. */
  secret: string;
  /** Until this instant deliveries are also signed with the previous secret (24h grace). */
  previous_secret_expires_at: string;
}

export type WebhookDeliveryStatus = "pending" | "delivered" | "failed" | "dead";

export interface WebhookDelivery {
  id: string;
  subscription_id: string;
  event_id: string;
  event_type: WebhookEventType;
  payload: Record<string, unknown>;
  status: WebhookDeliveryStatus;
  attempts: number;
  next_attempt_at: string;
  last_status_code: number | null;
  last_error: string | null;
  created_at: string;
  delivered_at: string | null;
}

// ---- Sandbox signup -------------------------------------------------------

export interface SandboxSignup {
  tenant_id: string;
  slug: string;
  /** The lk_sandbox_... key, shown exactly once. */
  api_key: string;
  key_prefix: string;
  expires_at: string;
}
