// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
)

func sideOf(asset string, units int64) Transaction {
	return Transaction{Postings: []Posting{
		{AccountID: uuid.New(), Direction: DirectionDebit, Amount: money.Amount{Asset: asset, Units: units}},
		{AccountID: uuid.New(), Direction: DirectionCredit, Amount: money.Amount{Asset: asset, Units: units}},
	}}
}

func TestPairReversalScopes(t *testing.T) {
	src, dst := sideOf("USD", 10000), sideOf("USD", 10000)
	if a, b, err := PairReversalScopes(src, dst, nil); err != nil || a.Amount != nil || b.Amount != nil {
		t.Fatalf("full = (%+v, %+v, %v), want zero scopes", a, b, err)
	}
	a, b, err := PairReversalScopes(src, dst, &money.Amount{Asset: "USD", Units: 2500})
	if err != nil || a.Amount.Units != 2500 || b.Amount.Units != 2500 || b.Amount.Asset != "USD" {
		t.Fatalf("partial = (%+v, %+v, %v), want 2500 on both", a, b, err)
	}
	// The target side is scaled by the same proportion, rounded down.
	if _, b, err := PairReversalScopes(sideOf("USD", 10000), sideOf("EUR", 9000), &money.Amount{Asset: "USD", Units: 3333}); err != nil || b.Amount.Asset != "EUR" || b.Amount.Units != 2999 {
		t.Fatalf("scaled = (%+v, %v), want 2999 EUR", b.Amount, err)
	}
	for name, amount := range map[string]*money.Amount{
		"zero":      {Asset: "USD", Units: 0},
		"too large": {Asset: "USD", Units: 10001},
	} {
		if _, _, err := PairReversalScopes(src, dst, amount); !errors.Is(err, ErrReversalAmount) {
			t.Errorf("%s: %v, want ErrReversalAmount", name, err)
		}
	}
	multi := src
	multi.Postings = append(append([]Posting{}, multi.Postings...), Posting{AccountID: uuid.New(), Direction: DirectionDebit, Amount: money.Amount{Asset: "EUR", Units: 1}})
	if _, _, err := PairReversalScopes(multi, dst, &money.Amount{Asset: "USD", Units: 1}); !errors.Is(err, ErrReversalAmount) {
		t.Errorf("multi-asset side: %v, want ErrReversalAmount", err)
	}
}
