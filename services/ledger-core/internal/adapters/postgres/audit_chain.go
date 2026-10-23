// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"
)

// ListAuditLog returns the tenant's audit entries matching f in chain order
// (migration 0034; libs/go/audit).
func (s *Store) ListAuditLog(ctx context.Context, tenantID uuid.UUID, f audit.Filter) ([]audit.Entry, error) {
	var out []audit.Entry
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) (err error) {
		out, err = audit.Query(ctx, tx, tenantID, f)
		return err
	})
	return out, err
}

// VerifyAuditChain recomputes the tenant's audit hash chain; no breaks means
// it is intact.
func (s *Store) VerifyAuditChain(ctx context.Context, tenantID uuid.UUID) (audit.Head, []audit.Break, error) {
	var head audit.Head
	var breaks []audit.Break
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) (err error) {
		head, breaks, err = audit.Verify(ctx, tx, tenantID)
		return err
	})
	return head, breaks, err
}

// AuditHeads is the tenant's audit chain head as an anchor record, for the
// anchor-heads subcommand.
func (s *Store) AuditHeads(ctx context.Context, tenantID uuid.UUID, at time.Time) ([]audit.AnchorRecord, error) {
	return audit.Heads(ctx, s.pool, "ledger-core", []uuid.UUID{tenantID}, at)
}
