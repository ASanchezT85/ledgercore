// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

// A frozen account refuses the postings its mode names and takes the others;
// the override relaxes every mode; closed never moves.
func TestCheckMovableByFreezeMode(t *testing.T) {
	frozen := func(m FreezeMode) Account {
		return Account{ID: uuid.New(), Status: AccountFrozen, FreezeMode: m}
	}
	cases := []struct {
		name     string
		account  Account
		override bool
		dir      Direction
		refused  bool
	}{
		{"active debit", Account{Status: AccountActive}, false, DirectionDebit, false},
		{"all refuses debit", frozen(FreezeAll), false, DirectionDebit, true},
		{"all refuses credit", frozen(FreezeAll), false, DirectionCredit, true},
		{"legacy frozen row (no mode) is all", frozen(""), false, DirectionCredit, true},
		{"debits refuses debit", frozen(FreezeDebits), false, DirectionDebit, true},
		{"debits takes credit", frozen(FreezeDebits), false, DirectionCredit, false},
		{"credits refuses credit", frozen(FreezeCredits), false, DirectionCredit, true},
		{"credits takes debit", frozen(FreezeCredits), false, DirectionDebit, false},
		{"override passes all", frozen(FreezeAll), true, DirectionDebit, false},
		{"override passes debits", frozen(FreezeDebits), true, DirectionDebit, false},
		{"override passes credits", frozen(FreezeCredits), true, DirectionCredit, false},
		{"closed refuses", Account{Status: AccountClosed}, false, DirectionCredit, true},
		{"override never reaches closed", Account{Status: AccountClosed}, true, DirectionCredit, true},
	}
	for _, c := range cases {
		err := c.account.CheckMovable(c.override, c.dir)
		if got := errors.Is(err, ErrAccountInactive); got != c.refused {
			t.Errorf("%s: CheckMovable = %v, want refused=%v", c.name, err, c.refused)
		}
	}
}

// A hold reserves what a later debit (credit-normal account) or credit
// (debit-normal) spends, so a debits freeze refuses a wallet's hold and a
// credits freeze takes it.
func TestReservingDirection(t *testing.T) {
	wallet := Account{NormalBalance: NormalCredit, Status: AccountFrozen}
	bank := Account{NormalBalance: NormalDebit, Status: AccountFrozen}
	for _, c := range []struct {
		a       Account
		mode    FreezeMode
		refused bool
	}{
		{wallet, FreezeDebits, true}, {wallet, FreezeCredits, false},
		{bank, FreezeDebits, false}, {bank, FreezeCredits, true},
	} {
		c.a.FreezeMode = c.mode
		err := c.a.CheckActive(c.a.ReservingDirection())
		if got := errors.Is(err, ErrAccountInactive); got != c.refused {
			t.Errorf("%s account frozen %s: hold check = %v, want refused=%v", c.a.NormalBalance, c.mode, err, c.refused)
		}
	}
}

func TestFreezeAndUnfreeze(t *testing.T) {
	active := Account{ID: uuid.New(), Status: AccountActive}
	freeze := FreezeChange{Mode: FreezeDebits, Reason: "court order", CaseRef: "CASE-7"}

	frozen, changed := active.Freeze(freeze)
	if !changed || frozen.Status != AccountFrozen || frozen.FreezeMode != FreezeDebits ||
		frozen.FreezeReason != "court order" || frozen.FreezeCaseRef != "CASE-7" {
		t.Fatalf("freeze = %+v, %v", frozen, changed)
	}
	if _, changed := frozen.Freeze(freeze); changed {
		t.Error("the same freeze again must change nothing")
	}
	wider, changed := frozen.Freeze(FreezeChange{Mode: FreezeAll, Reason: "court order", CaseRef: "CASE-7"})
	if !changed || wider.FreezeMode != FreezeAll {
		t.Errorf("widening the mode = %+v, %v", wider, changed)
	}
	reworded, changed := frozen.Freeze(FreezeChange{Mode: FreezeDebits, Reason: "new order", CaseRef: "CASE-7"})
	if !changed || reworded.FreezeReason != "new order" {
		t.Errorf("a new reason must replace the old one: %+v, %v", reworded, changed)
	}

	thawed, changed := frozen.Freeze(FreezeChange{Unfreeze: true, Reason: "cleared"})
	if !changed || thawed.Status != AccountActive || thawed.FreezeMode != "" || thawed.FreezeReason != "" || thawed.FreezeCaseRef != "" {
		t.Errorf("unfreeze = %+v, %v", thawed, changed)
	}
	if _, changed := active.Freeze(FreezeChange{Unfreeze: true, Reason: "cleared"}); changed {
		t.Error("unfreezing an active account must change nothing")
	}

	closed := Account{ID: uuid.New(), Status: AccountClosed}
	for _, c := range []FreezeChange{freeze, {Unfreeze: true, Reason: "x"}} {
		if got, changed := closed.Freeze(c); changed || got.Status != AccountClosed {
			t.Errorf("a closed account must stay closed: %+v, %v", got, changed)
		}
	}
}

// A bare PATCH of status keeps working: frozen means mode all with no reason,
// and leaving frozen clears whatever the freeze carried.
func TestApplyStatusSetsFreezeFields(t *testing.T) {
	leaf := Account{ID: uuid.New(), Status: AccountActive, Postable: true}
	frozenStatus, activeStatus := AccountFrozen, AccountActive

	frozen, changed, err := leaf.Apply(AccountUpdate{Status: &frozenStatus}, nil)
	if err != nil || !changed || frozen.FreezeMode != FreezeAll || frozen.FreezeReason != "" {
		t.Fatalf("PATCH frozen = %+v, %v, %v", frozen, changed, err)
	}

	frozen.FreezeMode, frozen.FreezeReason, frozen.FreezeCaseRef = FreezeCredits, "r", "c"
	same, changed, err := frozen.Apply(AccountUpdate{Status: &frozenStatus}, nil)
	if err != nil || changed || same.FreezeMode != FreezeCredits {
		t.Errorf("PATCH frozen on a credits freeze must change nothing: %+v, %v, %v", same, changed, err)
	}

	thawed, changed, err := frozen.Apply(AccountUpdate{Status: &activeStatus}, nil)
	if err != nil || !changed || thawed.FreezeMode != "" || thawed.FreezeReason != "" || thawed.FreezeCaseRef != "" {
		t.Errorf("PATCH active = %+v, %v, %v", thawed, changed, err)
	}
}
