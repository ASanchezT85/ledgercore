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

// Audit rows carry ids and names, never a credential.

// ListPasskeys returns the user's live (not revoked) passkeys, oldest first.
func (s *Store) ListPasskeys(ctx context.Context, tenantID, userID uuid.UUID) ([]domain.Passkey, error) {
	var out []domain.Passkey
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx,
			`SELECT id, credential_id, credential, name, created_at, last_used_at
			 FROM user_passkeys WHERE user_id = $1 AND revoked_at IS NULL ORDER BY created_at, id`, userID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p domain.Passkey
			if err := rows.Scan(&p.ID, &p.CredentialID, &p.Credential, &p.Name, &p.CreatedAt, &p.LastUsedAt); err != nil {
				return err
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: list passkeys: %w", err)
	}
	return out, nil
}

// SaveCeremony stores the server half of a ceremony.
func (s *Store) SaveCeremony(ctx context.Context, tenantID, userID uuid.UUID, kind string, data []byte, expires time.Time) (uuid.UUID, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.Nil, err
	}
	err = pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		// The user's expired ceremonies are dropped on the way: no sweeper needed.
		if _, err := tx.Exec(ctx, `DELETE FROM passkey_ceremonies WHERE user_id = $1 AND expires_at < now()`, userID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO passkey_ceremonies (id, tenant_id, user_id, kind, session_data, expires_at) VALUES ($1, $2, $3, $4, $5, $6)`,
			id, tenantID, userID, kind, data, expires)
		return err
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("postgres: save passkey ceremony: %w", err)
	}
	return id, nil
}

// TakeCeremony returns and deletes a live ceremony of the user: a challenge
// works once. domain.ErrNotFound when it is unknown, expired, of another kind
// or another user's.
func (s *Store) TakeCeremony(ctx context.Context, tenantID, userID, id uuid.UUID, kind string) ([]byte, error) {
	var data []byte
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx,
			`DELETE FROM passkey_ceremonies WHERE id = $1 AND user_id = $2 AND kind = $3 AND expires_at > now() RETURNING session_data`,
			id, userID, kind).Scan(&data)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotFound
		}
		return err
	})
	if errors.Is(err, domain.ErrNotFound) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("postgres: take passkey ceremony: %w", err)
	}
	return data, nil
}

// AddPasskey stores a verified credential and audits it.
func (s *Store) AddPasskey(ctx context.Context, tenantID, userID uuid.UUID, credentialID, credential []byte, name string) (domain.Passkey, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return domain.Passkey{}, err
	}
	p := domain.Passkey{ID: id, CredentialID: credentialID, Credential: credential, Name: name}
	err = pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx,
			`INSERT INTO user_passkeys (id, tenant_id, user_id, credential_id, credential, name) VALUES ($1, $2, $3, $4, $5, $6) RETURNING created_at`,
			id, tenantID, userID, credentialID, credential, name).Scan(&p.CreatedAt); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "2fa.passkey_added", ResourceType: "user", ResourceID: userID.String(),
			After: map[string]any{"passkey_id": id, "name": name},
		})
	})
	if err != nil {
		return domain.Passkey{}, fmt.Errorf("postgres: add passkey: %w", err)
	}
	return p, nil
}

// RevokePasskey revokes one passkey of the user; domain.ErrNotFound when it is
// not theirs or already revoked.
func (s *Store) RevokePasskey(ctx context.Context, tenantID, userID, id uuid.UUID) error {
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE user_passkeys SET revoked_at = now() WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL`, id, userID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrNotFound
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "2fa.passkey_revoked", ResourceType: "user", ResourceID: userID.String(),
			After: map[string]any{"passkey_id": id},
		})
	})
	if errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if err != nil {
		return fmt.Errorf("postgres: revoke passkey: %w", err)
	}
	return nil
}

// TouchPasskey stores the credential record after a successful assertion (new
// sign counter) and audits action.
func (s *Store) TouchPasskey(ctx context.Context, tenantID, userID uuid.UUID, credentialID, credential []byte, action string) error {
	err := pgxutil.WithTenantTx(ctx, s.pool, tenantID, func(tx pgx.Tx) error {
		var id uuid.UUID
		err := tx.QueryRow(ctx,
			`UPDATE user_passkeys SET credential = $3, last_used_at = now()
			 WHERE credential_id = $1 AND user_id = $2 AND revoked_at IS NULL RETURNING id`,
			credentialID, userID, credential).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotFound
		}
		if err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: action, ResourceType: "user", ResourceID: userID.String(),
			After: map[string]any{"passkey_id": id},
		})
	})
	if errors.Is(err, domain.ErrNotFound) {
		return err
	}
	if err != nil {
		return fmt.Errorf("postgres: touch passkey: %w", err)
	}
	return nil
}
