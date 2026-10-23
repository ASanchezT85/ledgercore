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

// ADR-019 section 4 / I-14: a movement that closes with transit left opens one
// high movement_transit_residual exception; the transit_cleared event resolves
// it. Redeliveries and a clear that overtakes its close open nothing more.
func TestMovementTransitResidualOpensAndResolves(t *testing.T) {
	pool := auditPool(t)
	svc := app.NewService(NewStore(pool), slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	tenantID, otherTenant, ledgerID := uuid.New(), uuid.New(), uuid.New()
	closed := func(movementID uuid.UUID, residual ...app.MoneyAmount) app.MovementClosed {
		return app.MovementClosed{MovementID: movementID, LedgerID: ledgerID, Type: "remittance", Reference: "order-42",
			Outcome: "failed", TransitResidual: residual, ClosedAt: time.Now().UTC()}
	}
	cleared := func(movementID uuid.UUID) app.MovementTransitCleared {
		return app.MovementTransitCleared{MovementID: movementID, LedgerID: ledgerID, TransactionID: uuid.New(), ClearedAt: time.Now().UTC()}
	}
	recordClosed := func(tenant uuid.UUID, m app.MovementClosed) bool {
		t.Helper()
		opened, err := svc.RecordMovementClosed(ctx, tenant, m)
		if err != nil {
			t.Fatalf("record closed: %v", err)
		}
		return opened
	}
	recordCleared := func(tenant uuid.UUID, c app.MovementTransitCleared) bool {
		t.Helper()
		changed, err := svc.RecordMovementTransitCleared(ctx, tenant, c)
		if err != nil {
			t.Fatalf("record cleared: %v", err)
		}
		return changed
	}
	list := func(tenant uuid.UUID, status domain.DiscrepancyStatus) []domain.Discrepancy {
		t.Helper()
		ds, err := svc.ListDiscrepancies(ctx, tenant, domain.DiscrepancyFilter{Status: status}, 50, httpx.Cursor{})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		return ds
	}
	usd := app.MoneyAmount{Asset: "USD", Amount: "400"}

	if recordClosed(tenantID, closed(uuid.New())) {
		t.Fatal("a close without residual must open nothing")
	}
	m1 := uuid.New()
	if !recordClosed(tenantID, closed(m1, usd)) {
		t.Fatal("a close with residual must open an exception")
	}
	if recordClosed(tenantID, closed(m1, usd)) {
		t.Fatal("a redelivered close must open nothing")
	}
	open := list(tenantID, domain.DiscrepancyOpen)
	if len(open) != 1 {
		t.Fatalf("open exceptions = %d, want 1", len(open))
	}
	d := open[0]
	if d.Kind != domain.KindMovementTransitResidual || d.Severity != domain.SeverityHigh || d.RunID != nil ||
		d.Details["movement_id"] != m1.String() || d.Details["outcome"] != "failed" {
		t.Fatalf("exception = %+v, want a run-less high movement_transit_residual for %s", d, m1)
	}
	if got := list(otherTenant, domain.DiscrepancyOpen); len(got) != 0 {
		t.Fatalf("another tenant sees %d exceptions, want 0 (RLS)", len(got))
	}

	if !recordCleared(tenantID, cleared(m1)) {
		t.Fatal("transit_cleared must resolve the exception")
	}
	if recordCleared(tenantID, cleared(m1)) {
		t.Fatal("a redelivered transit_cleared must change nothing")
	}
	if got := list(tenantID, domain.DiscrepancyOpen); len(got) != 0 {
		t.Fatalf("open exceptions after clear = %d, want 0", len(got))
	}
	res := list(tenantID, domain.DiscrepancyResolved)
	if len(res) != 1 || res[0].ResolvedAt == nil || res[0].Details["cleared_by"] == nil {
		t.Fatalf("resolved = %+v, want the cleared exception", res)
	}

	// The clear overtakes its close (a redelivery reordered them): the late close opens nothing.
	m2 := uuid.New()
	if !recordCleared(tenantID, cleared(m2)) {
		t.Fatal("a clear with no exception yet must record it resolved")
	}
	if recordClosed(tenantID, closed(m2, usd)) {
		t.Fatal("a close after its clear must open nothing")
	}
	if got := list(tenantID, domain.DiscrepancyOpen); len(got) != 0 {
		t.Fatalf("open exceptions = %d, want 0", len(got))
	}
}
