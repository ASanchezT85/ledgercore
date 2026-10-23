// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// The back office reads across tenants by design (roadmap 7.5): these queries
// run without tenant context, which the system_access policies allow, and only
// app.BackOfficeService — after it checked for a platform operator — calls them.

const summaryFrom = `
	FROM tenant_accounts a JOIN tenants t ON t.id = a.tenant_id`

// summaryCols is accountCols plus the tenant's name and slug and its first owner's email.
const summaryCols = accountCols + `, t.name, t.slug,
	COALESCE((SELECT u.email FROM users u WHERE u.tenant_id = a.tenant_id AND u.role = 'owner' ORDER BY u.created_at LIMIT 1), '')`

func scanSummary(row pgx.Row) (app.AccountSummary, error) {
	var s app.AccountSummary
	var status string
	err := row.Scan(append(accountDests(&s.Account, &status), &s.TenantName, &s.TenantSlug, &s.OwnerEmail)...)
	s.Account.Status = domain.AccountStatus(status)
	if errors.Is(err, pgx.ErrNoRows) {
		return app.AccountSummary{}, domain.ErrNotFound
	}
	if err != nil {
		return app.AccountSummary{}, fmt.Errorf("postgres: scan account summary: %w", err)
	}
	return s, nil
}

// GetAccountSummary implements app.BackOfficeRepository.
func (s *Store) GetAccountSummary(ctx context.Context, tenantID uuid.UUID) (app.AccountSummary, error) {
	return scanSummary(s.pool.QueryRow(ctx, `SELECT `+summaryCols+summaryFrom+` WHERE a.tenant_id = $1`, tenantID))
}

// ListAccounts implements app.BackOfficeRepository.
func (s *Store) ListAccounts(ctx context.Context, status domain.AccountStatus, limit int) ([]app.AccountSummary, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+summaryCols+summaryFrom+`
		WHERE a.tenant_id <> $1 AND ($2 = '' OR a.status = $2)
		ORDER BY COALESCE(a.submitted_at, a.created_at), a.tenant_id
		LIMIT $3`, domain.PlatformTenantID, string(status), limit)
	if err != nil {
		return nil, fmt.Errorf("postgres: list accounts: %w", err)
	}
	defer rows.Close()
	out := []app.AccountSummary{}
	for rows.Next() {
		sum, err := scanSummary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sum)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: iterate accounts: %w", err)
	}
	return out, nil
}

// AccountHistory implements app.BackOfficeRepository: the account's rows of
// the audit log, oldest first.
func (s *Store) AccountHistory(ctx context.Context, tenantID uuid.UUID) ([]app.AccountEvent, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT occurred_at, action, actor, COALESCE(before::text, ''), COALESCE(after::text, '')
		FROM audit_log WHERE tenant_id = $1 AND resource_type = 'account' ORDER BY id`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("postgres: account history: %w", err)
	}
	defer rows.Close()
	out := []app.AccountEvent{}
	for rows.Next() {
		var e app.AccountEvent
		if err := rows.Scan(&e.At, &e.Action, &e.Actor, &e.Before, &e.After); err != nil {
			return nil, fmt.Errorf("postgres: scan account event: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
