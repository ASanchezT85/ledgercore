// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
)

func usd(u int64) money.Amount { return money.Amount{Asset: "USD", Units: u} }

// A deposit of 10000 with a 300 fee, reversed by 3333: each side is scaled
// pro rata with the largest remainder, so both still sum to 3333.
func TestApplyReversalScopePartial(t *testing.T) {
	cash, wallet, fees := uuid.New(), uuid.New(), uuid.New()
	orig := Transaction{ID: uuid.New(), Status: TransactionPosted, Postings: []Posting{
		{AccountID: cash, Direction: DirectionDebit, Amount: usd(10000)},
		{AccountID: wallet, Direction: DirectionCredit, Amount: usd(9700)},
		{AccountID: fees, Direction: DirectionCredit, Amount: usd(300)},
	}}
	rev, err := Reverse(orig, uuid.New(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	amt := usd(3333)
	full, err := ApplyReversalScope(&rev, orig, ReversalScope{Amount: &amt}, 0)
	if err != nil || full {
		t.Fatalf("partial = (full %v, %v), want partial", full, err)
	}
	got := map[uuid.UUID]int64{}
	for _, p := range rev.Postings {
		got[p.AccountID] = p.Amount.Units
	}
	// 9700*3333/10000 = 3233.01, 300*3333/10000 = 99.99: the fee takes the unit.
	if got[cash] != 3333 || got[wallet] != 3233 || got[fees] != 100 {
		t.Errorf("scaled postings = %v", got)
	}
	if err := ValidateBalanced(rev.Postings); err != nil {
		t.Errorf("scaled reversal does not balance: %v", err)
	}

	// The rest closes it; more than the rest is refused.
	rest := usd(6667)
	rev2, _ := Reverse(orig, uuid.New(), time.Now())
	if full, err := ApplyReversalScope(&rev2, orig, ReversalScope{Amount: &rest}, 3333); err != nil || !full {
		t.Errorf("closing partial = (full %v, %v), want full", full, err)
	}
	over := usd(6668)
	rev3, _ := Reverse(orig, uuid.New(), time.Now())
	if _, err := ApplyReversalScope(&rev3, orig, ReversalScope{Amount: &over}, 3333); !errors.Is(err, ErrReversalExceedsRemain) {
		t.Errorf("over-reversal = %v, want ErrReversalExceedsRemain", err)
	}
	// A full reversal after a partial is over-reversal too.
	rev4, _ := Reverse(orig, uuid.New(), time.Now())
	if _, err := ApplyReversalScope(&rev4, orig, ReversalScope{}, 1); !errors.Is(err, ErrReversalExceedsRemain) {
		t.Errorf("full after partial = %v, want ErrReversalExceedsRemain", err)
	}
}

func TestApplyReversalScopeRefusals(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	orig := Transaction{ID: uuid.New(), Status: TransactionPosted, Postings: []Posting{
		{AccountID: a, Direction: DirectionDebit, Amount: usd(100)},
		{AccountID: b, Direction: DirectionCredit, Amount: usd(100)},
	}}
	cases := map[string]struct {
		orig  Transaction
		scope ReversalScope
		want  error
	}{
		"other asset":   {orig, ReversalScope{Amount: &money.Amount{Asset: "EUR", Units: 10}}, ErrReversalAmount},
		"zero":          {orig, ReversalScope{Amount: &money.Amount{Asset: "USD"}}, ErrReversalAmount},
		"of a reversal": {func() Transaction { o := orig; o.ReversesID = &a; return o }(), ReversalScope{Amount: &money.Amount{Asset: "USD", Units: 10}}, ErrReversalAmount},
		"stray account": {orig, ReversalScope{AccountOverrides: map[uuid.UUID]uuid.UUID{uuid.New(): a}}, ErrReversalOverride},
	}
	for name, c := range cases {
		rev, _ := Reverse(c.orig, uuid.New(), time.Now())
		if _, err := ApplyReversalScope(&rev, c.orig, c.scope, 0); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}

	// An override moves the leg and nothing else.
	other := uuid.New()
	rev, _ := Reverse(orig, uuid.New(), time.Now())
	if _, err := ApplyReversalScope(&rev, orig, ReversalScope{AccountOverrides: map[uuid.UUID]uuid.UUID{b: other}}, 0); err != nil {
		t.Fatal(err)
	}
	if rev.Postings[0].AccountID != a || rev.Postings[1].AccountID != other || rev.Postings[1].Direction != DirectionDebit {
		t.Errorf("override postings = %+v", rev.Postings)
	}
}

func TestNewReversalState(t *testing.T) {
	orig := Transaction{Postings: []Posting{{Direction: DirectionDebit, Amount: usd(100)}, {Direction: DirectionCredit, Amount: usd(100)}}}
	for reversed, want := range map[int64]TransactionStatus{0: TransactionPosted, 40: TransactionPartiallyReversed, 100: TransactionReversed} {
		if got := NewReversalState(orig, reversed).EffectiveStatus; got != want {
			t.Errorf("reversed %d: %s, want %s", reversed, got, want)
		}
	}
}
