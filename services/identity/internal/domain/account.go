// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

// AccountStatus is where a tenant stands in the onboarding state machine
// (roadmap 7.4, ADR-024).
//
//	registered → email_verified → mfa_enrolled → sandbox → under_review → approved
//	                                                         under_review → rejected → under_review
//	                                                         approved ⇄ suspended
//
// The first four steps are driven by facts (email verified, authenticator
// confirmed, phone verified) and may be completed in any order; the status only
// ever moves along the edges above.
type AccountStatus string

const (
	AccountRegistered    AccountStatus = "registered"
	AccountEmailVerified AccountStatus = "email_verified"
	AccountMFAEnrolled   AccountStatus = "mfa_enrolled"
	// AccountSandbox: email, authenticator and phone are verified; sandbox
	// credentials may be issued (decision D1).
	AccountSandbox     AccountStatus = "sandbox"
	AccountUnderReview AccountStatus = "under_review"
	// AccountApproved: the back office approved the account; live credentials
	// may exist.
	AccountApproved  AccountStatus = "approved"
	AccountRejected  AccountStatus = "rejected"
	AccountSuspended AccountStatus = "suspended"
)

var accountTransitions = map[AccountStatus][]AccountStatus{
	AccountRegistered:    {AccountEmailVerified},
	AccountEmailVerified: {AccountMFAEnrolled},
	AccountMFAEnrolled:   {AccountSandbox},
	AccountSandbox:       {AccountUnderReview},
	AccountUnderReview:   {AccountApproved, AccountRejected},
	AccountRejected:      {AccountUnderReview},
	AccountApproved:      {AccountSuspended},
	AccountSuspended:     {AccountApproved},
}

// Valid reports whether s is a known status.
func (s AccountStatus) Valid() bool { _, ok := accountTransitions[s]; return ok }

// CanTransition reports whether the state machine has an edge from → to.
func CanTransition(from, to AccountStatus) bool {
	for _, n := range accountTransitions[from] {
		if n == to {
			return true
		}
	}
	return false
}

// AllowsSandbox reports whether sandbox credentials may be issued: all three
// verifications passed and the account was not suspended.
func (s AccountStatus) AllowsSandbox() bool {
	switch s {
	case AccountSandbox, AccountUnderReview, AccountApproved, AccountRejected:
		return true
	}
	return false
}

// AllowsLive reports whether live credentials may exist: only an approved
// account. Everything else, including an unknown status, is refused.
func (s AccountStatus) AllowsLive() bool { return s == AccountApproved }

// Errors of the onboarding model.
var (
	// ErrInvalidTransition: the account is not in a status the move starts from.
	ErrInvalidTransition = errors.New("the account cannot make that status change")
	// ErrAccountNotApproved: live credentials need an approved account.
	ErrAccountNotApproved = errors.New("account_not_approved: live credentials need an approved account")
	// ErrAccountNotVerified: sandbox credentials need email, authenticator and phone verified.
	ErrAccountNotVerified = errors.New("account_not_verified: verify your email, phone and two-factor authentication first")
)

// Account is a tenant's onboarding record.
type Account struct {
	TenantID          uuid.UUID
	Status            AccountStatus
	Profile           AccountProfile // zero for tenants that skipped the signup form
	EmailVerifiedAt   *time.Time
	PhoneVerifiedAt   *time.Time
	SubmittedAt       *time.Time
	DecidedAt         *time.Time
	DecidedBy         string
	DecisionReason    string
	StatusChangedAt   time.Time
	CreatedAt         time.Time
	TwoFactorEnrolled bool // an owner has a confirmed authenticator (derived, not stored)
}

// Decisions a back office operator may take (roadmap 7.5).
const (
	DecisionApprove   = "approve"
	DecisionReject    = "reject"
	DecisionSuspend   = "suspend"
	DecisionReinstate = "reinstate"
)

// DecisionTarget maps a decision to the status it leads to and the status it
// must start from.
func DecisionTarget(decision string) (from, to AccountStatus, ok bool) {
	switch decision {
	case DecisionApprove:
		return AccountUnderReview, AccountApproved, true
	case DecisionReject:
		return AccountUnderReview, AccountRejected, true
	case DecisionSuspend:
		return AccountApproved, AccountSuspended, true
	case DecisionReinstate:
		return AccountSuspended, AccountApproved, true
	}
	return "", "", false
}
