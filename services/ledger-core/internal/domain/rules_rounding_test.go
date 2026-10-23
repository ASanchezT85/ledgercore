// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"testing"

	"github.com/google/uuid"
)

func side(ps []Posting, d Direction) (n int64) {
	for _, p := range ps {
		if p.Direction == d {
			n += p.Amount.Units
		}
	}
	return n
}

// A percentage fee (2.9 %): fee is rounded by the rule's mode and net is
// gross − fee, so the pair always adds to gross, whatever the odd cents: the
// cent a rounding gains or loses lands on the net, never outside the entry.
func TestRuleRoundingPercentageFee(t *testing.T) {
	cash, fees, wallet := uuid.New(), uuid.New(), uuid.New()
	for _, mode := range []string{RoundDown, RoundUp, RoundHalfUp, RoundHalfEven} {
		r := PostingRule{EventType: "deposit.settled", Version: 1,
			Computed: []RuleAmount{
				{Name: "fee", Op: OpMul, Of: []string{"gross"}, Factor: "0.029", Rounding: mode},
				{Name: "net", Op: OpSub, Of: []string{"gross", "fee"}},
			},
			Lines: depositRule(cash, fees).Lines}
		if err := r.Validate(); err != nil {
			t.Fatal(err)
		}
		for gross := int64(1); gross <= 20_000; gross++ {
			ps, err := r.Apply(EventParams{Asset: "USD", Amounts: map[string]int64{"gross": gross},
				Accounts: map[string]uuid.UUID{"wallet": wallet}})
			if err != nil {
				t.Fatalf("%s gross=%d: %v", mode, gross, err)
			}
			if err := ValidateBalanced(ps); err != nil {
				t.Fatalf("%s gross=%d: %v", mode, gross, err)
			}
		}
	}
	// Golden: 2.9 % of 10.01 is 0.29029; of 0.50, 0.0145 (a tie never occurs
	// at 2.9 %, so half_up and half_even agree).
	rate, _ := ParseRate("0.029")
	for _, c := range []struct {
		gross int64
		mode  string
		want  int64
	}{
		{1001, RoundHalfUp, 29}, {1001, RoundUp, 30}, {1001, RoundDown, 29},
		{50, RoundHalfUp, 1}, {50, RoundHalfEven, 1}, {50, RoundDown, 1}, {50, RoundUp, 2},
	} {
		if got, _ := MulRound(c.gross, rate, c.mode); got != c.want {
			t.Errorf("2.9%% of %d (%s) = %d, want %d", c.gross, c.mode, got, c.want)
		}
	}
}

// Prorating a fee across providers: each item's fee is rounded on its own, the
// item stays balanced, and the fee income is the sum of the rounded item fees,
// which can differ from the rounded fee of the total by a few cents. That is
// the rule (round per item), deterministic and never unbalanced.
func TestRuleRoundingProratedFee(t *testing.T) {
	fees, buyer := uuid.New(), uuid.New()
	r := PostingRule{EventType: "order.paid", Version: 1,
		Computed: []RuleAmount{
			{Name: "fee", Each: "providers", Op: OpMul, Of: []string{"amount"}, Factor: "0.029", Rounding: RoundHalfUp},
			{Name: "payout", Each: "providers", Op: OpSub, Of: []string{"amount", "fee"}},
			{Name: "gross", Op: OpSum, Of: []string{"providers.amount"}},
		},
		Lines: []RuleLine{
			{Account: "buyer", Direction: DirectionDebit, Amount: "gross"},
			{Each: "providers", Account: "seller", Direction: DirectionCredit, Amount: "payout"},
			{Each: "providers", AccountID: &fees, Direction: DirectionCredit, Amount: "fee"},
		}}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	// Three providers of 0.50: 2.9 % of 0.50 is 0.0145 → 0.01 each (0.03),
	// while 2.9 % of 1.50 is 0.0435 → 0.04.
	ps, err := r.Apply(EventParams{Asset: "USD", Amounts: map[string]int64{}, Accounts: map[string]uuid.UUID{"buyer": buyer},
		Lists: map[string][]EventItem{"providers": {seller(uuid.New(), 50), seller(uuid.New(), 50), seller(uuid.New(), 50)}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateBalanced(ps); err != nil {
		t.Fatal(err)
	}
	var fee int64
	for _, p := range ps {
		if p.AccountID == fees {
			fee += p.Amount.Units
		}
	}
	if fee != 3 || side(ps, DirectionDebit) != 150 {
		t.Fatalf("fee income = %d, debit = %d; want 3 and 150", fee, side(ps, DirectionDebit))
	}
}

// Splitting one payment across providers: the shares come with the event, so
// whatever they miss (or overshoot) by is computed and booked to a declared
// rounding account by a signed line; without that line the entry is refused.
func TestRuleRoundingSplitPayment(t *testing.T) {
	payer, dust := uuid.New(), uuid.New()
	lines := []RuleLine{
		{Account: "payer", Direction: DirectionDebit, Amount: "total"},
		{Each: "providers", Account: "provider", Direction: DirectionCredit, Amount: "share"},
	}
	withDust := PostingRule{EventType: "payment.split", Version: 1,
		Computed: []RuleAmount{{Name: "rounding", Op: OpSub, Of: []string{"total", "providers.share"}}},
		Lines:    append(append([]RuleLine{}, lines...), RuleLine{AccountID: &dust, Direction: DirectionCredit, Amount: "rounding", Signed: true})}
	without := PostingRule{EventType: "payment.split", Version: 1,
		Computed: []RuleAmount{}, Lines: lines}
	if err := withDust.Validate(); err != nil {
		t.Fatal(err)
	}
	event := func(shares ...int64) EventParams {
		items := make([]EventItem, len(shares))
		for i, s := range shares {
			items[i] = EventItem{Amounts: map[string]int64{"share": s}, Accounts: map[string]uuid.UUID{"provider": uuid.New()}}
		}
		return EventParams{Asset: "USD", Amounts: map[string]int64{"total": 10_000},
			Accounts: map[string]uuid.UUID{"payer": payer}, Lists: map[string][]EventItem{"providers": items}}
	}
	for _, c := range []struct {
		name   string
		shares []int64
		dust   int64 // credited to the rounding account; negative means debited
	}{
		{"exact", []int64{5_000, 5_000}, 0},
		{"a cent short", []int64{3_333, 3_333, 3_333}, 1},
		{"two cents over", []int64{3_334, 3_334, 3_334}, -2},
	} {
		ps, err := withDust.Apply(event(c.shares...))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if err := ValidateBalanced(ps); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
		var got int64
		for _, p := range ps {
			if p.AccountID == dust {
				got = p.Amount.Units
				if p.Direction == DirectionDebit {
					got = -got
				}
			}
		}
		if got != c.dust {
			t.Errorf("%s: rounding account got %d, want %d", c.name, got, c.dust)
		}
	}
	// No rounding line: a split that does not add up is rejected, never booked.
	ps, err := without.Apply(event(3_333, 3_333, 3_333))
	if err != nil {
		t.Fatal(err)
	}
	if ValidateBalanced(ps) == nil {
		t.Fatal("an unbalanced split passed")
	}
}
