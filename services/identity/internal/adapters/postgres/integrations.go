// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// Integration secrets belong to the platform (roadmap 7.9): their audit rows go
// under the platform tenant and, like every audit row, never carry the value.

// ListIntegrationSecrets implements app.IntegrationRepository: metadata only.
func (s *Store) ListIntegrationSecrets(ctx context.Context) ([]app.IntegrationSecret, error) {
	rows, err := s.pool.Query(ctx, `SELECT provider, environment, name, rotated_at, rotated_by FROM integration_secrets`)
	if err != nil {
		return nil, fmt.Errorf("postgres: list integration secrets: %w", err)
	}
	defer rows.Close()
	var out []app.IntegrationSecret
	for rows.Next() {
		var r app.IntegrationSecret
		if err := rows.Scan(&r.Provider, &r.Environment, &r.Name, &r.RotatedAt, &r.RotatedBy); err != nil {
			return nil, fmt.Errorf("postgres: scan integration secret: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetIntegrationSecret implements app.IntegrationRepository.
func (s *Store) GetIntegrationSecret(ctx context.Context, provider, environment, name string) (string, error) {
	var sealed string
	err := s.pool.QueryRow(ctx,
		`SELECT secret_enc FROM integration_secrets WHERE provider = $1 AND environment = $2 AND name = $3`,
		provider, environment, name).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("postgres: get integration secret: %w", err)
	}
	return sealed, nil
}

// PutIntegrationSecret implements app.IntegrationRepository.
func (s *Store) PutIntegrationSecret(ctx context.Context, provider, environment, name, sealed string, now time.Time) (bool, error) {
	var created bool
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			INSERT INTO integration_secrets (provider, environment, name, secret_enc, created_at, rotated_at, rotated_by)
			VALUES ($1, $2, $3, $4, $5, $5, $6)
			ON CONFLICT (provider, environment, name)
			DO UPDATE SET secret_enc = EXCLUDED.secret_enc, rotated_at = EXCLUDED.rotated_at, rotated_by = EXCLUDED.rotated_by
			RETURNING (xmax = 0)`,
			provider, environment, name, sealed, now, audit.ActorFromContext(ctx)).Scan(&created); err != nil {
			return err
		}
		action := "integration_secret.rotate"
		if created {
			action = "integration_secret.set"
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: domain.PlatformTenantID, Action: action, ResourceType: "integration_secret",
			ResourceID: provider + "/" + environment + "/" + name,
			After:      map[string]any{"rotated_at": now},
		})
	})
	if err != nil {
		return false, fmt.Errorf("postgres: put integration secret: %w", err)
	}
	return created, nil
}

// DeleteIntegrationSecret implements app.IntegrationRepository.
func (s *Store) DeleteIntegrationSecret(ctx context.Context, provider, environment, name string) error {
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`DELETE FROM integration_secrets WHERE provider = $1 AND environment = $2 AND name = $3`,
			provider, environment, name)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrNotFound
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: domain.PlatformTenantID, Action: "integration_secret.delete", ResourceType: "integration_secret",
			ResourceID: provider + "/" + environment + "/" + name,
		})
	})
	if errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if err != nil {
		return fmt.Errorf("postgres: delete integration secret: %w", err)
	}
	return nil
}
