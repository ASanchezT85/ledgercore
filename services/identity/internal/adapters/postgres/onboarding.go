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
	"github.com/ASanchezT85/ledgercore/services/identity/internal/app"
	"github.com/ASanchezT85/ledgercore/services/identity/internal/domain"
)

// Audit rows written here carry ids, statuses and channels, never an email, a
// phone number, a code or a password. The back office's free-text reason is
// the one human-written field.

// accountCols is the account row plus whether an owner has a confirmed
// authenticator (derived on read).
const accountCols = `a.tenant_id, a.status, COALESCE(a.kind, ''), COALESCE(a.legal_name, ''), COALESCE(a.registration_number, ''),
	COALESCE(a.tax_id, ''), COALESCE(a.country, ''), COALESCE(a.region, ''), COALESCE(a.city, ''), COALESCE(a.address_line, ''),
	COALESCE(a.postal_code, ''), COALESCE(a.website, ''), COALESCE(a.phone, ''),
	a.email_verified_at, a.phone_verified_at, a.submitted_at, a.decided_at, COALESCE(a.decided_by, ''), COALESCE(a.decision_reason, ''),
	a.status_changed_at, a.created_at,
	EXISTS (SELECT 1 FROM user_totp t JOIN users u ON u.id = t.user_id
	        WHERE t.tenant_id = a.tenant_id AND t.confirmed_at IS NOT NULL AND u.role = 'owner')`

// accountDests are the scan targets of accountCols, in order; status receives
// the raw status string.
func accountDests(a *domain.Account, status *string) []any {
	p := &a.Profile
	return []any{&a.TenantID, status, &p.Kind, &p.LegalName, &p.RegistrationNumber, &p.TaxID, &p.Country, &p.Region,
		&p.City, &p.AddressLine, &p.PostalCode, &p.Website, &p.Phone,
		&a.EmailVerifiedAt, &a.PhoneVerifiedAt, &a.SubmittedAt, &a.DecidedAt, &a.DecidedBy, &a.DecisionReason,
		&a.StatusChangedAt, &a.CreatedAt, &a.TwoFactorEnrolled}
}

func scanAccount(row pgx.Row) (domain.Account, error) {
	var a domain.Account
	var status string
	err := row.Scan(accountDests(&a, &status)...)
	a.Status = domain.AccountStatus(status)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Account{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Account{}, fmt.Errorf("postgres: scan account: %w", err)
	}
	return a, nil
}

// GetAccount returns a tenant's onboarding record.
func (s *Store) GetAccount(ctx context.Context, tenantID uuid.UUID) (domain.Account, error) {
	return scanAccount(s.pool.QueryRow(ctx, `SELECT `+accountCols+` FROM tenant_accounts a WHERE a.tenant_id = $1`, tenantID))
}

// AccountStatus returns only the status; domain.ErrNotFound when the tenant has
// no record (which callers treat as "not allowed").
func (s *Store) AccountStatus(ctx context.Context, tenantID uuid.UUID) (domain.AccountStatus, error) {
	var st string
	err := s.pool.QueryRow(ctx, `SELECT status FROM tenant_accounts WHERE tenant_id = $1`, tenantID).Scan(&st)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("postgres: account status: %w", err)
	}
	return domain.AccountStatus(st), nil
}

// RegisterAccount creates the tenant, its active owner, the onboarding record
// and the first email code in one transaction.
func (s *Store) RegisterAccount(ctx context.Context, r app.Registration) error {
	ctx = audit.WithActor(ctx, userActor(r.Owner.ID))
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO tenants (id, name, slug, status, created_at) VALUES ($1, $2, $3, $4, $5)`,
			r.Tenant.ID, r.Tenant.Name, r.Tenant.Slug, r.Tenant.Status, r.Tenant.CreatedAt); err != nil {
			if isUnique(err, "tenants_slug_key") {
				return domain.ErrSlugConflict
			}
			return err
		}
		p := r.Profile
		if _, err := tx.Exec(ctx, `
			INSERT INTO tenant_accounts (tenant_id, status, kind, legal_name, registration_number, tax_id, country, region,
			                             city, address_line, postal_code, website, phone, status_changed_at, created_at)
			VALUES ($1, 'registered', $2, $3, NULLIF($4, ''), $5, $6, $7, $8, $9, $10, NULLIF($11, ''), $12, $13, $13)`,
			r.Tenant.ID, p.Kind, p.LegalName, p.RegistrationNumber, p.TaxID, p.Country, p.Region,
			p.City, p.AddressLine, p.PostalCode, p.Website, p.Phone, r.Tenant.CreatedAt); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, tenant_id, email, password_hash, role, status, created_at, activated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $7)`,
			r.Owner.ID, r.Owner.TenantID, r.Owner.Email, r.Owner.PasswordHash, string(r.Owner.Role), r.Owner.Status, r.Owner.CreatedAt); err != nil {
			if isUnique(err, "users_email_key") {
				return domain.ErrUserEmailTaken
			}
			return err
		}
		if err := insertCode(ctx, tx, r.Code); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: r.Tenant.ID, Action: "account.register", ResourceType: "account", ResourceID: r.Tenant.ID.String(),
			After: map[string]any{"status": domain.AccountRegistered, "kind": p.Kind, "country": p.Country},
		})
	})
	if errors.Is(err, domain.ErrSlugConflict) || errors.Is(err, domain.ErrUserEmailTaken) {
		return err
	}
	if err != nil {
		return fmt.Errorf("postgres: register account: %w", err)
	}
	return nil
}

func insertCode(ctx context.Context, tx pgx.Tx, c domain.VerificationCode) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO verification_codes (id, tenant_id, user_id, channel, secret_hash, expires_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		c.ID, c.TenantID, c.UserID, c.Channel, c.SecretHash, c.ExpiresAt, c.CreatedAt)
	return err
}

// IssueCode stores a new code for the channel after enforcing the cooldown and
// the hourly cap, and revokes the codes it replaces. The account row is locked
// so two concurrent requests cannot both pass the checks.
func (s *Store) IssueCode(ctx context.Context, vc domain.VerificationCode, now time.Time) error {
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM tenant_accounts WHERE tenant_id = $1 FOR UPDATE`, vc.TenantID); err != nil {
			return err
		}
		var last, oldestInHour *time.Time
		var inHour int
		if err := tx.QueryRow(ctx, `
			SELECT max(created_at), min(created_at) FILTER (WHERE created_at > $3), count(*) FILTER (WHERE created_at > $3)
			FROM verification_codes WHERE user_id = $1 AND channel = $2`,
			vc.UserID, vc.Channel, now.Add(-time.Hour)).Scan(&last, &oldestInHour, &inHour); err != nil {
			return err
		}
		if last != nil && now.Sub(*last) < domain.ResendCooldown {
			return app.CodeThrottledError{RetryAfter: domain.ResendCooldown - now.Sub(*last)}
		}
		if inHour >= domain.MaxCodesPerHour {
			return app.CodeThrottledError{RetryAfter: oldestInHour.Add(time.Hour).Sub(now)}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE verification_codes SET revoked_at = $3
			WHERE user_id = $1 AND channel = $2 AND consumed_at IS NULL AND revoked_at IS NULL`,
			vc.UserID, vc.Channel, now); err != nil {
			return err
		}
		if err := insertCode(ctx, tx, vc); err != nil {
			return err
		}
		return audit.Record(ctx, tx, audit.Event{
			TenantID: vc.TenantID, Action: "verification.code_sent", ResourceType: "account", ResourceID: vc.TenantID.String(),
			After: map[string]any{"channel": vc.Channel},
		})
	})
	var throttled app.CodeThrottledError
	if errors.As(err, &throttled) {
		return err
	}
	if err != nil {
		return fmt.Errorf("postgres: issue verification code: %w", err)
	}
	return nil
}

// VerifyCode implements app.OnboardingRepository. Returning (false, nil) after
// a wrong guess commits the attempt counter: that is the point.
func (s *Store) VerifyCode(ctx context.Context, tenantID, userID uuid.UUID, channel, code string, now time.Time) (bool, error) {
	ok := false
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		var id uuid.UUID
		var hash []byte
		var attempts int
		err := tx.QueryRow(ctx, `
			SELECT id, secret_hash, attempts FROM verification_codes
			WHERE user_id = $1 AND channel = $2 AND consumed_at IS NULL AND revoked_at IS NULL
			  AND expires_at > $3 AND attempts < $4
			ORDER BY created_at DESC LIMIT 1 FOR UPDATE`,
			userID, channel, now, domain.CodeMaxAttempts).Scan(&id, &hash, &attempts)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !domain.CodeMatches(id, code, hash) {
			if _, err := tx.Exec(ctx, `UPDATE verification_codes SET attempts = attempts + 1 WHERE id = $1`, id); err != nil {
				return err
			}
			if attempts+1 >= domain.CodeMaxAttempts {
				return audit.Record(ctx, tx, audit.Event{
					TenantID: tenantID, Action: "verification.exhausted", ResourceType: "account", ResourceID: tenantID.String(),
					After: map[string]any{"channel": channel},
				})
			}
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE verification_codes SET consumed_at = $2 WHERE id = $1`, id, now); err != nil {
			return err
		}
		col := "email_verified_at"
		if channel == domain.ChannelPhone {
			col = "phone_verified_at"
		}
		if _, err := tx.Exec(ctx, `UPDATE tenant_accounts SET `+col+` = $2 WHERE tenant_id = $1`, tenantID, now); err != nil {
			return err
		}
		ok = true
		return audit.Record(ctx, tx, audit.Event{
			TenantID: tenantID, Action: "verification.verified", ResourceType: "account", ResourceID: tenantID.String(),
			After: map[string]any{"channel": channel},
		})
	})
	if err != nil {
		return false, fmt.Errorf("postgres: verify code: %w", err)
	}
	return ok, nil
}

// recordTransition audits one status change.
func recordTransition(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, from, to domain.AccountStatus, reason string) error {
	after := map[string]any{"status": to}
	if reason != "" {
		after["reason"] = reason
	}
	return audit.Record(ctx, tx, audit.Event{
		TenantID: tenantID, Action: "account.status_changed", ResourceType: "account", ResourceID: tenantID.String(),
		Before: map[string]any{"status": from}, After: after,
	})
}

// AdvanceAccount implements app.OnboardingRepository.
func (s *Store) AdvanceAccount(ctx context.Context, tenantID uuid.UUID) (domain.AccountStatus, error) {
	var status domain.AccountStatus
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		var st string
		var emailOK, phoneOK bool
		err := tx.QueryRow(ctx, `
			SELECT status, email_verified_at IS NOT NULL, phone_verified_at IS NOT NULL
			FROM tenant_accounts WHERE tenant_id = $1 FOR UPDATE`, tenantID).Scan(&st, &emailOK, &phoneOK)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotFound
		}
		if err != nil {
			return err
		}
		var mfa bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM user_totp t JOIN users u ON u.id = t.user_id
			               WHERE t.tenant_id = $1 AND t.confirmed_at IS NOT NULL AND u.role = 'owner')`, tenantID).Scan(&mfa); err != nil {
			return err
		}
		status = domain.AccountStatus(st)
		for {
			var next domain.AccountStatus
			switch {
			case status == domain.AccountRegistered && emailOK:
				next = domain.AccountEmailVerified
			case status == domain.AccountEmailVerified && mfa:
				next = domain.AccountMFAEnrolled
			case status == domain.AccountMFAEnrolled && phoneOK:
				next = domain.AccountSandbox
			default:
				return nil
			}
			if _, err := tx.Exec(ctx, `UPDATE tenant_accounts SET status = $2, status_changed_at = now() WHERE tenant_id = $1`, tenantID, string(next)); err != nil {
				return err
			}
			if err := recordTransition(ctx, tx, tenantID, status, next, ""); err != nil {
				return err
			}
			status = next
		}
	})
	if errors.Is(err, domain.ErrNotFound) {
		return "", err
	}
	if err != nil {
		return "", fmt.Errorf("postgres: advance account: %w", err)
	}
	return status, nil
}

// TransitionAccount implements app.OnboardingRepository.
func (s *Store) TransitionAccount(ctx context.Context, tenantID uuid.UUID, from, to domain.AccountStatus, reason string, now time.Time) error {
	if !domain.CanTransition(from, to) {
		return domain.ErrInvalidTransition
	}
	err := pgxutil.WithSystemTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE tenant_accounts SET status = $3, status_changed_at = $4,
			    submitted_at    = CASE WHEN $3 = 'under_review' THEN $4 ELSE submitted_at END,
			    decided_at      = CASE WHEN $3 = 'under_review' THEN NULL ELSE $4 END,
			    decided_by      = CASE WHEN $3 = 'under_review' THEN NULL ELSE $5 END,
			    decision_reason = CASE WHEN $3 = 'under_review' THEN NULL ELSE NULLIF($6, '') END
			WHERE tenant_id = $1 AND status = $2`,
			tenantID, string(from), string(to), now, audit.ActorFromContext(ctx), reason)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrInvalidTransition
		}
		// A suspended account must not log in or sign anything: the tenant's
		// own status is what login, token issuance and signatures already check.
		switch {
		case to == domain.AccountSuspended:
			_, err = tx.Exec(ctx, `UPDATE tenants SET status = $2 WHERE id = $1`, tenantID, domain.TenantStatusSuspended)
		case from == domain.AccountSuspended:
			_, err = tx.Exec(ctx, `UPDATE tenants SET status = $2 WHERE id = $1`, tenantID, domain.TenantStatusActive)
		}
		if err != nil {
			return err
		}
		return recordTransition(ctx, tx, tenantID, from, to, reason)
	})
	if errors.Is(err, domain.ErrInvalidTransition) {
		return err
	}
	if err != nil {
		return fmt.Errorf("postgres: transition account: %w", err)
	}
	return nil
}
