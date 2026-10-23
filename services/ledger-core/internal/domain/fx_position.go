// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package domain

import (
	"math/big"

	"github.com/google/uuid"
)

// AssetNet is a signed amount (debits - credits) of one asset.
type AssetNet struct {
	Asset string
	Net   int64
}

// FXValue is one row of an FX position in the reporting asset. QuoteID is nil
// for the reporting asset itself, which needs no quote.
type FXValue struct {
	ConversionNet       int64
	CustomerAssets      int64
	CustomerLiabilities int64
	QuoteID             *uuid.UUID
}

// FXPositionRow is one asset of the position: the open position (net of the
// ledger's conversion accounts, the ones its fx posting groups cite) and the
// customer funds and liabilities of the coverage report, in minor units.
type FXPositionRow struct {
	Asset               string
	ConversionNet       int64
	CustomerAssets      int64
	CustomerLiabilities int64
	Value               *FXValue // nil when no reporting asset or no quote covers it
}

// FXPositionReport is a derived report; it books nothing.
type FXPositionReport struct {
	LedgerID       uuid.UUID
	ReportingAsset string
	Rows           []FXPositionRow
	Total          *FXValue // sum of the valued rows; nil without a reporting asset
	Unvalued       []string // assets no given quote reaches the reporting asset from
	Quotes         []FXQuote
}

// QuoteFactor is the factor, in minor units, that turns one minor unit of
// asset into reporting using q; false when q does not price that pair (in
// either direction).
func QuoteFactor(q FXQuote, asset, reporting string) (*big.Rat, bool, error) {
	if !(q.BaseAsset == asset && q.QuoteAsset == reporting) && !(q.BaseAsset == reporting && q.QuoteAsset == asset) {
		return nil, false, nil
	}
	f, err := q.UnitFactor()
	if err != nil {
		return nil, false, err
	}
	if q.BaseAsset == asset {
		return f, true, nil
	}
	return new(big.Rat).Inv(f), true, nil
}

// ValueInReporting converts v minor units with the factor, rounding half to
// even. It reports false when the result does not fit an int64.
func ValueInReporting(v int64, f *big.Rat) (int64, bool) {
	return MulRound(v, f, RoundHalfEven)
}
