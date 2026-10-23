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

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/httpx"

	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/app"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/domain"
)

// resolvedBy returns details.resolved_by of an auto-resolved exception.
func resolvedBy(t *testing.T, d domain.Discrepancy) map[string]any {
	t.Helper()
	by, _ := d.Details["resolved_by"].(map[string]any)
	if d.Status != domain.DiscrepancyResolved || d.ResolvedAt == nil || d.Details["auto_resolved"] != true || by == nil {
		t.Fatalf("exception = %+v, want resolved, auto_resolved and linked by resolved_by", d)
	}
	return by
}

// Roadmap 6.24: an exception whose cause was corrected closes by itself, with
// the audit trail and a link to what resolved it, and stays idempotent.
func TestCorrectedDiscrepanciesCloseThemselves(t *testing.T) {
	pool := auditPool(t)
	store := NewStore(pool)
	svc := app.NewService(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	tenantID := uuid.New()
	bank := uuid.New()
	list := func(st domain.DiscrepancyStatus, kind domain.DiscrepancyKind) []domain.Discrepancy {
		t.Helper()
		all, err := svc.ListDiscrepancies(ctx, tenantID, domain.DiscrepancyFilter{Status: st}, 50, httpx.Cursor{})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		var out []domain.Discrepancy
		for _, d := range all {
			if d.Kind == kind {
				out = append(out, d)
			}
		}
		return out
	}
	src, err := svc.CreateSource(ctx, tenantID, "autoclose-"+uuid.NewString(), domain.SourceBank)
	if err != nil {
		t.Fatalf("source: %v", err)
	}

	// missing_internal: the statement row arrives before the ledger posting.
	if i, err := svc.ImportStatement(ctx, tenantID, src.ID, "s.csv",
		strings.NewReader("external_ref,amount,asset,occurred_at\nref-1,10.00,USD,2026-10-02T00:00:00Z\n")); err != nil || i.Status != domain.ImportProcessed {
		t.Fatalf("import: %v %+v", err, i)
	}
	if _, err := svc.StartRun(ctx, tenantID, src.ID, 0); err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if got := list(domain.DiscrepancyOpen, domain.KindMissingInternal); len(got) != 1 {
		t.Fatalf("open missing_internal after run 1 = %d, want 1", len(got))
	}
	now := time.Now().UTC()
	if err := store.InsertMirrorEntries(ctx, tenantID, []domain.MirrorEntry{{ID: uuid.New(), TenantID: tenantID, TransactionID: uuid.New(),
		AccountID: bank, Direction: domain.DirectionDebit, Amount: 1000, Asset: "USD", Reference: "ref-1", PostedAt: now}}); err != nil {
		t.Fatalf("mirror: %v", err)
	}
	run2, err := svc.StartRun(ctx, tenantID, src.ID, 0)
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if got := list(domain.DiscrepancyOpen, domain.KindMissingInternal); len(got) != 0 {
		t.Fatalf("open missing_internal after the ledger caught up = %d, want 0", len(got))
	}
	done := list(domain.DiscrepancyResolved, domain.KindMissingInternal)
	if len(done) != 1 {
		t.Fatalf("resolved missing_internal = %d, want 1", len(done))
	}
	if by := resolvedBy(t, done[0]); by["type"] != "match" || by["run_id"] != run2.ID.String() || by["match_id"] == "" {
		t.Errorf("resolved_by = %v, want the match of run %s", by, run2.ID)
	}
	if _, err := svc.StartRun(ctx, tenantID, src.ID, 0); err != nil {
		t.Fatalf("run 3: %v", err)
	}
	if got := list(domain.DiscrepancyResolved, domain.KindMissingInternal); len(got) != 1 || !got[0].ResolvedAt.Equal(*done[0].ResolvedAt) {
		t.Fatalf("a later run must leave the closed exception as it was, got %+v", got)
	}

	// balance_mismatch: the ledger catches up and a later snapshot agrees.
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	snap := func(asOf time.Time, reported int64) domain.CustodyBalance {
		t.Helper()
		c, err := svc.RecordCustodyBalance(ctx, tenantID, domain.CustodyBalance{SourceID: src.ID, AccountID: bank, Asset: "USD", AsOf: asOf, Reported: reported})
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		return c
	}
	if err := store.InsertMirrorEntries(ctx, tenantID, []domain.MirrorEntry{{ID: uuid.New(), TenantID: tenantID, TransactionID: uuid.New(),
		AccountID: bank, Direction: domain.DirectionDebit, Amount: 500, Asset: "USD", Reference: "fee", PostedAt: t0.Add(12 * time.Hour)}}); err != nil {
		t.Fatalf("mirror: %v", err)
	}
	// The mirror holds 1000 (ref-1, posted now) and 500 (fee, day 1 noon).
	broken := snap(t0, 500) // ledger 0 at day 0: the fee was not booked yet
	if broken.DiscrepancyID == nil {
		t.Fatal("snapshot with a difference must open an exception")
	}
	snap(t0.Add(-time.Hour), 0) // an earlier agreeing snapshot closes nothing
	if got := list(domain.DiscrepancyOpen, domain.KindBalanceMismatch); len(got) != 1 {
		t.Fatalf("open balance_mismatch after an earlier agreeing snapshot = %d, want 1", len(got))
	}
	fixed := snap(t0.Add(24*time.Hour), 500)
	if fixed.DiscrepancyID != nil {
		t.Fatalf("agreeing snapshot = %+v, want no exception", fixed)
	}
	done = list(domain.DiscrepancyResolved, domain.KindBalanceMismatch)
	if len(done) != 1 || done[0].ID != *broken.DiscrepancyID {
		t.Fatalf("resolved balance_mismatch = %+v, want the one of %s", done, broken.ID)
	}
	if by := resolvedBy(t, done[0]); by["custody_balance_id"] != fixed.ID.String() {
		t.Errorf("resolved_by = %v, want snapshot %s", by, fixed.ID)
	}

	// provider_backing_break: closes when a check no longer finds it.
	ledgerID := uuid.New()
	brk := app.ProviderBackingBreak{LedgerID: ledgerID, Kind: "negative_custody", Provider: "bank_x", Asset: "USD", Amount: "100", DetectedAt: now}
	if opened, err := svc.RecordProviderBackingBreak(ctx, tenantID, brk); err != nil || !opened {
		t.Fatalf("break: %v %v", opened, err)
	}
	other := app.ProviderBackingBreak{LedgerID: uuid.New(), Kind: "ledger_shortfall", Asset: "USD", Amount: "7", DetectedAt: now}
	if opened, err := svc.RecordProviderBackingBreak(ctx, tenantID, other); err != nil || !opened {
		t.Fatalf("other ledger break: %v %v", opened, err)
	}
	check := func(breaks ...app.ProviderBackingBreak) int {
		t.Helper()
		n, err := svc.RecordProviderBackingChecked(ctx, tenantID, app.ProviderBackingChecked{LedgerID: ledgerID, Breaks: breaks, CheckedAt: now})
		if err != nil {
			t.Fatalf("checked: %v", err)
		}
		return n
	}
	if n := check(brk); n != 0 {
		t.Fatalf("a check that still finds the break closed %d, want 0", n)
	}
	if n := check(); n != 1 {
		t.Fatalf("a healthy check closed %d, want 1", n)
	}
	if n := check(); n != 0 {
		t.Fatalf("a repeated healthy check closed %d, want 0 (idempotent)", n)
	}
	done = list(domain.DiscrepancyResolved, domain.KindProviderBackingBreak)
	if len(done) != 1 || done[0].Details["key"] != strings.Join([]string{ledgerID.String(), "negative_custody", "bank_x", "USD"}, "|") {
		t.Fatalf("resolved backing breaks = %+v, want only the one of ledger %s", done, ledgerID)
	}
	if by := resolvedBy(t, done[0]); by["type"] != "backing_check" {
		t.Errorf("resolved_by = %v, want the backing check", by)
	}
	if got := list(domain.DiscrepancyOpen, domain.KindProviderBackingBreak); len(got) != 1 {
		t.Fatalf("the other ledger's break must stay open, open = %d", len(got))
	}
	// A break that comes back after being closed opens a new exception.
	if opened, err := svc.RecordProviderBackingBreak(ctx, tenantID, brk); err != nil || !opened {
		t.Fatalf("break again: %v %v", opened, err)
	}

	// Every auto-close is audited as a system update.
	autoAudited := 0
	for _, e := range auditTrail(t, pool, tenantID) {
		if e.Action == "discrepancy.update" && e.Actor == audit.ActorSystem && strings.Contains(string(e.After), "auto_resolved") {
			autoAudited++
		}
	}
	if autoAudited != 3 {
		t.Errorf("audited auto-closes = %d, want 3 (match, snapshot, backing check)", autoAudited)
	}
}
