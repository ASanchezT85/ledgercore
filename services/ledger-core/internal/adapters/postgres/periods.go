// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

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
// (checkPeriodTx) and later entries see the new status. Creating an
// adjustment request also reads the period FOR SHARE, so the checklist read
// under this lock is the final word on what a hard close strands. A closed
// period answers with its checklist; a transition and its audit row commit
// together.
func (s *Store) TransitionPeriod(ctx context.Context, tenantID, id uuid.UUID, t domain.PeriodTransition, now time.Time) (domain.AccountingPeriod, *domain.PeriodChecklist, error) {
	var (
		out domain.AccountingPeriod
		cl  *domain.PeriodChecklist
	)
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		before, err := scanPeriod(tx.QueryRow(ctx,
			`SELECT `+periodColumns+` FROM accounting_periods WHERE id = $1 FOR UPDATE`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("accounting period %s: %w", id, app.ErrNotFound)
		}
		if err != nil {
			return err
		}
		after, changed, err := before.Transition(t.To, now)
		if err != nil {
			return err
		}
		out = after
		if after.Status != domain.PeriodOpen {
			c, err := periodChecklistTx(ctx, tx, after, now)
			if err != nil {
				return err
			}
			cl = &c
		}
		if !changed {
			return nil
		}
		if err := cl.CheckClose(t); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE accounting_periods SET status = $2, updated_at = $3 WHERE id = $1`,
			id, string(after.Status), after.UpdatedAt); err != nil {
			return err
		}
		auditAfter := map[string]any{"status": after.Status}
		if t.To == domain.PeriodHardClosed && cl.PendingAdjustments.Count > 0 {
			// Forced: CheckClose let it through. The override is the audit row.
			auditAfter["forced"] = true
			auditAfter["reason"] = t.Reason
			auditAfter["stranded_adjustment_requests"] = cl.PendingAdjustments.Count
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "period.transition", ResourceType: "accounting_period", ResourceID: id.String(),
			Before: map[string]any{"status": before.Status}, After: auditAfter,
		})
	})
	return out, cl, mapErr(err)
}

// PeriodChecklist reads what is still open for a period (6.19).
func (s *Store) PeriodChecklist(ctx context.Context, tenantID, id uuid.UUID, now time.Time) (domain.PeriodChecklist, error) {
	var out domain.PeriodChecklist
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		p, err := optionalPeriod(tx.QueryRow(ctx, `SELECT `+periodColumns+` FROM accounting_periods WHERE id = $1`, id))
		if err != nil {
			return err
		}
		if p == nil {
			return fmt.Errorf("accounting period %s: %w", id, app.ErrNotFound)
		}
		out, err = periodChecklistTx(ctx, tx, *p, now)
		return err
	})
	return out, err
}

// closeItems counts the rows of q, an `id, at` query over $1 = ledger,
// $2 = period end and $3 = period start, and lists the oldest few.
func closeItems(ctx context.Context, tx pgx.Tx, p domain.AccountingPeriod, q string) (domain.CloseItems, error) {
	var c domain.CloseItems
	err := tx.QueryRow(ctx, `
		WITH q AS (`+q+`)
		SELECT count(*), min(at),
		       (SELECT array_agg(id ORDER BY at, id) FROM (SELECT id, at FROM q ORDER BY at, id LIMIT $4) s)
		FROM q`, p.LedgerID, p.EndsAt, p.StartsAt, domain.CloseItemsSample).Scan(&c.Count, &c.OldestAt, &c.IDs)
	return c, err
}

// periodChecklistTx reads the checklist of p. An object counts when it
// started before the period end and is still open now: a hold created in the
// period and released since is not listed.
func periodChecklistTx(ctx context.Context, tx pgx.Tx, p domain.AccountingPeriod, now time.Time) (domain.PeriodChecklist, error) {
	c := domain.PeriodChecklist{PeriodID: p.ID, AsOf: p.EndsAt, GeneratedAt: now, OpenMovementsByStatus: map[string]int64{}}
	var err error
	if c.OpenMovements, err = closeItems(ctx, tx, p, `
		SELECT id, opened_at AS at FROM movements
		WHERE ledger_id = $1 AND closed_at IS NULL AND opened_at < $2 AND $3::timestamptz IS NOT NULL`); err != nil {
		return c, err
	}
	if c.TransitResiduals, err = closeItems(ctx, tx, p, `
		SELECT id, closed_at AS at FROM movements
		WHERE ledger_id = $1 AND transit_residual IS NOT NULL AND opened_at < $2 AND $3::timestamptz IS NOT NULL`); err != nil {
		return c, err
	}
	if c.ActiveHolds, err = closeItems(ctx, tx, p, `
		SELECT id, created_at AS at FROM holds
		WHERE ledger_id = $1 AND status = 'active' AND created_at < $2 AND $3::timestamptz IS NOT NULL`); err != nil {
		return c, err
	}
	if c.PendingAdjustments, err = closeItems(ctx, tx, p, `
		SELECT id, created_at AS at FROM adjustment_requests
		WHERE ledger_id = $1 AND status IN ('pending', 'approved') AND effective_at < $2 AND effective_at >= $3`); err != nil {
		return c, err
	}
	rows, err := tx.Query(ctx, `
		SELECT status, count(*) FROM movements
		WHERE ledger_id = $1 AND closed_at IS NULL AND opened_at < $2
		GROUP BY status`, p.LedgerID, p.EndsAt)
	if err != nil {
		return c, err
	}
	for rows.Next() {
		var st string
		var n int64
		if err := rows.Scan(&st, &n); err != nil {
			rows.Close()
			return c, err
		}
		c.OpenMovementsByStatus[st] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return c, err
	}
	if c.Suspense, err = suspenseBalancesTx(ctx, tx, p); err != nil {
		return c, err
	}
	// /coverage counts effective_at = as_of in; the period end is exclusive.
	var asOf *time.Time
	if end := p.EndsAt.Add(-time.Microsecond); end.Before(now) {
		asOf = &end
	}
	cov, err := coverageTx(ctx, tx, p.LedgerID, asOf)
	if err != nil {
		return c, err
	}
	for _, r := range cov {
		if !r.Covered() {
			c.Uncovered = append(c.Uncovered, r)
		}
	}
	return c, nil
}

// suspenseBalancesTx reads the balance of every suspense account of the
// ledger at the period end and the effective date of the oldest entry it
// still contains: walking the entries that grew it from the newest back, the
// first date at which they add up to the balance (FIFO).
func suspenseBalancesTx(ctx context.Context, tx pgx.Tx, p domain.AccountingPeriod) ([]domain.SuspenseBalance, error) {
	rows, err := tx.Query(ctx, `
		WITH e AS (
		         SELECT p.id, p.account_id, p.asset, t.effective_at,
		                p.direction = upper(a.normal_balance) AS grows,
		                CASE WHEN p.direction = upper(a.normal_balance) THEN p.amount ELSE -p.amount END AS signed
		         FROM postings p
		         JOIN transactions t ON t.id = p.transaction_id
		         JOIN accounts a ON a.id = p.account_id
		         WHERE a.ledger_id = $1 AND a.suspense
		           AND t.status IN ('posted', 'reversed') AND t.effective_at < $2),
		     b AS (SELECT account_id, asset, SUM(signed) AS balance FROM e
		           GROUP BY account_id, asset HAVING SUM(signed) <> 0),
		     g AS (SELECT account_id, asset, effective_at,
		                  SUM(signed) OVER (PARTITION BY account_id, asset ORDER BY effective_at DESC, id DESC) AS cum
		           FROM e WHERE grows)
		SELECT b.account_id, a.path, b.asset, b.balance::bigint,
		       CASE WHEN b.balance > 0 THEN (SELECT max(g.effective_at) FROM g
		            WHERE g.account_id = b.account_id AND g.asset = b.asset AND g.cum >= b.balance) END
		FROM b JOIN accounts a ON a.id = b.account_id
		ORDER BY a.path, b.asset`, p.LedgerID, p.EndsAt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.SuspenseBalance
	for rows.Next() {
		var sb domain.SuspenseBalance
		if err := rows.Scan(&sb.AccountID, &sb.Path, &sb.Asset, &sb.Balance, &sb.OldestAt); err != nil {
			return nil, err
		}
		out = append(out, sb)
	}
	return out, rows.Err()
}
