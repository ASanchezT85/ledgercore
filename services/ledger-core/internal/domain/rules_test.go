// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math"
	"math/big"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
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
	h := RuleHash(r)
	if len(h) != 32 || !bytes.Equal(h, RuleHash(depositRule(cash, fees))) {
		t.Fatalf("hash not stable: %x", h)
	}
	r.Lines[1].Amount = "gross"
	if bytes.Equal(h, RuleHash(r)) {
		t.Fatal("hash ignores a changed line")
	}
	other := depositRule(cash, fees)
	other.EventType = "deposit.other"
	if bytes.Equal(h, RuleHash(other)) {
		t.Fatal("hash ignores the event type")
	}
	withComputed := depositRule(cash, fees)
	withComputed.Computed = []RuleAmount{{Name: "x", Op: OpSum, Of: []string{"gross"}}}
	if bytes.Equal(h, RuleHash(withComputed)) {
		t.Fatal("hash ignores the computed amounts")
	}
}

// Golden: the hash of an ADR-014 rule (no computed amounts, no repeated or
// signed lines) is the one stored before ADR-027, byte for byte.
func TestRuleHashGoldenADR014(t *testing.T) {
	cash := uuid.MustParse("00000000-0000-0000-0000-00000000000a")
	fees := uuid.MustParse("00000000-0000-0000-0000-00000000000b")
	const want = "5eae32a070deeeee01722e5c306aab2e9186a522f5020dcca7e125d15a690443"
	if got := hex.EncodeToString(RuleHash(depositRule(cash, fees))); got != want {
		t.Fatalf("ADR-014 rule hash changed: %s, want %s", got, want)
	}
}

// orderRule: a marketplace order. The buyer pays the gross; each seller gets
// its amount less a 12 % commission (half_up), which goes to fees.
func orderRule(fees uuid.UUID) PostingRule {
	return PostingRule{EventType: "order.paid", Version: 1,
		Computed: []RuleAmount{
			{Name: "commission", Each: "sellers", Op: OpMul, Of: []string{"amount"}, Factor: "0.12", Rounding: RoundHalfUp},
			{Name: "payout", Each: "sellers", Op: OpSub, Of: []string{"amount", "commission"}},
			{Name: "gross", Op: OpSum, Of: []string{"sellers.amount"}},
		},
		Lines: []RuleLine{
			{Account: "buyer", Direction: DirectionDebit, Amount: "gross"},
			{Each: "sellers", Account: "seller", Direction: DirectionCredit, Amount: "payout"},
			{Each: "sellers", AccountID: &fees, Direction: DirectionCredit, Amount: "commission"},
		}}
}

func seller(acc uuid.UUID, amount int64) EventItem {
	return EventItem{Amounts: map[string]int64{"amount": amount}, Accounts: map[string]uuid.UUID{"seller": acc}}
}

func TestPostingRuleRepeatedLinesAndComputedAmounts(t *testing.T) {
	fees, buyer, s1, s2 := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	r := orderRule(fees)
	if err := r.Validate(); err != nil {
		t.Fatalf("Validate = %v", err)
	}
	event := func() EventParams {
		return EventParams{Asset: "USD", Amounts: map[string]int64{}, Accounts: map[string]uuid.UUID{"buyer": buyer},
			Lists: map[string][]EventItem{"sellers": {seller(s1, 60_005), seller(s2, 40_000)}}}
	}
	ps, err := r.Apply(event())
	if err != nil {
		t.Fatalf("Apply = %v", err)
	}
	// Golden: 12 % of 600.05 is 72.006 → 72.01 (half_up); of 400.00, 48.00.
	want := []Posting{
		{AccountID: buyer, Direction: DirectionDebit, Amount: money.Amount{Asset: "USD", Units: 100_005}},
		{AccountID: s1, Direction: DirectionCredit, Amount: money.Amount{Asset: "USD", Units: 52_804}},
		{AccountID: s2, Direction: DirectionCredit, Amount: money.Amount{Asset: "USD", Units: 35_200}},
		{AccountID: fees, Direction: DirectionCredit, Amount: money.Amount{Asset: "USD", Units: 7_201}},
		{AccountID: fees, Direction: DirectionCredit, Amount: money.Amount{Asset: "USD", Units: 4_800}},
	}
	if len(ps) != len(want) {
		t.Fatalf("Apply = %+v, want %+v", ps, want)
	}
	for i := range want {
		if ps[i] != want[i] {
			t.Fatalf("posting %d = %+v, want %+v", i, ps[i], want[i])
		}
	}
	if err := ValidateBalanced(ps); err != nil {
		t.Fatalf("balanced = %v", err)
	}
	// No sellers: nothing to book.
	empty := event()
	empty.Lists["sellers"] = nil
	if ps, err := r.Apply(empty); err != nil || len(ps) != 0 {
		t.Fatalf("empty list = (%+v, %v)", ps, err)
	}

	for name, mutate := range map[string]func(*EventParams){
		"missing list":        func(p *EventParams) { p.Lists = nil },
		"extra list":          func(p *EventParams) { p.Lists["buyers"] = nil },
		"item missing amount": func(p *EventParams) { p.Lists["sellers"][0].Amounts = map[string]int64{} },
		"item missing role":   func(p *EventParams) { p.Lists["sellers"][1].Accounts = map[string]uuid.UUID{} },
		"item extra amount":   func(p *EventParams) { p.Lists["sellers"][0].Amounts["tip"] = 1 },
		"item extra role":     func(p *EventParams) { p.Lists["sellers"][0].Accounts["other"] = s2 },
		"computed supplied":   func(p *EventParams) { p.Amounts["gross"] = 1 },
		"item shadows event":  func(p *EventParams) { p.Lists["sellers"][0].Accounts["buyer"] = s2 },
		"negative payout":     func(p *EventParams) { p.Lists["sellers"][0].Amounts["amount"] = -100 },
		"too many items":      func(p *EventParams) { p.Lists["sellers"] = make([]EventItem, MaxListItems+1) },
	} {
		p := event()
		mutate(&p)
		if _, err := r.Apply(p); !errors.Is(err, ErrInvalidEvent) {
			t.Errorf("%s: Apply = %v, want ErrInvalidEvent", name, err)
		}
	}
}

func TestPostingRuleComputedValidate(t *testing.T) {
	fees := uuid.New()
	for name, mutate := range map[string]func(*PostingRule){
		"bad op":              func(r *PostingRule) { r.Computed[0].Op = "div" },
		"mul two operands":    func(r *PostingRule) { r.Computed[0].Of = []string{"amount", "amount"} },
		"sub one operand":     func(r *PostingRule) { r.Computed[1].Of = []string{"amount"} },
		"no factor":           func(r *PostingRule) { r.Computed[0].Factor = "" },
		"negative factor":     func(r *PostingRule) { r.Computed[0].Factor = "-0.12" },
		"no rounding":         func(r *PostingRule) { r.Computed[0].Rounding = "" },
		"factor on sum":       func(r *PostingRule) { r.Computed[2].Factor = "2" },
		"duplicate name":      func(r *PostingRule) { r.Computed[1].Name = "commission" },
		"forward reference":   func(r *PostingRule) { r.Computed[0].Of = []string{"payout"} },
		"item amount at top":  func(r *PostingRule) { r.Computed[2].Of = []string{"payout"} },
		"list sum in item":    func(r *PostingRule) { r.Computed[1].Of = []string{"sellers.amount", "commission"} },
		"line out of scope":   func(r *PostingRule) { r.Lines[0].Amount = "payout" },
		"bad each":            func(r *PostingRule) { r.Lines[1].Each = "Sellers" },
		"negative not signed": func(r *PostingRule) { r.Lines[2].NegativeAccount = "loss" },
		"two negatives": func(r *PostingRule) {
			r.Lines[2].Signed, r.Lines[2].NegativeAccount, r.Lines[2].NegativeAccountID = true, "loss", &fees
		},
	} {
		r := orderRule(fees)
		mutate(&r)
		if err := r.Validate(); !errors.Is(err, ErrInvalidRule) {
			t.Errorf("%s: Validate() = %v, want ErrInvalidRule", name, err)
		}
	}
}

func TestMulRound(t *testing.T) {
	half := big.NewRat(1, 2)
	for _, c := range []struct {
		v    int64
		mode string
		want int64
	}{
		{5, RoundDown, 2}, {5, RoundUp, 3}, {5, RoundHalfUp, 3}, {5, RoundHalfEven, 2},
		{7, RoundHalfEven, 4}, {-5, RoundDown, -2}, {-5, RoundUp, -3}, {-5, RoundHalfUp, -3},
		{-5, RoundHalfEven, -2}, {-7, RoundHalfEven, -4}, {4, RoundUp, 2},
	} {
		if got, ok := MulRound(c.v, half, c.mode); !ok || got != c.want {
			t.Errorf("MulRound(%d, 1/2, %s) = %d, want %d", c.v, c.mode, got, c.want)
		}
	}
	if _, ok := MulRound(math.MaxInt64, big.NewRat(2, 1), RoundDown); ok {
		t.Fatal("overflow not reported")
	}
}

// A remittance whose spread can be a gain or a loss: one signed line, with a
// loss account for negative spreads.
func TestPostingRuleSignedLine(t *testing.T) {
	cash, gain, loss, wallet := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	r := PostingRule{EventType: "remittance.paid", Version: 1,
		Computed: []RuleAmount{{Name: "spread", Op: OpSub, Of: []string{"charged", "paid"}}},
		Lines: []RuleLine{
			{AccountID: &cash, Direction: DirectionDebit, Amount: "charged"},
			{Account: "wallet", Direction: DirectionCredit, Amount: "paid"},
			{AccountID: &gain, Direction: DirectionCredit, Amount: "spread", Signed: true, NegativeAccountID: &loss},
		}}
	if err := r.Validate(); err != nil {
		t.Fatalf("Validate = %v", err)
	}
	ev := func(charged, paid int64) EventParams {
		return EventParams{Asset: "USD", Amounts: map[string]int64{"charged": charged, "paid": paid},
			Accounts: map[string]uuid.UUID{"wallet": wallet}}
	}
	ps, err := r.Apply(ev(1000, 950))
	if err != nil || len(ps) != 3 || ps[2].AccountID != gain || ps[2].Direction != DirectionCredit || ps[2].Amount.Units != 50 {
		t.Fatalf("gain = (%+v, %v)", ps, err)
	}
	ps, err = r.Apply(ev(1000, 1030))
	if err != nil || len(ps) != 3 || ps[2].AccountID != loss || ps[2].Direction != DirectionDebit || ps[2].Amount.Units != 30 {
		t.Fatalf("loss = (%+v, %v)", ps, err)
	}
	if err := ValidateBalanced(ps); err != nil {
		t.Fatalf("loss balanced = %v", err)
	}
	// Without a negative account the same account takes the other side.
	r.Lines[2].NegativeAccountID = nil
	if ps, _ := r.Apply(ev(1000, 1030)); ps[2].AccountID != gain || ps[2].Direction != DirectionDebit {
		t.Fatalf("signed without negative account = %+v", ps[2])
	}
}

// Golden (sim_fx.py): 1,000.00 MXN at a mid rate of 0.055 is 55.00 USD; the
// customer gets 99 % (54.45) and the 0.55 spread is income, as a group of one
// member per asset that passes CheckConversion (ADR-028).
func TestPostingRuleConvert(t *testing.T) {
	mxn, usd, fx, income := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	q := FXQuote{ID: uuid.New(), BaseAsset: "MXN", QuoteAsset: "USD", Rate: "0.055", ExpiresAt: time.Now().Add(time.Hour)}
	r := PostingRule{EventType: "fx.convert", Version: 1, FX: &RuleFX{AccountID: &fx},
		Computed: []RuleAmount{
			{Name: "mid", Op: OpConvert, Of: []string{"sold"}, Rounding: RoundDown},
			{Name: "bought", Op: OpMul, Of: []string{"mid"}, Factor: "0.99", Rounding: RoundDown},
			{Name: "spread", Op: OpSub, Of: []string{"mid", "bought"}},
		},
		Lines: []RuleLine{
			{Account: "from", Direction: DirectionDebit, Amount: "sold", Asset: "MXN"},
			{AccountID: &fx, Direction: DirectionCredit, Amount: "sold", Asset: "MXN"},
			{AccountID: &fx, Direction: DirectionDebit, Amount: "mid", Asset: "USD"},
			{Account: "to", Direction: DirectionCredit, Amount: "bought", Asset: "USD"},
			{AccountID: &income, Direction: DirectionCredit, Amount: "spread", Asset: "USD"},
		}}
	if err := r.Validate(); err != nil {
		t.Fatalf("Validate = %v", err)
	}
	p := EventParams{Amounts: map[string]int64{"sold": 100_000}, Accounts: map[string]uuid.UUID{"from": mxn, "to": usd}, FXQuoteID: &q.ID}
	ps, err := r.ApplyQuote(p, &q)
	if err != nil {
		t.Fatalf("ApplyQuote = %v", err)
	}
	if ps[2].Amount.Units != 5_500 || ps[3].Amount.Units != 5_445 || ps[4].Amount.Units != 55 {
		t.Fatalf("legs = %+v", ps)
	}
	members := SplitByAsset(ps)
	if len(members) != 2 || len(members[0]) != 2 || len(members[1]) != 3 || members[1][0].Amount.Asset != "USD" {
		t.Fatalf("members = %+v", members)
	}
	txs := []Transaction{{Postings: members[0]}, {Postings: members[1]}}
	if err := ValidateGroupMembers(txs); err != nil {
		t.Fatalf("members = %v", err)
	}
	if err := CheckConversion(q, fx, txs, time.Now()); err != nil {
		t.Fatalf("CheckConversion = %v", err)
	}
	if bytes.Equal(RuleHash(r), RuleHash(PostingRule{EventType: r.EventType, Computed: r.Computed, Lines: r.Lines})) {
		t.Fatal("hash ignores fx")
	}

	if _, err := r.Apply(p); !errors.Is(err, ErrInvalidEvent) {
		t.Errorf("no quote supplied = %v, want ErrInvalidEvent", err)
	}
	noID := p
	noID.FXQuoteID = nil
	if _, err := r.ApplyQuote(noID, &q); !errors.Is(err, ErrInvalidEvent) {
		t.Errorf("no fx_quote_id = %v, want ErrInvalidEvent", err)
	}
	plain := depositRule(fx, income)
	if _, err := plain.ApplyQuote(EventParams{Asset: "USD", Amounts: map[string]int64{"gross": 1, "net": 1, "fee": 0},
		Accounts: map[string]uuid.UUID{"wallet": usd}, FXQuoteID: &q.ID}, &q); !errors.Is(err, ErrInvalidEvent) {
		t.Errorf("fx_quote_id on a plain rule = %v, want ErrInvalidEvent", err)
	}
	noFX := r
	noFX.FX = nil
	if err := noFX.Validate(); !errors.Is(err, ErrInvalidRule) {
		t.Errorf("convert without fx = %v, want ErrInvalidRule", err)
	}
	badFX := r
	badFX.FX = &RuleFX{AccountID: &fx, Account: "fx"}
	if err := badFX.Validate(); !errors.Is(err, ErrInvalidRule) {
		t.Errorf("fx with two accounts = %v, want ErrInvalidRule", err)
	}
}

func TestQuoteUnitFactor(t *testing.T) {
	// 1 USD = 150 JPY: one cent is 1.5 yen (JPY has no minor unit).
	q := &FXQuote{BaseAsset: "USD", QuoteAsset: "JPY", Rate: "150"}
	f, err := q.UnitFactor()
	if err != nil || f.Cmp(big.NewRat(3, 2)) != 0 {
		t.Fatalf("UnitFactor = (%v, %v), want 3/2", f, err)
	}
	if _, err := (*FXQuote)(nil).UnitFactor(); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("nil quote = %v", err)
	}
}
