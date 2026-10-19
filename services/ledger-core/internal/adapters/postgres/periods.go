// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: FSL-1.1-ALv2

package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"

	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/app"
	"github.com/ASanchezT85/ledgercore/services/ledger-core/internal/domain"
)

const periodColumns = `id, tenant_id, ledger_id, name, starts_at, ends_at, status, created_at, updated_at`

func scanPeriod(row pgx.Row) (domain.AccountingPeriod, error) {
	var p domain.AccountingPeriod
	var status string
	err := row.Scan(&p.ID, &p.TenantID, &p.LedgerID, &p.Name, &p.StartsAt, &p.EndsAt, &status, &p.CreatedAt, &p.UpdatedAt)
	p.Status = domain.PeriodStatus(status)
	return p, err
}

// optionalPeriod reads at most one period; nil when the query matches none.
func optionalPeriod(row pgx.Row) (*domain.AccountingPeriod, error) {
	p, err := scanPeriod(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// checkPeriodTx applies domain.CheckPeriod to an entry about to be written or
// posted. The period containing effective_at is read FOR SHARE: a concurrent
// close (FOR UPDATE on the same row) waits for this entry to commit, and an
// entry arriving after a close reads the closed status. The adjusted period
// needs no lock: its status only moves forward, away from open.
func checkPeriodTx(ctx context.Context, tx pgx.Tx, t domain.Transaction) error {
	var adjusts *domain.AccountingPeriod
	if t.AdjustsPeriodID != nil {
		p, err := optionalPeriod(tx.QueryRow(ctx,
			`SELECT `+periodColumns+` FROM accounting_periods WHERE id = $1 AND ledger_id = $2`,
			*t.AdjustsPeriodID, t.LedgerID))
		if err != nil {
			return err
		}
		if p == nil {
			return fmt.Errorf("accounting period %s: %w", *t.AdjustsPeriodID, app.ErrNotFound)
		}
		adjusts = p
	}
	period, err := optionalPeriod(tx.QueryRow(ctx, `
		SELECT `+periodColumns+` FROM accounting_periods
		WHERE ledger_id = $1 AND starts_at <= $2 AND $2 < ends_at
		FOR SHARE`, t.LedgerID, t.EffectiveAt))
	if err != nil {
		return err
	}
	return domain.CheckPeriod(period, adjusts, t.EffectiveAt)
}

// CreatePeriod appends an open period to its ledger. The ledger is read
// first under RLS (a foreign key alone would accept another tenant's ledger).
// The contiguity check here answers with a typed error; the BEFORE INSERT
// trigger repeats it under a per-ledger lock, which is what holds against a
// concurrent creation.
func (s *Store) CreatePeriod(ctx context.Context, p domain.AccountingPeriod) (domain.AccountingPeriod, error) {
	var out domain.AccountingPeriod
	err := pgxutil.WithTenantTx(ctx, s.pool, p.TenantID, func(tx pgx.Tx) error {
		if err := lockLedger(ctx, tx, p.LedgerID, "KEY SHARE"); err != nil {
			return err
		}
		last, err := optionalPeriod(tx.QueryRow(ctx, `
			SELECT `+periodColumns+` FROM accounting_periods
			WHERE ledger_id = $1 ORDER BY starts_at DESC LIMIT 1`, p.LedgerID))
		if err != nil {
			return err
		}
		if err := domain.CheckNextPeriod(last, p); err != nil {
			return err
		}
		out, err = scanPeriod(tx.QueryRow(ctx, `
			INSERT INTO accounting_periods (id, tenant_id, ledger_id, name, starts_at, ends_at, status, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			RETURNING `+periodColumns,
			p.ID, p.TenantID, p.LedgerID, p.Name, p.StartsAt, p.EndsAt, string(p.Status), p.CreatedAt, p.UpdatedAt))
		return err
	})
	return out, mapErr(err)
}

// ListPeriods pages through a ledger's periods, newest first.
func (s *Store) ListPeriods(ctx context.Context, tenantID, ledgerID uuid.UUID, page app.Page) ([]domain.AccountingPeriod, error) {
	cAt, cID := cursorArgs(page.Cursor)
	var out []domain.AccountingPeriod
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+periodColumns+`
			FROM accounting_periods
			WHERE ledger_id = $1
			  AND ($2::timestamptz IS NULL OR (created_at, id) < ($2, $3::uuid))
			ORDER BY created_at DESC, id DESC
			LIMIT $4`, ledgerID, cAt, cID, normalizeLimit(page.Limit))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			p, err := scanPeriod(rows)
			if err != nil {
				return err
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// TransitionPeriod moves a period forward. The row is locked FOR UPDATE, so
// the transition waits for every entry in flight that read it FOR SHARE
// (checkPeriodTx) and later entries see the new status. A transition and its
// audit row commit together.
func (s *Store) TransitionPeriod(ctx context.Context, tenantID, id uuid.UUID, to domain.PeriodStatus, now time.Time) (domain.AccountingPeriod, error) {
	var out domain.AccountingPeriod
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		before, err := scanPeriod(tx.QueryRow(ctx,
			`SELECT `+periodColumns+` FROM accounting_periods WHERE id = $1 FOR UPDATE`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("accounting period %s: %w", id, app.ErrNotFound)
		}
		if err != nil {
			return err
		}
		after, changed, err := before.Transition(to, now)
		if err != nil {
			return err
		}
		out = after
		if !changed {
			return nil
		}
		if _, err := tx.Exec(ctx,
			`UPDATE accounting_periods SET status = $2, updated_at = $3 WHERE id = $1`,
			id, string(after.Status), after.UpdatedAt); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "period.transition", ResourceType: "accounting_period", ResourceID: id.String(),
			Before: map[string]any{"status": before.Status}, After: map[string]any{"status": after.Status},
		})
	})
	return out, mapErr(err)
}
