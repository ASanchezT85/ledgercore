// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

func newPeriod(t *testing.T, s *Store, f fixture, name string, from, to time.Time) domain.AccountingPeriod {
	t.Helper()
	now := time.Now().UTC()
	p, err := s.CreatePeriod(context.Background(), domain.AccountingPeriod{
		ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, Name: name,
		StartsAt: from, EndsAt: to, Status: domain.PeriodOpen, CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("create period %s: %v", name, err)
	}
	return p
}

func transition(t *testing.T, s *Store, f fixture, p domain.AccountingPeriod, to domain.PeriodStatus) {
	t.Helper()
	if _, err := s.TransitionPeriod(context.Background(), f.tenantID, p.ID, to, time.Now().UTC()); err != nil {
		t.Fatalf("transition %s -> %s: %v", p.Name, to, err)
	}
}

func datedTx(f fixture, key string, at time.Time, adjusts *uuid.UUID) domain.Transaction {
	tx := postedTx(f, key, 1000)
	tx.EffectiveAt = at
	tx.AdjustsPeriodID = adjusts
	return tx
}

// insertDirect writes a transaction row and its postings straight to the
// table, skipping the store's domain check, as any other writer could: only
// the database guards stand in the way.
func insertDirect(t *testing.T, f fixture, pool *pgxpool.Pool, tx domain.Transaction) error {
	t.Helper()
	return mapErr(pgxutil.WithTenantTx(context.Background(), pool, f.tenantID, func(q pgx.Tx) error {
		return insertTransactionTx(context.Background(), q, tx)
	}))
}

// twoPeriods is "last month" [base-2h, base-1h) and "this month"
// [base-1h, base+1h), so time.Now() falls in the second one.
func twoPeriods(t *testing.T, s *Store, f fixture) (base time.Time, last, current domain.AccountingPeriod) {
	base = time.Now().UTC().Truncate(time.Second)
	last = newPeriod(t, s, f, "last", base.Add(-2*time.Hour), base.Add(-time.Hour))
	current = newPeriod(t, s, f, "current", base.Add(-time.Hour), base.Add(time.Hour))
	return base, last, current
}

func TestPeriodsAreContiguous(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	base, _, _ := twoPeriods(t, s, f)

	try := func(from, to time.Time) error {
		_, err := s.CreatePeriod(ctx, domain.AccountingPeriod{
			ID: uuid.New(), TenantID: f.tenantID, LedgerID: f.ledger.ID, Name: "x",
			StartsAt: from, EndsAt: to, Status: domain.PeriodOpen, CreatedAt: base, UpdatedAt: base,
		})
		return err
	}
	for name, err := range map[string]error{
		"overlap":     try(base, base.Add(2*time.Hour)),
		"gap":         try(base.Add(2*time.Hour), base.Add(3*time.Hour)),
		"before":      try(base.Add(-4*time.Hour), base.Add(-3*time.Hour)),
		"empty range": try(base.Add(time.Hour), base.Add(time.Hour)),
	} {
		if !errors.Is(err, domain.ErrPeriodNotContiguous) {
			t.Errorf("%s: err = %v, want ErrPeriodNotContiguous", name, err)
		}
	}
	if err := try(base.Add(time.Hour), base.Add(2*time.Hour)); err != nil {
		t.Fatalf("contiguous next period: %v", err)
	}

	// Behind the store, the trigger refuses an overlap too.
	err := mapErr(pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(q pgx.Tx) error {
		_, err := q.Exec(ctx, `
			INSERT INTO accounting_periods (id, tenant_id, ledger_id, name, starts_at, ends_at)
			VALUES ($1, $2, $3, 'sql', $4, $5)`,
			uuid.New(), f.tenantID, f.ledger.ID, base.Add(-90*time.Minute), base.Add(5*time.Hour))
		return err
	}))
	if !errors.Is(err, domain.ErrPeriodNotContiguous) {
		t.Fatalf("direct overlapping insert: err = %v, want ErrPeriodNotContiguous", err)
	}

	// Another tenant's ledger is not found, even though its id exists.
	other := newFixture(t, s)
	if _, err := s.CreatePeriod(ctx, domain.AccountingPeriod{
		ID: uuid.New(), TenantID: other.tenantID, LedgerID: f.ledger.ID, Name: "x",
		StartsAt: base, EndsAt: base.Add(time.Hour), Status: domain.PeriodOpen, CreatedAt: base, UpdatedAt: base,
	}); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("period on another tenant's ledger: err = %v, want ErrNotFound", err)
	}

	got, err := s.ListPeriods(ctx, f.tenantID, f.ledger.ID, app.Page{})
	if err != nil || len(got) != 3 {
		t.Fatalf("list periods = (%d, %v), want 3", len(got), err)
	}
}

func TestPeriodTransitionsAreForwardOnlyAndAudited(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := apiContext(t, "req-periods", "api_key:periods")
	_, p, _ := twoPeriods(t, s, f)

	steps := []domain.PeriodStatus{domain.PeriodSoftClosed, domain.PeriodSoftClosed, domain.PeriodHardClosed}
	for _, to := range steps {
		got, err := s.TransitionPeriod(ctx, f.tenantID, p.ID, to, time.Now().UTC())
		if err != nil || got.Status != to {
			t.Fatalf("transition to %s = (%s, %v)", to, got.Status, err)
		}
	}
	for _, back := range []domain.PeriodStatus{domain.PeriodOpen, domain.PeriodSoftClosed} {
		if _, err := s.TransitionPeriod(ctx, f.tenantID, p.ID, back, time.Now().UTC()); !errors.Is(err, domain.ErrPeriodBackward) {
			t.Errorf("hard_closed -> %s: err = %v, want ErrPeriodBackward", back, err)
		}
	}
	if _, err := s.TransitionPeriod(ctx, f.tenantID, uuid.New(), domain.PeriodHardClosed, time.Now().UTC()); !errors.Is(err, app.ErrNotFound) {
		t.Errorf("unknown period: err = %v, want ErrNotFound", err)
	}

	// The database refuses to reopen, resize or delete a period on its own.
	for name, stmt := range map[string]string{
		"reopen": `UPDATE accounting_periods SET status = 'open' WHERE id = $1`,
		"resize": `UPDATE accounting_periods SET ends_at = ends_at + interval '1 day' WHERE id = $1`,
		"delete": `DELETE FROM accounting_periods WHERE id = $1`,
	} {
		err := pgxutil.WithTenantTx(context.Background(), pool, f.tenantID, func(q pgx.Tx) error {
			_, err := q.Exec(context.Background(), stmt, p.ID)
			return err
		})
		if err == nil {
			t.Errorf("direct %s of a period must be rejected by the guard", name)
		}
	}

	// Two real transitions, two audit rows: the no-op retry left none.
	var rows []audit.Entry
	for _, e := range auditTrail(t, pool, f.tenantID) {
		if e.Action == "period.transition" {
			rows = append(rows, e)
		}
	}
	if len(rows) != 2 {
		t.Fatalf("period.transition audit rows = %d, want 2", len(rows))
	}
	for i, want := range [][2]string{{"open", "soft_closed"}, {"soft_closed", "hard_closed"}} {
		e := rows[i]
		if e.ResourceID != p.ID.String() || e.Actor != "api_key:periods" ||
			e.RequestID == nil || *e.RequestID != "req-periods" ||
			jsonField(t, e.Before, "status") != want[0] || jsonField(t, e.After, "status") != want[1] {
			t.Errorf("audit row %d = %+v, want %s -> %s", i, e, want[0], want[1])
		}
	}
}

func TestHardClosedPeriodRejectsEntries(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	base, last, current := twoPeriods(t, s, f)
	inLast := base.Add(-90 * time.Minute)

	posted := datedTx(f, "hard-before-close", inLast, nil)
	if _, _, err := s.CreateTransaction(ctx, posted); err != nil {
		t.Fatalf("entry while open: %v", err)
	}
	draft := datedTx(f, "hard-draft", inLast, nil)
	draft.Status, draft.PostedAt = domain.TransactionDraft, nil
	if _, _, err := s.CreateTransaction(ctx, draft); err != nil {
		t.Fatalf("draft while open: %v", err)
	}
	transition(t, s, f, last, domain.PeriodHardClosed)

	if _, _, err := s.CreateTransaction(ctx, datedTx(f, "hard-after-close", inLast, nil)); !errors.Is(err, domain.ErrPeriodClosed) {
		t.Fatalf("entry in hard_closed period: err = %v, want ErrPeriodClosed", err)
	}
	if _, err := s.PostTransaction(ctx, f.tenantID, draft.ID, time.Now().UTC()); !errors.Is(err, domain.ErrPeriodClosed) {
		t.Fatalf("posting a draft of a hard_closed period: err = %v, want ErrPeriodClosed", err)
	}
	if _, _, err := s.CreateTransaction(ctx, datedTx(f, "hard-own-adjust", inLast, &last.ID)); !errors.Is(err, domain.ErrPeriodClosed) {
		t.Fatalf("adjustment dated in the hard_closed period: err = %v, want ErrPeriodClosed", err)
	}
	// In the database too, for a writer that skips the domain check.
	if err := insertDirect(t, f, pool, datedTx(f, "hard-direct", inLast, nil)); !errors.Is(err, domain.ErrPeriodClosed) {
		t.Fatalf("direct insert in hard_closed period: err = %v, want ErrPeriodClosed", err)
	}
	err := mapErr(pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(q pgx.Tx) error {
		_, err := q.Exec(ctx, `UPDATE transactions SET status = 'posted', posted_at = now() WHERE id = $1`, draft.ID)
		return err
	}))
	if !errors.Is(err, domain.ErrPeriodClosed) {
		t.Fatalf("direct post of a draft in hard_closed period: err = %v, want ErrPeriodClosed", err)
	}

	// The way forward: reverse it, or adjust it, from the open period.
	if _, _, err := s.ReverseTransaction(ctx, f.tenantID, posted.ID, "", "closed period", time.Now().UTC()); err != nil {
		t.Fatalf("reversal dated in the open period: %v", err)
	}
	adj := datedTx(f, "hard-adjust", time.Now().UTC(), &last.ID)
	if _, _, err := s.CreateTransaction(ctx, adj); err != nil {
		t.Fatalf("adjustment in the open period: %v", err)
	}
	if got, err := s.GetTransaction(ctx, f.tenantID, adj.ID); err != nil || got.AdjustsPeriodID == nil || *got.AdjustsPeriodID != last.ID {
		t.Fatalf("stored adjustment = (%v, %v), want adjusts_period_id %s", got.AdjustsPeriodID, err, last.ID)
	}
	// After the last period nothing governs the date (and in a ledger without
	// periods, nothing ever does: every other test of this package).
	if _, _, err := s.CreateTransaction(ctx, datedTx(f, "hard-after-all", current.EndsAt.Add(time.Hour), nil)); err != nil {
		t.Fatalf("entry after the last period: %v", err)
	}

	// The adjustment reference is part of the hashed entry, and the chain of
	// the ledger stays intact.
	var canonical string
	if err := pgxutil.WithTenantTx(ctx, pool, f.tenantID, func(q pgx.Tx) error {
		return q.QueryRow(ctx, `SELECT entry_canonical(id, journal_number, prev_hash) FROM transactions WHERE id = $1`, adj.ID).Scan(&canonical)
	}); err != nil {
		t.Fatalf("read canonical: %v", err)
	}
	if !strings.HasPrefix(canonical, "ledgercore.entry.v2\n") ||
		!strings.Contains(canonical, "\nreverses=\nadjusts_period="+last.ID.String()+"\nreference=") {
		t.Fatalf("an adjustment must serialize as v2 with its adjusts_period line:\n%s", canonical)
	}
	if _, breaks, err := s.VerifyChain(ctx, f.tenantID, f.ledger.ID); err != nil || len(breaks) != 0 {
		t.Fatalf("verify chain = (%v, %v), want intact", breaks, err)
	}
}

func TestSoftClosedPeriodAcceptsOnlyItsAdjustments(t *testing.T) {
	s, pool := newTestStore(t)
	f := newFixture(t, s)
	ctx := context.Background()
	base, last, current := twoPeriods(t, s, f)
	inLast := base.Add(-90 * time.Minute)
	transition(t, s, f, last, domain.PeriodSoftClosed)

	if _, _, err := s.CreateTransaction(ctx, datedTx(f, "soft-regular", inLast, nil)); !errors.Is(err, domain.ErrPeriodClosed) {
		t.Fatalf("regular entry in soft_closed period: err = %v, want ErrPeriodClosed", err)
	}
	if _, _, err := s.CreateTransaction(ctx, datedTx(f, "soft-adjust", inLast, &last.ID)); err != nil {
		t.Fatalf("adjustment of the soft_closed period: %v", err)
	}
	if _, _, err := s.CreateTransaction(ctx, datedTx(f, "soft-adjust-open", time.Now().UTC(), &current.ID)); !errors.Is(err, domain.ErrInvalidAdjustment) {
		t.Fatalf("adjustment of an open period: err = %v, want ErrInvalidAdjustment", err)
	}
	if _, _, err := s.CreateTransaction(ctx, datedTx(f, "soft-adjust-early", base.Add(-3*time.Hour), &last.ID)); !errors.Is(err, domain.ErrInvalidAdjustment) {
		t.Fatalf("adjustment dated before its period: err = %v, want ErrInvalidAdjustment", err)
	}
	other := newLedgerFixture(t, s, f.tenantID, "other")
	if _, _, err := s.CreateTransaction(ctx, datedTx(other, "soft-adjust-foreign", time.Now().UTC(), &last.ID)); !errors.Is(err, app.ErrNotFound) {
		t.Fatalf("adjustment of another ledger's period: err = %v, want ErrNotFound", err)
	}

	// The same rules hold in the database.
	if err := insertDirect(t, f, pool, datedTx(f, "soft-direct-regular", inLast, nil)); !errors.Is(err, domain.ErrPeriodClosed) {
		t.Fatalf("direct regular entry in soft_closed period: err = %v, want ErrPeriodClosed", err)
	}
	if err := insertDirect(t, f, pool, datedTx(f, "soft-direct-open", time.Now().UTC(), &current.ID)); !errors.Is(err, domain.ErrInvalidAdjustment) {
		t.Fatalf("direct adjustment of an open period: err = %v, want ErrInvalidAdjustment", err)
	}
	if err := insertDirect(t, f, pool, datedTx(other, "soft-direct-foreign", time.Now().UTC(), &last.ID)); err == nil {
		t.Fatal("direct adjustment of another ledger's period must be rejected")
	}
}
