// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/money"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

// TestPeriodCloseChecklist reproduces sim_period_close.py: a period closed
// with a movement open, a hold active, an adjustment request pending and an
// unidentified deposit in suspense. Soft close reports them; hard close refuses
// to strand the request unless forced, and the forced close is audited.
func TestPeriodCloseChecklist(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	suspense := domain.Account{ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID,
		Name: "liabilities:suspense", Path: "liabilities:suspense", Type: domain.AccountLiability,
		NormalBalance: domain.NormalCredit, Status: "active", Suspense: true, CreatedAt: now}
	if got, err := s.CreateAccount(ctx, suspense); err != nil || !got.Suspense {
		t.Fatalf("create suspense account: suspense=%v err=%v", got.Suspense, err)
	}
	p := newPeriod(t, s, f, "2026-10", now.Add(-10*24*time.Hour), now.Add(time.Hour))

	// 75.00 and 20.00 parked in suspense; the 75.00 is identified later, so
	// what is left is the 20.00 from two days ago (FIFO).
	day := 24 * time.Hour
	park := func(key string, debit, credit uuid.UUID, units int64, at time.Time) {
		t.Helper()
		tx := postedTx(f, key, units)
		tx.EffectiveAt = at
		tx.Postings = []domain.Posting{
			{ID: uuid.New(), AccountID: debit, Direction: domain.DirectionDebit, Amount: money.Amount{Asset: "USD", Units: units}},
			{ID: uuid.New(), AccountID: credit, Direction: domain.DirectionCredit, Amount: money.Amount{Asset: "USD", Units: units}},
		}
		if _, _, err := s.CreateTransaction(ctx, tx); err != nil {
			t.Fatalf("%s: %v", key, err)
		}
	}
	park("unk-1", f.cash.ID, suspense.ID, 7500, now.Add(-5*day))
	park("unk-2", f.cash.ID, suspense.ID, 2000, now.Add(-2*day))
	park("unk-1-assign", suspense.ID, f.wallet.ID, 7500, now.Add(-day))

	if _, _, err := s.CreateTransaction(ctx, postedTx(f, "fund", 10000)); err != nil {
		t.Fatalf("fund wallet: %v", err)
	}
	m := mustOpen(t, s, newMovement(f, "mv-open"))
	h, _, err := s.CreateHold(ctx, holdExpiring(f, "hold-open", 4000, now.Add(time.Hour)))
	if err != nil {
		t.Fatalf("create hold: %v", err)
	}
	r, _, err := s.CreateAdjustmentRequest(apiContext(t, "req-create", maker), proposal(f, "late", now.Add(-3*day), nil))
	if err != nil {
		t.Fatalf("create adjustment request: %v", err)
	}

	got, cl, err := s.TransitionPeriod(ctx, f.tenantID, p.ID, domain.PeriodTransition{To: domain.PeriodSoftClosed}, now)
	if err != nil || got.Status != domain.PeriodSoftClosed || cl == nil {
		t.Fatalf("soft close: status=%s checklist=%v err=%v", got.Status, cl != nil, err)
	}
	if cl.OpenMovements.Count != 1 || cl.OpenMovements.IDs[0] != m.ID || cl.OpenMovementsByStatus["open"] != 1 {
		t.Errorf("open movements = %+v by status %v, want %s", cl.OpenMovements, cl.OpenMovementsByStatus, m.ID)
	}
	if cl.ActiveHolds.Count != 1 || cl.ActiveHolds.IDs[0] != h.ID || cl.ActiveHolds.OldestAt == nil {
		t.Errorf("active holds = %+v, want %s", cl.ActiveHolds, h.ID)
	}
	if cl.PendingAdjustments.Count != 1 || cl.PendingAdjustments.IDs[0] != r.ID {
		t.Errorf("pending adjustments = %+v, want %s", cl.PendingAdjustments, r.ID)
	}
	if len(cl.Suspense) != 1 || cl.Suspense[0].Balance != 2000 || cl.Suspense[0].OldestAt == nil ||
		!cl.Suspense[0].OldestAt.Equal(now.Add(-2*day)) {
		t.Errorf("suspense = %+v, want 2000 since %s", cl.Suspense, now.Add(-2*day))
	}
	if cl.Clear() || cl.CheckClose(domain.PeriodTransition{To: domain.PeriodHardClosed}) == nil {
		t.Error("checklist should be neither clear nor allow a hard close")
	}

	// The GET reads the same thing.
	if again, err := s.PeriodChecklist(ctx, f.tenantID, p.ID, now); err != nil || again.PendingAdjustments.Count != 1 {
		t.Fatalf("checklist: %+v %v", again.PendingAdjustments, err)
	}

	_, _, err = s.TransitionPeriod(ctx, f.tenantID, p.ID, domain.PeriodTransition{To: domain.PeriodHardClosed}, now)
	if !errors.Is(err, domain.ErrPeriodPendingAdjustments) {
		t.Fatalf("hard close with a pending request: err = %v, want ErrPeriodPendingAdjustments", err)
	}
	got, _, err = s.TransitionPeriod(ctx, f.tenantID, p.ID,
		domain.PeriodTransition{To: domain.PeriodHardClosed, Force: true, Reason: "request withdrawn by email"}, now)
	if err != nil || got.Status != domain.PeriodHardClosed {
		t.Fatalf("forced hard close: status=%s err=%v", got.Status, err)
	}

	var forced bool
	var reason string
	var stranded int
	err = pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(q pgx.Tx) error {
		return q.QueryRow(ctx, `
			SELECT (after->>'forced')::boolean, after->>'reason', (after->>'stranded_adjustment_requests')::int
			FROM audit_log WHERE resource_id = $1 AND action = 'period.transition' AND after->>'status' = 'hard_closed'`,
			p.ID.String()).Scan(&forced, &reason, &stranded)
	})
	if err != nil || !forced || reason != "request withdrawn by email" || stranded != 1 {
		t.Fatalf("audit of the forced close: forced=%v reason=%q stranded=%d err=%v", forced, reason, stranded, err)
	}
}

// TestHardCloseWithNothingPendingIsNotForced: a clean hard close needs no
// override and its audit row says nothing about one.
func TestHardCloseWithNothingPendingIsNotForced(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	now := time.Now().UTC()
	p := newPeriod(t, s, f, "2026-09", now.Add(-40*24*time.Hour), now.Add(-10*24*time.Hour))
	_, cl, err := s.TransitionPeriod(ctx, f.tenantID, p.ID, domain.PeriodTransition{To: domain.PeriodHardClosed}, now)
	if err != nil || cl == nil || !cl.Clear() {
		t.Fatalf("hard close of an empty period: checklist=%+v err=%v", cl, err)
	}
	var hasForced bool
	err = pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(q pgx.Tx) error {
		return q.QueryRow(ctx, `SELECT after ? 'forced' FROM audit_log WHERE resource_id = $1 AND action = 'period.transition'`,
			p.ID.String()).Scan(&hasForced)
	})
	if err != nil || hasForced {
		t.Fatalf("audit row: forced present=%v err=%v", hasForced, err)
	}
}
