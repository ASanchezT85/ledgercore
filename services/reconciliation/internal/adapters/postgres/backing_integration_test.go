// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"

	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/app"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/domain"
)

// ADR-020 section 2: ledger.provider_backing.broken opens one critical,
// run-less exception per break on the tenant's system source. The ledger repeats
// the event while the break lasts, so a repeat opens nothing; after the
// exception is resolved a break that is still there opens a new one.
func TestProviderBackingBreakOpensOneExceptionPerBreak(t *testing.T) {
	pool := auditPool(t)
	svc := app.NewService(NewStore(pool), slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	tenantID, otherTenant, ledgerID := uuid.New(), uuid.New(), uuid.New()
	brk := func(kind, provider, amount string) app.ProviderBackingBreak {
		return app.ProviderBackingBreak{LedgerID: ledgerID, Kind: kind, Provider: provider, Asset: "USD", Amount: amount, DetectedAt: time.Now().UTC()}
	}
	record := func(tenant uuid.UUID, b app.ProviderBackingBreak) bool {
		t.Helper()
		opened, err := svc.RecordProviderBackingBreak(ctx, tenant, b)
		if err != nil {
			t.Fatalf("record %+v: %v", b, err)
		}
		return opened
	}
	open := func(tenant uuid.UUID) []domain.Discrepancy {
		t.Helper()
		ds, err := svc.ListDiscrepancies(ctx, tenant, domain.DiscrepancyFilter{Status: domain.DiscrepancyOpen}, 50, httpx.Cursor{})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		return ds
	}

	if !record(tenantID, brk("negative_custody", "bank_x", "100")) {
		t.Fatal("first event must open an exception")
	}
	if record(tenantID, brk("negative_custody", "bank_x", "120")) {
		t.Fatal("a repeat of the same break must open nothing")
	}
	if !record(tenantID, brk("ledger_shortfall", "", "700")) || !record(tenantID, brk("negative_custody", "psp_z", "5")) {
		t.Fatal("other breaks (another kind, another provider) must open their own exception")
	}
	ds := open(tenantID)
	if len(ds) != 3 {
		t.Fatalf("open exceptions = %d, want 3", len(ds))
	}
	for _, d := range ds {
		if d.Kind != domain.KindProviderBackingBreak || d.Severity != domain.SeverityCritical || d.RunID != nil {
			t.Errorf("exception = %+v, want a run-less critical provider_backing_break", d)
		}
	}
	if got := open(otherTenant); len(got) != 0 {
		t.Fatalf("another tenant sees %d exceptions, want 0 (RLS)", len(got))
	}
	if !record(otherTenant, brk("negative_custody", "bank_x", "100")) {
		t.Fatal("the same break in another tenant is its own exception")
	}

	// Resolve the bank_x one: the next event, with the break still there, opens a new exception.
	var bankX domain.Discrepancy
	for _, d := range ds {
		if d.Details["provider"] == "bank_x" {
			bankX = d
		}
	}
	resolved := domain.DiscrepancyResolved
	if _, err := svc.UpdateDiscrepancy(ctx, tenantID, bankX.ID, app.DiscrepancyPatch{Status: &resolved, ResolutionNote: "funded"}); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !record(tenantID, brk("negative_custody", "bank_x", "100")) {
		t.Fatal("a break that outlives its resolved exception must open a new one")
	}
	if got := open(tenantID); len(got) != 3 {
		t.Fatalf("open exceptions after re-open = %d, want 3", len(got))
	}
}
