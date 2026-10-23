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
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

const credentialColumns = `id, tenant_id, environment, name, api_key, secret_enc, scopes, allowed_cidrs,
	ip_mode, created_by, created_at, expires_at, revoked_at, rotated_to`

func scanCredential(row pgx.Row) (domain.APICredential, error) {
	var c domain.APICredential
	err := row.Scan(&c.ID, &c.TenantID, &c.Environment, &c.Name, &c.APIKey, &c.SecretEnc, &c.Scopes, &c.AllowedCIDRs,
		&c.IPMode, &c.CreatedBy, &c.CreatedAt, &c.ExpiresAt, &c.RevokedAt, &c.RotatedTo)
	return c, err
}

func insertCredential(ctx context.Context, tx pgx.Tx, c domain.APICredential) error {
	cidrs := c.AllowedCIDRs
	if cidrs == nil {
		cidrs = []string{} // the column is NOT NULL
	}
	mode := c.IPMode
	if mode == "" {
		mode = domain.IPModeObserve
	}
	_, err := tx.Exec(ctx,
		`INSERT INTO api_credentials (`+credentialColumns+`)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
		c.ID, c.TenantID, c.Environment, c.Name, c.APIKey, c.SecretEnc, c.Scopes, cidrs,
		mode, c.CreatedBy, c.CreatedAt, c.ExpiresAt, c.RevokedAt, c.RotatedTo)
	return err
}

// CreateCredential inserts a credential and its audit row (which carries
// neither the secret nor its sealed form).
func (s *Store) CreateCredential(ctx context.Context, c domain.APICredential) error {
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		if err := insertCredential(ctx, tx, c); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: c.TenantID, Action: "api_credential.create", ResourceType: "api_credential", ResourceID: c.ID.String(),
			After: map[string]any{"environment": c.Environment, "name": c.Name, "api_key": c.APIKey,
				"scopes": c.Scopes, "expires_at": c.ExpiresAt, "allowed_cidrs": c.AllowedCIDRs, "ip_mode": c.IPMode},
		})
	})
	if err != nil {
		return fmt.Errorf("postgres: insert api credential: %w", err)
	}
	return nil
}

// GetCredentialByAPIKey looks a credential up by its public key id.
func (s *Store) GetCredentialByAPIKey(ctx context.Context, apiKey string) (domain.APICredential, error) {
	c, err := scanCredential(s.pool.QueryRow(ctx,
		`SELECT `+credentialColumns+` FROM api_credentials WHERE api_key = $1`, apiKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.APICredential{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.APICredential{}, fmt.Errorf("postgres: get api credential by key: %w", err)
	}
	return c, nil
}

// GetCredential looks a credential up by id.
func (s *Store) GetCredential(ctx context.Context, id uuid.UUID) (domain.APICredential, error) {
	c, err := scanCredential(s.pool.QueryRow(ctx,
		`SELECT `+credentialColumns+` FROM api_credentials WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.APICredential{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.APICredential{}, fmt.Errorf("postgres: get api credential: %w", err)
	}
	return c, nil
}

// ListCredentials returns a tenant's credentials, newest first.
func (s *Store) ListCredentials(ctx context.Context, tenantID uuid.UUID) ([]domain.APICredential, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+credentialColumns+` FROM api_credentials WHERE tenant_id = $1
		 ORDER BY created_at DESC, id DESC`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("postgres: list api credentials: %w", err)
	}
	defer rows.Close()
	var out []domain.APICredential
	for rows.Next() {
		c, err := scanCredential(rows)
		if err != nil {
			return nil, fmt.Errorf("postgres: scan api credential: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("postgres: iterate api credentials: %w", err)
	}
	return out, nil
}

// RotateCredential inserts next and ends prev's term in one transaction.
func (s *Store) RotateCredential(ctx context.Context, prev uuid.UUID, prevExpiresAt time.Time, next domain.APICredential) error {
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		if err := insertCredential(ctx, tx, next); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx,
			`UPDATE api_credentials SET expires_at = $2, rotated_to = $3
			 WHERE id = $1 AND revoked_at IS NULL AND rotated_to IS NULL`, prev, prevExpiresAt, next.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrNotFound // revoked or rotated by a concurrent call
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: next.TenantID, Action: "api_credential.rotate", ResourceType: "api_credential", ResourceID: prev.String(),
			After: map[string]any{"rotated_to": next.ID, "api_key": next.APIKey, "previous_expires_at": prevExpiresAt,
				"expires_at": next.ExpiresAt},
		})
	})
	if errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if err != nil {
		return fmt.Errorf("postgres: rotate api credential: %w", err)
	}
	return nil
}

// RevokeCredential marks a credential revoked; revoking twice is a no-op.
func (s *Store) RevokeCredential(ctx context.Context, id uuid.UUID) error {
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		var tenantID uuid.UUID
		var revokedAt time.Time
		err := tx.QueryRow(ctx,
			`UPDATE api_credentials SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL
			 RETURNING tenant_id, revoked_at`, id).Scan(&tenantID, &revokedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "api_credential.revoke", ResourceType: "api_credential", ResourceID: id.String(),
			Before: map[string]any{"revoked_at": nil}, After: map[string]any{"revoked_at": revokedAt},
		})
	})
	if err != nil {
		return fmt.Errorf("postgres: revoke api credential: %w", err)
	}
	return nil
}

// UpdateIPAllowlist replaces the list and mode and audits the change.
func (s *Store) UpdateIPAllowlist(ctx context.Context, prev domain.APICredential, cidrs []string, mode string) error {
	if cidrs == nil {
		cidrs = []string{}
	}
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE api_credentials SET allowed_cidrs = $2, ip_mode = $3 WHERE id = $1 AND revoked_at IS NULL`,
			prev.ID, cidrs, mode)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrNotFound
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: prev.TenantID, Action: "api_credential.ip_allowlist.update", ResourceType: "api_credential", ResourceID: prev.ID.String(),
			Before: map[string]any{"allowed_cidrs": prev.AllowedCIDRs, "ip_mode": prev.IPMode},
			After:  map[string]any{"allowed_cidrs": cidrs, "ip_mode": mode, "api_key": prev.APIKey},
		})
	})
	if errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if err != nil {
		return fmt.Errorf("postgres: update ip allowlist: %w", err)
	}
	return nil
}

// RecordIPEvent upserts the (credential, ip, outcome) counter. A rejection also
// leaves an audit row with its error code: every refusal is traceable, while
// the counter keeps a noisy client from growing the events table.
// ponytail: one audit row per rejected request; sample per (credential, ip) if a
// misconfigured client ever floods it.
func (s *Store) RecordIPEvent(ctx context.Context, c domain.APICredential, ip, outcome string) error {
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO api_credential_ip_events (credential_id, tenant_id, ip, outcome)
			 VALUES ($1, $2, $3, $4)
			 ON CONFLICT (credential_id, ip, outcome)
			 DO UPDATE SET hits = api_credential_ip_events.hits + 1, last_seen_at = now()`,
			c.ID, c.TenantID, ip, outcome); err != nil {
			return err
		}
		if outcome != "rejected" {
			return nil
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: c.TenantID, Action: "api_credential.ip_rejected", ResourceType: "api_credential", ResourceID: c.ID.String(),
			After: map[string]any{"code": "ip_not_allowed", "ip": ip, "api_key": c.APIKey},
		})
	})
	if err != nil {
		return fmt.Errorf("postgres: record ip event: %w", err)
	}
	return nil
}

// ListIPEvents reads under the tenant's RLS, so another tenant's rows are
// invisible even if a credential id leaks.
func (s *Store) ListIPEvents(ctx context.Context, tenantID, credentialID uuid.UUID, limit int) ([]domain.IPEvent, error) {
	var out []domain.IPEvent
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT ip, outcome, hits, first_seen_at, last_seen_at FROM api_credential_ip_events
			 WHERE credential_id = $1 ORDER BY last_seen_at DESC, ip LIMIT $2`, credentialID, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.IPEvent
			if err := rows.Scan(&e.IP, &e.Outcome, &e.Hits, &e.FirstSeenAt, &e.LastSeenAt); err != nil {
				return err
			}
			out = append(out, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: list ip events: %w", err)
	}
	return out, nil
}

// ConsumeNonce records the nonce; false means it was already there (replay).
func (s *Store) ConsumeNonce(ctx context.Context, credentialID uuid.UUID, nonce string, expiresAt time.Time) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`INSERT INTO signature_nonces (credential_id, nonce, expires_at) VALUES ($1, $2, $3)
		 ON CONFLICT (credential_id, nonce) DO NOTHING`, credentialID, nonce, expiresAt)
	if err != nil {
		return false, fmt.Errorf("postgres: consume nonce: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// PurgeNonces deletes nonces whose retention ended.
func (s *Store) PurgeNonces(ctx context.Context, now time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM signature_nonces WHERE expires_at < $1`, now)
	if err != nil {
		return 0, fmt.Errorf("postgres: purge nonces: %w", err)
	}
	return tag.RowsAffected(), nil
}
