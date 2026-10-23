// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
)

func TestMovementStatus(t *testing.T) {
	terminal := map[MovementStatus]bool{MovementCompleted: true, MovementFailed: true, MovementCancelled: true}
	for _, s := range movementStatuses {
		if !s.Valid() {
			t.Errorf("%q is not valid", s)
		}
		if s.Terminal() != terminal[s] {
			t.Errorf("%q terminal = %v, want %v", s, s.Terminal(), terminal[s])
		}
	}
	for _, s := range []MovementStatus{"", "OPEN", "closed", "paused"} {
		if s.Valid() {
			t.Errorf("%q is valid", s)
		}
	}
	// "open" in the list filter is every status that is not terminal.
	got := NonTerminalMovementStatuses()
	if len(got) != 4 {
		t.Fatalf("non-terminal statuses = %v", got)
	}
	for _, s := range got {
		if s.Terminal() {
			t.Errorf("%q is terminal", s)
		}
	}
}

func TestValidMovementType(t *testing.T) {
	valid := []string{"remittance", "payroll_run", "card.settled", "a", "0x", "wallet-to-wallet", strings.Repeat("a", 64)}
	invalid := []string{"", "Remittance", "_run", ".x", "-x", "has space", "a/b", "ñ", strings.Repeat("a", 65), "x\n"}
	for _, s := range valid {
		if !ValidMovementType(s) {
			t.Errorf("%q rejected", s)
		}
	}
	for _, s := range invalid {
		if ValidMovementType(s) {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestMovementStage(t *testing.T) {
	for _, s := range movementStages {
		if !s.Valid() {
			t.Errorf("%q is not valid", s)
		}
	}
	// `close` is not a stage: it is an outcome a write may carry.
	for _, s := range []MovementStage{"", "Authorize", "Correct", "close", "settle"} {
		if s.Valid() {
			t.Errorf("%q is valid", s)
		}
	}
}

func TestMovementRefCheck(t *testing.T) {
	id := uuid.New()
	for name, r := range map[string]MovementRef{
		"plain":                {ID: id, Stage: StageCapture},
		"write and close":      {ID: id, Stage: StageComplete, Close: MovementCompleted},
		"correction":           {ID: id, Stage: StageCorrect, Reason: "booked 4.00 short"},
		"longest reason":       {ID: id, Stage: StageCorrect, Reason: strings.Repeat("r", MaxCorrectionReason)},
		"fail and cancel":      {ID: id, Stage: StageFail, Close: MovementCancelled},
		"capture, then failed": {ID: id, Stage: StageCapture, Close: MovementFailed},
	} {
		if err := r.Check(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, r := range map[string]MovementRef{
		"no id":                  {Stage: StageCapture},
		"no stage":               {ID: id},
		"unknown stage":          {ID: id, Stage: "settle"},
		"correct without reason": {ID: id, Stage: StageCorrect},
		"reason too long":        {ID: id, Stage: StageCorrect, Reason: strings.Repeat("r", MaxCorrectionReason+1)},
		"reason off correct":     {ID: id, Stage: StageComplete, Reason: "why"},
		"close to open":          {ID: id, Stage: StageComplete, Close: MovementOpen},
		"close to captured":      {ID: id, Stage: StageComplete, Close: MovementCaptured},
		"close unknown":          {ID: id, Stage: StageComplete, Close: "done"},
		"correct and close":      {ID: id, Stage: StageCorrect, Reason: "x", Close: MovementFailed},
	} {
		if r.Check() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// Admit is the whole status machine of ADR-019 §2 for tagged writes.
func TestMovementAdmit(t *testing.T) {
	type step struct {
		status  MovementStatus
		stage   MovementStage
		want    MovementStatus
		wantErr error
	}
	for _, c := range []step{
		// Ordered stages move forward, skipping is allowed.
		{MovementOpen, StageAuthorize, MovementAuthorized, nil},
		{MovementOpen, StageCapture, MovementCaptured, nil},
		{MovementOpen, StageDispatch, MovementDispatched, nil},
		{MovementAuthorized, StageCapture, MovementCaptured, nil},
		{MovementCaptured, StageDispatch, MovementDispatched, nil},
		// Several writes may share a stage (two partial captures).
		{MovementAuthorized, StageAuthorize, MovementAuthorized, nil},
		{MovementCaptured, StageCapture, MovementCaptured, nil},
		{MovementDispatched, StageDispatch, MovementDispatched, nil},
		// Going back is not allowed.
		{MovementCaptured, StageAuthorize, MovementCaptured, ErrMovementStageInvalid},
		{MovementDispatched, StageCapture, MovementDispatched, ErrMovementStageInvalid},
		{MovementDispatched, StageAuthorize, MovementDispatched, ErrMovementStageInvalid},
		// complete and fail are accepted anywhere and never move the status.
		{MovementOpen, StageComplete, MovementOpen, nil},
		{MovementCaptured, StageFail, MovementCaptured, nil},
		{MovementDispatched, StageComplete, MovementDispatched, nil},
		// A terminal movement admits nothing (correct needs a residual).
		{MovementCompleted, StageComplete, MovementCompleted, ErrMovementClosed},
		{MovementFailed, StageAuthorize, MovementFailed, ErrMovementClosed},
		{MovementCancelled, StageFail, MovementCancelled, ErrMovementClosed},
		{MovementCompleted, StageCorrect, MovementCompleted, ErrMovementClosed},
		// correct is for a closed movement only.
		{MovementOpen, StageCorrect, MovementOpen, ErrMovementStageInvalid},
		{MovementDispatched, StageCorrect, MovementDispatched, ErrMovementStageInvalid},
	} {
		m := Movement{ID: uuid.New(), Status: c.status}
		got, err := m.Admit(c.stage)
		if !errors.Is(err, c.wantErr) || got != c.want {
			t.Errorf("%s + %s = (%s, %v), want (%s, %v)", c.status, c.stage, got, err, c.want, c.wantErr)
		}
	}
	// A closed movement with a residual admits correct, and only correct.
	residual := []money.Amount{{Asset: "USD", Units: 400}}
	for _, st := range []MovementStatus{MovementCompleted, MovementFailed, MovementCancelled} {
		m := Movement{ID: uuid.New(), Status: st, TransitResidual: residual}
		if got, err := m.Admit(StageCorrect); err != nil || got != st {
			t.Errorf("%s with residual + correct = (%s, %v)", st, got, err)
		}
		if _, err := m.Admit(StageComplete); !errors.Is(err, ErrMovementClosed) {
			t.Errorf("%s with residual + complete = %v, want ErrMovementClosed", st, err)
		}
	}
}

// CloseTo is idempotent by outcome, and completed needs a capture first.
func TestMovementCloseTo(t *testing.T) {
	for _, c := range []struct {
		status  MovementStatus
		outcome MovementStatus
		replay  bool
		wantErr error
	}{
		{MovementOpen, MovementFailed, false, nil},
		{MovementOpen, MovementCancelled, false, nil},
		{MovementAuthorized, MovementCancelled, false, nil},
		{MovementCaptured, MovementCompleted, false, nil},
		{MovementDispatched, MovementCompleted, false, nil},
		{MovementDispatched, MovementFailed, false, nil},
		{MovementOpen, MovementCompleted, false, ErrMovementStageInvalid},
		{MovementAuthorized, MovementCompleted, false, ErrMovementStageInvalid},
		{MovementCompleted, MovementCompleted, true, nil},
		{MovementFailed, MovementFailed, true, nil},
		{MovementCompleted, MovementFailed, false, ErrMovementClosed},
		{MovementCancelled, MovementCompleted, false, ErrMovementClosed},
	} {
		replay, err := Movement{ID: uuid.New(), Status: c.status}.CloseTo(c.outcome)
		if replay != c.replay || !errors.Is(err, c.wantErr) {
			t.Errorf("%s closed %s = (%v, %v), want (%v, %v)", c.status, c.outcome, replay, err, c.replay, c.wantErr)
		}
	}
}
