// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package domain

import (
	"bytes"
	"errors"
	"testing"

	"github.com/google/uuid"
)

// depositRule: cash (fixed) is debited the gross; the customer's wallet (a
// role) is credited the net and fees (fixed) the fee.
func depositRule(cash, fees uuid.UUID) PostingRule {
	return PostingRule{EventType: "deposit.settled", Version: 1, Lines: []RuleLine{
		{AccountID: &cash, Direction: DirectionDebit, Amount: "gross"},
		{Account: "wallet", Direction: DirectionCredit, Amount: "net"},
		{AccountID: &fees, Direction: DirectionCredit, Amount: "fee"},
	}}
}

func TestPostingRuleValidate(t *testing.T) {
	cash, fees := uuid.New(), uuid.New()
	if err := depositRule(cash, fees).Validate(); err != nil {
		t.Fatalf("valid rule = %v", err)
	}
	for name, mutate := range map[string]func(*PostingRule){
		"bad event type":     func(r *PostingRule) { r.EventType = "Deposit" },
		"one line":           func(r *PostingRule) { r.Lines = r.Lines[:1] },
		"both account kinds": func(r *PostingRule) { r.Lines[1].AccountID = &cash },
		"no account":         func(r *PostingRule) { r.Lines[0].AccountID = nil },
		"bad role":           func(r *PostingRule) { r.Lines[1].Account = "Wallet" },
		"bad direction":      func(r *PostingRule) { r.Lines[0].Direction = "LEFT" },
		"bad amount name":    func(r *PostingRule) { r.Lines[0].Amount = "gross amount" },
		"bad asset":          func(r *PostingRule) { r.Lines[0].Asset = "usd" },
		"credits only":       func(r *PostingRule) { r.Lines[0].Direction = DirectionCredit },
	} {
		r := depositRule(cash, fees)
		r.Lines = append([]RuleLine(nil), r.Lines...)
		mutate(&r)
		if err := r.Validate(); !errors.Is(err, ErrInvalidRule) {
			t.Errorf("%s: Validate() = %v, want ErrInvalidRule", name, err)
		}
	}
}

func TestPostingRuleApply(t *testing.T) {
	cash, fees, wallet := uuid.New(), uuid.New(), uuid.New()
	r := depositRule(cash, fees)
	ev := func(gross, net, fee int64) EventParams {
		return EventParams{Asset: "USD", Amounts: map[string]int64{"gross": gross, "net": net, "fee": fee},
			Accounts: map[string]uuid.UUID{"wallet": wallet}}
	}

	ps, err := r.Apply(ev(10000, 9700, 300))
	if err != nil || len(ps) != 3 || ps[1].AccountID != wallet || ps[1].Amount.Units != 9700 || ps[0].Amount.Asset != "USD" {
		t.Fatalf("Apply = (%+v, %v)", ps, err)
	}
	if err := ValidateBalanced(ps); err != nil {
		t.Fatalf("balanced event = %v", err)
	}
	// Same event, same rule: same postings (ids are the caller's).
	again, _ := r.Apply(ev(10000, 9700, 300))
	for i := range ps {
		if again[i] != ps[i] {
			t.Fatalf("Apply is not deterministic: %+v vs %+v", again[i], ps[i])
		}
	}
	// A zero fee skips its line; the rest still balances.
	if ps, err := r.Apply(ev(10000, 10000, 0)); err != nil || len(ps) != 2 || ValidateBalanced(ps) != nil {
		t.Fatalf("fee-free = (%+v, %v)", ps, err)
	}
	// Inconsistent amounts fit the rule but do not balance.
	if ps, err := r.Apply(ev(10000, 9800, 300)); err != nil || !errors.Is(ValidateBalanced(ps), ErrUnbalanced) {
		t.Fatalf("inconsistent amounts = (%v, %v), want unbalanced", err, ValidateBalanced(ps))
	}

	for name, p := range map[string]EventParams{
		"missing amount": {Asset: "USD", Amounts: map[string]int64{"gross": 1, "net": 1}, Accounts: map[string]uuid.UUID{"wallet": wallet}},
		"extra amount":   {Asset: "USD", Amounts: map[string]int64{"gross": 1, "net": 1, "fee": 0, "tip": 1}, Accounts: map[string]uuid.UUID{"wallet": wallet}},
		"missing role":   {Asset: "USD", Amounts: map[string]int64{"gross": 1, "net": 1, "fee": 0}},
		"extra role":     {Asset: "USD", Amounts: map[string]int64{"gross": 1, "net": 1, "fee": 0}, Accounts: map[string]uuid.UUID{"wallet": wallet, "other": wallet}},
		"no asset":       {Amounts: map[string]int64{"gross": 1, "net": 1, "fee": 0}, Accounts: map[string]uuid.UUID{"wallet": wallet}},
		"negative":       {Asset: "USD", Amounts: map[string]int64{"gross": 1, "net": 2, "fee": -1}, Accounts: map[string]uuid.UUID{"wallet": wallet}},
	} {
		if _, err := r.Apply(p); !errors.Is(err, ErrInvalidEvent) {
			t.Errorf("%s: Apply = %v, want ErrInvalidEvent", name, err)
		}
	}

	// A line with its own asset ignores the event's.
	r.Lines[2].Asset = "EUR"
	if ps, _ := r.Apply(ev(1, 1, 1)); ps[2].Amount.Asset != "EUR" {
		t.Fatalf("line asset = %s, want EUR", ps[2].Amount.Asset)
	}
}

func TestRuleHash(t *testing.T) {
	cash, fees := uuid.New(), uuid.New()
	r := depositRule(cash, fees)
	h := RuleHash(r.EventType, r.Lines)
	if len(h) != 32 || !bytes.Equal(h, RuleHash(r.EventType, depositRule(cash, fees).Lines)) {
		t.Fatalf("hash not stable: %x", h)
	}
	r.Lines[1].Amount = "gross"
	if bytes.Equal(h, RuleHash(r.EventType, r.Lines)) {
		t.Fatal("hash ignores a changed line")
	}
	if bytes.Equal(h, RuleHash("deposit.other", depositRule(cash, fees).Lines)) {
		t.Fatal("hash ignores the event type")
	}
}
