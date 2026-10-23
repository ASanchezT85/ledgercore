// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/ident"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/adapters/purge"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/app"
	"github.com/ASanchezT85/ledgercore/services/reconciliation/internal/domain"
)

func auditPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("LEDGERCORE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("LEDGERCORE_TEST_DATABASE_URL not set; skipping integration test")
	}
	ctx := context.Background()
	if !roleModelProvisioned {
		if err := Migrate(ctx, url); err != nil {
			t.Fatalf("migrate: %v", err)
		}
	}
	pool, err := pgxutil.NewPool(ctx, url, "recon")
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func auditTrail(t *testing.T, pool *pgxpool.Pool, tenantID uuid.UUID) []audit.Entry {
	t.Helper()
	var out []audit.Entry
	err := pgxutil.WithTenantTx(context.Background(), pool, tenantID, func(tx pgx.Tx) error {
		var err error
		out, err = audit.List(context.Background(), tx, tenantID, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
		return err
	})
	if err != nil {
		t.Fatalf("read audit trail: %v", err)
	}
	return out
}

// seedDiscrepancy stores a source, a run and one open discrepancy.
func seedDiscrepancy(t *testing.T, store *Store, tenantID uuid.UUID) domain.Discrepancy {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	src := domain.Source{ID: uuid.New(), TenantID: tenantID, Name: "audit-" + uuid.NewString(), Kind: domain.SourceBank, CreatedAt: now}
	run := domain.Run{ID: uuid.New(), TenantID: tenantID, SourceID: src.ID, Status: domain.RunCompleted, StartedAt: now, FinishedAt: &now}
	d := domain.Discrepancy{ID: uuid.New(), TenantID: tenantID, SourceID: src.ID, RunID: &run.ID, Kind: domain.KindAmountMismatch,
		Details: map[string]any{}, Status: domain.DiscrepancyOpen, CreatedAt: now}
	d.SetSeverity(domain.DefaultSeverity(d.Kind))
	if err := store.Within(ctx, tenantID, func(tx app.TxStore) error {
		if err := tx.InsertSource(ctx, src); err != nil {
			return err
		}
		if err := tx.InsertRun(ctx, run); err != nil {
			return err
		}
		return tx.InsertDiscrepancy(ctx, d)
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return d
}

func resolve(note string) app.DiscrepancyPatch {
	st := domain.DiscrepancyResolved
	return app.DiscrepancyPatch{Status: &st, ResolutionNote: note}
}

func TestDiscrepancyTriageAndPurgeAreAudited(t *testing.T) {
	pool := auditPool(t)
	store := NewStore(pool)
	svc := app.NewService(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	tenantID := uuid.New()
	d := seedDiscrepancy(t, store, tenantID)

	subject := "api_key:" + uuid.NewString()
	ctx := ident.ContextWithClaims(context.Background(), ident.Claims{Subject: subject, TenantID: tenantID})
	const note = "checked with Jane Doe at the bank"
	if _, err := svc.UpdateDiscrepancy(ctx, tenantID, d.ID, resolve(note)); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if _, err := purge.Tenant(context.Background(), pool, tenantID); err != nil {
		t.Fatalf("purge: %v", err)
	}
	if _, err := purge.Tenant(context.Background(), pool, tenantID); err != nil {
		t.Fatalf("second purge: %v", err)
	}

	got := auditTrail(t, pool, tenantID)
	if len(got) != 2 || got[0].Action != "discrepancy.update" || got[0].Actor != subject ||
		got[1].Action != "tenant.purge" || got[1].Actor != audit.ActorSystem {
		t.Fatalf("audit trail = %+v, want discrepancy.update by %s then one tenant.purge by system", got, subject)
	}
	if b, a := string(got[0].Before), string(got[0].After); !strings.Contains(b, `"open"`) || !strings.Contains(a, `"resolved"`) {
		t.Errorf("discrepancy.update before=%s after=%s, want open -> resolved", b, a)
	}
	if strings.Contains(string(got[0].After), "Jane") {
		t.Errorf("the free-text note leaked into the audit trail: %s", got[0].After)
	}
}

func TestAuditLogIsAppendOnly(t *testing.T) {
	pool := auditPool(t)
	store := NewStore(pool)
	svc := app.NewService(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	tenantID := uuid.New()
	d := seedDiscrepancy(t, store, tenantID)
	if _, err := svc.UpdateDiscrepancy(context.Background(), tenantID, d.ID, resolve("")); err != nil {
		t.Fatalf("seed audit row: %v", err)
	}
	tamper := []string{
		`UPDATE audit_log SET actor = 'someone-else'`,
		`DELETE FROM audit_log`,
		`TRUNCATE audit_log`,
	}
	try := func(p *pgxpool.Pool, sql string) error {
		return pgxutil.WithTenantTx(context.Background(), p, tenantID, func(tx pgx.Tx) error {
			_, err := tx.Exec(context.Background(), sql)
			return err
		})
	}
	for _, sql := range tamper {
		if err := try(pool, sql); err == nil {
			t.Errorf("runtime role ran %q", sql)
		}
	}
	if adminURL := os.Getenv("LEDGERCORE_TEST_ADMIN_URL"); adminURL != "" {
		admin, err := pgxutil.NewPool(context.Background(), adminURL, "recon")
		if err != nil {
			t.Fatalf("admin pool: %v", err)
		}
		defer admin.Close()
		for _, sql := range tamper {
			if err := try(admin, sql); err == nil || !strings.Contains(err.Error(), "append-only") {
				t.Errorf("superuser %q = %v, want the append-only trigger to refuse it", sql, err)
			}
		}
	}
	if got := auditTrail(t, pool, tenantID); len(got) != 1 {
		t.Fatalf("audit rows changed: %+v", got)
	}
}
