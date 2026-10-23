// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"fmt"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
)

// MaxStepUpThresholds bounds how many assets one ledger's step-up policy lists.
const MaxStepUpThresholds = 100

// StepUpThresholds is a ledger's step-up policy (ADR-030): per asset, the
// gross amount in minor units at or above which a person (a console user)
// must hold a fresh TOTP elevation to post the transaction. An asset that is
// not listed never asks; an empty policy is off, the default.
type StepUpThresholds map[string]int64

// Validate checks asset codes and that every threshold is positive.
func (t StepUpThresholds) Validate() error {
	if len(t) > MaxStepUpThresholds {
		return fmt.Errorf("at most %d step-up thresholds per ledger", MaxStepUpThresholds)
	}
	for asset, units := range t {
		if err := money.ValidateAssetCode(asset); err != nil {
			return err
		}
		if units <= 0 {
			return fmt.Errorf("step-up threshold for %s must be greater than zero", asset)
		}
	}
	return nil
}

// Reached reports the first asset whose gross amount in postings (the sum of
// its debits, which equals the sum of its credits) meets its threshold.
func (t StepUpThresholds) Reached(postings []Posting) (string, bool) {
	if len(t) == 0 {
		return "", false
	}
	gross := map[string]int64{}
	for _, p := range postings {
		if p.Direction == DirectionDebit {
			gross[p.Amount.Asset] += p.Amount.Units
		}
	}
	for asset, units := range gross {
		if limit, ok := t[asset]; ok && units >= limit {
			return asset, true
		}
	}
	return "", false
}
