// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/money"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// Page is a keyset-pagination request: an opaque (created_at, id) cursor plus
// a page size. Listings return rows strictly older than the cursor, newest
// first.
type Page struct {
	Cursor httpx.Cursor
	Limit  int
}

// LedgerRef names a ledger across tenants.
type LedgerRef struct {
	TenantID uuid.UUID
	ID       uuid.UUID
}

// HoldRef names a hold across tenants (the hold sweeper's work list).
type HoldRef struct {
	TenantID uuid.UUID
	ID       uuid.UUID
}

// MovementRef names a movement across tenants (the stale sweeper's work list).
type MovementRef struct {
	TenantID uuid.UUID
	ID       uuid.UUID
}

// AccountFilter narrows account listings.
type AccountFilter struct {
	LedgerID *uuid.UUID
	Type     *domain.AccountType
}

// MetadataMatch is an exact key/value match on a transaction's metadata.
type MetadataMatch struct {
	Key, Value string
}

// NewMetadataMatch builds the match from the two query parameters: both empty
// means no filter, one without the other is a validation error. The pair goes
// through the write-side metadata rules, so a value that could never have been
// stored (PII, too long) is refused instead of being searched for.
func NewMetadataMatch(key, value string) (*MetadataMatch, error) {
	if key == "" && value == "" {
		return nil, nil
	}
	if key == "" || value == "" {
		return nil, fmt.Errorf("%w: metadata_key and metadata_value go together", ErrValidation)
	}
	if err := domain.ValidateMetadata(map[string]string{key: value}); err != nil {
		return nil, err
	}
	return &MetadataMatch{Key: key, Value: value}, nil
}

// TransactionFilter narrows transaction listings. AccountID matches the
// transactions with a posting on that account or, for a parent account, on
// any account of its subtree.
type TransactionFilter struct {
	LedgerID  *uuid.UUID
	Status    *domain.TransactionStatus
	AccountID *uuid.UUID
	Metadata  *MetadataMatch
}

// MovementFilter narrows movement listings. Every field is optional; a movement
// must match all that are set.
type MovementFilter struct {
	LedgerID  *uuid.UUID
	Type      string
	Reference string
	// Statuses matches any of the listed statuses; empty means every status.
	Statuses []domain.MovementStatus
	// OpenedBefore and OpenedAfter bound opened_at, both exclusive.
	OpenedBefore, OpenedAfter *time.Time
}

// Store is the persistence port of the ledger engine. Every method is
// tenant-scoped and runs inside a single database transaction with RLS
// enforced (pgxutil.WithTenantTx); multi-step methods (transaction creation,
// balance application, outbox writes) are all-or-nothing.
type Store interface {
	CreateLedger(ctx context.Context, l domain.Ledger) error
	GetLedger(ctx context.Context, tenantID, id uuid.UUID) (domain.Ledger, error)
	ListLedgers(ctx context.Context, tenantID uuid.UUID, page Page) ([]domain.Ledger, error)
	// SetMetadataPolicy locks the ledger FOR UPDATE and, when the normalized
	// policy differs from the stored one, writes it with an audit row in the
	// same transaction. Movements and account creation read the policy under
	// the ledger's FOR KEY SHARE lock, so each is judged by the policy
	// committed before it.
	SetMetadataPolicy(ctx context.Context, tenantID, ledgerID uuid.UUID, p domain.MetadataPolicy) (domain.Ledger, error)
	// SetFXPolicy sets require_fx_quote the same way (ADR-018).
	// SetAdjustmentPolicy turns the reconciliation auto-approval rule on or
	// off, audited (6.20).
	SetAdjustmentPolicy(ctx context.Context, tenantID, ledgerID uuid.UUID, autoApprove bool) (domain.Ledger, error)
	SetFXPolicy(ctx context.Context, tenantID, ledgerID uuid.UUID, require bool) (domain.Ledger, error)
	// SetLossAllocation sets loss_allocation the same way (ADR-020 §6).
	SetLossAllocation(ctx context.Context, tenantID, ledgerID uuid.UUID, rule domain.LossAllocation) (domain.Ledger, error)
	// SetMovementPolicy sets stale_movement_after the same way (ADR-019 §8).
	SetMovementPolicy(ctx context.Context, tenantID, ledgerID uuid.UUID, staleAfter time.Duration) (domain.Ledger, error)
	// SetStepUpPolicy sets step_up_thresholds, audited (ADR-030).
	SetStepUpPolicy(ctx context.Context, tenantID, ledgerID uuid.UUID, t domain.StepUpThresholds) (domain.Ledger, error)
	// ProviderExposureData reads the ledger and its per-account posted sums,
	// now or asOf, with the fund_class and liquidity in force then: the input
	// of the exposure views (ADR-020).
	ProviderExposureData(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf *time.Time) (domain.Ledger, []domain.ExposureAccount, error)
	// ProviderTrace reads what the by_provider fold walks: the ledger's
	// accounts and the postings of its posted (or later reversed)
	// transactions in commit order, up to asOf on effective_at.
	ProviderTrace(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf *time.Time) (map[uuid.UUID]domain.TraceAccount, []domain.TracePosting, error)

	// CreateAccount inserts an account and returns it with its derived fields
	// (Postable) filled in.
	CreateAccount(ctx context.Context, a domain.Account) (domain.Account, error)
	GetAccount(ctx context.Context, tenantID, id uuid.UUID) (domain.Account, error)
	ListAccounts(ctx context.Context, tenantID uuid.UUID, filter AccountFilter, page Page) ([]domain.Account, error)
	// UpdateAccount locks the account row FOR UPDATE, applies u under
	// domain.Account.Apply and, when something changed, writes it together
	// with a ledger.account.updated outbox event. An update that changes
	// nothing returns the account untouched and emits nothing.
	UpdateAccount(ctx context.Context, tenantID, id uuid.UUID, u domain.AccountUpdate, now time.Time) (domain.Account, error)
	// FreezeSubtree applies c to the account and every account under its path
	// in one database transaction, locked in id order, with one audit row and
	// one ledger.account.updated event per account that changed. It returns
	// the subtree after the change.
	FreezeSubtree(ctx context.Context, tenantID, id uuid.UUID, c domain.FreezeChange, now time.Time) ([]domain.Account, error)
	// OnboardAccounts creates the accounts of specs (in order, parents first) that
	// the ledger does not have yet, in one transaction. One that exists with the
	// same shape is returned as is; with another shape it is ErrInvalidState and
	// nothing is created.
	OnboardAccounts(ctx context.Context, tenantID, ledgerID uuid.UUID, specs []domain.Account) ([]OnboardedAccount, error)
	// FreezeProvider applies c to every asset and liability account of the
	// ledger that identifies the provider (accounts.provider), under the same
	// locks and with the same audit and events as FreezeSubtree (6.26). A
	// provider with no accounts is ErrNotFound.
	FreezeProvider(ctx context.Context, tenantID, ledgerID uuid.UUID, provider string, c domain.FreezeChange, now time.Time) ([]domain.Account, error)
	// SweepHolder closes the holder whose parent account is id, moving what its
	// liability leaves hold to its dormant leaf in one transaction (ADR-020 §7).
	SweepHolder(ctx context.Context, tenantID, id uuid.UUID, c domain.FreezeChange, now time.Time) (DormantSweep, error)
	// InactiveHolders lists holders of the ledger with money whose balances have
	// not changed since before, oldest first, at most limit.
	InactiveHolders(ctx context.Context, tenantID, ledgerID uuid.UUID, before time.Time, limit int) ([]InactiveHolder, error)
	// ProviderCustody returns the one leaf, customer-class, liquid asset account
	// that identifies the provider (6.4): ErrNotFound with none, ErrInvalidState
	// with more than one.
	ProviderCustody(ctx context.Context, tenantID, ledgerID uuid.UUID, provider string) (domain.Account, error)
	GetBalances(ctx context.Context, tenantID, accountID uuid.UUID) (domain.Account, []domain.Balance, error)
	ListEntries(ctx context.Context, tenantID, accountID uuid.UUID, asset string, meta *MetadataMatch, page Page) ([]domain.Entry, error)

	// CreateTransaction persists a validated transaction. The bool result is
	// true when the idempotency key had already been used: the stored original
	// transaction is returned instead and nothing is written.
	CreateTransaction(ctx context.Context, t domain.Transaction) (domain.Transaction, bool, error)
	GetTransaction(ctx context.Context, tenantID, id uuid.UUID) (domain.Transaction, error)
	ListTransactions(ctx context.Context, tenantID uuid.UUID, filter TransactionFilter, page Page) ([]domain.Transaction, error)
	PostTransaction(ctx context.Context, tenantID, id uuid.UUID, now time.Time) (domain.Transaction, error)
	// DiscardTransaction moves a draft to discarded, releasing its pending
	// balance, with an audit row and a ledger.transaction.discarded event.
	DiscardTransaction(ctx context.Context, tenantID, id uuid.UUID, now time.Time) (domain.Transaction, error)
	ReverseTransaction(ctx context.Context, tenantID, id uuid.UUID, idempotencyKey, reason, frozenOverride string, metadata map[string]string, movement *domain.MovementRef, scope domain.ReversalScope, now time.Time) (domain.Transaction, bool, error)

	// CreateHold reserves funds. The bool result is true on idempotent replay.
	CreateHold(ctx context.Context, h domain.Hold) (domain.Hold, bool, error)
	CaptureHold(ctx context.Context, tenantID, id uuid.UUID, amount *money.Amount, transactionID *uuid.UUID, movement *domain.MovementRef, now time.Time) (domain.Hold, error)
	ReleaseHold(ctx context.Context, tenantID, id uuid.UUID, movement *domain.MovementRef, now time.Time) (domain.Hold, error)
	GetHold(ctx context.Context, tenantID, id uuid.UUID) (domain.Hold, error)
	// Posting group requests (maker-checker for large batches, 6.32). Create
	// takes the group built from the request, to check its accounts and compute
	// the request hash; Execute takes the builder that rebuilds it at execution.
	CreatePostingGroupRequest(ctx context.Context, r domain.PostingGroupRequest, g domain.PostingGroup) (domain.PostingGroupRequest, bool, error)
	GetPostingGroupRequest(ctx context.Context, tenantID, id uuid.UUID) (domain.PostingGroupRequest, error)
	ApprovePostingGroupRequest(ctx context.Context, tenantID, id uuid.UUID, approver string, requestHash []byte, now time.Time) (domain.PostingGroupRequest, error)
	ClosePostingGroupRequest(ctx context.Context, tenantID, id uuid.UUID, to domain.AdjustmentStatus, now time.Time) (domain.PostingGroupRequest, error)
	ExecutePostingGroupRequest(ctx context.Context, tenantID, id uuid.UUID, now time.Time, build func(payload []byte, now time.Time) (domain.PostingGroup, error)) (domain.PostingGroup, bool, error)
	// ExtendHold moves an active hold's expires_at forward in place. The bool is
	// true when expiresAt already was the hold's expiry (an idempotent replay).
	ExtendHold(ctx context.Context, tenantID, id uuid.UUID, expiresAt, now time.Time) (domain.Hold, bool, error)
	// DueHolds lists active holds past expires_at at now, across tenants.
	DueHolds(ctx context.Context, now time.Time, limit int) ([]HoldRef, error)
	// ProviderLedgers lists, across tenants, the ledgers that have accounts
	// naming a provider: the backing sweeper's work list.
	ProviderLedgers(ctx context.Context) ([]LedgerRef, error)
	// PublishBackingBreaks writes one ledger.provider_backing.broken event
	// per break and one ledger.provider_backing.checked event for the pass
	// (also with no breaks) to the outbox, in one tenant transaction.
	PublishBackingBreaks(ctx context.Context, tenantID, ledgerID uuid.UUID, breaks []domain.BackingBreak, now time.Time) error
	// ExpireHold moves one due hold to expired; false when it is no longer due.
	ExpireHold(ctx context.Context, tenantID, id uuid.UUID, now time.Time) (bool, error)
	// DueStaleMovements lists open movements past their ledger's
	// stale_movement_after and not yet reported, across tenants (ADR-019 §8).
	DueStaleMovements(ctx context.Context, now time.Time, limit int) ([]MovementRef, error)
	// MarkMovementStale reports one due movement stale; false when it no
	// longer is due.
	MarkMovementStale(ctx context.Context, tenantID, id uuid.UUID, now time.Time) (bool, error)

	// TrialBalance reports the current state (from account_balances) when
	// asOf is nil, or reconstructs the historical state by aggregating
	// postings with effective_at <= asOf.
	TrialBalance(ctx context.Context, tenantID, ledgerID uuid.UUID, from, asOf *time.Time) (domain.TrialBalance, error)

	// Statement builds the account statement for [from, to]: opening balance
	// before from, paged entries with running balances, and closing balance.
	Statement(ctx context.Context, tenantID, accountID uuid.UUID, from, to time.Time, meta *MetadataMatch, page Page) (domain.Statement, error)

	// ProviderAccountBalances returns the account/asset aggregates of every
	// asset- or liability-type account, read from account_balances.
	ProviderAccountBalances(ctx context.Context, tenantID, ledgerID uuid.UUID) ([]domain.ProviderAccountBalance, error)
	// FXConversionNets sums, per asset, the posted debits - credits of the
	// ledger's conversion accounts (those its fx posting groups cite).
	FXConversionNets(ctx context.Context, tenantID, ledgerID uuid.UUID) ([]domain.AssetNet, error)
	// IntercompanyDueAccounts lists the due accounts of every ledger transfer
	// of the tenant.
	IntercompanyDueAccounts(ctx context.Context, tenantID uuid.UUID) ([]uuid.UUID, error)

	// VerifyBalances recomputes balances from postings and returns the rows
	// where the derived account_balances table drifts from that source.
	VerifyBalances(ctx context.Context, tenantID, ledgerID uuid.UUID) ([]domain.BalanceDiscrepancy, error)

	// CreatePeriod appends an open period to its ledger; it must start where
	// the ledger's last period ends (domain.CheckNextPeriod).
	CreatePeriod(ctx context.Context, p domain.AccountingPeriod) (domain.AccountingPeriod, error)
	// ListPeriods pages through a ledger's periods, newest first.
	ListPeriods(ctx context.Context, tenantID, ledgerID uuid.UUID, page Page) ([]domain.AccountingPeriod, error)
	// TransitionPeriod locks the period FOR UPDATE, applies
	// domain.AccountingPeriod.Transition and, when the status changed, writes
	// it together with a period.transition audit row. A period that ends up
	// closed comes with its checklist, read under the lock; a hard close
	// refused by domain.PeriodChecklist.CheckClose changes nothing.
	TransitionPeriod(ctx context.Context, tenantID, id uuid.UUID, t domain.PeriodTransition, now time.Time) (domain.AccountingPeriod, *domain.PeriodChecklist, error)
	// PeriodChecklist reads what is still open for a period (6.19).
	PeriodChecklist(ctx context.Context, tenantID, id uuid.UUID, now time.Time) (domain.PeriodChecklist, error)
	// Coverage sums, per asset, the posted balances of the ledger's
	// customer-class asset and liability accounts, read from account_balances.
	// With asOf it rebuilds the report at that instant from postings with
	// effective_at <= asOf and the fund_class each account had then.
	Coverage(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf *time.Time) ([]domain.CoverageRow, error)
	// CreateCoverageSnapshot stores the coverage at asOf as an immutable,
	// hashed snapshot; Get and List read them back.
	CreateCoverageSnapshot(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf, now time.Time) (domain.CoverageSnapshot, error)
	GetCoverageSnapshot(ctx context.Context, tenantID, id uuid.UUID) (domain.CoverageSnapshot, error)
	// ListAuditLog returns the tenant's audit entries matching f in chain
	// order; VerifyAuditChain recomputes the tenant's audit hash chain.
	ListAuditLog(ctx context.Context, tenantID uuid.UUID, f audit.Filter) ([]audit.Entry, error)
	VerifyAuditChain(ctx context.Context, tenantID uuid.UUID) (audit.Head, []audit.Break, error)
	// ListCoverageSnapshots pages through a ledger's snapshots, newest first.
	ListCoverageSnapshots(ctx context.Context, tenantID, ledgerID uuid.UUID, page Page) ([]domain.CoverageSnapshot, error)

	// CreateAdjustmentRequest validates the proposed transaction against the
	// ledger (accounts, allowlist, periods) and stores the request, whose
	// request_hash the database computes. The bool result is true on an
	// idempotent replay of the same key and content.
	CreateAdjustmentRequest(ctx context.Context, r domain.AdjustmentRequest) (domain.AdjustmentRequest, bool, error)
	GetAdjustmentRequest(ctx context.Context, tenantID, id uuid.UUID) (domain.AdjustmentRequest, error)
	// ListAdjustmentRequests pages through a ledger's requests, newest first.
	ListAdjustmentRequests(ctx context.Context, tenantID, ledgerID uuid.UUID, status *domain.AdjustmentStatus, page Page) ([]domain.AdjustmentRequest, error)
	// ApproveAdjustmentRequest locks the request FOR UPDATE, applies
	// domain.AdjustmentRequest.Approve and writes the approval, the status
	// change and an audit row together.
	ApproveAdjustmentRequest(ctx context.Context, tenantID, id uuid.UUID, approver string, requestHash []byte, now time.Time) (domain.AdjustmentRequest, error)
	// CloseAdjustmentRequest rejects or cancels a request (domain
	// AdjustmentRequest.Close), audited.
	CloseAdjustmentRequest(ctx context.Context, tenantID, id uuid.UUID, to domain.AdjustmentStatus, now time.Time) (domain.AdjustmentRequest, error)
	// ExecuteAdjustmentRequest locks the request FOR UPDATE and, when it is
	// approved, writes its transaction through the CreateTransaction path and
	// links both, audited. An executed request returns its transaction with
	// the bool result true.
	ExecuteAdjustmentRequest(ctx context.Context, tenantID, id uuid.UUID, now time.Time) (domain.Transaction, bool, error)

	// CreateFXQuote stores an immutable FX quote (ADR-013).
	CreateFXQuote(ctx context.Context, q domain.FXQuote) (domain.FXQuote, error)
	GetFXQuote(ctx context.Context, tenantID, id uuid.UUID) (domain.FXQuote, error)
	// CreatePostingGroup writes the group and all its members in one database
	// transaction, judging the conversion legs against the cited quote first.
	// The bool result is true on an idempotent replay.
	CreatePostingGroup(ctx context.Context, g domain.PostingGroup) (domain.PostingGroup, bool, error)
	GetPostingGroup(ctx context.Context, tenantID, id uuid.UUID) (domain.PostingGroup, error)

	// CreatePostingRule publishes the next version of the rule for its ledger
	// and event type (ADR-014); fixed accounts must belong to the ledger.
	CreatePostingRule(ctx context.Context, r domain.PostingRule) (domain.PostingRule, error)
	GetPostingRule(ctx context.Context, tenantID, id uuid.UUID) (domain.PostingRule, error)
	// ListPostingRules pages through a ledger's rules, newest first,
	// optionally for one event type.
	ListPostingRules(ctx context.Context, tenantID, ledgerID uuid.UUID, eventType string, page Page) ([]domain.PostingRule, error)
	// BookPostingEvent replays the event stored under its key when the
	// request matches, or applies the rule version asked for (0 = latest) and
	// writes the resulting transaction and the event together. tmpl carries
	// every transaction field but the postings. The bool result reports a
	// replay.
	BookPostingEvent(ctx context.Context, ev domain.PostingEvent, requestedVersion int, tmpl domain.Transaction) (domain.PostingEvent, domain.Transaction, bool, error)
	GetPostingEvent(ctx context.Context, tenantID, id uuid.UUID) (domain.PostingEvent, domain.Transaction, error)

	// CreateLedgerTransfer writes both sides of a transfer between ledgers in
	// one database transaction (ADR-015). The bool result reports a replay.
	CreateLedgerTransfer(ctx context.Context, t domain.LedgerTransfer) (domain.LedgerTransfer, bool, error)
	GetLedgerTransfer(ctx context.Context, tenantID, id uuid.UUID) (domain.LedgerTransfer, error)
	// ReverseLedgerTransfer reverses both sides of a transfer in one database
	// transaction (6.22); amount, when set, reverses part of it. The bool
	// reports an idempotent replay.
	ReverseLedgerTransfer(ctx context.Context, tenantID, id uuid.UUID, idempotencyKey, reason, frozenOverride string, metadata map[string]string, amount *money.Amount, now time.Time) (domain.LedgerTransferReversal, bool, error)
	// IntercompanyTenants lists, across tenants, those that have ledger
	// transfers: the intercompany sweeper's work list.
	IntercompanyTenants(ctx context.Context) ([]uuid.UUID, error)
	// CheckIntercompany finds the tenant's transfers whose due accounts do not
	// eliminate and writes one ledger.intercompany.checked event with them to
	// the outbox, in one tenant transaction. It returns the breaks.
	CheckIntercompany(ctx context.Context, tenantID uuid.UUID, now time.Time) ([]domain.IntercompanyBreak, error)

	// OpenMovement stores a new movement (ADR-019), or returns the one already
	// opened under the same idempotency key when the request matches. The bool
	// result reports a replay.
	OpenMovement(ctx context.Context, m domain.Movement) (domain.Movement, bool, error)
	GetMovement(ctx context.Context, tenantID, id uuid.UUID) (domain.Movement, error)
	// ListMovements pages through the tenant's movements, newest first.
	ListMovements(ctx context.Context, tenantID uuid.UUID, filter MovementFilter, page Page) ([]domain.Movement, error)
	// SummarizeMovements sums the movements closed in [from, to) by type and
	// asset (ADR-019 §5); nil bounds are open.
	SummarizeMovements(ctx context.Context, tenantID uuid.UUID, ledgerID *uuid.UUID, from, to *time.Time) ([]domain.MovementSummaryRow, error)
	// CloseMovement makes the movement terminal with outcome, under its row
	// lock: releases its active holds, sets transit_residual when transit is
	// not zero and emits ledger.movement.closed (ADR-019 §2, §4). The same
	// outcome again returns the movement unchanged.
	CloseMovement(ctx context.Context, tenantID, id uuid.UUID, outcome domain.MovementStatus, now time.Time) (domain.Movement, error)
}
