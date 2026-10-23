// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

// Package domain contains the pure double-entry ledger model: entities,
// invariants and rules. It has no infrastructure dependencies — only the
// shared money primitives and uuid.
package domain

import (
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
)

// ---- Enumerations -----------------------------------------------------------

// AccountType is the accounting classification of an account.
type AccountType string

// Account types.
const (
	AccountAsset     AccountType = "asset"
	AccountLiability AccountType = "liability"
	AccountEquity    AccountType = "equity"
	AccountRevenue   AccountType = "revenue"
	AccountExpense   AccountType = "expense"
)

// Valid reports whether t is one of the known account types.
func (t AccountType) Valid() bool {
	switch t {
	case AccountAsset, AccountLiability, AccountEquity, AccountRevenue, AccountExpense:
		return true
	}
	return false
}

// NormalBalance is the side on which an account naturally grows.
type NormalBalance string

// Normal balance sides.
const (
	NormalDebit  NormalBalance = "debit"
	NormalCredit NormalBalance = "credit"
)

// Valid reports whether n is a known normal balance side.
func (n NormalBalance) Valid() bool { return n == NormalDebit || n == NormalCredit }

// Direction is the side of a posting.
type Direction string

// Posting directions.
const (
	DirectionDebit  Direction = "DEBIT"
	DirectionCredit Direction = "CREDIT"
)

// Valid reports whether d is DEBIT or CREDIT.
func (d Direction) Valid() bool { return d == DirectionDebit || d == DirectionCredit }

// Opposite returns the mirrored direction (DEBIT <-> CREDIT).
func (d Direction) Opposite() Direction {
	if d == DirectionDebit {
		return DirectionCredit
	}
	return DirectionDebit
}

// TransactionStatus is the lifecycle state of a transaction.
type TransactionStatus string

// Transaction lifecycle: draft -> posted -> reversed, or draft -> discarded.
// Only posted and reversed rows are financial facts (ADR-009).
const (
	TransactionDraft    TransactionStatus = "draft"
	TransactionPosted   TransactionStatus = "posted"
	TransactionReversed TransactionStatus = "reversed"
	// TransactionPartiallyReversed is never stored: it is an effective status
	// (ReversalState) of a posted transaction with part of it reversed.
	TransactionPartiallyReversed TransactionStatus = "partially_reversed"
	TransactionDiscarded         TransactionStatus = "discarded"
)

// HoldStatus is the lifecycle state of a hold.
type HoldStatus string

// Hold lifecycle states.
const (
	HoldActive   HoldStatus = "active"
	HoldCaptured HoldStatus = "captured"
	HoldReleased HoldStatus = "released"
	HoldExpired  HoldStatus = "expired"
)

// Account statuses. Only active accounts accept movements. active and frozen
// move freely into each other; closed is terminal.
const (
	AccountActive = "active"
	AccountFrozen = "frozen"
	AccountClosed = "closed"
)

// FreezeMode says which postings a frozen account still refuses (6.17). It is
// read against the direction of each posting, not against the account's
// normal balance: on a credit-normal wallet `debits` blocks the money going
// out and `credits` the money coming in.
type FreezeMode string

// Freeze modes.
const (
	FreezeAll     FreezeMode = "all"     // no posting at all
	FreezeDebits  FreezeMode = "debits"  // DEBIT postings refused, CREDIT ones accepted
	FreezeCredits FreezeMode = "credits" // CREDIT postings refused, DEBIT ones accepted
)

// Valid reports whether m is a known freeze mode.
func (m FreezeMode) Valid() bool { return m == FreezeAll || m == FreezeDebits || m == FreezeCredits }

// Blocks reports whether a frozen account in mode m refuses a posting in
// direction d. The empty mode (a frozen row that predates modes) is all.
func (m FreezeMode) Blocks(d Direction) bool {
	switch m {
	case FreezeDebits:
		return d == DirectionDebit
	case FreezeCredits:
		return d == DirectionCredit
	}
	return true
}

// ValidAccountStatus reports whether s is one of the known account statuses.
func ValidAccountStatus(s string) bool {
	return s == AccountActive || s == AccountFrozen || s == AccountClosed
}

// DefaultAllowNegative is the overdraft policy of a new account when the
// client does not choose one. Liabilities are what the ledger owes its
// customers (wallets, payables): a negative one means money was lent that
// nobody agreed to lend, so they default to strict. Assets, equity, revenue
// and expense accounts routinely carry contra balances — a settlement account
// with funds in flight, refunds outpacing revenue in a period, opening-balance
// equity — so they stay permissive.
func DefaultAllowNegative(t AccountType) bool { return t != AccountLiability }

// FundClass says whose money an account holds.
type FundClass string

// Fund classes.
const (
	FundCustomer FundClass = "customer" // held for or owed to customers
	FundOwn      FundClass = "own"      // the operator's own money
)

// Valid reports whether c is customer or own.
func (c FundClass) Valid() bool { return c == FundCustomer || c == FundOwn }

// Liquidity says whether a customer asset can pay out now. A claim (say, a
// receivable from a failed provider's estate) may take years to collect, so the
// coverage report keeps it apart and never counts it as backing.
type Liquidity string

// Liquidity values.
const (
	LiquidityLiquid Liquidity = "liquid" // cash or a balance the operator can use now
	LiquidityClaim  Liquidity = "claim"  // a claim that may take years to collect
)

// Valid reports whether l is liquid or claim.
func (l Liquidity) Valid() bool { return l == LiquidityLiquid || l == LiquidityClaim }

// CheckLiquidity refuses a claim on anything but an asset: liquidity says how
// fast an asset pays out, and liabilities or income accounts have no such
// meaning for the coverage report.
func CheckLiquidity(t AccountType, l Liquidity) error {
	if l == LiquidityClaim && t != AccountAsset {
		return fmt.Errorf("%w: account type is %s", ErrLiquidityNotAsset, t)
	}
	return nil
}

// DefaultFundClass is the fund class of an account when the client does not
// choose one: liabilities are customer, everything else is own. Conservative
// for the coverage report — every obligation counts as owed to customers, and
// no asset backs them until an operator marks it customer.
func DefaultFundClass(t AccountType) FundClass {
	if t == AccountLiability {
		return FundCustomer
	}
	return FundOwn
}

// ---- Entities ---------------------------------------------------------------

// Ledger is an isolated chart of accounts within a tenant.
type Ledger struct {
	ID          uuid.UUID         `json:"id"`
	TenantID    uuid.UUID         `json:"tenant_id"`
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Environment string            `json:"environment"` // "sandbox" | "live"
	Metadata    map[string]string `json:"metadata,omitempty"`
	// MetadataPolicy is the allowlist of metadata keys its transactions,
	// holds and accounts may carry (see metadata.go).
	MetadataPolicy MetadataPolicy `json:"metadata_policy"`
	// RequireFXQuote refuses a transaction in more than one asset, and a
	// transfer between ledgers that moves more than one, unless an FX quote
	// prices it (ADR-018).
	RequireFXQuote bool `json:"require_fx_quote"`
	// LossAllocation is the tenant's rule for sharing a provider's loss
	// (ADR-020 §6). Empty means never configured: there is no default, and the
	// owner matrix is refused until it is set.
	LossAllocation LossAllocation `json:"loss_allocation,omitempty"`
	// StaleMovementAfter is how long a movement may stay open before the
	// sweeper reports it stale (ADR-019 §8). Zero turns the check off.
	StaleMovementAfter time.Duration `json:"stale_movement_after,omitempty"`
	// AutoApproveReconciliation lets the reconciliation rule approve the
	// adjustment requests it covers (AutoApproves, 6.20).
	AutoApproveReconciliation bool `json:"auto_approve_reconciliation"`
	// StepUpThresholds asks a person for a fresh TOTP elevation before posting
	// at or above these amounts (ADR-030). Empty is off.
	StepUpThresholds StepUpThresholds `json:"step_up_thresholds,omitempty"`
	CreatedAt        time.Time        `json:"created_at"`
}

// Account holds balances per asset and receives postings.
type Account struct {
	ID            uuid.UUID     `json:"id"`
	TenantID      uuid.UUID     `json:"tenant_id"`
	LedgerID      uuid.UUID     `json:"ledger_id"`
	Name          string        `json:"name"`
	Path          string        `json:"path"` // colon-namespaced, unique within the ledger
	Type          AccountType   `json:"type"`
	NormalBalance NormalBalance `json:"normal_balance"`
	Status        string        `json:"status"` // AccountActive | AccountFrozen | AccountClosed
	// AllowNegative lets a posting take the available balance below zero.
	AllowNegative bool `json:"allow_negative"`
	// FundClass says whether the account holds customer funds (see Coverage).
	FundClass FundClass `json:"fund_class"`
	// Liquidity says whether a customer asset is cash that can back what is
	// owed now or a claim that may take years (see Coverage). Only assets may be
	// claims.
	Liquidity Liquidity `json:"liquidity"`
	// Transit marks an account whose postings make up the transit of the
	// movements that tag them (ADR-019). Set at creation, never changed.
	Transit bool `json:"transit"`
	// Suspense marks an account that parks money not yet identified
	// (unidentified deposits). The period close checklist reports the age of
	// its balance (6.19). It changes nothing else.
	Suspense bool `json:"suspense"`
	// Provider is the counterparty the account is with (custody, receivable,
	// payable of that provider), lower-case. A stored attribute, set at creation
	// and never changed (6.6): the provider views read it, never the path.
	Provider string `json:"provider,omitempty"`
	// ClaimProvider marks a holder's provider_claim account (ADR-020 §4): the
	// portion of the holder frozen with that provider. Never both with Provider.
	ClaimProvider string `json:"claim_provider,omitempty"`
	// FreezeMode, FreezeReason and FreezeCaseRef describe the freeze in force;
	// all three are empty unless Status is frozen. A freeze made with a bare
	// PATCH has mode all and no reason.
	FreezeMode    FreezeMode `json:"freeze_mode,omitempty"`
	FreezeReason  string     `json:"freeze_reason,omitempty"`
	FreezeCaseRef string     `json:"freeze_case_ref,omitempty"`
	// Postable is derived, never stored: false when another account of the
	// ledger lives under this one's path (see IsDescendantPath). Such an
	// aggregate account cannot receive postings or holds.
	Postable  bool              `json:"postable"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
}

// Posting is one leg of a transaction: a signed movement on an account.
type Posting struct {
	ID        uuid.UUID    `json:"id"`
	AccountID uuid.UUID    `json:"account_id"`
	Direction Direction    `json:"direction"`
	Amount    money.Amount `json:"amount"`
}

// Transaction is a balanced set of postings.
type Transaction struct {
	ID             uuid.UUID         `json:"id"`
	TenantID       uuid.UUID         `json:"tenant_id"`
	LedgerID       uuid.UUID         `json:"ledger_id"`
	Reference      string            `json:"reference,omitempty"`
	Description    string            `json:"description,omitempty"`
	IdempotencyKey string            `json:"idempotency_key"`
	Status         TransactionStatus `json:"status"`
	EffectiveAt    time.Time         `json:"effective_at"`
	// EffectiveAtProvided records whether the client explicitly supplied
	// effective_at in the request (vs. it being defaulted server-side). It is
	// part of the idempotency fingerprint (R-008): reusing a key with a
	// different — or newly present/absent — effective_at is a conflict, not a
	// silent replay. Not persisted to the wire (json:"-").
	EffectiveAtProvided bool       `json:"-"`
	PostedAt            *time.Time `json:"posted_at,omitempty"`
	// HoldID, when set on creation, names an active hold this transaction
	// settles: it is captured in the same database transaction, before the
	// overdraft check, so the payment may spend the funds it reserved.
	// Persisted on the hold (captured_transaction_id), not here.
	HoldID       *uuid.UUID `json:"hold_id,omitempty"`
	ReversedByID *uuid.UUID `json:"reversed_by,omitempty"` // set on the original when reversed
	ReversesID   *uuid.UUID `json:"reverses,omitempty"`    // set on the reversal, points at the original
	// Reversal is the effective reversal state, read on demand (6.12); nil
	// when not read.
	Reversal *ReversalState `json:"-"`
	// AdjustsPeriodID marks an adjustment: the closed accounting period of
	// the ledger it corrects (see CheckPeriod).
	AdjustsPeriodID *uuid.UUID `json:"adjusts_period_id,omitempty"`
	// PostingGroupID marks a member of a posting group (ADR-013).
	PostingGroupID *uuid.UUID `json:"posting_group_id,omitempty"`
	// PostingRuleID marks an entry booked from a posting rule (ADR-014).
	PostingRuleID *uuid.UUID `json:"posting_rule_id,omitempty"`
	// TransferID marks a side of a transfer between ledgers (ADR-015).
	TransferID *uuid.UUID `json:"transfer_id,omitempty"`
	// Movement is the staged movement this entry was written under and the
	// stage it was written in (ADR-019). Immutable and covered by entry_hash.
	Movement  *MovementRef      `json:"movement,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	Postings  []Posting         `json:"postings"`
	CreatedAt time.Time         `json:"created_at"`
	// FrozenOverrideReason, when set on creation, lets the transaction touch
	// frozen accounts (never closed ones); the store audits each use. Part of
	// the request fingerprint, not persisted on the row.
	FrozenOverrideReason string `json:"-"`
}

// Entry is a posting as seen from an account's statement: the leg plus its
// transaction context.
type Entry struct {
	ID            uuid.UUID    `json:"id"`
	TransactionID uuid.UUID    `json:"transaction_id"`
	AccountID     uuid.UUID    `json:"account_id"`
	Direction     Direction    `json:"direction"`
	Amount        money.Amount `json:"amount"`
	CreatedAt     time.Time    `json:"created_at"`
}

// Hold reserves funds on an account until captured or released.
type Hold struct {
	ID             uuid.UUID    `json:"id"`
	TenantID       uuid.UUID    `json:"tenant_id"`
	LedgerID       uuid.UUID    `json:"ledger_id"`
	AccountID      uuid.UUID    `json:"account_id"`
	IdempotencyKey string       `json:"idempotency_key"`
	Amount         money.Amount `json:"amount"`
	Status         HoldStatus   `json:"status"`
	ExpiresAt      time.Time    `json:"expires_at"`
	// ExpiresAtProvided records whether the client explicitly supplied
	// expires_at (vs. the default TTL). Part of the idempotency fingerprint
	// (R-008); not persisted to the wire (json:"-").
	ExpiresAtProvided     bool       `json:"-"`
	CapturedTransactionID *uuid.UUID `json:"captured_transaction_id,omitempty"`
	// Movement is the staged movement the hold belongs to and the stage it was
	// created in (ADR-019).
	Movement  *MovementRef      `json:"movement,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
}

// ErrHoldExpired: the hold reached expires_at. It no longer reserves funds
// and can be neither captured nor released.
var ErrHoldExpired = errors.New("domain: hold has expired")

// Due reports whether an active hold has reached expires_at and must move to
// expired. expires_at itself is the first expired instant.
func (h Hold) Due(now time.Time) bool {
	return h.Status == HoldActive && !now.Before(h.ExpiresAt)
}

// CheckNotExpired rejects settling (capture, release) a hold that expired,
// whether or not the sweeper has already moved it to expired.
func (h Hold) CheckNotExpired(now time.Time) error {
	if h.Status == HoldExpired || h.Due(now) {
		return fmt.Errorf("%w: hold %s expired at %s", ErrHoldExpired, h.ID, h.ExpiresAt.UTC().Format(time.RFC3339))
	}
	return nil
}

// Balance is the per-asset running balance of an account, maintained
// transactionally alongside postings.
type Balance struct {
	Asset          string `json:"asset"`
	PostedDebits   int64  `json:"posted_debits"`
	PostedCredits  int64  `json:"posted_credits"`
	PendingDebits  int64  `json:"pending_debits"`
	PendingCredits int64  `json:"pending_credits"`
	Held           int64  `json:"held"`
	Version        int64  `json:"version"`
}

// PostedNet returns the net posted balance signed by the normal balance side.
func (b Balance) PostedNet(nb NormalBalance) int64 {
	if nb == NormalDebit {
		return b.PostedDebits - b.PostedCredits
	}
	return b.PostedCredits - b.PostedDebits
}

// PendingNet returns the net pending (draft) balance signed by the normal
// balance side.
func (b Balance) PendingNet(nb NormalBalance) int64 {
	if nb == NormalDebit {
		return b.PendingDebits - b.PendingCredits
	}
	return b.PendingCredits - b.PendingDebits
}

// Available is what can be spent right now: posted net minus active holds.
func (b Balance) Available(nb NormalBalance) int64 {
	return b.PostedNet(nb) - b.Held
}

// StatementEntry is one line of an account statement: a posting with its
// transaction context and the running balance after it.
type StatementEntry struct {
	PostingID     uuid.UUID
	TransactionID uuid.UUID
	Reference     string
	Direction     Direction
	Amount        money.Amount
	EffectiveAt   time.Time
	// AccountID and AccountPath name the leaf the posting hit: on a parent
	// account's statement they tell the entries of its subtree apart.
	AccountID   uuid.UUID
	AccountPath string
	// Running is the balance after this entry, signed by the account's
	// normal balance side.
	Running int64
}

// AssetBalance is a per-asset signed balance snapshot.
type AssetBalance struct {
	Asset string
	Units int64 // signed by the account's normal balance side
}

// Statement is the account statement over a period: opening balance before
// From, the entries within [From, To] with running balances, and the closing
// balance at To.
type Statement struct {
	Account Account
	From    time.Time
	To      time.Time
	Opening []AssetBalance
	Closing []AssetBalance
	Entries []StatementEntry
}

// SignRaw converts a raw debit-minus-credit sum into a balance signed by the
// account's normal side: debit-normal accounts grow with debits, credit-normal
// accounts grow with credits.
func SignRaw(nb NormalBalance, raw int64) int64 {
	if nb == NormalDebit {
		return raw
	}
	return -raw
}

// RunningBalance composes the opening raw sum (debits-credits before the
// period) with the cumulative raw sum up to a statement line, signed by the
// account's normal balance.
func RunningBalance(nb NormalBalance, openingRaw, cumulativeRaw int64) int64 {
	return SignRaw(nb, openingRaw+cumulativeRaw)
}

// ---- Provider positions ------------------------------------------------------

// ProviderAccountBalance is one account/asset aggregate used to compute
// counterparty (provider) positions. Raw sums come from account_balances.
type ProviderAccountBalance struct {
	AccountID     uuid.UUID
	Path          string
	Type          AccountType
	Metadata      map[string]string
	Provider      string
	Asset         string
	PostedDebits  int64
	PostedCredits int64
}

// ProviderAssetPosition is the net position against one provider in one asset.
type ProviderAssetPosition struct {
	Asset string
	// Net is the signed raw sum (debits - credits) across the provider's
	// accounts: positive means the counterparty holds value for us
	// (they_owe_us), negative means we owe them.
	Net      int64
	Accounts []uuid.UUID
}

// ProviderPosition groups the per-asset positions of one provider.
type ProviderPosition struct {
	Provider  string
	Positions []ProviderAssetPosition
}

// ProviderOf INFERS the counterparty of an account from its name. Since 6.6 it
// is only a default: the migration that added accounts.provider used it for the
// accounts that existed, and CreateAccount uses it when the client names no
// provider (never for a transit account). Everything that reads a provider reads
// Account.Provider. metadata.provider
// wins as an explicit override; otherwise the account path must follow the
// convention <type>:provider:<name>:... (":" or "/" both accepted as
// separators, e.g. "assets:provider:acmepay:usd" or
// "liabilities/provider/nordpay/mxn"). The bool reports whether the account
// identifies a provider at all.
func ProviderOf(path string, metadata map[string]string) (string, bool) {
	if p := strings.TrimSpace(metadata["provider"]); p != "" {
		return strings.ToLower(p), true
	}
	segs := strings.FieldsFunc(path, func(r rune) bool { return r == ':' || r == '/' })
	for i := 0; i+1 < len(segs); i++ {
		if strings.EqualFold(segs[i], "provider") && segs[i+1] != "" {
			return strings.ToLower(segs[i+1]), true
		}
	}
	return "", false
}

// TrialBalanceRow is one account/asset aggregate of the trial balance.
type TrialBalanceRow struct {
	AccountID   uuid.UUID
	AccountName string
	AccountType AccountType
	Asset       string
	Debits      int64
	Credits     int64
}

// TrialBalanceTotal is the per-asset grand total of the trial balance.
type TrialBalanceTotal struct {
	Asset    string
	Debits   int64
	Credits  int64
	Balanced bool
}

// TrialBalance is the ledger-wide accounting sanity report.
type TrialBalance struct {
	LedgerID uuid.UUID
	From     *time.Time // set for a period report: only movements in [From, AsOf]
	AsOf     time.Time
	Rows     []TrialBalanceRow
	Totals   []TrialBalanceTotal
}

// ConsolidatedRow is a trial balance row tagged with its ledger.
type ConsolidatedRow struct {
	LedgerID uuid.UUID
	TrialBalanceRow
}

// ConsolidatedTrialBalance is the trial balance of several ledgers of a
// tenant added together with the due accounts of their ledger transfers taken
// out (6.23): Eliminated lists those rows, and Totals sum the rest.
type ConsolidatedTrialBalance struct {
	LedgerIDs  []uuid.UUID
	From       *time.Time
	AsOf       time.Time
	Rows       []ConsolidatedRow
	Eliminated []ConsolidatedRow
	Totals     []TrialBalanceTotal
}

// BalanceDiscrepancy is one (account, asset) where the derived
// account_balances row disagrees with the totals recomputed from postings
// and active holds.
// An empty slice of these means account_balances is consistent with its
// source of truth.
type BalanceDiscrepancy struct {
	AccountID              uuid.UUID
	Asset                  string
	ComputedPostedDebits   int64
	StoredPostedDebits     int64
	ComputedPostedCredits  int64
	StoredPostedCredits    int64
	ComputedPendingDebits  int64
	StoredPendingDebits    int64
	ComputedPendingCredits int64
	StoredPendingCredits   int64
	ComputedHeld           int64
	StoredHeld             int64
}

// ChainHead is the last link of a ledger's journal hash chain: what an anchor
// publishes. An empty ledger has JournalNumber 0 and the genesis hash (32 zero
// bytes) as EntryHash, so an anchor taken before the first posting still pins
// the chain's start.
type ChainHead struct {
	TenantID      uuid.UUID
	LedgerID      uuid.UUID
	JournalNumber int64
	EntryHash     []byte
	PostedAt      *time.Time // nil for an empty ledger
}

// ChainBreak is one broken link found by recomputing a ledger's hash chain.
// Problem is journal_gap, prev_hash, entry_hash or unchained (see migration
// 0014); Stored/Expected are the hashes compared, when the problem is one.
type ChainBreak struct {
	JournalNumber *int64
	TransactionID uuid.UUID
	Problem       string
	Stored        []byte
	Expected      []byte
}

// ---- Coverage ------------------------------------------------------------------

// CoverageRow compares, for one asset of a ledger, the posted balance of the
// liquid customer-class asset accounts (the funds that back customer money)
// with the posted balance of the customer-class liability accounts (what is
// owed to customers). Both are signed by the account type, not by
// normal_balance: an asset is worth debits - credits, a liability credits -
// debits, whatever contra setup an account has. Drafts and holds do not count.
//
// Liabilities adds only the liability accounts with a positive balance: one in
// the red (allow_negative) is a debt of that customer to the operator, not
// money that backs what the others are owed, so it is reported apart —
// Receivables is the sum of those negative balances (as a positive number) and
// NegativeAccounts how many there are. Assets are signed as they are: a
// customer-class asset in the red still lowers the backing.
//
// Claims is the balance of the customer-class asset accounts marked claim
// (see Liquidity): money that may take years to collect. It is reported apart
// and never counts as backing.
type CoverageRow struct {
	Asset            string
	Assets           int64
	Liabilities      int64
	Receivables      int64
	NegativeAccounts int64
	Claims           int64
}

// Covered reports whether the customer assets reach the customer liabilities.
func (c CoverageRow) Covered() bool { return c.Assets >= c.Liabilities }

// Shortfall is what the customer assets lack to cover the liabilities; zero
// when covered.
func (c CoverageRow) Shortfall() int64 {
	if c.Covered() {
		return 0
	}
	return c.Liabilities - c.Assets
}

// ---- Asset registry ----------------------------------------------------------

// DefaultAssetExponent is used for assets not present in the registry.
const DefaultAssetExponent = 2

// assetExponents maps asset codes to their display exponent (decimal places).
// Amounts are always stored in minor units; the exponent only matters at the
// presentation boundary.
var assetExponents = map[string]int{
	"USD": 2, "EUR": 2, "MXN": 2, "DOP": 2, "GTQ": 2, "COP": 2, "PEN": 2,
	"JPY": 0, "CLP": 0,
	"USDC": 6, "USDT": 6,
	"BTC": 8,
}

// AssetExponent returns the display exponent for an asset code.
func AssetExponent(code string) int {
	if exp, ok := assetExponents[code]; ok {
		return exp
	}
	return DefaultAssetExponent
}

// ---- Rules -------------------------------------------------------------------

// Domain rule violations.
var (
	ErrTooFewPostings    = errors.New("domain: a transaction requires at least two postings")
	ErrNonPositiveAmount = errors.New("domain: posting amounts must be greater than zero")
	ErrInvalidDirection  = errors.New("domain: posting direction must be DEBIT or CREDIT")
	ErrUnbalanced        = errors.New("domain: debits do not equal credits")
	ErrNotPosted         = errors.New("domain: only posted transactions can be reversed")
	ErrAlreadyReversed   = errors.New("domain: transaction is already reversed")
	ErrAccountInactive   = errors.New("domain: account is not active")
	ErrOverdraft         = errors.New("domain: available balance would go negative")
	ErrNotPostable       = errors.New("domain: account has child accounts and cannot receive postings")
	ErrParentHasActivity = errors.New("domain: parent account already has postings or active holds")
	ErrAccountClosed     = errors.New("domain: a closed account cannot be changed")
	ErrAccountNotEmpty   = errors.New("domain: only an empty account can be closed")
	ErrLiquidityNotAsset = errors.New("domain: liquidity claim applies to asset accounts only")
)

// PathSeparator splits an account path into tree levels.
const PathSeparator = ":"

// AncestorPaths returns every path the given one lives under, shortest first:
// "assets:cash:usd" -> ["assets", "assets:cash"]. A root path has none. Only
// ":" separates levels; other characters ("/", ".") are part of the name.
func AncestorPaths(path string) []string {
	var out []string
	for i := 0; i < len(path); i++ {
		if path[i] == PathSeparator[0] && i > 0 {
			out = append(out, path[:i])
		}
	}
	return out
}

// IsDescendantPath reports whether child lives under parent in the account
// tree, at any depth.
func IsDescendantPath(parent, child string) bool {
	return parent != "" && strings.HasPrefix(child, parent+PathSeparator)
}

// Leaves drops every account that has a descendant in accts: only leaves are
// postable.
func Leaves(accts []Account) []Account {
	var out []Account
	for _, a := range accts {
		leaf := true
		for _, b := range accts {
			if IsDescendantPath(a.Path, b.Path) {
				leaf = false
				break
			}
		}
		if leaf {
			out = append(out, a)
		}
	}
	return out
}

// CheckPostable rejects postings and holds on an aggregate (parent) account.
func (a Account) CheckPostable() error {
	if !a.Postable {
		return fmt.Errorf("%w: account %s (%s) has child accounts; post to one of them", ErrNotPostable, a.ID, a.Path)
	}
	return nil
}

// AggregateBalances sums per-asset balance rows of a subtree into one row per
// asset, sorted by asset. Version is the sum of the members' versions, so it
// still grows with every change anywhere in the subtree.
func AggregateBalances(rows []Balance) []Balance {
	idx := make(map[string]int, len(rows))
	var out []Balance
	for _, r := range rows {
		i, ok := idx[r.Asset]
		if !ok {
			i = len(out)
			idx[r.Asset] = i
			out = append(out, Balance{Asset: r.Asset})
		}
		out[i].PostedDebits += r.PostedDebits
		out[i].PostedCredits += r.PostedCredits
		out[i].PendingDebits += r.PendingDebits
		out[i].PendingCredits += r.PendingCredits
		out[i].Held += r.Held
		out[i].Version += r.Version
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Asset < out[j].Asset })
	return out
}

// CheckActive rejects a posting in direction d on a frozen account whose mode
// blocks it, and any posting on a closed one.
func (a Account) CheckActive(d Direction) error {
	return a.CheckMovable(false, d)
}

// CheckMovable is CheckActive with the frozen-account override: when
// frozenOverride is set a frozen account accepts the movement whatever its
// mode, a closed one never does.
func (a Account) CheckMovable(frozenOverride bool, d Direction) error {
	switch {
	case a.Status == AccountActive:
		return nil
	case a.Status == AccountFrozen && (frozenOverride || !a.FreezeMode.Blocks(d)):
		return nil
	case a.Status == AccountFrozen && a.FreezeMode != "" && a.FreezeMode != FreezeAll:
		return fmt.Errorf("%w: account %s is frozen for %s", ErrAccountInactive, a.ID, a.FreezeMode)
	}
	return fmt.Errorf("%w: account %s is %s", ErrAccountInactive, a.ID, a.Status)
}

// ReservingDirection is the direction of the postings that spend what a hold
// reserves: debits on a credit-normal account (a wallet), credits on a
// debit-normal one. A hold is refused whenever the freeze refuses it.
func (a Account) ReservingDirection() Direction {
	if a.NormalBalance == NormalCredit {
		return DirectionDebit
	}
	return DirectionCredit
}

// FreezeChange is one freeze or unfreeze applied to a whole subtree.
type FreezeChange struct {
	Unfreeze bool
	Mode     FreezeMode // freeze only
	Reason   string
	CaseRef  string
}

// Freeze returns the account frozen under c (or active again, for an
// unfreeze) and whether anything changed. A closed account is final and is
// left as it is. A freeze that finds the account frozen with the same mode,
// reason and case reference changes nothing, so a retry is a no-op; with a
// different mode or reason it replaces them.
func (a Account) Freeze(c FreezeChange) (Account, bool) {
	if a.Status == AccountClosed {
		return a, false
	}
	next := a
	if c.Unfreeze {
		next.Status, next.FreezeMode, next.FreezeReason, next.FreezeCaseRef = AccountActive, "", "", ""
	} else {
		next.Status, next.FreezeMode, next.FreezeReason, next.FreezeCaseRef = AccountFrozen, c.Mode, c.Reason, c.CaseRef
	}
	changed := next.Status != a.Status || next.FreezeMode != a.FreezeMode ||
		next.FreezeReason != a.FreezeReason || next.FreezeCaseRef != a.FreezeCaseRef
	return next, changed
}

// AccountUpdate is a partial change to an account's controls. A nil field is
// left as it is.
type AccountUpdate struct {
	Status        *string
	AllowNegative *bool
	FundClass     *FundClass
	Liquidity     *Liquidity
	Suspense      *bool
}

// Apply returns the account with u applied and whether anything changed.
//
// Closed is terminal: a closed account accepts no change (a request that
// changes nothing is still a no-op, so a retried close succeeds). Closing
// requires the account to be empty in every asset it has touched — zero
// posted net, no active holds and no draft amounts pending — because a closed
// account can never move again: whatever it still held, reserved or awaited
// would be stranded. balances are the account's rows, read after its row lock
// so no movement can land between this check and the commit.
//
// Lowering allow_negative on an account that is already below zero is
// allowed: the overdraft check only judges movements that lower the balance,
// so the account can be refilled but not taken further down.
//
// Only a postable (leaf) account can be changed: a parent receives no
// movements, so its status and policy would govern nothing.
func (a Account) Apply(u AccountUpdate, balances []Balance) (Account, bool, error) {
	next := a
	if u.Status != nil {
		next.Status = *u.Status
	}
	if u.AllowNegative != nil {
		next.AllowNegative = *u.AllowNegative
	}
	if u.FundClass != nil {
		next.FundClass = *u.FundClass
	}
	if u.Liquidity != nil {
		next.Liquidity = *u.Liquidity
	}
	if u.Suspense != nil {
		next.Suspense = *u.Suspense
	}
	if next.Status != a.Status {
		// A bare status change is a freeze of everything with no reason, or
		// the end of any freeze; modes and reasons come from Freeze.
		next.FreezeMode, next.FreezeReason, next.FreezeCaseRef = "", "", ""
		if next.Status == AccountFrozen {
			next.FreezeMode = FreezeAll
		}
	}
	if next.Status == a.Status && next.AllowNegative == a.AllowNegative && next.FundClass == a.FundClass && next.Liquidity == a.Liquidity &&
		next.Suspense == a.Suspense {
		return a, false, nil
	}
	if err := CheckLiquidity(a.Type, next.Liquidity); err != nil {
		return a, false, err
	}
	if !a.Postable {
		// Movements only ever check the leaf they land on, so a parent's
		// status or policy would govern nothing; coverage reads each
		// account's own balance rows, so a parent's fund class neither.
		return a, false, fmt.Errorf("%w: account %s (%s) has child accounts; change them instead",
			ErrNotPostable, a.ID, a.Path)
	}
	if a.Status == AccountClosed {
		return a, false, fmt.Errorf("%w: account %s is closed", ErrAccountClosed, a.ID)
	}
	if next.Status == AccountClosed {
		for _, b := range balances {
			switch {
			case b.PostedDebits != b.PostedCredits:
				return a, false, fmt.Errorf("%w: account %s has a posted balance of %d %s",
					ErrAccountNotEmpty, a.ID, b.PostedNet(a.NormalBalance), b.Asset)
			case b.Held != 0:
				return a, false, fmt.Errorf("%w: account %s has %d %s held by active holds",
					ErrAccountNotEmpty, a.ID, b.Held, b.Asset)
			case b.PendingDebits != 0 || b.PendingCredits != 0:
				return a, false, fmt.Errorf("%w: account %s has draft transactions pending in %s",
					ErrAccountNotEmpty, a.ID, b.Asset)
			}
		}
	}
	return next, true, nil
}

// BalanceDelta is the net effect of a transaction on one (account, asset)
// balance row.
type BalanceDelta struct {
	AccountID uuid.UUID
	Asset     string
	Debits    int64
	Credits   int64
}

// BalanceDeltas sums postings per (account, asset) and returns them sorted by
// account id, then asset. Every writer locks balance rows in this order, so
// two transactions touching the same accounts can never deadlock. Amounts are
// already bounded by ValidateBalanced's overflow check.
func BalanceDeltas(postings []Posting) []BalanceDelta {
	idx := make(map[[2]string]int, len(postings))
	var out []BalanceDelta
	for _, p := range postings {
		k := [2]string{p.AccountID.String(), p.Amount.Asset}
		i, ok := idx[k]
		if !ok {
			i = len(out)
			idx[k] = i
			out = append(out, BalanceDelta{AccountID: p.AccountID, Asset: p.Amount.Asset})
		}
		if p.Direction == DirectionDebit {
			out[i].Debits += p.Amount.Units
		} else {
			out[i].Credits += p.Amount.Units
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if c := strings.Compare(out[i].AccountID.String(), out[j].AccountID.String()); c != 0 {
			return c < 0
		}
		return out[i].Asset < out[j].Asset
	})
	return out
}

// CheckOverdraft enforces the account's overdraft policy for one balance row
// after a movement was applied. Only a movement that lowers the balance is
// judged, so a deposit is never rejected.
func CheckOverdraft(a Account, d BalanceDelta, after Balance) error {
	if a.AllowNegative || SignRaw(a.NormalBalance, d.Debits-d.Credits) >= 0 {
		return nil
	}
	if avail := after.Available(a.NormalBalance); avail < 0 {
		return fmt.Errorf("%w: account %s would have available %d %s", ErrOverdraft, a.ID, avail, d.Asset)
	}
	return nil
}

// ValidateBalanced enforces the central double-entry invariant over a set of
// postings: for EVERY asset, the sum of debits equals the sum of credits.
// It also requires at least two postings, strictly positive amounts, valid
// directions and asset codes, and detects int64 overflow while summing.
func ValidateBalanced(postings []Posting) error {
	if len(postings) < 2 {
		return fmt.Errorf("%w: got %d", ErrTooFewPostings, len(postings))
	}
	debits := make(map[string]money.Amount)
	credits := make(map[string]money.Amount)
	for i, p := range postings {
		if err := money.ValidateAssetCode(p.Amount.Asset); err != nil {
			return fmt.Errorf("posting %d: %w", i, err)
		}
		if p.Amount.Units <= 0 {
			return fmt.Errorf("%w: posting %d has amount %d", ErrNonPositiveAmount, i, p.Amount.Units)
		}
		var side map[string]money.Amount
		switch p.Direction {
		case DirectionDebit:
			side = debits
		case DirectionCredit:
			side = credits
		default:
			return fmt.Errorf("%w: posting %d has %q", ErrInvalidDirection, i, p.Direction)
		}
		current, ok := side[p.Amount.Asset]
		if !ok {
			current = money.Amount{Asset: p.Amount.Asset}
		}
		sum, err := current.Add(p.Amount)
		if err != nil {
			// money.ErrOverflow wrapped: the running sum exceeds int64.
			return fmt.Errorf("posting %d: %w", i, err)
		}
		side[p.Amount.Asset] = sum
	}
	for asset, d := range debits {
		c, ok := credits[asset]
		if !ok || c.Units != d.Units {
			return fmt.Errorf("%w: asset %s has debits %d and credits %d",
				ErrUnbalanced, asset, d.Units, c.Units)
		}
	}
	for asset, c := range credits {
		if _, ok := debits[asset]; !ok {
			return fmt.Errorf("%w: asset %s has credits %d and no debits",
				ErrUnbalanced, asset, c.Units)
		}
	}
	return nil
}

// ReversalScope narrows a reversal (6.12). The zero value is the full mirror.
type ReversalScope struct {
	// Amount, when set, reverses only that much of a single-asset original:
	// each side's postings are scaled pro rata (largest remainder), so a
	// deposit with a fee gives back the fee in the same proportion.
	Amount *money.Amount `json:"amount,omitempty"`
	// AccountOverrides moves a leg of the reversal onto another account
	// (original account -> replacement), e.g. a chargeback charged to another
	// account of the same holder. The ledger has no holder object (ADR-020), so
	// "same holder" is the caller's claim; the replacement must be in the same
	// ledger and movable like any posting.
	AccountOverrides map[uuid.UUID]uuid.UUID `json:"account_overrides,omitempty"`
}

// ReversalState is how much of a transaction is reversed and still in force:
// a reversal that was itself reversed (a dispute won) no longer counts. Status
// keeps the stored lifecycle ("reversed" stays once set); EffectiveStatus is
// posted, partially_reversed or reversed by the money.
type ReversalState struct {
	ReversedUnits   int64
	EffectiveStatus TransactionStatus
}

// NewReversalState judges reversed against the transaction's PostingTotal.
func NewReversalState(t Transaction, reversed int64) ReversalState {
	_, total, _ := PostingTotal(t)
	st := TransactionPartiallyReversed
	switch {
	case reversed <= 0:
		st = TransactionPosted
	case reversed >= total:
		st = TransactionReversed
	}
	return ReversalState{ReversedUnits: reversed, EffectiveStatus: st}
}

// Reversal errors (6.12).
var (
	ErrReversalAmount        = errors.New("domain: invalid partial reversal amount")
	ErrReversalExceedsRemain = errors.New("domain: reversal exceeds what is left to reverse")
	ErrReversalOverride      = errors.New("domain: account override does not name an account of the original")
)

// PostingTotal is the sum of a transaction's debit postings: the "size" a
// reversal is measured against. single reports one asset across all postings.
func PostingTotal(t Transaction) (asset string, units int64, single bool) {
	single = true
	for i, p := range t.Postings {
		if i == 0 {
			asset = p.Amount.Asset
		} else if p.Amount.Asset != asset {
			single = false
		}
		if p.Direction == DirectionDebit {
			units += p.Amount.Units
		}
	}
	return asset, units, single
}

// ApplyReversalScope narrows rev, the full mirror of original built by
// Reverse, to scope. reversed is how much of original is already reversed and
// in force (see the store's effective reversal); full reports that, after rev,
// nothing is left to reverse.
func ApplyReversalScope(rev *Transaction, original Transaction, scope ReversalScope, reversed int64) (full bool, err error) {
	asset, total, single := PostingTotal(original)
	units := total
	if scope.Amount != nil {
		if original.ReversesID != nil {
			return false, fmt.Errorf("%w: a reversal is only reversed in full", ErrReversalAmount)
		}
		if !single {
			return false, fmt.Errorf("%w: only a single-asset transaction is reversed in part", ErrReversalAmount)
		}
		if scope.Amount.Asset != asset || scope.Amount.Units <= 0 {
			return false, fmt.Errorf("%w: amount must be a positive %s amount", ErrReversalAmount, asset)
		}
		units = scope.Amount.Units
	}
	if units > total-reversed {
		return false, fmt.Errorf("%w: %d left, %d asked", ErrReversalExceedsRemain, total-reversed, units)
	}
	if units < total {
		rev.Postings = scalePostings(rev.Postings, units, total)
	}
	for from, to := range scope.AccountOverrides {
		hit := false
		for i := range rev.Postings {
			if rev.Postings[i].AccountID == from {
				rev.Postings[i].AccountID, hit = to, true
			}
		}
		if !hit {
			return false, fmt.Errorf("%w: %s", ErrReversalOverride, from)
		}
	}
	return reversed+units == total, nil
}

// scalePostings scales each side of postings from total to units with the
// largest-remainder method, so both sides still sum to units; legs that round
// to zero are dropped.
func scalePostings(postings []Posting, units, total int64) []Posting {
	out := make([]Posting, len(postings))
	copy(out, postings)
	for _, side := range []Direction{DirectionDebit, DirectionCredit} {
		var idx []int
		rem := map[int]int64{}
		left := units
		for i, p := range out {
			if p.Direction != side {
				continue
			}
			q, r := mulDiv(p.Amount.Units, units, total)
			out[i].Amount.Units, rem[i] = q, r
			left -= q
			idx = append(idx, i)
		}
		sort.SliceStable(idx, func(a, b int) bool { return rem[idx[a]] > rem[idx[b]] })
		for k := 0; left > 0; k, left = k+1, left-1 {
			out[idx[k]].Amount.Units++
		}
	}
	kept := out[:0]
	for _, p := range out {
		if p.Amount.Units > 0 {
			kept = append(kept, p)
		}
	}
	return kept
}

// mulDiv returns a*b/c and its remainder without overflowing int64.
func mulDiv(a, b, c int64) (int64, int64) {
	n := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	q, r := new(big.Int).QuoRem(n, big.NewInt(c), new(big.Int))
	return q.Int64(), r.Int64()
}

// ReversalReferencePrefix prefixes the reference and default idempotency key
// of reversal transactions.
const ReversalReferencePrefix = "reversal-of:"

// Reverse builds the mirror transaction that compensates a posted original:
// same postings with inverted directions, reference "reversal-of:<id>", and a
// link back to the original. The caller supplies the new transaction id and
// the clock so the function stays deterministic and pure.
func Reverse(original Transaction, reversalID uuid.UUID, now time.Time) (Transaction, error) {
	if original.ReversedByID != nil || original.Status == TransactionReversed {
		return Transaction{}, ErrAlreadyReversed
	}
	if original.Status != TransactionPosted {
		return Transaction{}, fmt.Errorf("%w: status is %q", ErrNotPosted, original.Status)
	}
	originalID := original.ID
	postedAt := now
	rev := Transaction{
		ID:             reversalID,
		TenantID:       original.TenantID,
		LedgerID:       original.LedgerID,
		Reference:      ReversalReferencePrefix + originalID.String(),
		IdempotencyKey: ReversalReferencePrefix + originalID.String(),
		Status:         TransactionPosted,
		EffectiveAt:    now,
		PostedAt:       &postedAt,
		ReversesID:     &originalID,
		CreatedAt:      now,
		Postings:       make([]Posting, len(original.Postings)),
	}
	for i, p := range original.Postings {
		id, err := uuid.NewV7()
		if err != nil {
			return Transaction{}, fmt.Errorf("domain: generate posting id: %w", err)
		}
		rev.Postings[i] = Posting{
			ID:        id,
			AccountID: p.AccountID,
			Direction: p.Direction.Opposite(),
			Amount:    p.Amount,
		}
	}
	return rev, nil
}
