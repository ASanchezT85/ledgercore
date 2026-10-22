// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package domain

import (
	"strings"
	"testing"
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
