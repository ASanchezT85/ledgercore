// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// MaxDecisionReason bounds the free-text reason of a back-office decision.
const MaxDecisionReason = 1000

// DefaultQueueLimit and MaxQueueLimit bound a queue page.
const (
	DefaultQueueLimit = 50
	MaxQueueLimit     = 200
)

// AccountSummary is one account as the back office reads it: the onboarding
// record plus who the tenant is and who owns it.
type AccountSummary struct {
	Account    domain.Account
	TenantName string
	TenantSlug string
	OwnerEmail string
}

// AccountEvent is one audited step of an account's history.
type AccountEvent struct {
	At     time.Time
	Action string
	Actor  string
	Before string // JSON, "" when none
	After  string
}

// BackOfficeRepository is what the review desk needs besides the transitions
// themselves (OnboardingRepository). Reads run without tenant context: the
// desk sees every tenant by design, and only a platform operator reaches it.
type BackOfficeRepository interface {
	GetAccountSummary(ctx context.Context, tenantID uuid.UUID) (AccountSummary, error)
	// ListAccounts returns up to limit accounts, oldest submission first,
	// optionally only those in status ("" means all). The platform tenant is never listed.
	ListAccounts(ctx context.Context, status domain.AccountStatus, limit int) ([]AccountSummary, error)
	AccountHistory(ctx context.Context, tenantID uuid.UUID) ([]AccountEvent, error)
	TransitionAccount(ctx context.Context, tenantID uuid.UUID, from, to domain.AccountStatus, reason string, now time.Time) error
}

// BackOfficeService is the review desk of LedgerCore (roadmap 7.5): platform
// operators read the queue and approve, reject, suspend or reinstate accounts,
// each with a reason, each audited with the operator as actor.
type BackOfficeService struct {
	repo BackOfficeRepository
	now  func() time.Time
}

// NewBackOfficeService wires the desk.
func NewBackOfficeService(repo BackOfficeRepository) *BackOfficeService {
	return &BackOfficeService{repo: repo, now: func() time.Time { return time.Now().UTC() }}
}

// requireOperator: only a platform operator of the platform tenant. Any tenant
// role, however powerful, is refused.
func requireOperator(au Authenticated) error {
	if au.User.Role != domain.RolePlatformOperator || au.Tenant.ID != domain.PlatformTenantID {
		return ErrForbidden
	}
	return nil
}

// Queue lists accounts in the given status (default: under_review).
func (b *BackOfficeService) Queue(ctx context.Context, au Authenticated, status domain.AccountStatus, limit int) ([]AccountSummary, error) {
	if err := requireOperator(au); err != nil {
		return nil, err
	}
	if status == "" {
		status = domain.AccountUnderReview
	}
	if status != "all" && !status.Valid() {
		return nil, ValidationError{Msg: "status must be one of registered, email_verified, mfa_enrolled, sandbox, under_review, approved, rejected, suspended or all"}
	}
	if status == "all" {
		status = ""
	}
	if limit == 0 {
		limit = DefaultQueueLimit
	}
	if limit < 0 || limit > MaxQueueLimit {
		return nil, ValidationError{Msg: "limit must be between 1 and 200"}
	}
	return b.repo.ListAccounts(ctx, status, limit)
}

// Detail returns one account with its audited history.
func (b *BackOfficeService) Detail(ctx context.Context, au Authenticated, tenantID uuid.UUID) (AccountSummary, []AccountEvent, error) {
	if err := requireOperator(au); err != nil {
		return AccountSummary{}, nil, err
	}
	if tenantID == domain.PlatformTenantID {
		return AccountSummary{}, nil, domain.ErrNotFound
	}
	sum, err := b.repo.GetAccountSummary(ctx, tenantID)
	if err != nil {
		return AccountSummary{}, nil, err
	}
	events, err := b.repo.AccountHistory(ctx, tenantID)
	if err != nil {
		return AccountSummary{}, nil, err
	}
	return sum, events, nil
}

// Decide applies a decision (domain.Decision*) to an account. The reason is
// required for every decision. The move starts from the status the decision
// needs (approve and reject: under_review; suspend: approved; reinstate:
// suspended) and anything else is domain.ErrInvalidTransition, so two
// operators deciding at once cannot both win.
func (b *BackOfficeService) Decide(ctx context.Context, au Authenticated, tenantID uuid.UUID, decision, reason string) (AccountSummary, error) {
	if err := requireOperator(au); err != nil {
		return AccountSummary{}, err
	}
	from, to, ok := domain.DecisionTarget(decision)
	if !ok {
		return AccountSummary{}, ValidationError{Msg: "decision must be approve, reject, suspend or reinstate"}
	}
	reason = strings.TrimSpace(reason)
	if reason == "" || len([]rune(reason)) > MaxDecisionReason {
		return AccountSummary{}, ValidationError{Msg: "reason is required and must be at most 1000 characters"}
	}
	if tenantID == domain.PlatformTenantID {
		return AccountSummary{}, domain.ErrNotFound
	}
	if _, err := b.repo.GetAccountSummary(ctx, tenantID); err != nil {
		return AccountSummary{}, err
	}
	if err := b.repo.TransitionAccount(userCtx(ctx, au.User.ID), tenantID, from, to, reason, b.now()); err != nil {
		return AccountSummary{}, err
	}
	return b.repo.GetAccountSummary(ctx, tenantID)
}

// InvitePlatformOperator invites a member of LedgerCore's staff (admin API,
// X-Admin-Token): a user of the platform tenant with the platform_operator
// role, who sets a password through the usual one-time invitation and enrols
// the mandatory authenticator at the first login.
func (a *AuthService) InvitePlatformOperator(ctx context.Context, email string) (domain.User, error) {
	u, err := a.invite(ctx, domain.PlatformTenantID, email, domain.RolePlatformOperator)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.User{}, errors.New("app: the platform tenant is missing (migration 0010 not applied)")
	}
	return u, err
}
