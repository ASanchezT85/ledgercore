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

const coverageSnapshotColumns = `id, tenant_id, ledger_id, as_of, report, snapshot_hash, taken_by, taken_at`

func scanCoverageSnapshot(row pgx.Row) (domain.CoverageSnapshot, error) {
	var c domain.CoverageSnapshot
	err := row.Scan(&c.ID, &c.TenantID, &c.LedgerID, &c.AsOf, &c.Report, &c.Hash, &c.TakenBy, &c.TakenAt)
	c.AsOf, c.TakenAt = c.AsOf.UTC(), c.TakenAt.UTC()
	return c, err
}

// CreateCoverageSnapshot computes the ledger's coverage at asOf and stores it,
// in one transaction, with its canonical report and hash. The row is never
// edited afterwards (trigger coverage_snapshots_immutable).
func (s *Store) CreateCoverageSnapshot(ctx context.Context, tenantID, ledgerID uuid.UUID, asOf, now time.Time) (domain.CoverageSnapshot, error) {
	var out domain.CoverageSnapshot
	// timestamptz keeps microseconds: hash the instant the database will store.
	asOf, now = asOf.Truncate(time.Microsecond), now.Truncate(time.Microsecond)
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := coverageTx(ctx, tx, ledgerID, &asOf)
		if err != nil {
			return err
		}
		out = domain.NewCoverageSnapshot(uuid.New(), tenantID, ledgerID, asOf, rows, audit.ActorFromContext(ctx), now)
		_, err = tx.Exec(ctx, `
			INSERT INTO coverage_snapshots (id, tenant_id, ledger_id, as_of, report, snapshot_hash, taken_by, taken_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			out.ID, out.TenantID, out.LedgerID, out.AsOf, out.Report, out.Hash, out.TakenBy, out.TakenAt)
		return err
	})
	return out, mapErr(err)
}

// GetCoverageSnapshot reads one snapshot.
func (s *Store) GetCoverageSnapshot(ctx context.Context, tenantID, id uuid.UUID) (domain.CoverageSnapshot, error) {
	var out domain.CoverageSnapshot
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var err error
		out, err = scanCoverageSnapshot(tx.QueryRow(ctx,
			`SELECT `+coverageSnapshotColumns+` FROM coverage_snapshots WHERE id = $1`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("coverage snapshot %s: %w", id, app.ErrNotFound)
		}
		return err
	})
	return out, mapErr(err)
}

// ListCoverageSnapshots pages through a ledger's snapshots, newest first.
func (s *Store) ListCoverageSnapshots(ctx context.Context, tenantID, ledgerID uuid.UUID, page app.Page) ([]domain.CoverageSnapshot, error) {
	cAt, cID := cursorArgs(page.Cursor)
	var out []domain.CoverageSnapshot
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ledgers WHERE id = $1)`, ledgerID).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("ledger %s: %w", ledgerID, app.ErrNotFound)
		}
		rows, err := tx.Query(ctx, `
			SELECT `+coverageSnapshotColumns+`
			FROM coverage_snapshots
			WHERE ledger_id = $1
			  AND ($2::timestamptz IS NULL OR (taken_at, id) < ($2, $3::uuid))
			ORDER BY taken_at DESC, id DESC
			LIMIT $4`, ledgerID, cAt, cID, normalizeLimit(page.Limit))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			c, err := scanCoverageSnapshot(rows)
			if err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, mapErr(err)
}

// LatestCoverageSnapshots returns the most recently taken snapshot of every
// ledger of the tenant that has one: what the daily anchor publishes next to
// the chain heads (docs/ledger-hash-chain.md).
func (s *Store) LatestCoverageSnapshots(ctx context.Context, tenantID uuid.UUID) ([]domain.CoverageSnapshot, error) {
	var out []domain.CoverageSnapshot
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT DISTINCT ON (ledger_id) `+coverageSnapshotColumns+`
			FROM coverage_snapshots
			ORDER BY ledger_id, seq DESC`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			c, err := scanCoverageSnapshot(rows)
			if err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, err
}
