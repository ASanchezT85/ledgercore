// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/app"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/domain"
)

// TestCloseChecklist covers reconciliation's half of the period close
// checklist (6.19): unmatched statement rows dated before the period end and
// open settlement batches declared before it, per source.
func TestCloseChecklist(t *testing.T) {
	pool := auditPool(t)
	store := NewStore(pool)
	svc := app.NewService(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	tenantID := uuid.New()

	src, err := svc.CreateSource(ctx, tenantID, "close-"+uuid.NewString(), domain.SourceBank)
	if err != nil {
		t.Fatalf("source: %v", err)
	}
	if _, err := svc.CreateSource(ctx, tenantID, "quiet-"+uuid.NewString(), domain.SourceBank); err != nil {
		t.Fatalf("source: %v", err)
	}
	if i, err := svc.ImportStatement(ctx, tenantID, src.ID, "s.csv", strings.NewReader(
		"external_ref,amount,asset,occurred_at\n"+
			"BX-1,30.00,USD,2026-10-20T10:00:00Z\n"+
			"BX-2,10.00,USD,2026-10-18T10:00:00Z\n"+
			"BX-3,5.00,USD,2026-10-21T10:00:00Z\n")); err != nil || i.Status != domain.ImportProcessed {
		t.Fatalf("import: %v %+v", err, i)
	}
	if _, err := svc.CreateSettlementBatch(ctx, tenantID, domain.SettlementBatch{SourceID: src.ID, BatchRef: "B-1",
		AccountID: uuid.New(), Asset: "USD", Gross: 1000, Fees: 10}); err != nil {
		t.Fatalf("batch: %v", err)
	}

	end := time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)
	got, err := svc.CloseChecklist(ctx, tenantID, end)
	if err != nil || len(got) != 1 {
		t.Fatalf("checklist at %s = %+v, %v; want one source", end, got, err)
	}
	c := got[0]
	if c.SourceID != src.ID || c.UnmatchedRows != 2 || c.OldestUnmatchedAt == nil ||
		!c.OldestUnmatchedAt.Equal(time.Date(2026, 10, 18, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("unmatched = %d since %v, want 2 since 2026-10-18T10:00Z", c.UnmatchedRows, c.OldestUnmatchedAt)
	}
	// The batch was declared now, after that period end.
	if c.OpenBatches != 0 {
		t.Errorf("open batches before %s = %d, want 0", end, c.OpenBatches)
	}
	later, err := svc.CloseChecklist(ctx, tenantID, time.Now().Add(time.Hour))
	if err != nil || len(later) != 1 || later[0].UnmatchedRows != 3 || later[0].OpenBatches != 1 {
		t.Fatalf("checklist now = %+v, %v; want 3 rows and 1 open batch", later, err)
	}
	if _, err := svc.CloseChecklist(ctx, tenantID, time.Time{}); err == nil {
		t.Fatal("checklist without as_of: want a validation error")
	}
}
