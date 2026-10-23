// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
)

// 6.16: the position of the conversion account per asset, valued in a
// reporting asset with the quotes the client names; nothing is booked.
func TestFXPositionValuesInTheReportingAsset(t *testing.T) {
	s, _ := newTestStore(t)
	f := newFXFixture(t, s)
	ctx := context.Background()
	if _, _, err := f.svc.CreatePostingGroup(ctx, f.tenantID, f.conversion("pos-1", 10000, 9213)); err != nil {
		t.Fatalf("convert: %v", err)
	}

	rep, err := f.svc.FXPosition(ctx, f.tenantID, f.ledger.ID, "", nil)
	if err != nil {
		t.Fatalf("position: %v", err)
	}
	nets := map[string]int64{}
	for _, r := range rep.Rows {
		nets[r.Asset] = r.ConversionNet
		if r.Value != nil {
			t.Errorf("%s valued without a reporting asset", r.Asset)
		}
	}
	if nets["USD"] != -10000 || nets["EUR"] != 9213 || rep.Total != nil {
		t.Errorf("nets = %v total=%v, want USD -10000, EUR 9213, no total", nets, rep.Total)
	}

	// 9213 EUR cents at the USD->EUR quote 0.9213 is exactly 10000 USD cents.
	rep, err = f.svc.FXPosition(ctx, f.tenantID, f.ledger.ID, "USD", []uuid.UUID{f.quote.ID})
	if err != nil {
		t.Fatalf("valued: %v", err)
	}
	for _, r := range rep.Rows {
		if r.Value == nil {
			t.Fatalf("%s is not valued", r.Asset)
		}
		if r.Asset == "EUR" && (r.Value.ConversionNet != 10000 || r.Value.QuoteID == nil || *r.Value.QuoteID != f.quote.ID) {
			t.Errorf("EUR value = %+v, want 10000 by the quote", r.Value)
		}
		if r.Asset == "USD" && (r.Value.ConversionNet != -10000 || r.Value.QuoteID != nil) {
			t.Errorf("USD value = %+v, want -10000 without a quote", r.Value)
		}
	}
	if rep.Total == nil || rep.Total.ConversionNet != 0 || len(rep.Unvalued) != 0 {
		t.Errorf("total = %+v unvalued=%v, want a flat position", rep.Total, rep.Unvalued)
	}

	// No quote reaches GBP; with no quote, EUR stays unvalued.
	rep, _ = f.svc.FXPosition(ctx, f.tenantID, f.ledger.ID, "GBP", []uuid.UUID{f.quote.ID})
	if len(rep.Unvalued) != 2 {
		t.Errorf("unvalued = %v, want EUR and USD", rep.Unvalued)
	}
	rep, _ = f.svc.FXPosition(ctx, f.tenantID, f.ledger.ID, "USD", nil)
	if len(rep.Unvalued) != 1 || rep.Unvalued[0] != "EUR" {
		t.Errorf("unvalued = %v, want EUR", rep.Unvalued)
	}

	if _, err := f.svc.FXPosition(ctx, f.tenantID, f.ledger.ID, "", []uuid.UUID{f.quote.ID}); !errors.Is(err, app.ErrValidation) {
		t.Errorf("quote without reporting asset = %v, want ErrValidation", err)
	}
	if _, err := f.svc.FXPosition(ctx, f.tenantID, f.ledger.ID, "USD", []uuid.UUID{uuid.New()}); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("unknown quote = %v, want ErrNotFound", err)
	}
	if _, err := f.svc.FXPosition(ctx, f.tenantID, uuid.New(), "", nil); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("unknown ledger = %v, want ErrNotFound", err)
	}
}
