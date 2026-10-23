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

// ADR-019 section 8: ledger.movement.stale opens one movement_stale exception
// per movement; the movement's close resolves it. Redeliveries and a close that
// overtakes its stale event open nothing more, and a close of a movement never
// reported stale touches nothing.
func TestMovementStaleOpensAndResolves(t *testing.T) {
	pool := auditPool(t)
	svc := app.NewService(NewStore(pool), slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	tenantID, ledgerID := uuid.New(), uuid.New()
	now := time.Now().UTC()
	stale := func(movementID uuid.UUID) app.MovementStale {
		return app.MovementStale{MovementID: movementID, LedgerID: ledgerID, Type: "remittance", Reference: "order-7",
			Status: "dispatched", OpenedAt: now.Add(-31 * 24 * time.Hour), StaleAfterSeconds: 30 * 24 * 3600, StaleAt: now}
	}
	closed := func(movementID uuid.UUID, staleAt *time.Time) app.MovementClosed {
		return app.MovementClosed{MovementID: movementID, LedgerID: ledgerID, Type: "remittance", Reference: "order-7",
			Outcome: "completed", ClosedAt: now, StaleAt: staleAt}
	}
	recordStale := func(m app.MovementStale) bool {
		t.Helper()
		opened, err := svc.RecordMovementStale(ctx, tenantID, m)
		if err != nil {
			t.Fatalf("record stale: %v", err)
		}
		return opened
	}
	recordClosed := func(m app.MovementClosed) {
		t.Helper()
		if _, err := svc.RecordMovementClosed(ctx, tenantID, m); err != nil {
			t.Fatalf("record closed: %v", err)
		}
	}
	list := func(status domain.DiscrepancyStatus) []domain.Discrepancy {
		t.Helper()
		ds, err := svc.ListDiscrepancies(ctx, tenantID, domain.DiscrepancyFilter{Status: status}, 50, httpx.Cursor{})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		return ds
	}

	m1 := uuid.New()
	if !recordStale(stale(m1)) {
		t.Fatal("a stale event must open an exception")
	}
	if recordStale(stale(m1)) {
		t.Fatal("a redelivered stale event must open nothing")
	}
	open := list(domain.DiscrepancyOpen)
	if len(open) != 1 || open[0].Severity != domain.SeverityMedium || open[0].RunID != nil ||
		open[0].Details["movement_id"] != m1.String() || open[0].Details["movement_status"] != "dispatched" {
		t.Fatalf("open = %+v, want one run-less medium movement_stale for %s", open, m1)
	}

	// A close of a movement never reported stale leaves the queue alone.
	recordClosed(closed(uuid.New(), nil))
	if got := list(domain.DiscrepancyResolved); len(got) != 0 {
		t.Fatalf("resolved after an unrelated close = %d, want 0", len(got))
	}

	recordClosed(closed(m1, &now))
	recordClosed(closed(m1, &now))
	if got := list(domain.DiscrepancyOpen); len(got) != 0 {
		t.Fatalf("open after close = %d, want 0", len(got))
	}
	res := list(domain.DiscrepancyResolved)
	if len(res) != 1 || res[0].ResolvedAt == nil || res[0].Details["resolution_note"] != "movement closed completed" {
		t.Fatalf("resolved = %+v, want the closed movement's exception", res)
	}

	// The close overtakes its stale event: the late stale event opens nothing.
	m2 := uuid.New()
	recordClosed(closed(m2, &now))
	if recordStale(stale(m2)) {
		t.Fatal("a stale event after its close must open nothing")
	}
	if got := list(domain.DiscrepancyOpen); len(got) != 0 {
		t.Fatalf("open = %d, want 0", len(got))
	}
}
