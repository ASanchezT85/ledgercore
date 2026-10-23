// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"testing"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
)

func TestStepUpThresholdsReached(t *testing.T) {
	leg := func(d Direction, asset string, units int64) Posting {
		return Posting{Direction: d, Amount: money.Amount{Asset: asset, Units: units}}
	}
	// 600 + 400 USD out of two accounts into one: gross 1000 USD.
	split := []Posting{
		leg(DirectionDebit, "USD", 600), leg(DirectionDebit, "USD", 400), leg(DirectionCredit, "USD", 1000),
		leg(DirectionDebit, "EUR", 5), leg(DirectionCredit, "EUR", 5),
	}
	cases := []struct {
		name string
		th   StepUpThresholds
		want bool
	}{
		{"off", nil, false},
		{"at the threshold", StepUpThresholds{"USD": 1000}, true},
		{"below it", StepUpThresholds{"USD": 1001}, false},
		{"another asset only", StepUpThresholds{"MXN": 1}, false},
		{"second asset", StepUpThresholds{"USD": 5000, "EUR": 5}, true},
	}
	for _, tc := range cases {
		if _, got := tc.th.Reached(split); got != tc.want {
			t.Errorf("%s: Reached = %v, want %v", tc.name, got, tc.want)
		}
	}
	if err := (StepUpThresholds{"USD": 0}).Validate(); err == nil {
		t.Error("a zero threshold was accepted")
	}
	if err := (StepUpThresholds{"usd!": 1}).Validate(); err == nil {
		t.Error("a malformed asset was accepted")
	}
}
