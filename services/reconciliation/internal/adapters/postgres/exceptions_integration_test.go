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

	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/app"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/domain"
)

// TestDiscrepancyExceptionLifecycle drives one exception through assignment,
// severity change, the overdue queue and resolution, and checks the database
// CHECKs that back the domain rules.
func TestDiscrepancyExceptionLifecycle(t *testing.T) {
	pool := auditPool(t)
	store := NewStore(pool)
	svc := app.NewService(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	tenantID := uuid.New()

	// A 30h-old amount_mismatch: high severity, 24h SLA, so already overdue.
	d := seedDiscrepancy(t, store, tenantID)
	old := d.CreatedAt.Add(-30 * time.Hour).Truncate(time.Second)
	if err := pgxutil.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE discrepancies SET created_at = $2, due_at = $3 WHERE id = $1`,
			d.ID, old, old.Add(domain.SLA(domain.SeverityHigh)))
		return err
	}); err != nil {
		t.Fatalf("age the seed: %v", err)
	}
	fresh := seedDiscrepancy(t, store, tenantID)

	list := func(f domain.DiscrepancyFilter) []uuid.UUID {
		t.Helper()
		got, err := svc.ListDiscrepancies(ctx, tenantID, f, 50, httpx.Cursor{})
		if err != nil {
			t.Fatalf("list %+v: %v", f, err)
		}
		ids := make([]uuid.UUID, 0, len(got))
		for _, x := range got {
			ids = append(ids, x.ID)
		}
		return ids
	}
	if got := list(domain.DiscrepancyFilter{Overdue: true}); len(got) != 1 || got[0] != d.ID {
		t.Fatalf("overdue queue = %v, want only %s", got, d.ID)
	}

	owner := "ops-team"
	low := domain.SeverityLow
	upd, err := svc.UpdateDiscrepancy(ctx, tenantID, d.ID, app.DiscrepancyPatch{Owner: &owner, Severity: &low})
	if err != nil {
		t.Fatalf("assign: %v", err)
	}
	if upd.Owner != owner || !upd.DueAt.Equal(old.Add(7*24*time.Hour)) {
		t.Fatalf("after assign: owner %q due %s, want %q due created+7d", upd.Owner, upd.DueAt, owner)
	}
	if got := list(domain.DiscrepancyFilter{Overdue: true}); len(got) != 0 {
		t.Fatalf("low severity (7d) at 30h must leave the overdue queue, got %v", got)
	}
	if got := list(domain.DiscrepancyFilter{Owner: owner, Severity: low}); len(got) != 1 || got[0] != d.ID {
		t.Fatalf("owner+severity filter = %v, want %s", got, d.ID)
	}
	if got := list(domain.DiscrepancyFilter{Severity: domain.SeverityHigh}); len(got) != 1 || got[0] != fresh.ID {
		t.Fatalf("severity=high filter = %v, want only the fresh one", got)
	}

	trail := auditTrail(t, pool, tenantID)
	if a := string(trail[len(trail)-1].After); !strings.Contains(a, `"owner": "ops-team"`) && !strings.Contains(a, `"owner":"ops-team"`) {
		t.Errorf("audit after = %s, want the owner", a)
	}

	bad := "jane@bank.com"
	if _, err := svc.UpdateDiscrepancy(ctx, tenantID, d.ID, app.DiscrepancyPatch{Owner: &bad}); !errors.Is(err, app.ErrValidation) {
		t.Fatalf("email owner: err = %v, want validation", err)
	}
	if _, err := svc.UpdateDiscrepancy(ctx, tenantID, d.ID, app.DiscrepancyPatch{}); !errors.Is(err, app.ErrValidation) {
		t.Fatalf("empty patch: err = %v, want validation", err)
	}

	res, err := svc.UpdateDiscrepancy(ctx, tenantID, d.ID, resolve(""))
	if err != nil || res.ResolvedAt == nil {
		t.Fatalf("resolve: %v resolved_at %v", err, res.ResolvedAt)
	}
	reopen := domain.DiscrepancyOpen
	if res, err = svc.UpdateDiscrepancy(ctx, tenantID, d.ID, app.DiscrepancyPatch{Status: &reopen}); err != nil || res.ResolvedAt != nil {
		t.Fatalf("reopen: %v resolved_at %v", err, res.ResolvedAt)
	}

	// The CHECKs hold even for a writer that skips the domain.
	for _, sql := range []string{
		`UPDATE discrepancies SET status = 'resolved' WHERE id = $1`,
		`UPDATE discrepancies SET resolved_at = now() WHERE id = $1`,
		`UPDATE discrepancies SET owner = 'jane@bank.com' WHERE id = $1`,
		`UPDATE discrepancies SET due_at = created_at - interval '1 second' WHERE id = $1`,
	} {
		err := pgxutil.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, sql, d.ID)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "check constraint") {
			t.Errorf("%s: err = %v, want a check constraint violation", sql, err)
		}
	}
}

// TestReportCountsOverdueExceptions checks the per-source overdue counter.
func TestReportCountsOverdueExceptions(t *testing.T) {
	pool := auditPool(t)
	store := NewStore(pool)
	svc := app.NewService(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	tenantID := uuid.New()
	d := seedDiscrepancy(t, store, tenantID)
	if err := pgxutil.WithTenantTx(ctx, pool, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE discrepancies SET created_at = now() - interval '2 days', due_at = now() - interval '1 day' WHERE id = $1`, d.ID)
		return err
	}); err != nil {
		t.Fatalf("age the seed: %v", err)
	}
	seedDiscrepancy(t, store, tenantID) // fresh, not overdue
	sums, err := svc.Report(ctx, tenantID)
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	overdue := 0
	for _, s := range sums {
		overdue += s.OverdueDiscrepancies
	}
	if overdue != 1 {
		t.Fatalf("overdue = %d, want 1 (%+v)", overdue, sums)
	}
}
