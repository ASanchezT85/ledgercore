// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/httpx"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/adapters/purge"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/app"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/domain"
)

// TestCustodyBalancesAndSettlementBatches covers ADR-011: a custody snapshot
// against the mirror balance at a cut-off, and settlement batches settled or
// mismatched by the payout on the statement.
func TestCustodyBalancesAndSettlementBatches(t *testing.T) {
	pool := auditPool(t)
	store := NewStore(pool)
	svc := app.NewService(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	tenantID := uuid.New()
	bank, clearing := uuid.New(), uuid.New()

	src, err := svc.CreateSource(ctx, tenantID, "custody-"+uuid.NewString(), domain.SourcePSP)
	if err != nil {
		t.Fatalf("source: %v", err)
	}
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	leg := func(acct uuid.UUID, dir string, amt int64, at time.Time, batch string) domain.MirrorEntry {
		meta := map[string]string{}
		if batch != "" {
			meta["settlement_id"] = batch
		}
		return domain.MirrorEntry{ID: uuid.New(), TenantID: tenantID, TransactionID: uuid.New(), AccountID: acct,
			Direction: dir, Amount: amt, Asset: "USD", Reference: "r-" + uuid.NewString(), Metadata: meta, PostedAt: at}
	}
	if err := store.InsertMirrorEntries(ctx, tenantID, []domain.MirrorEntry{
		leg(bank, domain.DirectionDebit, 10000, t0, ""),
		// A reversal's compensating leg reaches the mirror as a posting
		// (ledger-core emits .posted for it), so it counts like any other.
		leg(bank, domain.DirectionCredit, 3000, t0.Add(48*time.Hour), ""),
		leg(clearing, domain.DirectionDebit, 1000, t0, "B-1"),
		leg(clearing, domain.DirectionDebit, 2500, t0, "B-1"),
		leg(clearing, domain.DirectionCredit, 3500, t0.Add(time.Hour), "B-1"), // the payout booking: not a capture
	}); err != nil {
		t.Fatalf("mirror: %v", err)
	}

	// Custody: in agreement at day 1, a break at day 3.
	ok1, err := svc.RecordCustodyBalance(ctx, tenantID, domain.CustodyBalance{SourceID: src.ID, AccountID: bank,
		Asset: "USD", AsOf: t0.Add(24 * time.Hour), Reported: 10000})
	if err != nil || ok1.Ledger != 10000 || ok1.DiscrepancyID != nil {
		t.Fatalf("day 1 snapshot = %+v, %v; want ledger 10000 and no exception", ok1, err)
	}
	brk, err := svc.RecordCustodyBalance(ctx, tenantID, domain.CustodyBalance{SourceID: src.ID, AccountID: bank,
		Asset: "USD", AsOf: t0.Add(72 * time.Hour), Reported: 7500})
	if err != nil || brk.Ledger != 7000 || brk.Difference() != 500 || brk.DiscrepancyID == nil {
		t.Fatalf("day 3 snapshot = %+v, %v; want ledger 7000, difference 500 and an exception", brk, err)
	}
	discs, err := svc.ListDiscrepancies(ctx, tenantID, domain.DiscrepancyFilter{Severity: domain.SeverityCritical}, 10, httpx.Cursor{})
	if err != nil || len(discs) != 1 || discs[0].Kind != domain.KindBalanceMismatch || discs[0].RunID != nil || discs[0].SourceID != src.ID {
		t.Fatalf("critical exceptions = %+v, %v; want one run-less balance_mismatch on the source", discs, err)
	}
	if err := pgxutil.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE custody_balances SET reported = ledger WHERE id = $1`, brk.ID)
		return err
	}); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("UPDATE custody_balances: err = %v, want the append-only trigger", err)
	}
	if snaps, err := svc.ListCustodyBalances(ctx, tenantID, src.ID, 10, httpx.Cursor{}); err != nil || len(snaps) != 2 || snaps[0].ID != brk.ID {
		t.Fatalf("snapshots = %d, %v; want 2, newest first", len(snaps), err)
	}

	// Settlement: B-1 (gross 3500, fees 100) waits for its payout.
	b1, err := svc.CreateSettlementBatch(ctx, tenantID, domain.SettlementBatch{SourceID: src.ID, BatchRef: "B-1",
		AccountID: clearing, Asset: "USD", Gross: 3500, Fees: 100})
	if err != nil || b1.Status != domain.BatchOpen || b1.Captured == nil || *b1.Captured != 3500 {
		t.Fatalf("B-1 = %+v, %v; want open with 3500 captured", b1, err)
	}
	if _, err := svc.CreateSettlementBatch(ctx, tenantID, domain.SettlementBatch{SourceID: src.ID, BatchRef: "B-1",
		AccountID: clearing, Asset: "USD", Gross: 1}); !errors.Is(err, domain.ErrConflict) {
		t.Fatalf("repeated batch ref: err = %v, want conflict", err)
	}

	// B-2's payout is already on a statement, short by the undeclared fee.
	imp := func(body string) {
		t.Helper()
		if i, err := svc.ImportStatement(ctx, tenantID, src.ID, "s.csv", strings.NewReader(body)); err != nil || i.Status != domain.ImportProcessed {
			t.Fatalf("import: %v %+v", err, i)
		}
	}
	imp("external_ref,amount,asset,occurred_at\nB-2,9.00,USD,2026-10-02T00:00:00Z\n")
	b2, err := svc.CreateSettlementBatch(ctx, tenantID, domain.SettlementBatch{SourceID: src.ID, BatchRef: "B-2",
		AccountID: clearing, Asset: "USD", Gross: 1000})
	if err != nil || b2.Status != domain.BatchMismatched || b2.DiscrepancyID == nil || b2.PayoutExternalID == nil {
		t.Fatalf("B-2 = %+v, %v; want mismatched with an exception and the payout row", b2, err)
	}

	// B-3: gross 1000, a chargeback of 300 and a refund of 50 (the PSP pays
	// 650). Both are partial linked reversals of the captures, tagged with the
	// batch; the payout booking has no link, so it is not counted.
	rev := func(amt int64, at time.Time) domain.MirrorEntry {
		e := leg(clearing, domain.DirectionCredit, amt, at, "B-3")
		orig := uuid.New()
		e.ReversesID = &orig
		return e
	}
	if err := store.InsertMirrorEntries(ctx, tenantID, []domain.MirrorEntry{
		leg(clearing, domain.DirectionDebit, 1000, t0, "B-3"),
		rev(300, t0.Add(time.Hour)),
		rev(50, t0.Add(2*time.Hour)),
		leg(clearing, domain.DirectionCredit, 650, t0.Add(3*time.Hour), "B-3"), // payout booking
	}); err != nil {
		t.Fatalf("mirror B-3: %v", err)
	}
	b3, err := svc.CreateSettlementBatch(ctx, tenantID, domain.SettlementBatch{SourceID: src.ID, BatchRef: "B-3",
		AccountID: clearing, Asset: "USD", Gross: 1000, Chargebacks: 300, Refunds: 50})
	if err != nil || b3.Status != domain.BatchOpen || b3.Net() != 650 || b3.Reversed == nil || *b3.Reversed != 350 {
		t.Fatalf("B-3 = %+v, %v; want open, net 650 and 350 reversed", b3, err)
	}
	imp("external_ref,amount,asset,occurred_at\nB-3,6.50,USD,2026-10-03T00:00:00Z\n")

	// The payout of B-1 arrives; the next run settles the batch.
	imp("external_ref,amount,asset,occurred_at\nB-1,34.00,USD,2026-10-03T00:00:00Z\n")
	run, err := svc.StartRun(ctx, tenantID, src.ID, 0)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	settled, err := svc.ListSettlementBatches(ctx, tenantID, src.ID, "settled", 10, httpx.Cursor{})
	if err != nil || len(settled) != 2 || settled[0].ID != b3.ID || settled[1].ID != b1.ID || settled[0].PayoutExternalID == nil || settled[1].PayoutExternalID == nil {
		t.Fatalf("settled batches = %+v, %v; want B-3 (chargeback and refund netted) and B-1 with their payouts", settled, err)
	}

	sums, err := svc.Report(ctx, tenantID)
	if err != nil || len(sums) != 1 {
		t.Fatalf("report: %+v, %v", sums, err)
	}
	// balance_mismatch + settlement_mismatch (B-2) + whatever the run found
	// for the two payout rows, which have no ledger entry of their own.
	if sums[0].OpenDiscrepancies < 2 {
		t.Fatalf("open exceptions on the source = %d, want the run-less ones counted (run %+v)", sums[0].OpenDiscrepancies, run)
	}

	if _, err := purge.Tenant(ctx, pool, tenantID); err != nil {
		t.Fatalf("purge with custody and batches: %v", err)
	}
}
