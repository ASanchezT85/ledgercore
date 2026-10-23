// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"time"

	"github.com/google/uuid"
)

// PostingGroupRequest is the maker-checker request for a large posting group
// (6.32): the group as sent (Payload) and the hash that identifies it. It has
// the same lifecycle, statuses and approval rules as an AdjustmentRequest,
// which it reuses so the two cannot drift apart.
type PostingGroupRequest struct {
	ID             uuid.UUID
	TenantID       uuid.UUID
	LedgerID       uuid.UUID
	IdempotencyKey string
	Payload        []byte // JSON of app.CreatePostingGroupInput
	Members        int
	RequestHash    []byte
	Maker          string
	Status         AdjustmentStatus
	Approvals      []AdjustmentApproval
	GroupID        *uuid.UUID
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (r PostingGroupRequest) asAdjustment() AdjustmentRequest {
	return AdjustmentRequest{ID: r.ID, RequestHash: r.RequestHash, Maker: r.Maker, Status: r.Status,
		Approvals: r.Approvals, UpdatedAt: r.UpdatedAt}
}

func (r PostingGroupRequest) withAdjustment(a AdjustmentRequest) PostingGroupRequest {
	r.Status, r.Approvals, r.UpdatedAt = a.Status, a.Approvals, a.UpdatedAt
	return r
}

// Approve records approver's sign-off on hash (AdjustmentRequest.Approve).
func (r PostingGroupRequest) Approve(approver string, hash []byte, now time.Time) (PostingGroupRequest, AdjustmentApproval, error) {
	a, ap, err := r.asAdjustment().Approve(approver, hash, now)
	if err != nil {
		return r, ap, err
	}
	return r.withAdjustment(a), ap, nil
}

// Close rejects or cancels the request (AdjustmentRequest.Close).
func (r PostingGroupRequest) Close(to AdjustmentStatus, now time.Time) (PostingGroupRequest, bool, error) {
	a, changed, err := r.asAdjustment().Close(to, now)
	if err != nil {
		return r, false, err
	}
	return r.withAdjustment(a), changed, nil
}
