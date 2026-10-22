// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package domain

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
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
	// `correct` arrives with the close (ADR-019 step 3); `close` is not a stage.
	for _, s := range []MovementStage{"", "Authorize", "correct", "close", "settle"} {
		if s.Valid() {
			t.Errorf("%q is valid", s)
		}
	}
}

func TestMovementRefCheck(t *testing.T) {
	id := uuid.New()
	if err := (MovementRef{ID: id, Stage: StageCapture}).Check(); err != nil {
		t.Errorf("valid ref: %v", err)
	}
	for name, r := range map[string]MovementRef{
		"no id":         {Stage: StageCapture},
		"no stage":      {ID: id},
		"unknown stage": {ID: id, Stage: "settle"},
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
		// A terminal movement admits nothing.
		{MovementCompleted, StageComplete, MovementCompleted, ErrMovementClosed},
		{MovementFailed, StageAuthorize, MovementFailed, ErrMovementClosed},
		{MovementCancelled, StageFail, MovementCancelled, ErrMovementClosed},
	} {
		m := Movement{ID: uuid.New(), Status: c.status}
		got, err := m.Admit(c.stage)
		if !errors.Is(err, c.wantErr) || got != c.want {
			t.Errorf("%s + %s = (%s, %v), want (%s, %v)", c.status, c.stage, got, err, c.want, c.wantErr)
		}
	}
}
