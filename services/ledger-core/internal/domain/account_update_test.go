// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

func ptr[T any](v T) *T { return &v }

func TestValidAccountStatus(t *testing.T) {
	for s, want := range map[string]bool{
		AccountActive: true, AccountFrozen: true, AccountClosed: true,
		"": false, "Active": false, "deleted": false,
	} {
		if got := ValidAccountStatus(s); got != want {
			t.Errorf("ValidAccountStatus(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestApplyAccountUpdate(t *testing.T) {
	wallet := func(status string) Account {
		return Account{ID: uuid.New(), Type: AccountLiability, NormalBalance: NormalCredit,
			Status: status, AllowNegative: false, Postable: true}
	}
	empty := []Balance{{Asset: "USD", PostedDebits: 500, PostedCredits: 500}}

	cases := []struct {
		name        string
		from        string
		u           AccountUpdate
		balances    []Balance
		wantStatus  string
		wantAllow   bool
		wantChanged bool
		wantErr     error
	}{
		{"freeze", AccountActive, AccountUpdate{Status: ptr(AccountFrozen)}, nil, AccountFrozen, false, true, nil},
		{"unfreeze", AccountFrozen, AccountUpdate{Status: ptr(AccountActive)}, nil, AccountActive, false, true, nil},
		{"freeze ignores the balance", AccountActive, AccountUpdate{Status: ptr(AccountFrozen)},
			[]Balance{{Asset: "USD", PostedCredits: 900, Held: 100}}, AccountFrozen, false, true, nil},
		{"allow negative only", AccountActive, AccountUpdate{AllowNegative: ptr(true)}, nil, AccountActive, true, true, nil},
		{"both fields", AccountActive, AccountUpdate{Status: ptr(AccountFrozen), AllowNegative: ptr(true)}, nil, AccountFrozen, true, true, nil},
		{"same values are a no-op", AccountActive, AccountUpdate{Status: ptr(AccountActive), AllowNegative: ptr(false)}, nil, AccountActive, false, false, nil},
		{"close an empty account", AccountActive, AccountUpdate{Status: ptr(AccountClosed)}, empty, AccountClosed, false, true, nil},
		{"close a frozen empty account", AccountFrozen, AccountUpdate{Status: ptr(AccountClosed)}, nil, AccountClosed, false, true, nil},
		{"closing again is a no-op", AccountClosed, AccountUpdate{Status: ptr(AccountClosed)}, nil, AccountClosed, false, false, nil},
		{"reopen a closed account", AccountClosed, AccountUpdate{Status: ptr(AccountActive)}, nil, AccountClosed, false, false, ErrAccountClosed},
		{"unfreeze a closed account", AccountClosed, AccountUpdate{Status: ptr(AccountFrozen)}, nil, AccountClosed, false, false, ErrAccountClosed},
		{"policy of a closed account", AccountClosed, AccountUpdate{AllowNegative: ptr(true)}, nil, AccountClosed, false, false, ErrAccountClosed},
		{"close with a posted balance", AccountActive, AccountUpdate{Status: ptr(AccountClosed)},
			[]Balance{{Asset: "USD", PostedCredits: 1}}, AccountActive, false, false, ErrAccountNotEmpty},
		{"close with a negative balance", AccountActive, AccountUpdate{Status: ptr(AccountClosed)},
			[]Balance{{Asset: "USD", PostedDebits: 1}}, AccountActive, false, false, ErrAccountNotEmpty},
		{"close with active holds", AccountActive, AccountUpdate{Status: ptr(AccountClosed)},
			[]Balance{{Asset: "USD", Held: 1}}, AccountActive, false, false, ErrAccountNotEmpty},
		{"close with pending drafts", AccountActive, AccountUpdate{Status: ptr(AccountClosed)},
			[]Balance{{Asset: "USD", PendingDebits: 1}}, AccountActive, false, false, ErrAccountNotEmpty},
		{"one non-empty asset blocks the close", AccountActive, AccountUpdate{Status: ptr(AccountClosed)},
			[]Balance{empty[0], {Asset: "EUR", PostedCredits: 7}}, AccountActive, false, false, ErrAccountNotEmpty},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := wallet(c.from)
			got, changed, err := before.Apply(c.u, c.balances)
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("Apply() error = %v, want %v", err, c.wantErr)
			}
			if got.Status != c.wantStatus || got.AllowNegative != c.wantAllow || changed != c.wantChanged {
				t.Errorf("Apply() = (status %s, allow_negative %v, changed %v), want (%s, %v, %v)",
					got.Status, got.AllowNegative, changed, c.wantStatus, c.wantAllow, c.wantChanged)
			}
			if got.ID != before.ID || got.Type != before.Type || got.NormalBalance != before.NormalBalance {
				t.Errorf("Apply() touched fields outside the update: %+v", got)
			}
		})
	}
}

func TestApplyRejectsParentAccounts(t *testing.T) {
	parent := Account{ID: uuid.New(), Path: "liabilities:customers", Status: AccountActive, Postable: false}
	for name, u := range map[string]AccountUpdate{
		"freeze": {Status: ptr(AccountFrozen)},
		"close":  {Status: ptr(AccountClosed)},
		"policy": {AllowNegative: ptr(true)},
	} {
		if _, changed, err := parent.Apply(u, nil); !errors.Is(err, ErrNotPostable) || changed {
			t.Errorf("%s on a parent = (changed %v, %v), want ErrNotPostable", name, changed, err)
		}
	}
	// A request that changes nothing stays a no-op, even on a parent.
	if _, changed, err := parent.Apply(AccountUpdate{Status: ptr(AccountActive)}, nil); err != nil || changed {
		t.Errorf("no-op on a parent = (changed %v, %v), want (false, nil)", changed, err)
	}
}

func TestApplyFundClass(t *testing.T) {
	leaf := Account{ID: uuid.New(), Type: AccountAsset, NormalBalance: NormalDebit,
		Status: AccountActive, FundClass: FundOwn, Postable: true}
	got, changed, err := leaf.Apply(AccountUpdate{FundClass: ptr(FundCustomer)}, nil)
	if err != nil || !changed || got.FundClass != FundCustomer {
		t.Fatalf("leaf: (%s, %v, %v), want customer, changed", got.FundClass, changed, err)
	}
	if _, changed, err := leaf.Apply(AccountUpdate{FundClass: ptr(FundOwn)}, nil); err != nil || changed {
		t.Fatalf("same class: changed=%v err=%v, want a no-op", changed, err)
	}
	parent := leaf
	parent.Postable = false
	if _, _, err := parent.Apply(AccountUpdate{FundClass: ptr(FundCustomer)}, nil); !errors.Is(err, ErrNotPostable) {
		t.Fatalf("parent: err = %v, want ErrNotPostable", err)
	}
	closed := leaf
	closed.Status = AccountClosed
	if _, _, err := closed.Apply(AccountUpdate{FundClass: ptr(FundCustomer)}, nil); !errors.Is(err, ErrAccountClosed) {
		t.Fatalf("closed: err = %v, want ErrAccountClosed", err)
	}
}
