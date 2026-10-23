// Copyright 2025-2026 Alexander J. Sánchez T.
// SPDX-License-Identifier: LicenseRef-Proprietary

package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/ASanchezT85/ledgercore/libs/go/audit"
	"github.com/ASanchezT85/ledgercore/libs/go/events"
	"github.com/ASanchezT85/ledgercore/libs/go/pgxutil"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// ---- Sandbox signup (atomic provisioning) ------------------------------------

// ProvisionSandboxTenant creates the tenant, its sandbox API key and the
// signup record in ONE transaction, enforcing the global per-day cap with a
// serialized count (the signups table is locked for the check+insert window
// so concurrent signups cannot race past the limit). Nothing is persisted if
// any step fails.
func (s *Store) ProvisionSandboxTenant(ctx context.Context, email string, t domain.Tenant, k domain.APIKey, owner *app.Invitation, dailyLimit int) error {
	return pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		// Serialize the daily-cap check against concurrent signups.
		if _, err := tx.Exec(ctx, `LOCK TABLE sandbox_signups IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return fmt.Errorf("postgres: lock sandbox_signups: %w", err)
		}
		var todays int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM sandbox_signups WHERE created_at >= date_trunc('day', now())`,
		).Scan(&todays); err != nil {
			return fmt.Errorf("postgres: count today's signups: %w", err)
		}
		if todays >= dailyLimit {
			return domain.ErrSignupLimitReached
		}

		if _, err := tx.Exec(ctx,
			`INSERT INTO tenants (id, name, slug, status, created_at, expires_at) VALUES ($1, $2, $3, $4, $5, $6)`,
			t.ID, t.Name, t.Slug, t.Status, t.CreatedAt, t.ExpiresAt,
		); err != nil {
			if isUnique(err, "tenants_slug_key") {
				return domain.ErrSlugConflict
			}
			return fmt.Errorf("postgres: insert sandbox tenant: %w", err)
		}
		// The public sandbox gives sandbox keys at once and never live ones.
		if _, err := tx.Exec(ctx,
			`INSERT INTO tenant_accounts (tenant_id, status, created_at) VALUES ($1, 'sandbox', $2)`,
			t.ID, t.CreatedAt); err != nil {
			return fmt.Errorf("postgres: insert sandbox account: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO api_keys (id, tenant_id, environment, name, key_prefix, secret_hash, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			k.ID, k.TenantID, k.Environment, k.Name, k.KeyPrefix, k.SecretHash, k.CreatedAt,
		); err != nil {
			return fmt.Errorf("postgres: insert sandbox api key: %w", err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO sandbox_signups (email, tenant_id, created_at) VALUES ($1, $2, $3)`,
			email, t.ID, t.CreatedAt,
		); err != nil {
			if isUnique(err, "sandbox_signups_pkey") {
				return domain.ErrEmailTaken
			}
			return fmt.Errorf("postgres: insert sandbox signup: %w", err)
		}
		if owner != nil {
			if _, err := tx.Exec(ctx,
				`INSERT INTO users (id, tenant_id, email, role, status, created_at) VALUES ($1, $2, $3, $4, 'invited', $5)`,
				owner.User.ID, t.ID, owner.User.Email, string(owner.User.Role), owner.User.CreatedAt,
			); err != nil {
				if isUnique(err, "users_email_key") {
					return domain.ErrEmailTaken
				}
				return fmt.Errorf("postgres: insert sandbox owner: %w", err)
			}
			if err := insertToken(ctx, tx, owner.User, domain.TokenKindInvite, owner.TokenHash, owner.ExpiresAt); err != nil {
				return fmt.Errorf("postgres: insert owner invitation: %w", err)
			}
			return audit.Record(audit.WithActor(ctx, audit.ActorSystem), tx, audit.Event{
				TenantID: t.ID, Action: "user.invite", ResourceType: "user", ResourceID: owner.User.ID.String(),
				After: map[string]any{"role": owner.User.Role, "status": owner.User.Status},
			})
		}
		return nil
	})
}

func isUnique(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == uniqueViolation && pgErr.ConstraintName == constraint
}

// ---- Sweeper ------------------------------------------------------------------

// ExpiredSandboxTenants returns sandbox tenants past their TTL that have not
// been announced yet (status still active or suspended).
func (s *Store) ExpiredSandboxTenants(ctx context.Context, now time.Time) ([]domain.Tenant, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT t.id, t.name, t.slug, t.status, t.created_at, t.expires_at
		FROM tenants t
		WHERE t.expires_at IS NOT NULL
		  AND t.expires_at < $1
		  AND t.status IN ('active', 'suspended')
		ORDER BY t.expires_at`, now)
	if err != nil {
		return nil, fmt.Errorf("postgres: select expired sandbox tenants: %w", err)
	}
	defer rows.Close()
	var out []domain.Tenant
	for rows.Next() {
		var t domain.Tenant
		if err := rows.Scan(&t.ID, &t.Name, &t.Slug, &t.Status, &t.CreatedAt, &t.ExpiresAt); err != nil {
			return nil, fmt.Errorf("postgres: scan expired tenant: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// MarkTenantPurging flips the tenant to purging AND enqueues the expiry
// envelope in the outbox, in one transaction. Idempotent: if the tenant is
// no longer active/suspended nothing happens (no duplicate event).
func (s *Store) MarkTenantPurging(ctx context.Context, env events.Envelope) error {
	payload, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("postgres: marshal expiry envelope: %w", err)
	}
	return pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE tenants SET status = $1 WHERE id = $2 AND status IN ('active', 'suspended')`,
			domain.TenantStatusPurging, env.TenantID,
		)
		if err != nil {
			return fmt.Errorf("postgres: mark tenant purging: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return nil // already announced by a concurrent sweep
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO outbox (tenant_id, topic, envelope) VALUES ($1, $2, $3)`,
			env.TenantID, env.Type, payload,
		); err != nil {
			return fmt.Errorf("postgres: enqueue expiry event: %w", err)
		}
		return audit.Record(audit.WithActor(ctx, audit.ActorSystem), tx, audit.Event{
			TenantID: env.TenantID, Action: "tenant.expire", ResourceType: "tenant", ResourceID: env.TenantID.String(),
			After: map[string]any{"status": domain.TenantStatusPurging},
		})
	})
}

// PurgeableTenants returns purging tenants whose expiry is older than the
// grace period (expires_at < now - grace).
func (s *Store) PurgeableTenants(ctx context.Context, cutoff time.Time) ([]uuid.UUID, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id FROM tenants WHERE status = $1 AND expires_at < $2`,
		domain.TenantStatusPurging, cutoff,
	)
	if err != nil {
		return nil, fmt.Errorf("postgres: select purgeable tenants: %w", err)
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("postgres: scan purgeable tenant: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// FinalizeTenantPurge deletes the tenant's API keys and marks it purged, in
// one transaction. Idempotent by the status guard.
func (s *Store) FinalizeTenantPurge(ctx context.Context, tenantID uuid.UUID) (int64, error) {
	var deletedKeys int64
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE tenants SET status = $1 WHERE id = $2 AND status = $3`,
			domain.TenantStatusPurged, tenantID, domain.TenantStatusPurging,
		)
		if err != nil {
			return fmt.Errorf("postgres: mark tenant purged: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		del, err := tx.Exec(ctx, `DELETE FROM api_keys WHERE tenant_id = $1`, tenantID)
		if err != nil {
			return fmt.Errorf("postgres: delete tenant api keys: %w", err)
		}
		deletedKeys = del.RowsAffected()
		// API credentials (ADR-023) go too; their nonces cascade.
		if _, err := tx.Exec(ctx, `DELETE FROM api_credentials WHERE tenant_id = $1`, tenantID); err != nil {
			return fmt.Errorf("postgres: delete tenant api credentials: %w", err)
		}
		// Console users go with the tenant (their sessions and tokens cascade).
		if _, err := tx.Exec(ctx, `DELETE FROM users WHERE tenant_id = $1`, tenantID); err != nil {
			return fmt.Errorf("postgres: delete tenant users: %w", err)
		}
		return audit.Record(audit.WithActor(ctx, audit.ActorSystem), tx, audit.Event{
			TenantID: tenantID, Action: "tenant.purge", ResourceType: "tenant", ResourceID: tenantID.String(),
			Before: map[string]any{"status": domain.TenantStatusPurging},
			After:  map[string]any{"status": domain.TenantStatusPurged, "api_keys_deleted": deletedKeys},
		})
	})
	return deletedKeys, err
}
