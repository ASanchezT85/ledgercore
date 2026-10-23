// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
)

func TestDefaultAllowNegative(t *testing.T) {
	for typ, want := range map[AccountType]bool{
		AccountLiability: false,
		AccountAsset:     true,
		AccountEquity:    true,
		AccountRevenue:   true,
		AccountExpense:   true,
	} {
		if got := DefaultAllowNegative(typ); got != want {
			t.Errorf("DefaultAllowNegative(%s) = %v, want %v", typ, got, want)
		}
	}
}

func TestCheckActive(t *testing.T) {
	for status, wantErr := range map[string]bool{AccountActive: false, AccountFrozen: true, AccountClosed: true} {
		err := Account{ID: uuid.New(), Status: status}.CheckActive(DirectionDebit)
		if got := errors.Is(err, ErrAccountInactive); got != wantErr {
			t.Errorf("status %s: CheckActive() = %v, want inactive=%v", status, err, wantErr)
		}
	}
}

func TestCheckMovableFrozenOverride(t *testing.T) {
	for status, wantErr := range map[string]bool{AccountActive: false, AccountFrozen: false, AccountClosed: true} {
		err := Account{ID: uuid.New(), Status: status}.CheckMovable(true, DirectionDebit)
		if got := errors.Is(err, ErrAccountInactive); got != wantErr {
			t.Errorf("status %s with override: CheckMovable() = %v, want inactive=%v", status, err, wantErr)
		}
	}
}

func TestBalanceDeltasAggregatesAndSorts(t *testing.T) {
	a, b := uuid.MustParse("00000000-0000-0000-0000-00000000000a"), uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	usd := func(units int64) money.Amount { return money.Amount{Asset: "USD", Units: units} }
	got := BalanceDeltas([]Posting{
		{AccountID: b, Direction: DirectionCredit, Amount: usd(70)},
		{AccountID: a, Direction: DirectionDebit, Amount: money.Amount{Asset: "EUR", Units: 5}},
		{AccountID: a, Direction: DirectionDebit, Amount: usd(30)},
		{AccountID: a, Direction: DirectionCredit, Amount: usd(10)},
		{AccountID: b, Direction: DirectionDebit, Amount: usd(50)},
	})
	want := []BalanceDelta{
		{AccountID: a, Asset: "EUR", Debits: 5},
		{AccountID: a, Asset: "USD", Debits: 30, Credits: 10},
		{AccountID: b, Asset: "USD", Debits: 50, Credits: 70},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d deltas, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("delta %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestCheckOverdraft(t *testing.T) {
	wallet := Account{ID: uuid.New(), NormalBalance: NormalCredit} // liability: grows with credits
	cash := Account{ID: uuid.New(), NormalBalance: NormalDebit}
	tests := []struct {
		name    string
		account Account
		allow   bool
		delta   BalanceDelta
		after   Balance
		wantErr bool
	}{
		{"spend down to exactly zero", wallet, false,
			BalanceDelta{Debits: 100}, Balance{PostedCredits: 100, PostedDebits: 100}, false},
		{"spend one unit past zero", wallet, false,
			BalanceDelta{Debits: 101}, Balance{PostedCredits: 100, PostedDebits: 101}, true},
		{"spend into held funds", wallet, false,
			BalanceDelta{Debits: 60}, Balance{PostedCredits: 100, PostedDebits: 60, Held: 50}, true},
		{"overdraft allowed by policy", wallet, true,
			BalanceDelta{Debits: 500}, Balance{PostedCredits: 100, PostedDebits: 500}, false},
		{"a deposit is never rejected, even below zero", wallet, false,
			BalanceDelta{Credits: 10}, Balance{PostedCredits: 10, Held: 50}, false},
		{"debit-normal account lowered by a credit", cash, false,
			BalanceDelta{Credits: 1}, Balance{PostedCredits: 1}, true},
		{"debit-normal account raised by a debit", cash, false,
			BalanceDelta{Debits: 1}, Balance{PostedDebits: 1}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := tt.account
			a.AllowNegative = tt.allow
			tt.delta.AccountID, tt.delta.Asset = a.ID, "USD"
			err := CheckOverdraft(a, tt.delta, tt.after)
			if got := errors.Is(err, ErrOverdraft); got != tt.wantErr {
				t.Errorf("CheckOverdraft() = %v, want overdraft=%v", err, tt.wantErr)
			}
		})
	}
}
