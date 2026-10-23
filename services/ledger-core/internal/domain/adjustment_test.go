// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

func pendingRequest() AdjustmentRequest {
	return AdjustmentRequest{ID: uuid.New(), Maker: "api_key:maker", Status: AdjustmentPending, RequestHash: []byte{1, 2, 3}}
}

func TestApproveNeedsTwoDistinctCheckersOnTheSameHash(t *testing.T) {
	now := time.Now()
	r := pendingRequest()
	hash := r.RequestHash

	for name, c := range map[string]struct {
		approver string
		hash     []byte
		want     error
	}{
		"maker":      {"api_key:maker", hash, ErrSelfApproval},
		"other hash": {"api_key:a", []byte{9}, ErrRequestHashMismatch},
	} {
		if _, _, err := r.Approve(c.approver, c.hash, now); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", name, err, c.want)
		}
	}

	r, _, err := r.Approve("api_key:a", hash, now)
	if err != nil || r.Status != AdjustmentPending || len(r.Approvals) != 1 {
		t.Fatalf("first approval = (%s, %d, %v), want pending with 1", r.Status, len(r.Approvals), err)
	}
	if _, _, err := r.Approve("api_key:a", hash, now); !errors.Is(err, ErrAlreadyApproved) {
		t.Fatalf("same approver twice: err = %v, want ErrAlreadyApproved", err)
	}
	r, _, err = r.Approve("api_key:b", hash, now)
	if err != nil || r.Status != AdjustmentApproved {
		t.Fatalf("second approval = (%s, %v), want approved", r.Status, err)
	}
	if _, _, err := r.Approve("api_key:c", hash, now); !errors.Is(err, ErrAdjustmentState) {
		t.Fatalf("third approval: err = %v, want ErrAdjustmentState", err)
	}
}

func TestCloseAndExecuteOnlyMoveForward(t *testing.T) {
	now := time.Now()
	cases := []struct {
		from, to AdjustmentStatus
		ok       bool
	}{
		{AdjustmentPending, AdjustmentRejected, true},
		{AdjustmentPending, AdjustmentCancelled, true},
		{AdjustmentApproved, AdjustmentCancelled, true},
		{AdjustmentApproved, AdjustmentRejected, false},
		{AdjustmentExecuted, AdjustmentCancelled, false},
		{AdjustmentRejected, AdjustmentCancelled, false},
	}
	for _, c := range cases {
		r := pendingRequest()
		r.Status = c.from
		_, changed, err := r.Close(c.to, now)
		if c.ok != (err == nil && changed) || (!c.ok && !errors.Is(err, ErrAdjustmentState)) {
			t.Errorf("%s -> %s: (changed %v, err %v), want ok=%v", c.from, c.to, changed, err, c.ok)
		}
	}
	r := pendingRequest()
	r.Status = AdjustmentRejected
	if _, changed, err := r.Close(AdjustmentRejected, now); changed || err != nil {
		t.Errorf("closing to the same status must be a no-op, got (%v, %v)", changed, err)
	}

	if _, err := pendingRequest().Transaction(uuid.NewV7, now); !errors.Is(err, ErrAdjustmentState) {
		t.Errorf("executing a pending request: err = %v, want ErrAdjustmentState", err)
	}
}

func TestAdjustmentIsNeverADraft(t *testing.T) {
	period := uuid.New()
	r := pendingRequest()
	r.Status, r.AdjustsPeriodID = AdjustmentApproved, &period
	executed, err := r.Transaction(uuid.NewV7, time.Now().UTC())
	if err != nil {
		t.Fatalf("transaction: %v", err)
	}
	if executed.Status != TransactionPosted || executed.CheckNotDraftAdjustment() != nil {
		t.Fatalf("executed request = %s (%v), want a posted adjustment", executed.Status, executed.CheckNotDraftAdjustment())
	}
	draft := executed
	draft.Status = TransactionDraft
	if err := draft.CheckNotDraftAdjustment(); !errors.Is(err, ErrInvalidAdjustment) {
		t.Errorf("draft adjustment = %v, want ErrInvalidAdjustment", err)
	}
	draft.AdjustsPeriodID = nil
	if err := draft.CheckNotDraftAdjustment(); err != nil {
		t.Errorf("plain draft = %v, want nil", err)
	}
}
