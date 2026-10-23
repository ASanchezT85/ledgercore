// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package app

import (
	"context"
	"fmt"
	"math/big"
	"regexp"
	"sort"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// MaxFXQuotes bounds the quotes of one FX position report.
const MaxFXQuotes = 20

// assetCodeRe is the asset code shape the API accepts.
var assetCodeRe = regexp.MustCompile(`^[A-Z0-9_]{1,16}$`)

// FXPosition reports, per asset, the open position of the ledger's conversion
// accounts and its customer funds and liabilities (the coverage report). With
// a reporting asset and the quotes the client names, each row and a total are
// also valued in that asset (half-even rounding, a quote used in either
// direction); an asset no quote reaches is listed in Unvalued and left out of
// the total. It is derived: it books nothing and sources no rates.
func (s *Service) FXPosition(ctx context.Context, tenantID, ledgerID uuid.UUID, reporting string, quoteIDs []uuid.UUID) (domain.FXPositionReport, error) {
	if reporting == "" && len(quoteIDs) > 0 {
		return domain.FXPositionReport{}, fmt.Errorf("%w: quote_id needs reporting_asset", ErrValidation)
	}
	if reporting != "" && !assetCodeRe.MatchString(reporting) {
		return domain.FXPositionReport{}, fmt.Errorf("%w: reporting_asset is not an asset code", ErrValidation)
	}
	if len(quoteIDs) > MaxFXQuotes {
		return domain.FXPositionReport{}, fmt.Errorf("%w: at most %d quote_id", ErrValidation, MaxFXQuotes)
	}
	cov, err := s.store.Coverage(ctx, tenantID, ledgerID, nil)
	if err != nil {
		return domain.FXPositionReport{}, err
	}
	nets, err := s.store.FXConversionNets(ctx, tenantID, ledgerID)
	if err != nil {
		return domain.FXPositionReport{}, err
	}
	byAsset := map[string]*domain.FXPositionRow{}
	row := func(a string) *domain.FXPositionRow {
		r, ok := byAsset[a]
		if !ok {
			r = &domain.FXPositionRow{Asset: a}
			byAsset[a] = r
		}
		return r
	}
	for _, c := range cov {
		r := row(c.Asset)
		r.CustomerAssets, r.CustomerLiabilities = c.Assets, c.Liabilities
	}
	for _, n := range nets {
		row(n.Asset).ConversionNet = n.Net
	}
	assets := make([]string, 0, len(byAsset))
	for a := range byAsset {
		assets = append(assets, a)
	}
	sort.Strings(assets)

	rep := domain.FXPositionReport{LedgerID: ledgerID, ReportingAsset: reporting}
	for _, id := range quoteIDs {
		q, err := s.store.GetFXQuote(ctx, tenantID, id)
		if err != nil {
			return domain.FXPositionReport{}, err
		}
		rep.Quotes = append(rep.Quotes, q)
	}
	var total domain.FXValue
	for _, a := range assets {
		r := byAsset[a]
		if reporting != "" {
			v, err := valueRow(*r, reporting, rep.Quotes)
			if err != nil {
				return domain.FXPositionReport{}, err
			}
			r.Value = v
			if v == nil {
				rep.Unvalued = append(rep.Unvalued, a)
			} else if total, err = addValue(total, *v); err != nil {
				return domain.FXPositionReport{}, err
			}
		}
		rep.Rows = append(rep.Rows, *r)
	}
	if reporting != "" {
		rep.Total = &total
	}
	return rep, nil
}

// valueRow values a row in reporting with the one quote that prices its asset
// against it; nil when no quote does, an error when two do.
func valueRow(r domain.FXPositionRow, reporting string, quotes []domain.FXQuote) (*domain.FXValue, error) {
	if r.Asset == reporting {
		return &domain.FXValue{ConversionNet: r.ConversionNet, CustomerAssets: r.CustomerAssets, CustomerLiabilities: r.CustomerLiabilities}, nil
	}
	var factor *big.Rat
	var used *domain.FXQuote
	for i := range quotes {
		f, ok, err := domain.QuoteFactor(quotes[i], r.Asset, reporting)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrValidation, err)
		}
		if !ok {
			continue
		}
		if used != nil {
			return nil, fmt.Errorf("%w: quotes %s and %s both price %s/%s", ErrValidation, used.ID, quotes[i].ID, r.Asset, reporting)
		}
		factor, used = f, &quotes[i]
	}
	if used == nil {
		return nil, nil
	}
	v := domain.FXValue{QuoteID: &used.ID}
	for _, p := range []struct {
		in  int64
		out *int64
	}{{r.ConversionNet, &v.ConversionNet}, {r.CustomerAssets, &v.CustomerAssets}, {r.CustomerLiabilities, &v.CustomerLiabilities}} {
		out, ok := domain.ValueInReporting(p.in, factor)
		if !ok {
			return nil, fmt.Errorf("%w: the value of %s in %s does not fit 64 bits", ErrValidation, r.Asset, reporting)
		}
		*p.out = out
	}
	return &v, nil
}

// addValue adds v to the running total, refusing an int64 overflow.
func addValue(t, v domain.FXValue) (domain.FXValue, error) {
	add := func(x, y int64) (int64, bool) {
		z := x + y
		return z, (z >= x) == (y >= 0)
	}
	var ok1, ok2, ok3 bool
	t.ConversionNet, ok1 = add(t.ConversionNet, v.ConversionNet)
	t.CustomerAssets, ok2 = add(t.CustomerAssets, v.CustomerAssets)
	t.CustomerLiabilities, ok3 = add(t.CustomerLiabilities, v.CustomerLiabilities)
	if !ok1 || !ok2 || !ok3 {
		return t, fmt.Errorf("%w: the total does not fit 64 bits", ErrValidation)
	}
	t.QuoteID = nil
	return t, nil
}
