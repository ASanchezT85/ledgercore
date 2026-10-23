// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

// Package app contains the application services (use cases) of the ledger
// engine. It validates inputs against the domain rules and orchestrates the
// persistence port; it knows nothing about HTTP or SQL.
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/money"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// DefaultHoldTTL is how long a hold lives when the client does not provide
// expires_at.
const DefaultHoldTTL = 7 * 24 * time.Hour

// Service exposes every ledger use case.
type Service struct {
	store Store
	now   func() time.Time
}

// NewService builds the application service on top of a persistence port.
func NewService(store Store) *Service {
	return &Service{store: store, now: func() time.Time { return time.Now().UTC() }}
}

func newID() (uuid.UUID, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.Nil, fmt.Errorf("generate id: %w", err)
	}
	return id, nil
}

// ---- Ledgers ------------------------------------------------------------------

// CreateLedgerInput carries the fields to create a ledger.
type CreateLedgerInput struct {
	Name        string
	Description string
	Environment string // from the token claims: "sandbox" | "live"
	Metadata    map[string]string
}

// CreateLedger creates a ledger in the caller's environment.
func (s *Service) CreateLedger(ctx context.Context, tenantID uuid.UUID, in CreateLedgerInput) (domain.Ledger, error) {
	if in.Name == "" || len(in.Name) > 255 {
		return domain.Ledger{}, fmt.Errorf("%w: name must be 1-255 characters", ErrValidation)
	}
	if err := domain.ValidateMetadata(in.Metadata); err != nil {
		return domain.Ledger{}, err
	}
	id, err := newID()
	if err != nil {
		return domain.Ledger{}, err
	}
	l := domain.Ledger{
		ID:          id,
		TenantID:    tenantID,
		Name:        in.Name,
		Description: in.Description,
		Environment: in.Environment,
		Metadata:    in.Metadata,
		CreatedAt:   s.now(),
	}
	if err := s.store.CreateLedger(ctx, l); err != nil {
		return domain.Ledger{}, err
	}
	return l, nil
}

// GetLedger fetches one ledger by id.
func (s *Service) GetLedger(ctx context.Context, tenantID, id uuid.UUID) (domain.Ledger, error) {
	return s.store.GetLedger(ctx, tenantID, id)
}

// SetMetadataPolicy replaces a ledger's metadata allowlists. A nil list
// removes that allowlist (any key accepted again); an empty one accepts no
// key. The change is audited in the same database transaction; setting the
// policy the ledger already has is a no-op. It only governs metadata written
// from then on: what is already stored is never re-judged.
func (s *Service) SetMetadataPolicy(ctx context.Context, tenantID, ledgerID uuid.UUID, p domain.MetadataPolicy) (domain.Ledger, error) {
	p, err := p.Normalize()
	if err != nil {
		return domain.Ledger{}, err
	}
	return s.store.SetMetadataPolicy(ctx, tenantID, ledgerID, p)
}

// SetFXPolicy turns a ledger's require_fx_quote on or off (ADR-018). It only
// governs movements written from then on. Audited; setting the value the
// ledger already has is a no-op.
func (s *Service) SetFXPolicy(ctx context.Context, tenantID, ledgerID uuid.UUID, require bool) (domain.Ledger, error) {
	return s.store.SetFXPolicy(ctx, tenantID, ledgerID, require)
}

// SetAdjustmentPolicy turns a ledger's reconciliation auto-approval rule on
// or off (6.20, ADR-029 addendum). Audited; setting the current value is a
// no-op.
func (s *Service) SetAdjustmentPolicy(ctx context.Context, tenantID, ledgerID uuid.UUID, autoApprove bool) (domain.Ledger, error) {
	return s.store.SetAdjustmentPolicy(ctx, tenantID, ledgerID, autoApprove)
}

// Coverage reports, per asset of a ledger, whether the customer-class asset
// accounts cover the customer-class liabilities (see domain.CoverageRow).
// With asOf it is the report as it stood then, with the fund_class in force
// then, so reclassifying an account later never rewrites a past report.
func (s *Service) Coverage(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf *time.Time) ([]domain.CoverageRow, error) {
	if asOf != nil {
		t := asOf.UTC().Truncate(time.Microsecond)
		asOf = &t
	}
	return s.store.Coverage(ctx, tenantID, ledgerID, asOf)
}

// CreateCoverageSnapshot freezes the coverage report at asOf (not in the
// future: later postings could still land before it).
func (s *Service) CreateCoverageSnapshot(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf time.Time) (domain.CoverageSnapshot, error) {
	now := s.now()
	if asOf.IsZero() || asOf.After(now) {
		return domain.CoverageSnapshot{}, fmt.Errorf("%w: as_of is required and must not be in the future", ErrValidation)
	}
	return s.store.CreateCoverageSnapshot(ctx, tenantID, ledgerID, asOf.UTC(), now.UTC())
}

// GetCoverageSnapshot reads one coverage snapshot.
func (s *Service) GetCoverageSnapshot(ctx context.Context, tenantID, id uuid.UUID) (domain.CoverageSnapshot, error) {
	return s.store.GetCoverageSnapshot(ctx, tenantID, id)
}

// ListAuditLog returns the tenant's audit entries matching f, oldest first.
func (s *Service) ListAuditLog(ctx context.Context, tenantID uuid.UUID, f audit.Filter) ([]audit.Entry, error) {
	return s.store.ListAuditLog(ctx, tenantID, f)
}

// VerifyAuditChain recomputes the tenant's audit hash chain.
func (s *Service) VerifyAuditChain(ctx context.Context, tenantID uuid.UUID) (audit.Head, []audit.Break, error) {
	return s.store.VerifyAuditChain(ctx, tenantID)
}

// ListCoverageSnapshots pages through a ledger's coverage snapshots, newest first.
func (s *Service) ListCoverageSnapshots(ctx context.Context, tenantID, ledgerID uuid.UUID, page Page) ([]domain.CoverageSnapshot, error) {
	return s.store.ListCoverageSnapshots(ctx, tenantID, ledgerID, page)
}

// ListLedgers pages through the tenant's ledgers, newest first.
func (s *Service) ListLedgers(ctx context.Context, tenantID uuid.UUID, page Page) ([]domain.Ledger, error) {
	return s.store.ListLedgers(ctx, tenantID, page)
}

// ---- Accounts -----------------------------------------------------------------

// CreateAccountInput carries the fields to create an account.
type CreateAccountInput struct {
	LedgerID      uuid.UUID
	Name          string
	Type          domain.AccountType
	NormalBalance domain.NormalBalance
	AllowNegative *bool             // nil: domain.DefaultAllowNegative(Type)
	FundClass     *domain.FundClass // nil: domain.DefaultFundClass(Type)
	Liquidity     *domain.Liquidity // nil: domain.LiquidityLiquid
	Transit       bool              // ADR-019: a transit account, fixed at creation
	Suspense      bool              // 6.19: parks unidentified money
	// Provider (6.6) names the counterparty the account is with. nil: inferred
	// from the name (domain.ProviderOf) unless the account is transit; "" says
	// none, whatever the name.
	Provider *string
	Metadata map[string]string
}

// CreateAccount creates an account inside an existing ledger. The account
// name doubles as its unique path within the ledger, and ":" in it places the
// account in the ledger's tree: creating "assets:cash" turns an existing
// "assets" into a non-postable aggregate, which is refused while "assets" has
// postings or active holds (domain.ErrParentHasActivity).
func (s *Service) CreateAccount(ctx context.Context, tenantID uuid.UUID, in CreateAccountInput) (domain.Account, error) {
	if in.Name == "" || len(in.Name) > 255 {
		return domain.Account{}, fmt.Errorf("%w: name must be 1-255 characters", ErrValidation)
	}
	if !in.Type.Valid() {
		return domain.Account{}, fmt.Errorf("%w: type must be one of asset|liability|equity|revenue|expense", ErrValidation)
	}
	if !in.NormalBalance.Valid() {
		return domain.Account{}, fmt.Errorf("%w: normal_balance must be DEBIT or CREDIT", ErrValidation)
	}
	if in.LedgerID == uuid.Nil {
		return domain.Account{}, fmt.Errorf("%w: ledger_id is required", ErrValidation)
	}
	if in.FundClass != nil && !in.FundClass.Valid() {
		return domain.Account{}, fmt.Errorf("%w: fund_class must be customer or own", ErrValidation)
	}
	liquidity := domain.LiquidityLiquid
	if in.Liquidity != nil {
		liquidity = *in.Liquidity
	}
	if !liquidity.Valid() {
		return domain.Account{}, fmt.Errorf("%w: liquidity must be liquid or claim", ErrValidation)
	}
	if err := domain.CheckLiquidity(in.Type, liquidity); err != nil {
		return domain.Account{}, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	if err := domain.ValidateMetadata(in.Metadata); err != nil {
		return domain.Account{}, err
	}
	id, err := newID()
	if err != nil {
		return domain.Account{}, err
	}
	allowNegative := domain.DefaultAllowNegative(in.Type)
	if in.AllowNegative != nil {
		allowNegative = *in.AllowNegative
	}
	fundClass := domain.DefaultFundClass(in.Type)
	if in.FundClass != nil {
		fundClass = *in.FundClass
	}
	provider := ""
	switch {
	case in.Provider != nil:
		provider = strings.ToLower(strings.TrimSpace(*in.Provider))
		if provider != "" && in.Transit {
			return domain.Account{}, fmt.Errorf("%w: a transit account cannot name a provider", ErrValidation)
		}
	case !in.Transit:
		provider, _ = domain.ProviderOf(in.Name, in.Metadata)
	}
	claimProvider := ""
	if provider == "" && !in.Transit {
		claimProvider, _ = domain.ClaimProviderOf(in.Name)
	}
	a := domain.Account{
		ID:            id,
		TenantID:      tenantID,
		LedgerID:      in.LedgerID,
		Name:          in.Name,
		Path:          in.Name,
		Provider:      provider,
		ClaimProvider: claimProvider,
		Type:          in.Type,
		NormalBalance: in.NormalBalance,
		Status:        domain.AccountActive,
		AllowNegative: allowNegative,
		FundClass:     fundClass,
		Liquidity:     liquidity,
		Transit:       in.Transit,
		Suspense:      in.Suspense,
		Metadata:      in.Metadata,
		CreatedAt:     s.now(),
	}
	return s.store.CreateAccount(ctx, a)
}

// GetAccount fetches one account by id.
func (s *Service) GetAccount(ctx context.Context, tenantID, id uuid.UUID) (domain.Account, error) {
	return s.store.GetAccount(ctx, tenantID, id)
}

// ListAccounts pages through the tenant's accounts, newest first.
func (s *Service) ListAccounts(ctx context.Context, tenantID uuid.UUID, filter AccountFilter, page Page) ([]domain.Account, error) {
	return s.store.ListAccounts(ctx, tenantID, filter, page)
}

// UpdateAccountInput carries the account controls a client may change. A nil
// field is left as it is; at least one must be set.
type UpdateAccountInput struct {
	Status        *string // active | frozen | closed
	AllowNegative *bool
	FundClass     *domain.FundClass // customer | own
	Liquidity     *domain.Liquidity // liquid | claim (claim: assets only)
	Suspense      *bool
}

// UpdateAccount changes an account's status, overdraft policy and/or fund
// class. Freezing
// waits for the postings already in flight on the account and blocks new ones
// until it commits; closing is final and requires an empty account (see
// domain.Account.Apply). The change emits ledger.account.updated.
//
// Naturally idempotent: the request states the target values, so a retry
// finds them already applied and is a no-op that emits nothing.
func (s *Service) UpdateAccount(ctx context.Context, tenantID, id uuid.UUID, in UpdateAccountInput) (domain.Account, error) {
	if in.Status == nil && in.AllowNegative == nil && in.FundClass == nil && in.Liquidity == nil && in.Suspense == nil {
		return domain.Account{}, fmt.Errorf("%w: at least one of status, allow_negative, fund_class, liquidity, suspense is required", ErrValidation)
	}
	if in.Liquidity != nil && !in.Liquidity.Valid() {
		return domain.Account{}, fmt.Errorf("%w: liquidity must be liquid or claim", ErrValidation)
	}
	if in.Status != nil && !domain.ValidAccountStatus(*in.Status) {
		return domain.Account{}, fmt.Errorf("%w: status must be one of active|frozen|closed", ErrValidation)
	}
	if in.FundClass != nil && !in.FundClass.Valid() {
		return domain.Account{}, fmt.Errorf("%w: fund_class must be customer or own", ErrValidation)
	}
	return s.store.UpdateAccount(ctx, tenantID, id, domain.AccountUpdate{
		Status:        in.Status,
		AllowNegative: in.AllowNegative,
		FundClass:     in.FundClass,
		Liquidity:     in.Liquidity,
		Suspense:      in.Suspense,
	}, s.now())
}

// FreezeInput carries a freeze or an unfreeze of a holder's subtree.
type FreezeInput struct {
	Mode    string // freeze only: all (default), debits or credits
	Reason  string // required, 1-MaxFreezeReason characters
	CaseRef string // optional, up to MaxFreezeCaseRef characters
}

// Bounds of the free text a freeze carries.
const (
	MaxFreezeReason  = 1024
	MaxFreezeCaseRef = 128
)

// FreezeAccount freezes the account and everything under it atomically (6.17).
// It works on a parent, which PATCH refuses. Naturally idempotent: a retry
// finds the subtree already frozen with the same mode and reason.
func (s *Service) FreezeAccount(ctx context.Context, tenantID, id uuid.UUID, in FreezeInput) ([]domain.Account, error) {
	mode := domain.FreezeMode(in.Mode)
	if in.Mode == "" {
		mode = domain.FreezeAll
	}
	if !mode.Valid() {
		return nil, fmt.Errorf("%w: mode must be one of all|debits|credits", ErrValidation)
	}
	return s.changeFreeze(ctx, tenantID, id, domain.FreezeChange{Mode: mode, Reason: in.Reason, CaseRef: in.CaseRef})
}

// UnfreezeAccount returns every frozen account of the subtree to active,
// whatever its mode. Closed accounts and active ones are left as they are.
func (s *Service) UnfreezeAccount(ctx context.Context, tenantID, id uuid.UUID, in FreezeInput) ([]domain.Account, error) {
	if in.Mode != "" {
		return nil, fmt.Errorf("%w: unfreeze takes no mode", ErrValidation)
	}
	return s.changeFreeze(ctx, tenantID, id, domain.FreezeChange{Unfreeze: true, Reason: in.Reason, CaseRef: in.CaseRef})
}

func (s *Service) changeFreeze(ctx context.Context, tenantID, id uuid.UUID, c domain.FreezeChange) ([]domain.Account, error) {
	if err := validateFreeze(c); err != nil {
		return nil, err
	}
	return s.store.FreezeSubtree(ctx, tenantID, id, c, s.now())
}

func validateFreeze(c domain.FreezeChange) error {
	if strings.TrimSpace(c.Reason) == "" || len(c.Reason) > MaxFreezeReason {
		return fmt.Errorf("%w: reason must be 1-%d characters", ErrValidation, MaxFreezeReason)
	}
	if len(c.CaseRef) > MaxFreezeCaseRef {
		return fmt.Errorf("%w: case_ref must be at most %d characters", ErrValidation, MaxFreezeCaseRef)
	}
	return nil
}

// FreezeProvider freezes every account of provider P in the ledger (custody,
// receivable, payable) in one transaction (6.26). Holders' wallets stay active:
// their money is a claim on the operator, not on P. Same modes, reason and case
// reference as FreezeAccount; the default mode is all.
func (s *Service) FreezeProvider(ctx context.Context, tenantID, ledgerID uuid.UUID, provider string, in FreezeInput) ([]domain.Account, error) {
	mode := domain.FreezeMode(in.Mode)
	if in.Mode == "" {
		mode = domain.FreezeAll
	}
	if !mode.Valid() {
		return nil, fmt.Errorf("%w: mode must be one of all|debits|credits", ErrValidation)
	}
	return s.changeProviderFreeze(ctx, tenantID, ledgerID, provider, domain.FreezeChange{Mode: mode, Reason: in.Reason, CaseRef: in.CaseRef})
}

// UnfreezeProvider returns every frozen account of provider P to active.
func (s *Service) UnfreezeProvider(ctx context.Context, tenantID, ledgerID uuid.UUID, provider string, in FreezeInput) ([]domain.Account, error) {
	if in.Mode != "" {
		return nil, fmt.Errorf("%w: unfreeze takes no mode", ErrValidation)
	}
	return s.changeProviderFreeze(ctx, tenantID, ledgerID, provider, domain.FreezeChange{Unfreeze: true, Reason: in.Reason, CaseRef: in.CaseRef})
}

func (s *Service) changeProviderFreeze(ctx context.Context, tenantID, ledgerID uuid.UUID, provider string, c domain.FreezeChange) ([]domain.Account, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return nil, fmt.Errorf("%w: provider is required", ErrValidation)
	}
	if err := validateFreeze(c); err != nil {
		return nil, err
	}
	return s.store.FreezeProvider(ctx, tenantID, ledgerID, provider, c, s.now())
}

// GetBalances returns the account plus one Balance row per asset it has
// touched. Available is derived from the account's normal balance.
func (s *Service) GetBalances(ctx context.Context, tenantID, accountID uuid.UUID) (domain.Account, []domain.Balance, error) {
	return s.store.GetBalances(ctx, tenantID, accountID)
}

// ListEntries pages through the postings that hit an account, newest first.
func (s *Service) ListEntries(ctx context.Context, tenantID, accountID uuid.UUID, asset string, meta *MetadataMatch, page Page) ([]domain.Entry, error) {
	if asset != "" {
		if err := money.ValidateAssetCode(asset); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrValidation, err)
		}
	}
	return s.store.ListEntries(ctx, tenantID, accountID, asset, meta, page)
}

// ---- Transactions ----------------------------------------------------------------

// PostingInput is one leg of a transaction as submitted by the client.
type PostingInput struct {
	AccountID uuid.UUID
	Direction domain.Direction
	Amount    money.Amount
}

// CreateTransactionInput carries the fields to create a transaction.
type CreateTransactionInput struct {
	LedgerID       uuid.UUID
	IdempotencyKey string
	Reference      string
	Description    string
	Status         domain.TransactionStatus // draft | posted (default posted)
	EffectiveAt    *time.Time
	Metadata       map[string]string
	Postings       []PostingInput
	HoldID         *uuid.UUID // optional hold captured by this (posted) transaction
	// Movement names the staged movement the transaction belongs to and the
	// stage it is written in (ADR-019); it requires status posted.
	Movement *domain.MovementRef
	// AdjustsPeriodID makes the transaction an adjustment of that closed
	// period of the ledger (see domain.CheckPeriod).
	AdjustsPeriodID *uuid.UUID
	// FrozenOverride, when set, is the reason (1-1024 characters) for recording
	// the transaction on frozen accounts. The caller checks the scope.
	FrozenOverride *string
}

// MaxFrozenOverrideReason bounds the reason a frozen override must carry.
const MaxFrozenOverrideReason = 1024

// validFrozenOverride checks the optional override reason and returns it ("" when absent).
func validFrozenOverride(reason *string) (string, error) {
	if reason == nil {
		return "", nil
	}
	if strings.TrimSpace(*reason) == "" || len(*reason) > MaxFrozenOverrideReason {
		return "", fmt.Errorf("%w: frozen_override.reason must be 1-%d characters", ErrValidation, MaxFrozenOverrideReason)
	}
	return *reason, nil
}

// CreateTransaction validates the double-entry invariant and persists the
// transaction atomically (postings + balances + outbox event + idempotency
// record in one database transaction). The bool result reports an idempotent
// replay.
func (s *Service) CreateTransaction(ctx context.Context, tenantID uuid.UUID, in CreateTransactionInput) (domain.Transaction, bool, error) {
	if in.IdempotencyKey == "" || len(in.IdempotencyKey) > 255 {
		return domain.Transaction{}, false, fmt.Errorf("%w: idempotency_key must be 1-255 characters", ErrValidation)
	}
	if in.LedgerID == uuid.Nil {
		return domain.Transaction{}, false, fmt.Errorf("%w: ledger_id is required", ErrValidation)
	}
	status := in.Status
	if status == "" {
		status = domain.TransactionPosted
	}
	if status != domain.TransactionDraft && status != domain.TransactionPosted {
		return domain.Transaction{}, false, fmt.Errorf("%w: status must be draft or posted", ErrValidation)
	}
	if in.HoldID != nil && status != domain.TransactionPosted {
		return domain.Transaction{}, false, fmt.Errorf("%w: hold_id requires status posted", ErrValidation)
	}
	if err := validMovementRef(in.Movement); err != nil {
		return domain.Transaction{}, false, err
	}
	if in.Movement != nil && status != domain.TransactionPosted {
		return domain.Transaction{}, false, fmt.Errorf("%w: movement requires status posted", ErrValidation)
	}
	override, err := validFrozenOverride(in.FrozenOverride)
	if err != nil {
		return domain.Transaction{}, false, err
	}
	if override != "" && status != domain.TransactionPosted {
		return domain.Transaction{}, false, fmt.Errorf("%w: frozen_override requires status posted", ErrValidation)
	}
	// Shape and PII here; the ledger's allowlist is checked by the store
	// before the row — and so the hash chain's canonical form — is written.
	if err := domain.ValidateMetadata(in.Metadata); err != nil {
		return domain.Transaction{}, false, err
	}

	postings, err := buildPostings(in.Postings)
	if err != nil {
		return domain.Transaction{}, false, err
	}
	now := s.now()
	id, err := newID()
	if err != nil {
		return domain.Transaction{}, false, err
	}
	t := domain.Transaction{
		ID:              id,
		TenantID:        tenantID,
		LedgerID:        in.LedgerID,
		Reference:       in.Reference,
		Description:     in.Description,
		IdempotencyKey:  in.IdempotencyKey,
		Status:          status,
		EffectiveAt:     now,
		Metadata:        in.Metadata,
		HoldID:          in.HoldID,
		Movement:        in.Movement,
		AdjustsPeriodID: in.AdjustsPeriodID,
		CreatedAt:       now,
		Postings:        postings,

		FrozenOverrideReason: override,
	}
	if in.EffectiveAt != nil {
		t.EffectiveAt = in.EffectiveAt.UTC()
		t.EffectiveAtProvided = true
	}
	if status == domain.TransactionPosted {
		postedAt := now
		t.PostedAt = &postedAt
	}
	return s.store.CreateTransaction(ctx, t)
}

// buildPostings assigns ids to the submitted legs and checks the central
// invariant: per asset, debits == credits.
func buildPostings(in []PostingInput) ([]domain.Posting, error) {
	if len(in) > 1000 {
		return nil, fmt.Errorf("%w: at most 1000 postings per transaction", ErrValidation)
	}
	out := make([]domain.Posting, len(in))
	for i, p := range in {
		pid, err := newID()
		if err != nil {
			return nil, err
		}
		out[i] = domain.Posting{ID: pid, AccountID: p.AccountID, Direction: p.Direction, Amount: p.Amount}
	}
	if err := domain.ValidateBalanced(out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetTransaction fetches one transaction with its postings.
func (s *Service) GetTransaction(ctx context.Context, tenantID, id uuid.UUID) (domain.Transaction, error) {
	return s.store.GetTransaction(ctx, tenantID, id)
}

// ListTransactions pages through transactions, newest first.
func (s *Service) ListTransactions(ctx context.Context, tenantID uuid.UUID, filter TransactionFilter, page Page) ([]domain.Transaction, error) {
	return s.store.ListTransactions(ctx, tenantID, filter, page)
}

// PostTransaction transitions a draft to posted, applying balances and
// emitting ledger.transaction.posted.
//
// R-008 note — naturally idempotent by design: post carries no request payload
// beyond the transaction id, and the operation is a pure state-machine
// transition (draft->posted). Re-posting an already-posted transaction is a
// no-op that returns it unchanged (see the store), so a retry can never
// double-apply balances or emit a duplicate event. There is therefore no
// idempotency key or request fingerprint to store: the transaction row itself
// is the idempotency record.
func (s *Service) PostTransaction(ctx context.Context, tenantID, id uuid.UUID) (domain.Transaction, error) {
	return s.store.PostTransaction(ctx, tenantID, id, s.now())
}

// DiscardTransaction moves a draft to the terminal status discarded (ADR-009),
// releasing its pending balance. Like post, it is naturally idempotent: an
// already-discarded transaction is returned unchanged.
func (s *Service) DiscardTransaction(ctx context.Context, tenantID, id uuid.UUID) (domain.Transaction, error) {
	return s.store.DiscardTransaction(ctx, tenantID, id, s.now())
}

// ReverseTransactionInput carries the optional reversal fields.
type ReverseTransactionInput struct {
	IdempotencyKey string // defaults to "reversal-of:<id>"
	Reason         string
	// FrozenOverride is the reason for reversing onto frozen accounts, if any.
	FrozenOverride *string
	// Metadata is copied onto the reversal, e.g. the settlement_id of the batch
	// the chargeback was deducted in. Checked against the ledger allowlist.
	Metadata map[string]string
	// Movement names the movement the reversal is written under and its stage
	// (ADR-019); a reversal does not inherit the original's. It is required when
	// the reversal touches a transit account.
	Movement *domain.MovementRef
	// Scope reverses only part of the original, or onto other accounts (6.12).
	Scope domain.ReversalScope
}

// ReverseTransaction creates and posts the mirror transaction, marks the
// original as reversed and emits ledger.transaction.reversed. It is idempotent
// by reversal idempotency key (R-008); the bool result reports an idempotent
// replay.
func (s *Service) ReverseTransaction(ctx context.Context, tenantID, id uuid.UUID, in ReverseTransactionInput) (domain.Transaction, bool, error) {
	if len(in.IdempotencyKey) > 255 {
		return domain.Transaction{}, false, fmt.Errorf("%w: idempotency_key must be at most 255 characters", ErrValidation)
	}
	if len(in.Reason) > 1024 {
		return domain.Transaction{}, false, fmt.Errorf("%w: reason must be at most 1024 characters", ErrValidation)
	}
	override, err := validFrozenOverride(in.FrozenOverride)
	if err != nil {
		return domain.Transaction{}, false, err
	}
	if err := domain.ValidateMetadata(in.Metadata); err != nil {
		return domain.Transaction{}, false, err
	}
	if err := validMovementRef(in.Movement); err != nil {
		return domain.Transaction{}, false, err
	}
	return s.store.ReverseTransaction(ctx, tenantID, id, in.IdempotencyKey, in.Reason, override, in.Metadata, in.Movement, in.Scope, s.now())
}

// ReverseLedgerTransferInput carries the optional fields of a pair reversal.
type ReverseLedgerTransferInput struct {
	IdempotencyKey string // defaults to "reversal-of:<transfer id>"; required for a partial reversal
	Reason         string
	// FrozenOverride is the reason for reversing onto frozen accounts, if any.
	FrozenOverride *string
	Metadata       map[string]string
	// Amount reverses only part of the transfer, in the source side's asset;
	// the target side is scaled by the same proportion (6.12).
	Amount *money.Amount
}

// ReverseLedgerTransfer reverses both sides of a transfer between ledgers in
// one call and one database transaction (6.22): a mirror per side, each linked
// to its side by reverses, full or partial. The bool result reports an
// idempotent replay.
func (s *Service) ReverseLedgerTransfer(ctx context.Context, tenantID, id uuid.UUID, in ReverseLedgerTransferInput) (domain.LedgerTransferReversal, bool, error) {
	if len(in.IdempotencyKey) > 240 {
		return domain.LedgerTransferReversal{}, false, fmt.Errorf("%w: idempotency_key must be at most 240 characters", ErrValidation)
	}
	if len(in.Reason) > 1024 {
		return domain.LedgerTransferReversal{}, false, fmt.Errorf("%w: reason must be at most 1024 characters", ErrValidation)
	}
	override, err := validFrozenOverride(in.FrozenOverride)
	if err != nil {
		return domain.LedgerTransferReversal{}, false, err
	}
	if err := domain.ValidateMetadata(in.Metadata); err != nil {
		return domain.LedgerTransferReversal{}, false, err
	}
	return s.store.ReverseLedgerTransfer(ctx, tenantID, id, in.IdempotencyKey, in.Reason, override, in.Metadata, in.Amount, s.now())
}

// ---- Accounting periods -----------------------------------------------------------

// CreatePeriodInput carries the fields to create an accounting period.
type CreatePeriodInput struct {
	LedgerID uuid.UUID
	Name     string
	StartsAt time.Time
	EndsAt   time.Time
}

// CreatePeriod appends an open period [StartsAt, EndsAt) to a ledger. The
// first period of a ledger may start anywhere; each next one must start
// exactly where the last one ends, so periods never overlap or leave gaps.
func (s *Service) CreatePeriod(ctx context.Context, tenantID uuid.UUID, in CreatePeriodInput) (domain.AccountingPeriod, error) {
	if in.LedgerID == uuid.Nil {
		return domain.AccountingPeriod{}, fmt.Errorf("%w: ledger_id is required", ErrValidation)
	}
	if in.Name == "" || len(in.Name) > 255 {
		return domain.AccountingPeriod{}, fmt.Errorf("%w: name must be 1-255 characters", ErrValidation)
	}
	if in.StartsAt.IsZero() || in.EndsAt.IsZero() {
		return domain.AccountingPeriod{}, fmt.Errorf("%w: starts_at and ends_at are required", ErrValidation)
	}
	id, err := newID()
	if err != nil {
		return domain.AccountingPeriod{}, err
	}
	now := s.now()
	return s.store.CreatePeriod(ctx, domain.AccountingPeriod{
		ID:        id,
		TenantID:  tenantID,
		LedgerID:  in.LedgerID,
		Name:      in.Name,
		StartsAt:  in.StartsAt.UTC(),
		EndsAt:    in.EndsAt.UTC(),
		Status:    domain.PeriodOpen,
		CreatedAt: now,
		UpdatedAt: now,
	})
}

// ListPeriods pages through a ledger's periods, newest first.
func (s *Service) ListPeriods(ctx context.Context, tenantID, ledgerID uuid.UUID, page Page) ([]domain.AccountingPeriod, error) {
	if ledgerID == uuid.Nil {
		return nil, fmt.Errorf("%w: ledger_id is required", ErrValidation)
	}
	return s.store.ListPeriods(ctx, tenantID, ledgerID, page)
}

// TransitionPeriod moves a period forward (open -> soft_closed ->
// hard_closed). Naturally idempotent: the request states the target status,
// so a retry is a no-op. Going back, including reopening a hard close, is
// refused (domain.ErrPeriodBackward).
//
// A closed period answers with its close checklist (6.19). A hard close that
// would strand pending adjustment requests dated in the period is refused
// (domain.ErrPeriodPendingAdjustments) unless Force carries a Reason, which
// the period.transition audit row records.
func (s *Service) TransitionPeriod(ctx context.Context, tenantID, id uuid.UUID, t domain.PeriodTransition) (domain.AccountingPeriod, *domain.PeriodChecklist, error) {
	if !t.To.Valid() {
		return domain.AccountingPeriod{}, nil, fmt.Errorf("%w: status must be one of open|soft_closed|hard_closed", ErrValidation)
	}
	if t.Force != (t.Reason != "") || len(t.Reason) > MaxCloseOverrideReason || (t.Force && strings.TrimSpace(t.Reason) == "") {
		return domain.AccountingPeriod{}, nil, fmt.Errorf("%w: force requires a reason of 1-%d characters, and a reason requires force", ErrValidation, MaxCloseOverrideReason)
	}
	return s.store.TransitionPeriod(ctx, tenantID, id, t, s.now())
}

// MaxCloseOverrideReason bounds the reason a forced hard close must carry.
const MaxCloseOverrideReason = 1024

// PeriodChecklist reports what is still open for a period: movements in
// transit or in flight, transit residuals, active holds, pending adjustment
// requests dated in it, suspense balances and coverage gaps (6.19, ADR-029).
func (s *Service) PeriodChecklist(ctx context.Context, tenantID, id uuid.UUID) (domain.PeriodChecklist, error) {
	return s.store.PeriodChecklist(ctx, tenantID, id, s.now())
}

// ---- Adjustment requests (maker-checker) --------------------------------------------

// CreateAdjustmentRequestInput is the complete proposed adjustment. Unlike a
// transaction, effective_at is required: it is part of what is approved.
type CreateAdjustmentRequestInput struct {
	LedgerID        uuid.UUID
	IdempotencyKey  string
	Reference       string
	Description     string
	EffectiveAt     *time.Time
	AdjustsPeriodID *uuid.UUID
	Metadata        map[string]string
	Postings        []PostingInput
	// Origin is the reconciliation source line the request books; only a key
	// with ledger:reconciliation_source may set it (the HTTP layer checks).
	Origin *domain.AdjustmentOrigin
}

// CreateAdjustmentRequest records a proposed adjustment made by the calling
// actor (the maker). Its request_hash is computed when it is stored and its
// content never changes after. Two other actors must approve it before it can
// be executed. The bool result reports an idempotent replay.
//
// A request with an Origin that the reconciliation rule covers
// (domain.AutoApproves) is approved by the rule when it is created and
// executed right away (6.20): the response is the executed request. If the
// execution is refused the request stays approved, as after two approvals.
func (s *Service) CreateAdjustmentRequest(ctx context.Context, tenantID uuid.UUID, in CreateAdjustmentRequestInput) (domain.AdjustmentRequest, bool, error) {
	if in.IdempotencyKey == "" || len(in.IdempotencyKey) > 255 {
		return domain.AdjustmentRequest{}, false, fmt.Errorf("%w: idempotency_key must be 1-255 characters", ErrValidation)
	}
	if in.LedgerID == uuid.Nil {
		return domain.AdjustmentRequest{}, false, fmt.Errorf("%w: ledger_id is required", ErrValidation)
	}
	if in.EffectiveAt == nil {
		return domain.AdjustmentRequest{}, false, fmt.Errorf("%w: effective_at is required", ErrValidation)
	}
	if err := domain.ValidateMetadata(in.Metadata); err != nil {
		return domain.AdjustmentRequest{}, false, err
	}
	if o := in.Origin; o != nil && (o.SourceID == uuid.Nil || o.ExternalRef == "" || len(o.ExternalRef) > 255) {
		return domain.AdjustmentRequest{}, false, fmt.Errorf("%w: origin needs source_id and an external_ref of 1-255 characters", ErrValidation)
	}
	postings, err := buildPostings(in.Postings)
	if err != nil {
		return domain.AdjustmentRequest{}, false, err
	}
	id, err := newID()
	if err != nil {
		return domain.AdjustmentRequest{}, false, err
	}
	now := s.now()
	r, replayed, err := s.store.CreateAdjustmentRequest(ctx, domain.AdjustmentRequest{
		ID:              id,
		TenantID:        tenantID,
		LedgerID:        in.LedgerID,
		IdempotencyKey:  in.IdempotencyKey,
		Reference:       in.Reference,
		Description:     in.Description,
		EffectiveAt:     in.EffectiveAt.UTC(),
		AdjustsPeriodID: in.AdjustsPeriodID,
		Metadata:        in.Metadata,
		Postings:        postings,
		Maker:           audit.ActorFromContext(ctx),
		Status:          domain.AdjustmentPending,
		Origin:          in.Origin,
		CreatedAt:       now,
		UpdatedAt:       now,
	})
	if err != nil || r.Status != domain.AdjustmentApproved || !r.AutoApproved() {
		return r, replayed, err
	}
	if _, _, err := s.store.ExecuteAdjustmentRequest(ctx, tenantID, r.ID, s.now()); err != nil {
		return r, replayed, err
	}
	r, err = s.store.GetAdjustmentRequest(ctx, tenantID, r.ID)
	return r, replayed, err
}

// GetAdjustmentRequest fetches one request with its approvals.
func (s *Service) GetAdjustmentRequest(ctx context.Context, tenantID, id uuid.UUID) (domain.AdjustmentRequest, error) {
	return s.store.GetAdjustmentRequest(ctx, tenantID, id)
}

// ListAdjustmentRequests pages through a ledger's requests, newest first,
// optionally only those in one status (e.g. pending, for checkers).
func (s *Service) ListAdjustmentRequests(ctx context.Context, tenantID, ledgerID uuid.UUID, status *domain.AdjustmentStatus, page Page) ([]domain.AdjustmentRequest, error) {
	if ledgerID == uuid.Nil {
		return nil, fmt.Errorf("%w: ledger_id is required", ErrValidation)
	}
	if status != nil && !status.Valid() {
		return nil, fmt.Errorf("%w: status must be one of pending|approved|executed|rejected|cancelled", ErrValidation)
	}
	return s.store.ListAdjustmentRequests(ctx, tenantID, ledgerID, status, page)
}

// ApproveAdjustmentRequest records the calling actor's approval of the
// request_hash they reviewed (domain.AdjustmentRequest.Approve).
func (s *Service) ApproveAdjustmentRequest(ctx context.Context, tenantID, id uuid.UUID, requestHash []byte) (domain.AdjustmentRequest, error) {
	if len(requestHash) == 0 {
		return domain.AdjustmentRequest{}, fmt.Errorf("%w: request_hash is required", ErrValidation)
	}
	return s.store.ApproveAdjustmentRequest(ctx, tenantID, id, audit.ActorFromContext(ctx), requestHash, s.now())
}

// RejectAdjustmentRequest closes a pending request without executing it.
func (s *Service) RejectAdjustmentRequest(ctx context.Context, tenantID, id uuid.UUID) (domain.AdjustmentRequest, error) {
	return s.store.CloseAdjustmentRequest(ctx, tenantID, id, domain.AdjustmentRejected, s.now())
}

// CancelAdjustmentRequest withdraws a pending or approved request.
func (s *Service) CancelAdjustmentRequest(ctx context.Context, tenantID, id uuid.UUID) (domain.AdjustmentRequest, error) {
	return s.store.CloseAdjustmentRequest(ctx, tenantID, id, domain.AdjustmentCancelled, s.now())
}

// ExecuteAdjustmentRequest writes the transaction of an approved request,
// exactly once: a repeated or concurrent execution returns the transaction
// already written, with the bool result true.
func (s *Service) ExecuteAdjustmentRequest(ctx context.Context, tenantID, id uuid.UUID) (domain.Transaction, bool, error) {
	return s.store.ExecuteAdjustmentRequest(ctx, tenantID, id, s.now())
}

// ---- Holds --------------------------------------------------------------------

// CreateHoldInput carries the fields to create a hold.
type CreateHoldInput struct {
	AccountID      uuid.UUID
	LedgerID       uuid.UUID // optional; validated against the account when set
	IdempotencyKey string
	Amount         money.Amount
	ExpiresAt      *time.Time
	Metadata       map[string]string
	// Movement names the staged movement the hold belongs to and the stage it is
	// created in (ADR-019).
	Movement *domain.MovementRef
}

// CreateHold reserves funds on an account, reducing its available balance
// without moving money. Fails with ErrInsufficientFunds when available is
// below the requested amount. The bool result reports an idempotent replay.
func (s *Service) CreateHold(ctx context.Context, tenantID uuid.UUID, in CreateHoldInput) (domain.Hold, bool, error) {
	if in.IdempotencyKey == "" || len(in.IdempotencyKey) > 255 {
		return domain.Hold{}, false, fmt.Errorf("%w: idempotency_key must be 1-255 characters", ErrValidation)
	}
	if in.AccountID == uuid.Nil {
		return domain.Hold{}, false, fmt.Errorf("%w: account_id is required", ErrValidation)
	}
	if err := money.ValidateAssetCode(in.Amount.Asset); err != nil {
		return domain.Hold{}, false, fmt.Errorf("%w: %v", ErrValidation, err)
	}
	if in.Amount.Units <= 0 {
		return domain.Hold{}, false, fmt.Errorf("%w: amount must be greater than zero", ErrValidation)
	}
	if err := domain.ValidateMetadata(in.Metadata); err != nil {
		return domain.Hold{}, false, err
	}
	if err := validHoldMovementRef(in.Movement); err != nil {
		return domain.Hold{}, false, err
	}
	now := s.now()
	expiresAt := now.Add(DefaultHoldTTL)
	expiresAtProvided := false
	if in.ExpiresAt != nil {
		expiresAt = in.ExpiresAt.UTC()
		expiresAtProvided = true
		if !expiresAt.After(now) {
			return domain.Hold{}, false, fmt.Errorf("%w: expires_at must be in the future", ErrValidation)
		}
	}
	id, err := newID()
	if err != nil {
		return domain.Hold{}, false, err
	}
	h := domain.Hold{
		ID:                id,
		TenantID:          tenantID,
		LedgerID:          in.LedgerID, // the store fills/validates it from the account
		AccountID:         in.AccountID,
		IdempotencyKey:    in.IdempotencyKey,
		Amount:            in.Amount,
		Status:            domain.HoldActive,
		ExpiresAt:         expiresAt,
		ExpiresAtProvided: expiresAtProvided,
		Metadata:          in.Metadata,
		Movement:          in.Movement,
		CreatedAt:         now,
	}
	return s.store.CreateHold(ctx, h)
}

// CreateProviderHold is the dispatch-time liquidity check of ADR-020 §3 (6.4):
// a hold on custody(P), the provider's custody account in the ledger. The
// movement names P; which P is the tenant router's choice. The hold fails with
// ErrInsufficientFunds when P's available custody is below the amount, and with
// the account's own refusal when P is frozen, so a dispatch never reserves what
// a provider cannot pay or a frozen provider holds. in.AccountID is ignored.
func (s *Service) CreateProviderHold(ctx context.Context, tenantID, ledgerID uuid.UUID, provider string, in CreateHoldInput) (domain.Hold, bool, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return domain.Hold{}, false, fmt.Errorf("%w: provider is required", ErrValidation)
	}
	custody, err := s.store.ProviderCustody(ctx, tenantID, ledgerID, provider)
	if err != nil {
		return domain.Hold{}, false, err
	}
	in.AccountID, in.LedgerID = custody.ID, ledgerID
	return s.CreateHold(ctx, tenantID, in)
}

// CaptureHoldInput carries the optional capture fields.
type CaptureHoldInput struct {
	Amount        *money.Amount // defaults to the full hold amount
	TransactionID *uuid.UUID    // optional posted transaction to link
	// Movement, when set, must be the movement the hold belongs to; the capture
	// is then a write of that movement at the stage given (ADR-019).
	Movement *domain.MovementRef
}

// CaptureHold finalizes a hold: the held funds are freed and the hold is
// marked captured, optionally linked to the posted transaction that moved the
// money. A partial capture releases the remainder.
//
// R-008 note — idempotent by the hold state machine, not by a request
// fingerprint. A hold transitions active->captured (or active->released) at
// most once; the store takes FOR UPDATE on the row and rejects any capture or
// release of a non-active hold with ErrInvalidState (surfaced as 409). A
// retried capture therefore can never free the held funds twice or emit a
// duplicate event. Because the hold row's terminal status is itself the
// idempotency record, capture/release deliberately do NOT take a separate
// Idempotency-Key/request_hash: adding one would duplicate a guarantee the
// state machine already provides. (CreateHold, which CAN be replayed with an
// identical request, does carry a fingerprint — see the store.)
func (s *Service) CaptureHold(ctx context.Context, tenantID, id uuid.UUID, in CaptureHoldInput) (domain.Hold, error) {
	if in.Amount != nil {
		if err := money.ValidateAssetCode(in.Amount.Asset); err != nil {
			return domain.Hold{}, fmt.Errorf("%w: %v", ErrValidation, err)
		}
		if in.Amount.Units <= 0 {
			return domain.Hold{}, fmt.Errorf("%w: capture amount must be greater than zero", ErrValidation)
		}
	}
	if err := validHoldMovementRef(in.Movement); err != nil {
		return domain.Hold{}, err
	}
	return s.store.CaptureHold(ctx, tenantID, id, in.Amount, in.TransactionID, in.Movement, s.now())
}

// ReleaseHold frees the reserved funds without moving money. With movement it
// is a write of that movement (ADR-019), and the hold must belong to it.
func (s *Service) ReleaseHold(ctx context.Context, tenantID, id uuid.UUID, movement *domain.MovementRef) (domain.Hold, error) {
	if err := validHoldMovementRef(movement); err != nil {
		return domain.Hold{}, err
	}
	return s.store.ReleaseHold(ctx, tenantID, id, movement, s.now())
}

// ExtendHold moves the expires_at of an active hold forward, in place: the
// reservation, amount and movement tag stay, so it needs no available balance
// and cannot lose the funds to another operation (6.10). Extending to the
// expires_at the hold already has is a replay (the bool result). A hold that is
// due is expired and is ErrHoldExpired, as for a capture.
func (s *Service) ExtendHold(ctx context.Context, tenantID, id uuid.UUID, expiresAt time.Time) (domain.Hold, bool, error) {
	now := s.now()
	expiresAt = expiresAt.UTC()
	if !expiresAt.After(now) {
		return domain.Hold{}, false, fmt.Errorf("%w: expires_at must be in the future", ErrValidation)
	}
	return s.store.ExtendHold(ctx, tenantID, id, expiresAt, now)
}

// GetHold fetches one hold by id.
func (s *Service) GetHold(ctx context.Context, tenantID, id uuid.UUID) (domain.Hold, error) {
	return s.store.GetHold(ctx, tenantID, id)
}

// HoldSweepBatch caps the holds one sweep pass expires.
// ponytail: one batch per tick; a backlog drains over several ticks.
const HoldSweepBatch = 500

// SweepExpiredHolds runs one pass of the hold sweeper (ADR-016): every active
// hold past expires_at moves to expired, each in its own tenant transaction.
// A hold that fails is logged and retried on the next pass; the others still
// expire. Returns how many holds this pass expired.
func (s *Service) SweepExpiredHolds(ctx context.Context) (int, error) {
	now := s.now()
	due, err := s.store.DueHolds(ctx, now, HoldSweepBatch)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, ref := range due {
		ok, err := s.store.ExpireHold(ctx, ref.TenantID, ref.ID, now)
		if err != nil {
			if ctx.Err() != nil {
				return n, ctx.Err()
			}
			slog.Error("hold expiry failed", "tenant_id", ref.TenantID, "hold_id", ref.ID, "error", err)
			continue
		}
		if ok {
			n++
		}
	}
	return n, nil
}

// RunHoldSweeper sweeps immediately and then on every tick until ctx is done.
func (s *Service) RunHoldSweeper(ctx context.Context, interval time.Duration) {
	slog.Info("hold expiry sweeper started", "interval", interval.String())
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		n, err := s.SweepExpiredHolds(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("hold sweep failed", "error", err)
		} else if n > 0 {
			slog.Info("holds expired", "count", n)
		}
		select {
		case <-ctx.Done():
			slog.Info("hold expiry sweeper stopped")
			return
		case <-ticker.C:
		}
	}
}

// StaleSweepBatch caps the movements one stale sweep pass reports.
// ponytail: one batch per tick, oldest first; a backlog drains over several ticks.
const StaleSweepBatch = 500

// MaxStaleMovementAfter bounds stale_movement_after: past ten years the check
// means nothing, and the bound keeps the interval far from overflow.
const MaxStaleMovementAfter = 10 * 365 * 24 * time.Hour

// SetMovementPolicy sets a ledger's stale_movement_after (ADR-019 §8): zero
// turns the check off; otherwise whole seconds, at least one minute.
func (s *Service) SetMovementPolicy(ctx context.Context, tenantID, ledgerID uuid.UUID, staleAfter time.Duration) (domain.Ledger, error) {
	if staleAfter != 0 && (staleAfter < time.Minute || staleAfter > MaxStaleMovementAfter || staleAfter%time.Second != 0) {
		return domain.Ledger{}, fmt.Errorf("%w: stale_movement_after must be whole seconds between 1m and 87600h, or null", ErrValidation)
	}
	return s.store.SetMovementPolicy(ctx, tenantID, ledgerID, staleAfter)
}

// SweepStaleMovements runs one pass of the stale sweeper (ADR-019 §8): every
// open movement past its ledger's stale_movement_after, not reported yet, gets
// stale_at and one ledger.movement.stale, each in its own tenant transaction.
// A movement that fails is logged and retried on the next pass. Returns how
// many movements this pass reported.
func (s *Service) SweepStaleMovements(ctx context.Context) (int, error) {
	now := s.now()
	due, err := s.store.DueStaleMovements(ctx, now, StaleSweepBatch)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, ref := range due {
		ok, err := s.store.MarkMovementStale(ctx, ref.TenantID, ref.ID, now)
		if err != nil {
			if ctx.Err() != nil {
				return n, ctx.Err()
			}
			slog.Error("stale movement check failed", "tenant_id", ref.TenantID, "movement_id", ref.ID, "error", err)
			continue
		}
		if ok {
			n++
		}
	}
	return n, nil
}

// RunStaleSweeper sweeps immediately and then on every tick until ctx is done.
func (s *Service) RunStaleSweeper(ctx context.Context, interval time.Duration) {
	slog.Info("stale movement sweeper started", "interval", interval.String())
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		n, err := s.SweepStaleMovements(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Error("stale movement sweep failed", "error", err)
		} else if n > 0 {
			slog.Warn("movements open past stale_movement_after", "count", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ---- Reports ------------------------------------------------------------------

// TrialBalance aggregates account_balances per account/asset for a ledger and
// verifies that total debits equal total credits per asset. With asOf set, the
// report is reconstructed from postings with effective_at <= asOf instead.
// With from set too, only postings with effective_at in [from, asOf] count (a
// period result); asOf defaults to now and from must not be after it.
func (s *Service) TrialBalance(ctx context.Context, tenantID, ledgerID uuid.UUID, from, asOf *time.Time) (domain.TrialBalance, error) {
	if from != nil {
		f := from.UTC()
		from = &f
		if asOf == nil {
			now := time.Now().UTC()
			asOf = &now
		}
	}
	if asOf != nil {
		t := asOf.UTC()
		asOf = &t
	}
	if from != nil && from.After(*asOf) {
		return domain.TrialBalance{}, fmt.Errorf("%w: from must not be after as_of", ErrValidation)
	}
	return s.store.TrialBalance(ctx, tenantID, ledgerID, from, asOf)
}

// VerifyBalances recomputes the per-account/asset balances of a ledger from
// its postings and returns the discrepancies against the derived
// account_balances table. An empty result means the derived balances are
// consistent with the postings that back them.
func (s *Service) VerifyBalances(ctx context.Context, tenantID, ledgerID uuid.UUID) ([]domain.BalanceDiscrepancy, error) {
	if ledgerID == uuid.Nil {
		return nil, fmt.Errorf("%w: ledger_id is required", ErrValidation)
	}
	return s.store.VerifyBalances(ctx, tenantID, ledgerID)
}

// StatementDefaultPeriod is the lookback window applied when the client does
// not provide from/to.
const StatementDefaultPeriod = 30 * 24 * time.Hour

// Statement builds an account statement: opening balance before from, paged
// entries within [from, to] with per-asset running balances, and the closing
// balance at to. Zero from/to default to the last 30 days.
func (s *Service) Statement(ctx context.Context, tenantID, accountID uuid.UUID, from, to time.Time, meta *MetadataMatch, page Page) (domain.Statement, error) {
	if accountID == uuid.Nil {
		return domain.Statement{}, fmt.Errorf("%w: account_id is required", ErrValidation)
	}
	if to.IsZero() {
		to = s.now()
	}
	if from.IsZero() {
		from = to.Add(-StatementDefaultPeriod)
	}
	from, to = from.UTC(), to.UTC()
	if from.After(to) {
		return domain.Statement{}, fmt.Errorf("%w: from must not be after to", ErrValidation)
	}
	return s.store.Statement(ctx, tenantID, accountID, from, to, meta, page)
}

// ProviderPositions aggregates the net position against every counterparty
// following the naming convention <type>:provider:<name>:... (or the
// metadata.provider override) over asset- and liability-type accounts. The
// aggregation source is account_balances, not postings.
//
// With a ledgerID the report covers that ledger only (404 when it does not
// exist); uuid.Nil is the consolidated view of every ledger of the tenant.
func (s *Service) ProviderPositions(ctx context.Context, tenantID, ledgerID uuid.UUID) ([]domain.ProviderPosition, error) {
	if ledgerID != uuid.Nil {
		if _, err := s.store.GetLedger(ctx, tenantID, ledgerID); err != nil {
			return nil, err
		}
	}
	rows, err := s.store.ProviderAccountBalances(ctx, tenantID, ledgerID)
	if err != nil {
		return nil, err
	}
	type key struct{ provider, asset string }
	nets := make(map[key]*domain.ProviderAssetPosition)
	providers := make(map[string][]string) // provider -> ordered asset keys
	var order []string
	for _, r := range rows {
		provider := r.Provider
		if provider == "" {
			continue
		}
		k := key{provider, r.Asset}
		pos, ok := nets[k]
		if !ok {
			pos = &domain.ProviderAssetPosition{Asset: r.Asset}
			nets[k] = pos
			if _, seen := providers[provider]; !seen {
				order = append(order, provider)
			}
			providers[provider] = append(providers[provider], r.Asset)
		}
		pos.Net += r.PostedDebits - r.PostedCredits
		pos.Accounts = append(pos.Accounts, r.AccountID)
	}
	sort.Strings(order)
	out := make([]domain.ProviderPosition, 0, len(order))
	for _, provider := range order {
		assets := providers[provider]
		sort.Strings(assets)
		p := domain.ProviderPosition{Provider: provider}
		for _, asset := range assets {
			p.Positions = append(p.Positions, *nets[key{provider, asset}])
		}
		out = append(out, p)
	}
	return out, nil
}

// MaxConsolidatedLedgers bounds the ledgers of one consolidated trial balance.
const MaxConsolidatedLedgers = 20

// ConsolidatedTrialBalance adds the trial balances of the given ledgers and
// takes out the due accounts of the tenant's ledger transfers (ADR-015): what
// one ledger owes another is not owed to anyone outside. Rows are tagged with
// their ledger; the taken-out rows are reported apart. A transfer whose other
// side is not among the ledgers leaves the totals unbalanced, which says so.
func (s *Service) ConsolidatedTrialBalance(ctx context.Context, tenantID uuid.UUID, ledgerIDs []uuid.UUID, from, asOf *time.Time) (domain.ConsolidatedTrialBalance, error) {
	seen := map[uuid.UUID]bool{}
	for _, id := range ledgerIDs {
		seen[id] = true
	}
	if len(ledgerIDs) < 2 || len(seen) != len(ledgerIDs) || len(ledgerIDs) > MaxConsolidatedLedgers {
		return domain.ConsolidatedTrialBalance{}, fmt.Errorf("%w: ledger_id must name 2 to %d different ledgers", ErrValidation, MaxConsolidatedLedgers)
	}
	due, err := s.store.IntercompanyDueAccounts(ctx, tenantID)
	if err != nil {
		return domain.ConsolidatedTrialBalance{}, err
	}
	isDue := make(map[uuid.UUID]bool, len(due))
	for _, id := range due {
		isDue[id] = true
	}
	out := domain.ConsolidatedTrialBalance{LedgerIDs: ledgerIDs}
	totals := map[string]*domain.TrialBalanceTotal{}
	var assets []string
	for _, id := range ledgerIDs {
		tb, err := s.TrialBalance(ctx, tenantID, id, from, asOf)
		if err != nil {
			return domain.ConsolidatedTrialBalance{}, err
		}
		out.From, out.AsOf = tb.From, tb.AsOf
		for _, r := range tb.Rows {
			row := domain.ConsolidatedRow{LedgerID: id, TrialBalanceRow: r}
			if isDue[r.AccountID] {
				out.Eliminated = append(out.Eliminated, row)
				continue
			}
			out.Rows = append(out.Rows, row)
			t, ok := totals[r.Asset]
			if !ok {
				t = &domain.TrialBalanceTotal{Asset: r.Asset}
				totals[r.Asset] = t
				assets = append(assets, r.Asset)
			}
			t.Debits += r.Debits
			t.Credits += r.Credits
		}
	}
	sort.Strings(assets)
	for _, a := range assets {
		t := *totals[a]
		t.Balanced = t.Debits == t.Credits
		out.Totals = append(out.Totals, t)
	}
	return out, nil
}

// ---- FX quotes and posting groups (ADR-013) -------------------------------------

// CreateFXQuoteInput carries the fields of a new FX quote.
type CreateFXQuoteInput struct {
	BaseAsset  string
	QuoteAsset string
	Rate       string
	Source     string
	QuotedAt   *time.Time // default now
	ExpiresAt  time.Time
}

// CreateFXQuote stores an immutable rate: 1 BaseAsset = Rate QuoteAsset. It
// must not be born expired.
func (s *Service) CreateFXQuote(ctx context.Context, tenantID uuid.UUID, in CreateFXQuoteInput) (domain.FXQuote, error) {
	now := s.now()
	id, err := newID()
	if err != nil {
		return domain.FXQuote{}, err
	}
	q := domain.FXQuote{
		ID: id, TenantID: tenantID, BaseAsset: in.BaseAsset, QuoteAsset: in.QuoteAsset,
		Rate: in.Rate, Source: in.Source, QuotedAt: now, ExpiresAt: in.ExpiresAt.UTC(), CreatedAt: now,
	}
	if in.QuotedAt != nil {
		q.QuotedAt = in.QuotedAt.UTC()
	}
	if err := q.Validate(); err != nil {
		return domain.FXQuote{}, err
	}
	if !q.ExpiresAt.After(now) {
		return domain.FXQuote{}, fmt.Errorf("%w: expires_at must be in the future", domain.ErrInvalidQuote)
	}
	return s.store.CreateFXQuote(ctx, q)
}

// GetFXQuote fetches one quote.
func (s *Service) GetFXQuote(ctx context.Context, tenantID, id uuid.UUID) (domain.FXQuote, error) {
	return s.store.GetFXQuote(ctx, tenantID, id)
}

// GroupTransactionInput is one member of a posting group as submitted.
type GroupTransactionInput struct {
	Reference   string
	Description string
	Metadata    map[string]string
	Postings    []PostingInput
}

// CreatePostingGroupInput carries the fields of a new posting group.
type CreatePostingGroupInput struct {
	LedgerID       uuid.UUID
	IdempotencyKey string
	Reference      string
	Description    string
	EffectiveAt    *time.Time // shared by every member
	FX             *domain.GroupFX
	// Movement tags every member with the movement and stage (ADR-019).
	Movement     *domain.MovementRef
	Transactions []GroupTransactionInput
}

// CreatePostingGroup builds 2..domain.MaxGroupMembers posted single-asset
// members, keyed "<idempotency_key>/<n>", and writes them atomically (ADR-013):
// all members or none. The bool result reports an idempotent replay.
func (s *Service) CreatePostingGroup(ctx context.Context, tenantID uuid.UUID, in CreatePostingGroupInput) (domain.PostingGroup, bool, error) {
	g, err := s.buildPostingGroup(tenantID, in, s.now())
	if err != nil {
		return domain.PostingGroup{}, false, err
	}
	return s.store.CreatePostingGroup(ctx, g)
}

// buildPostingGroup validates a group input and builds the group as of now.
func (s *Service) buildPostingGroup(tenantID uuid.UUID, in CreatePostingGroupInput, now time.Time) (domain.PostingGroup, error) {
	// Room for the "/<n>" suffix inside the 255-character member key.
	if in.IdempotencyKey == "" || len(in.IdempotencyKey) > 240 {
		return domain.PostingGroup{}, fmt.Errorf("%w: idempotency_key must be 1-240 characters", ErrValidation)
	}
	if in.LedgerID == uuid.Nil {
		return domain.PostingGroup{}, fmt.Errorf("%w: ledger_id is required", ErrValidation)
	}
	if len(in.Transactions) < 2 || len(in.Transactions) > domain.MaxGroupMembers {
		return domain.PostingGroup{}, fmt.Errorf("%w: a group has 2 to %d transactions, got %d",
			domain.ErrInvalidGroup, domain.MaxGroupMembers, len(in.Transactions))
	}
	if err := validMovementRef(in.Movement); err != nil {
		return domain.PostingGroup{}, err
	}
	id, err := newID()
	if err != nil {
		return domain.PostingGroup{}, err
	}
	g := domain.PostingGroup{
		ID: id, TenantID: tenantID, LedgerID: in.LedgerID, IdempotencyKey: in.IdempotencyKey,
		Reference: in.Reference, Description: in.Description, FX: in.FX, Movement: in.Movement, CreatedAt: now,
		EffectiveAtProvided: in.EffectiveAt != nil,
	}
	effectiveAt := now
	if in.EffectiveAt != nil {
		effectiveAt = in.EffectiveAt.UTC()
	}
	for i, m := range in.Transactions {
		if err := domain.ValidateMetadata(m.Metadata); err != nil {
			return domain.PostingGroup{}, err
		}
		postings, err := buildPostings(m.Postings)
		if err != nil {
			return domain.PostingGroup{}, fmt.Errorf("transactions[%d]: %w", i, err)
		}
		tid, err := newID()
		if err != nil {
			return domain.PostingGroup{}, err
		}
		postedAt := now
		g.Transactions = append(g.Transactions, domain.Transaction{
			ID: tid, TenantID: tenantID, LedgerID: in.LedgerID,
			Reference: m.Reference, Description: m.Description,
			IdempotencyKey: fmt.Sprintf("%s/%d", in.IdempotencyKey, i+1),
			Status:         domain.TransactionPosted, EffectiveAt: effectiveAt, EffectiveAtProvided: in.EffectiveAt != nil,
			PostedAt: &postedAt, PostingGroupID: &id, Movement: in.Movement, Metadata: m.Metadata, Postings: postings, CreatedAt: now,
		})
	}
	if err := domain.ValidateGroupMembers(g.Transactions); err != nil {
		return domain.PostingGroup{}, err
	}
	return g, nil
}

// ---- Posting group requests (maker-checker for large batches, 6.32) -------------------

// CreatePostingGroupRequest records a posting group as a request made by the
// calling actor (the maker) instead of writing it. The group is judged as
// CreatePostingGroup judges its shape, and its accounts must exist and be
// postable now; the book is only touched by ExecutePostingGroupRequest, after
// two other actors approved the request_hash. The bool result reports an
// idempotent replay.
func (s *Service) CreatePostingGroupRequest(ctx context.Context, tenantID uuid.UUID, in CreatePostingGroupInput) (domain.PostingGroupRequest, bool, error) {
	now := s.now()
	g, err := s.buildPostingGroup(tenantID, in, now)
	if err != nil {
		return domain.PostingGroupRequest{}, false, err
	}
	payload, err := json.Marshal(in)
	if err != nil {
		return domain.PostingGroupRequest{}, false, err
	}
	id, err := newID()
	if err != nil {
		return domain.PostingGroupRequest{}, false, err
	}
	return s.store.CreatePostingGroupRequest(ctx, domain.PostingGroupRequest{
		ID: id, TenantID: tenantID, LedgerID: in.LedgerID, IdempotencyKey: in.IdempotencyKey,
		Payload: payload, Members: len(in.Transactions), Maker: audit.ActorFromContext(ctx),
		Status: domain.AdjustmentPending, CreatedAt: now, UpdatedAt: now,
	}, g)
}

// GetPostingGroupRequest fetches one request with its approvals.
func (s *Service) GetPostingGroupRequest(ctx context.Context, tenantID, id uuid.UUID) (domain.PostingGroupRequest, error) {
	return s.store.GetPostingGroupRequest(ctx, tenantID, id)
}

// ApprovePostingGroupRequest records the calling actor's approval of the
// request_hash they reviewed.
func (s *Service) ApprovePostingGroupRequest(ctx context.Context, tenantID, id uuid.UUID, requestHash []byte) (domain.PostingGroupRequest, error) {
	if len(requestHash) == 0 {
		return domain.PostingGroupRequest{}, fmt.Errorf("%w: request_hash is required", ErrValidation)
	}
	return s.store.ApprovePostingGroupRequest(ctx, tenantID, id, audit.ActorFromContext(ctx), requestHash, s.now())
}

// RejectPostingGroupRequest closes a pending request without executing it.
func (s *Service) RejectPostingGroupRequest(ctx context.Context, tenantID, id uuid.UUID) (domain.PostingGroupRequest, error) {
	return s.store.ClosePostingGroupRequest(ctx, tenantID, id, domain.AdjustmentRejected, s.now())
}

// CancelPostingGroupRequest withdraws a pending or approved request.
func (s *Service) CancelPostingGroupRequest(ctx context.Context, tenantID, id uuid.UUID) (domain.PostingGroupRequest, error) {
	return s.store.ClosePostingGroupRequest(ctx, tenantID, id, domain.AdjustmentCancelled, s.now())
}

// ExecutePostingGroupRequest writes the group of an approved request, all
// members or none, exactly once: a repeated or concurrent execution returns
// the group already written, with the bool result true.
func (s *Service) ExecutePostingGroupRequest(ctx context.Context, tenantID, id uuid.UUID) (domain.PostingGroup, bool, error) {
	return s.store.ExecutePostingGroupRequest(ctx, tenantID, id, s.now(),
		func(payload []byte, now time.Time) (domain.PostingGroup, error) {
			var in CreatePostingGroupInput
			if err := json.Unmarshal(payload, &in); err != nil {
				return domain.PostingGroup{}, err
			}
			return s.buildPostingGroup(tenantID, in, now)
		})
}

// GetPostingGroup fetches one group with its members.
func (s *Service) GetPostingGroup(ctx context.Context, tenantID, id uuid.UUID) (domain.PostingGroup, error) {
	return s.store.GetPostingGroup(ctx, tenantID, id)
}

// ---- Posting rules and canonical events (ADR-014) ------------------------------

// CreatePostingRuleInput carries a new rule version.
type CreatePostingRuleInput struct {
	LedgerID    uuid.UUID
	EventType   string
	Description string
	Computed    []domain.RuleAmount
	Lines       []domain.RuleLine
	FX          *domain.RuleFX
}

// CreatePostingRule publishes the next version of the rule for an event type.
func (s *Service) CreatePostingRule(ctx context.Context, tenantID uuid.UUID, in CreatePostingRuleInput) (domain.PostingRule, error) {
	if in.LedgerID == uuid.Nil {
		return domain.PostingRule{}, fmt.Errorf("%w: ledger_id is required", ErrValidation)
	}
	if len(in.Description) > 1024 {
		return domain.PostingRule{}, fmt.Errorf("%w: description must be at most 1024 characters", ErrValidation)
	}
	id, err := newID()
	if err != nil {
		return domain.PostingRule{}, err
	}
	r := domain.PostingRule{
		ID: id, TenantID: tenantID, LedgerID: in.LedgerID, EventType: in.EventType,
		Description: in.Description, Computed: in.Computed, Lines: in.Lines, FX: in.FX, CreatedAt: s.now(),
	}
	if err := r.Validate(); err != nil {
		return domain.PostingRule{}, err
	}
	r.RuleHash = domain.RuleHash(r)
	return s.store.CreatePostingRule(ctx, r)
}

// GetPostingRule fetches one rule version.
func (s *Service) GetPostingRule(ctx context.Context, tenantID, id uuid.UUID) (domain.PostingRule, error) {
	return s.store.GetPostingRule(ctx, tenantID, id)
}

// ListPostingRules pages through a ledger's rules, newest first.
func (s *Service) ListPostingRules(ctx context.Context, tenantID, ledgerID uuid.UUID, eventType string, page Page) ([]domain.PostingRule, error) {
	return s.store.ListPostingRules(ctx, tenantID, ledgerID, eventType, page)
}

// CreatePostingEventInput carries a canonical event.
type CreatePostingEventInput struct {
	LedgerID       uuid.UUID
	EventType      string
	IdempotencyKey string
	RuleVersion    int // 0 = latest
	Reference      string
	Description    string
	EffectiveAt    *time.Time
	Metadata       map[string]string
	Params         domain.EventParams
	HoldID         *uuid.UUID // optional active hold the posted transaction captures
	// Movement books the event under a staged movement (ADR-019): its rule is the
	// latest version that existed when the movement opened, unless RuleVersion
	// names one.
	Movement *domain.MovementRef
}

// CreatePostingEvent books a canonical event through its posting rule: one
// posted transaction, linked to the rule version and stored with the event.
// The bool result reports an idempotent replay.
func (s *Service) CreatePostingEvent(ctx context.Context, tenantID uuid.UUID, in CreatePostingEventInput) (domain.PostingEvent, domain.Transaction, bool, error) {
	fail := func(err error) (domain.PostingEvent, domain.Transaction, bool, error) {
		return domain.PostingEvent{}, domain.Transaction{}, false, err
	}
	if in.IdempotencyKey == "" || len(in.IdempotencyKey) > 255 {
		return fail(fmt.Errorf("%w: idempotency_key must be 1-255 characters", ErrValidation))
	}
	if in.LedgerID == uuid.Nil {
		return fail(fmt.Errorf("%w: ledger_id is required", ErrValidation))
	}
	if !domain.ValidEventType(in.EventType) {
		return fail(fmt.Errorf("%w: event_type is malformed", domain.ErrInvalidEvent))
	}
	if in.RuleVersion < 0 {
		return fail(fmt.Errorf("%w: rule_version must be positive (or omitted for the latest)", ErrValidation))
	}
	if err := domain.ValidateMetadata(in.Metadata); err != nil {
		return fail(err)
	}
	if err := validMovementRef(in.Movement); err != nil {
		return fail(err)
	}
	now := s.now()
	evID, err := newID()
	if err != nil {
		return fail(err)
	}
	txID, err := newID()
	if err != nil {
		return fail(err)
	}
	postedAt := now
	t := domain.Transaction{
		ID: txID, TenantID: tenantID, LedgerID: in.LedgerID, Reference: in.Reference, Description: in.Description,
		IdempotencyKey: in.IdempotencyKey, Status: domain.TransactionPosted, EffectiveAt: now,
		PostedAt: &postedAt, Metadata: in.Metadata, CreatedAt: now, HoldID: in.HoldID, Movement: in.Movement,
	}
	if in.EffectiveAt != nil {
		t.EffectiveAt, t.EffectiveAtProvided = in.EffectiveAt.UTC(), true
	}
	if in.Params.Amounts == nil {
		in.Params.Amounts = map[string]int64{}
	}
	if in.Params.Accounts == nil {
		in.Params.Accounts = map[string]uuid.UUID{}
	}
	for _, items := range in.Params.Lists {
		for i := range items {
			if items[i].Amounts == nil {
				items[i].Amounts = map[string]int64{}
			}
			if items[i].Accounts == nil {
				items[i].Accounts = map[string]uuid.UUID{}
			}
		}
	}
	ev := domain.PostingEvent{
		ID: evID, TenantID: tenantID, LedgerID: in.LedgerID, EventType: in.EventType,
		IdempotencyKey: in.IdempotencyKey, Params: in.Params, CreatedAt: now,
	}
	return s.store.BookPostingEvent(ctx, ev, in.RuleVersion, t)
}

// GetPostingEvent fetches one event with its transaction.
func (s *Service) GetPostingEvent(ctx context.Context, tenantID, id uuid.UUID) (domain.PostingEvent, domain.Transaction, error) {
	return s.store.GetPostingEvent(ctx, tenantID, id)
}
