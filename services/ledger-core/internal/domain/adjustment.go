// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// AdjustmentStatus is the lifecycle state of an adjustment request. It only
// moves forward: pending -> approved -> executed, pending -> rejected, and
// pending|approved -> cancelled.
type AdjustmentStatus string

// Adjustment request states.
const (
	AdjustmentPending   AdjustmentStatus = "pending"
	AdjustmentApproved  AdjustmentStatus = "approved"
	AdjustmentExecuted  AdjustmentStatus = "executed"
	AdjustmentRejected  AdjustmentStatus = "rejected"
	AdjustmentCancelled AdjustmentStatus = "cancelled"
)

// Valid reports whether s is a known adjustment request status.
func (s AdjustmentStatus) Valid() bool {
	switch s {
	case AdjustmentPending, AdjustmentApproved, AdjustmentExecuted, AdjustmentRejected, AdjustmentCancelled:
		return true
	}
	return false
}

// RequiredApprovals is how many distinct actors, none of them the maker, must
// approve a request before it can be executed.
const RequiredApprovals = 2

// AdjustmentIdempotencyPrefix prefixes the idempotency key of the transaction
// an executed request writes.
const AdjustmentIdempotencyPrefix = "adjustment-request:"

// AdjustmentApproval is one approver's sign-off on the request_hash they saw.
type AdjustmentApproval struct {
	Approver    string    `json:"approver"`
	RequestHash []byte    `json:"request_hash"`
	ApprovedAt  time.Time `json:"approved_at"`
}

// AdjustmentRequest is a maker-checker request: the complete proposed
// transaction, immutable once created and identified by RequestHash (computed
// by the database over its canonical form, migration 0018), plus the state of
// its approval. Posting ids are not part of it; execution assigns them.
type AdjustmentRequest struct {
	ID              uuid.UUID
	TenantID        uuid.UUID
	LedgerID        uuid.UUID
	IdempotencyKey  string
	Reference       string
	Description     string
	EffectiveAt     time.Time
	AdjustsPeriodID *uuid.UUID
	Metadata        map[string]string
	Postings        []Posting
	RequestHash     []byte
	Maker           string
	Status          AdjustmentStatus
	Approvals       []AdjustmentApproval
	TransactionID   *uuid.UUID
	// Origin is the reconciliation source line the request books, set only
	// by a key with ledger:reconciliation_source. Immutable, outside
	// RequestHash.
	Origin    *AdjustmentOrigin
	CreatedAt time.Time
	UpdatedAt time.Time
}

// AdjustmentOrigin names the statement line of a reconciliation source that
// a request books (6.20).
type AdjustmentOrigin struct {
	SourceID    uuid.UUID
	ExternalRef string
}

// RuleApprover is the approver of record when the reconciliation rule
// approves a request. No actor can approve under that name (Approve).
const RuleApprover = "system:reconciliation_rule"

// AutoApproves reports whether the reconciliation rule approves r (6.20,
// ADR-029 addendum): the ledger opted in, r books a reconciliation source
// line, and r is dated in the soft-closed period it adjusts. period is the
// period containing r.EffectiveAt (nil when none does). A hard close ends
// it: nothing is dated in a hard-closed period.
func AutoApproves(optedIn bool, period *AccountingPeriod, r AdjustmentRequest) bool {
	return optedIn && r.Origin != nil && period != nil && period.Status == PeriodSoftClosed &&
		r.AdjustsPeriodID != nil && *r.AdjustsPeriodID == period.ID && period.Contains(r.EffectiveAt)
}

// AutoApproved reports whether the reconciliation rule approved r.
func (r AdjustmentRequest) AutoApproved() bool {
	for _, a := range r.Approvals {
		if a.Approver == RuleApprover {
			return true
		}
	}
	return false
}

// CheckNotDraftAdjustment enforces ADR-009 for maker-checker: an adjustment
// (adjusts_period_id) is written posted, in one step, by executing its
// approved request. It is never a draft, which could be posted later or
// discarded outside the approval.
func (t Transaction) CheckNotDraftAdjustment() error {
	if t.AdjustsPeriodID != nil && t.Status != TransactionPosted {
		return fmt.Errorf("%w: an adjustment is written posted by executing its request, never as %s",
			ErrInvalidAdjustment, t.Status)
	}
	return nil
}

// Maker-checker rule violations.
var (
	// ErrApprovalRequired: an adjustment was written without an executed
	// adjustment request.
	ErrApprovalRequired = errors.New("domain: an adjustment requires an approved adjustment request")
	// ErrSelfApproval: the maker tried to approve their own request.
	ErrSelfApproval = errors.New("domain: the maker of a request cannot approve it")
	// ErrAlreadyApproved: the actor already approved this request.
	ErrAlreadyApproved = errors.New("domain: this actor already approved the request")
	// ErrRequestHashMismatch: the approval names a hash other than the request's.
	ErrRequestHashMismatch = errors.New("domain: request_hash does not match the request")
	// ErrAdjustmentState: the step is not allowed in the request's status.
	ErrAdjustmentState = errors.New("domain: adjustment request status does not allow this")
)

// Approve records approver's sign-off on hash. The maker cannot approve, an
// actor approves at most once, and the hash must be the request's: what the
// approver reviewed is what will be executed. The RequiredApprovals-th
// approval moves the request to approved.
func (r AdjustmentRequest) Approve(approver string, hash []byte, now time.Time) (AdjustmentRequest, AdjustmentApproval, error) {
	if r.Status != AdjustmentPending {
		return r, AdjustmentApproval{}, fmt.Errorf("%w: request %s is %s", ErrAdjustmentState, r.ID, r.Status)
	}
	if approver == r.Maker {
		return r, AdjustmentApproval{}, fmt.Errorf("%w: %s", ErrSelfApproval, approver)
	}
	if approver == RuleApprover {
		return r, AdjustmentApproval{}, fmt.Errorf("%w: %s is reserved for the reconciliation rule", ErrSelfApproval, approver)
	}
	for _, a := range r.Approvals {
		if a.Approver == approver {
			return r, AdjustmentApproval{}, fmt.Errorf("%w: %s", ErrAlreadyApproved, approver)
		}
	}
	if !bytes.Equal(hash, r.RequestHash) {
		return r, AdjustmentApproval{}, ErrRequestHashMismatch
	}
	a := AdjustmentApproval{Approver: approver, RequestHash: r.RequestHash, ApprovedAt: now}
	next := r
	next.Approvals = append(append([]AdjustmentApproval(nil), r.Approvals...), a)
	if len(next.Approvals) >= RequiredApprovals {
		next.Status = AdjustmentApproved
	}
	next.UpdatedAt = now
	return next, a, nil
}

// Close rejects (from pending) or cancels (from pending or approved) the
// request. Stopping a request never moves money, so it takes no second actor.
// Closing to the status the request already has is a no-op.
func (r AdjustmentRequest) Close(to AdjustmentStatus, now time.Time) (AdjustmentRequest, bool, error) {
	if to == r.Status {
		return r, false, nil
	}
	ok := (to == AdjustmentRejected && r.Status == AdjustmentPending) ||
		(to == AdjustmentCancelled && (r.Status == AdjustmentPending || r.Status == AdjustmentApproved))
	if !ok {
		return r, false, fmt.Errorf("%w: request %s is %s and cannot become %s", ErrAdjustmentState, r.ID, r.Status, to)
	}
	next := r
	next.Status = to
	next.UpdatedAt = now
	return next, true, nil
}

// Transaction builds the posted transaction an approved request executes as:
// its content verbatim, with fresh ids and the idempotency key
// "adjustment-request:<id>".
func (r AdjustmentRequest) Transaction(newID func() (uuid.UUID, error), now time.Time) (Transaction, error) {
	if r.Status != AdjustmentApproved {
		return Transaction{}, fmt.Errorf("%w: request %s is %s, not approved", ErrAdjustmentState, r.ID, r.Status)
	}
	id, err := newID()
	if err != nil {
		return Transaction{}, err
	}
	postedAt := now
	t := Transaction{
		ID:                  id,
		TenantID:            r.TenantID,
		LedgerID:            r.LedgerID,
		Reference:           r.Reference,
		Description:         r.Description,
		IdempotencyKey:      AdjustmentIdempotencyPrefix + r.ID.String(),
		Status:              TransactionPosted,
		EffectiveAt:         r.EffectiveAt,
		EffectiveAtProvided: true,
		PostedAt:            &postedAt,
		AdjustsPeriodID:     r.AdjustsPeriodID,
		Metadata:            r.Metadata,
		CreatedAt:           now,
		Postings:            make([]Posting, len(r.Postings)),
	}
	for i, p := range r.Postings {
		pid, err := newID()
		if err != nil {
			return Transaction{}, err
		}
		p.ID = pid
		t.Postings[i] = p
	}
	return t, nil
}
