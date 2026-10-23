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

// Roadmap 6.22: ledger.intercompany.checked opens one critical, run-less
// exception per transfer and asset that does not eliminate, ignores the repeats
// while the break lasts, and closes (auto_resolved, I-15) the exceptions whose
// break the next pass no longer lists. A break that comes back opens a new one.
func TestIntercompanyBreaksOpenAndCloseThemselves(t *testing.T) {
	pool := auditPool(t)
	svc := app.NewService(NewStore(pool), slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	tenantID, otherTenant := uuid.New(), uuid.New()
	src, dst := uuid.New(), uuid.New()
	brk := func(transfer uuid.UUID, asset, amount string) app.IntercompanyBreak {
		return app.IntercompanyBreak{TransferID: transfer, SourceLedgerID: src, TargetLedgerID: dst, Asset: asset, Amount: amount}
	}
	pass := func(tenant uuid.UUID, breaks ...app.IntercompanyBreak) (opened, closed int) {
		t.Helper()
		o, c, err := svc.RecordIntercompanyChecked(ctx, tenant, app.IntercompanyChecked{Breaks: breaks, CheckedAt: time.Now().UTC()})
		if err != nil {
			t.Fatalf("record %+v: %v", breaks, err)
		}
		return o, c
	}
	list := func(tenant uuid.UUID, st domain.DiscrepancyStatus) []domain.Discrepancy {
		t.Helper()
		all, err := svc.ListDiscrepancies(ctx, tenant, domain.DiscrepancyFilter{Status: st}, 50, httpx.Cursor{})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		var out []domain.Discrepancy
		for _, d := range all {
			if d.Kind == domain.KindIntercompanyBreak {
				out = append(out, d)
			}
		}
		return out
	}
	t1, t2 := uuid.New(), uuid.New()

	if o, c := pass(tenantID, brk(t1, "USD", "500")); o != 1 || c != 0 {
		t.Fatalf("first pass = (%d opened, %d closed), want (1, 0)", o, c)
	}
	if o, c := pass(tenantID, brk(t1, "USD", "500")); o != 0 || c != 0 {
		t.Fatalf("repeat = (%d, %d), want nothing to change", o, c)
	}
	if o, _ := pass(tenantID, brk(t1, "USD", "500"), brk(t1, "EUR", "7"), brk(t2, "USD", "1")); o != 2 {
		t.Fatalf("other asset and other transfer opened %d, want 2", o)
	}
	open := list(tenantID, domain.DiscrepancyOpen)
	if len(open) != 3 {
		t.Fatalf("open exceptions = %d, want 3", len(open))
	}
	for _, d := range open {
		if d.Severity != domain.SeverityCritical || d.RunID != nil {
			t.Errorf("exception = %+v, want a run-less critical intercompany_break", d)
		}
	}
	if got := list(otherTenant, domain.DiscrepancyOpen); len(got) != 0 {
		t.Fatalf("another tenant sees %d exceptions, want 0 (RLS)", len(got))
	}

	// The next pass lists only t1/USD: the other two are corrected and close.
	if o, c := pass(tenantID, brk(t1, "USD", "500")); o != 0 || c != 2 {
		t.Fatalf("pass after the fix = (%d, %d), want (0, 2)", o, c)
	}
	resolved := list(tenantID, domain.DiscrepancyResolved)
	if len(resolved) != 2 {
		t.Fatalf("resolved = %d, want 2", len(resolved))
	}
	for _, d := range resolved {
		if by, _ := d.Details["resolved_by"].(map[string]any); d.Details["auto_resolved"] != true || by["type"] != "intercompany_check" {
			t.Errorf("exception = %+v, want auto_resolved by intercompany_check", d)
		}
	}

	// A healthy pass closes the last one; the same break coming back is a new exception.
	if o, c := pass(tenantID); o != 0 || c != 1 {
		t.Fatalf("healthy pass = (%d, %d), want (0, 1)", o, c)
	}
	if o, _ := pass(tenantID, brk(t1, "USD", "500")); o != 1 {
		t.Fatalf("a break that returns opened %d, want a new exception", o)
	}
	if got := list(tenantID, domain.DiscrepancyOpen); len(got) != 1 {
		t.Fatalf("open after the return = %d, want 1", len(got))
	}
}
