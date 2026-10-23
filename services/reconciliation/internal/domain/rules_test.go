// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"math"
	"strings"
	"testing"

	"github.com/google/uuid"
)

var bankAccount = uuid.MustParse("0192f000-0000-7000-8000-00000000b001")

// leg is a mirror entry on account acct carrying metadata settlement_id=batch.
func leg(acct uuid.UUID, ref, batch string, amount int64, dir string) MirrorEntry {
	return MirrorEntry{ID: uuid.New(), AccountID: acct, Reference: ref, Amount: amount, Asset: "USD",
		Direction: dir, Metadata: map[string]string{"settlement_id": batch}}
}

func TestMatchRuleValidate(t *testing.T) {
	acct := bankAccount
	ok := []MatchRule{
		DefaultRule(),
		{Cardinality: OneToMany, GroupBy: GroupByMetadata, MetadataKey: "settlement_id", AccountID: &acct},
		{Cardinality: ManyToOne, GroupBy: GroupByReference, AccountID: &acct, AmountTolerance: 5},
	}
	for _, r := range ok {
		if err := r.Validate(); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
	}
	bad := map[string]MatchRule{
		"aggregate without account": {Cardinality: OneToMany, GroupBy: GroupByReference},
		"metadata without key":      {Cardinality: OneToOne, GroupBy: GroupByMetadata},
		"key without metadata":      {Cardinality: OneToOne, GroupBy: GroupByReference, MetadataKey: "x"},
		"negative tolerance":        {Cardinality: OneToOne, GroupBy: GroupByReference, AmountTolerance: -1},
		"unknown cardinality":       {Cardinality: "many_to_many", GroupBy: GroupByReference},
	}
	for name, r := range bad {
		if r.Validate() == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

// One bank credit settles a batch of three captures (1:N by metadata). The
// other legs of those transactions are on other accounts and stay out.
func TestMatchOneToManyByMetadata(t *testing.T) {
	acct := bankAccount
	other := uuid.New()
	r := MatchRule{Cardinality: OneToMany, GroupBy: GroupByMetadata, MetadataKey: "settlement_id", AccountID: &acct}
	mirror := []MirrorEntry{
		leg(acct, "cap-1", "S-9", 1000, DirectionDebit), leg(other, "cap-1", "S-9", 1000, DirectionCredit),
		leg(acct, "cap-2", "S-9", 2500, DirectionDebit), leg(other, "cap-2", "S-9", 2500, DirectionCredit),
		leg(acct, "cap-3", "S-9", 500, DirectionDebit), leg(other, "cap-3", "S-9", 500, DirectionCredit),
	}
	x := ExternalTransaction{ID: uuid.New(), ExternalRef: "S-9", Amount: 4000, Asset: "USD", Direction: DirectionDebit}

	res := Match(r, []ExternalTransaction{x}, mirror)
	if len(res.Findings) != 0 || len(res.Matches) != 1 {
		t.Fatalf("want 1 match, got %+v", res)
	}
	g := res.Matches[0]
	if len(g.ExternalIDs) != 1 || len(g.EntryIDs) != 3 {
		t.Fatalf("group = %d rows / %d entries, want 1 / 3", len(g.ExternalIDs), len(g.EntryIDs))
	}

	// A second statement row for the same batch is a duplicate, not a re-sum.
	dup := x
	dup.ID = uuid.New()
	res = Match(r, []ExternalTransaction{x, dup}, mirror)
	if len(res.Matches) != 1 || len(res.Findings) != 1 || res.Findings[0].Kind != KindDuplicate || res.Findings[0].External.ID != dup.ID {
		t.Fatalf("second row: want a duplicate finding, got %+v", res.Findings)
	}
}

// One ledger payout is paid in two wires (N:1), within a 2-unit tolerance.
func TestMatchManyToOneWithTolerance(t *testing.T) {
	acct := bankAccount
	r := MatchRule{Cardinality: ManyToOne, GroupBy: GroupByReference, AccountID: &acct, AmountTolerance: 2}
	payout := leg(acct, "po-77", "", 10000, DirectionCredit)
	w1 := ExternalTransaction{ID: uuid.New(), ExternalRef: "po-77", Amount: 6000, Asset: "USD"}
	w2 := ExternalTransaction{ID: uuid.New(), ExternalRef: "po-77", Amount: 3999, Asset: "USD"}

	res := Match(r, []ExternalTransaction{w1, w2}, []MirrorEntry{payout})
	if len(res.Findings) != 0 || len(res.Matches) != 1 || len(res.Matches[0].ExternalIDs) != 2 {
		t.Fatalf("want one 2:1 match, got %+v", res)
	}

	// Short by more than the tolerance: one finding names the whole group.
	w2.Amount = 3000
	res = Match(r, []ExternalTransaction{w1, w2}, []MirrorEntry{payout})
	if len(res.Matches) != 0 || len(res.Findings) != 1 {
		t.Fatalf("want one group finding, got %+v", res)
	}
	f := res.Findings[0]
	if f.Kind != KindAmountMismatch || f.External.ID != w1.ID || len(f.Others) != 1 || f.Others[0].ID != w2.ID ||
		!strings.Contains(f.Detail, "statement sums 9000 USD") {
		t.Fatalf("finding = %+v", f)
	}

	// Two ledger entries under one key is not N:1.
	res = Match(r, []ExternalTransaction{w1}, []MirrorEntry{payout, leg(acct, "po-77", "", 1, DirectionCredit)})
	if len(res.Findings) != 1 || !strings.Contains(res.Findings[0].Detail, "expects one ledger entry") {
		t.Fatalf("want a cardinality finding, got %+v", res.Findings)
	}
}

func TestMatchGroupGuards(t *testing.T) {
	acct := bankAccount
	r := MatchRule{Cardinality: OneToMany, GroupBy: GroupByReference, AccountID: &acct}
	x := ExternalTransaction{ID: uuid.New(), ExternalRef: "k", Amount: 10, Asset: "USD", Direction: DirectionCredit}
	if res := Match(r, []ExternalTransaction{x}, []MirrorEntry{leg(acct, "k", "", 10, DirectionDebit)}); len(res.Findings) != 1 {
		t.Errorf("direction disagreement must not match: %+v", res)
	}
	if res := Match(r, []ExternalTransaction{x}, nil); len(res.Findings) != 1 || res.Findings[0].Kind != KindMissingInternal {
		t.Errorf("no candidates must be missing_internal: %+v", res)
	}
	x.Direction = ""
	big := []MirrorEntry{leg(acct, "k", "", math.MaxInt64, DirectionDebit), leg(acct, "k", "", 1, DirectionDebit)}
	if res := Match(r, []ExternalTransaction{x}, big); len(res.Findings) != 1 || !strings.Contains(res.Findings[0].Detail, "overflow") {
		t.Errorf("an overflowing sum must not match: %+v", res)
	}
}

func TestMatchOneToOneKeepsV1AndAddsTolerance(t *testing.T) {
	x := ext("dep-1", 1050, "USD")
	m := entry("dep-1", 1049, "USD")
	if res := Match(DefaultRule(), []ExternalTransaction{x}, []MirrorEntry{m}); len(res.Matches) != 0 {
		t.Fatalf("the default rule is exact: %+v", res)
	}
	r := DefaultRule()
	r.AmountTolerance = 1
	if res := Match(r, []ExternalTransaction{x}, []MirrorEntry{m}); len(res.Matches) != 1 {
		t.Fatalf("tolerance 1 must match: %+v", res)
	}
}

func TestWithin(t *testing.T) {
	cases := []struct {
		a, b, tol int64
		want      bool
	}{
		{5, 5, 0, true}, {5, 7, 2, true}, {7, 5, 1, false},
		{math.MaxInt64, math.MinInt64, math.MaxInt64, false},
		{math.MinInt64, 0, math.MaxInt64, false},
	}
	for _, c := range cases {
		if got := within(c.a, c.b, c.tol); got != c.want {
			t.Errorf("within(%d,%d,%d) = %v", c.a, c.b, c.tol, got)
		}
	}
}
